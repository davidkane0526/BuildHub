package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func daemon(args []string) error {
	flags := flag.NewFlagSet("buildhubd", flag.ContinueOnError)
	database := flags.String("db", "/var/lib/buildhub/buildhub.db", "SQLite database path")
	socket := flags.String("socket", defaultSocket, "Unix socket path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*socket) || !filepath.IsAbs(*database) {
		return errors.New("service requires absolute db and socket paths")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	lock, err := os.OpenFile(*database+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock BuildHub database: %w", err)
	}
	listener, err := openSocket(*socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	db, err := openStore(ctx, *database)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := recoverMockAttempts(ctx, db); err != nil {
		return err
	}
	boxes, err := loadInstaBoxes(os.Getenv("CREDENTIALS_DIRECTORY"))
	if err != nil {
		return err
	}
	profiles, err := loadProjects(os.Getenv("CREDENTIALS_DIRECTORY"))
	if err != nil {
		return err
	}
	remote := &remoteScheduler{db: db, profiles: profiles, stateDir: filepath.Dir(*database),
		logDir: filepath.Join(filepath.Dir(*database), "logs"), ingress: make(chan struct{}, 2)}
	if err := os.MkdirAll(remote.logDir, 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(remote.stateDir, "inputs"), 0700); err != nil {
		return err
	}
	provider := "mock"
	if len(boxes) > 0 {
		provider = "instabox"
		remote.box = boxes[0]
		if err := assignLegacyWorker(ctx, db, remote.box.machine); err != nil {
			return err
		}
	}
	if len(boxes) == 2 {
		remote.backup = boxes[1]
	}

	work := make(chan struct{}, 1)
	shared := api(db, work, remote, provider)
	web, webListener, err := startPanel(db, remote, work, shared)
	if err != nil {
		return err
	}
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		schedule(ctx, db, work, remote)
	}()
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for ctx.Err() == nil {
			for project := range remote.profiles {
				if err := remote.prune(ctx, project); err != nil && ctx.Err() == nil {
					log.Printf("prune artifact archive: %v", err)
				}
			}
			if err := remote.pruneInputs(ctx); err != nil && ctx.Err() == nil {
				log.Printf("prune snapshot archive: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-tick.C:
			}
		}
	}()
	wakeScheduler(work)

	server := &http.Server{
		Handler: shared, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8 << 10,
	}
	serverDone := make(chan error, 2)
	go func() { serverDone <- server.Serve(listener) }()
	if web != nil {
		defer webListener.Close()
		go func() { serverDone <- web.Serve(webListener) }()
	}
	log.Printf("BuildHub ready; provider=%s", provider)
	select {
	case err = <-serverDone:
	case <-ctx.Done():
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
		_ = server.Close()
		err = errors.Join(err, shutdownErr)
	}
	if web != nil {
		if shutdownErr := web.Shutdown(shutdown); shutdownErr != nil {
			_ = web.Close()
			err = errors.Join(err, shutdownErr)
		}
	}
	<-schedulerDone
	<-maintenanceDone
	return err
}

func openSocket(path string) (*net.UnixListener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("refusing to replace a non-socket file")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, dialErr := (&net.Dialer{}).DialContext(ctx, "unix", path)
		if dialErr == nil {
			conn.Close()
			return nil, errors.New("socket already serves a live process")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, dialErr
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0660); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func wakeScheduler(work chan<- struct{}) {
	select {
	case work <- struct{}{}:
	default:
	}
}

func api(db *sql.DB, work chan<- struct{}, remote *remoteScheduler, provider string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/doctor", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			writeAPIError(w, err)
			return
		}
		milestone := "M1"
		if remote.box != nil {
			milestone = "M2"
			if len(remote.profiles) > 0 {
				milestone = "M3"
				if os.Getenv("BUILDHUB_WEB_ORIGIN") != "" {
					milestone = "M4"
				}
			}
		}
		writeJSON(w, 200, map[string]any{"status": "ok", "provider": provider, "milestone": milestone, "workers": remote.workerCount()})
	})
	mux.HandleFunc("POST /v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(25 * time.Second))
		var request submission
		body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		body.DisallowUnknownFields()
		if body.Decode(&request) != nil || body.Decode(new(any)) != io.EOF {
			writeJSON(w, 400, apiError{Error: "invalid submission JSON"})
			return
		}
		j, code, err := remote.submitted(r, request, false)
		replySubmission(w, work, j, code, err)
	})
	remote.sourceRoutes(mux, work)
	mux.HandleFunc("GET /v1/jobs/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		raw := r.URL.Query().Get("offset")
		var offset int64
		if raw != "" {
			value, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || value < 0 {
				writeJSON(w, 400, apiError{Error: "invalid log offset"})
				return
			}
			offset = value
		}
		if !idPattern.MatchString(id) {
			writeJSON(w, 400, apiError{Error: "invalid job ID"})
			return
		}
		page, err := remote.logPage(r.Context(), id, offset)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		writeJSON(w, 200, page)
	})
	mux.HandleFunc("GET /v1/usage", func(w http.ResponseWriter, r *http.Request) {
		current := usage{Month: time.Now().UTC().Format("2006-01")}
		err := db.QueryRowContext(r.Context(), "SELECT azure_egress_bytes,instabox_egress_bytes FROM usage_monthly WHERE month=?", current.Month).
			Scan(&current.AzureEgressBytes, &current.BoxEgressBytes)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			writeAPIError(w, err)
			return
		}
		writeJSON(w, 200, current)
	})
	for _, route := range []string{"GET /v1/jobs/{id}", "POST /v1/jobs/{id}/cancel"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if !idPattern.MatchString(id) {
				writeJSON(w, 400, apiError{Error: "invalid job ID"})
				return
			}
			operation := getDetail
			if r.Method == http.MethodPost {
				operation = cancelJob
			}
			detail, err := operation(r.Context(), db, id)
			if err != nil {
				writeAPIError(w, err)
				return
			}
			if r.Method == http.MethodPost {
				wakeScheduler(work)
			}
			writeJSON(w, 200, detail)
		})
	}
	return mux
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Print(err)
	}
}

func writeAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errConflict):
		writeJSON(w, 409, apiError{Error: errConflict.Error()})
	case errors.Is(err, errNotFound):
		writeJSON(w, 404, apiError{Error: errNotFound.Error()})
	default:
		log.Print(err)
		writeJSON(w, 500, apiError{Error: "control service error"})
	}
}
