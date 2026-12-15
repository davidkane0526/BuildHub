package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func (s *remoteScheduler) submitted(r *http.Request, request submission, dirty bool) (job, int, error) {
	initial, err := request.validate()
	if err != nil {
		return job{}, 400, err
	}
	if dirty != (request.SourceType == "dirty") {
		return job{}, 400, errors.New("dirty source must arrive through the snapshot receiver")
	}
	real := job{submission: request}
	if real.remote() && s.box == nil {
		initial = noWorker
	}
	if real.buildsSource() && initial == queued {
		p := s.profiles[request.Project]
		if _, ok := p.Targets[request.Target]; !ok {
			initial = noWorker
		} else if !dirty {
			ref := request.CommitSHA
			if ref == "" {
				ref = request.Ref
			}
			request.CommitSHA, err = p.resolve(r.Context(), ref)
			if err != nil {
				return job{}, 400, err
			}
			request.Ref = ""
		}
	}
	if initial == queued && dirty {
		if err := s.receiveSnapshot(r, request.DirtyHash); err != nil {
			return job{}, 400, err
		}
	}
	result, err := saveSubmission(r.Context(), s.db, request, initial)
	return result, 0, err
}

func (s *remoteScheduler) receiveSnapshot(r *http.Request, digest string) error {
	if r.ContentLength > snapshotLimit {
		return errors.New("snapshot exceeds compressed size limit")
	}
	dir := filepath.Join(s.stateDir, "inputs")
	select {
	case <-r.Context().Done():
		return r.Context().Err()
	case s.ingress <- struct{}{}:
	}
	defer func() { <-s.ingress }()
	if err := reserveDisk(dir, 2*snapshotLimit); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".snapshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	check := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, check), io.LimitReader(r.Body, snapshotLimit+1))
	if err != nil || n > snapshotLimit || hex.EncodeToString(check.Sum(nil)) != digest {
		return errors.New("snapshot length or SHA-256 check failed")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := validateSnapshot(file); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := os.Link(file.Name(), filepath.Join(dir, digest+".tar.gz")); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func (s *remoteScheduler) sourceRoutes(mux *http.ServeMux, work chan<- struct{}) {
	mux.HandleFunc("POST /v1/dirty", func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(10 * time.Minute))
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Minute))
		q := r.URL.Query()
		request := submission{
			Project: q.Get("project"), Target: q.Get("target"), SourceType: "dirty",
			CommitSHA: q.Get("commit"), DirtyHash: q.Get("sha256"), RequestKey: q.Get("request_key"),
		}
		j, httpCode, err := s.submitted(r, request, true)
		replySubmission(w, work, j, httpCode, err)
	})
	mux.HandleFunc("GET /v1/jobs/{id}/artifacts", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !idPattern.MatchString(id) {
			writeJSON(w, 400, apiError{Error: "invalid job ID"})
			return
		}
		entries, err := s.artifactList(r.Context(), id)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		writeJSON(w, 200, entries)
	})
	mux.HandleFunc("POST /v1/jobs/{id}/artifacts/{name}/retrieve", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), r.PathValue("name")
		if !idPattern.MatchString(id) || !artifactName.MatchString(name) {
			writeJSON(w, 400, apiError{Error: "invalid artifact path"})
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Minute)
		defer cancel()
		if err := s.retrieveArtifact(ctx, id, name); err != nil {
			if errors.Is(err, errNotFound) {
				writeAPIError(w, err)
			} else {
				writeJSON(w, 409, apiError{Error: err.Error()})
			}
			return
		}
		writeJSON(w, 200, map[string]string{"location": "azure"})
	})
	mux.HandleFunc("GET /v1/jobs/{id}/artifacts/{name}", func(w http.ResponseWriter, r *http.Request) {
		id, name := r.PathValue("id"), r.PathValue("name")
		if !idPattern.MatchString(id) || !artifactName.MatchString(name) {
			writeJSON(w, 400, apiError{Error: "invalid artifact path"})
			return
		}
		entries, err := s.artifactList(r.Context(), id)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		for _, entry := range entries {
			if entry.Path != name {
				continue
			}
			if entry.Location != "azure" {
				writeJSON(w, 409, apiError{Error: "artifact is still on InstaBox and requires a worker wake"})
				return
			}
			file, err := os.Open(filepath.Join(s.stateDir, "artifacts", id, name))
			if err != nil {
				writeAPIError(w, err)
				return
			}
			defer file.Close()
			if err := reserveTraffic(r.Context(), s.db, "azure_egress_bytes", entry.Size); err != nil {
				writeJSON(w, 429, apiError{Error: errBudget.Error()})
				return
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))
			http.ServeContent(w, r, name, time.Time{}, file)
			return
		}
		writeAPIError(w, errNotFound)
	})
}

func replySubmission(w http.ResponseWriter, work chan<- struct{}, j job, code int, err error) {
	if err != nil {
		if code != 0 {
			writeJSON(w, code, apiError{Error: err.Error()})
		} else {
			writeAPIError(w, err)
		}
		return
	}
	if j.Status == queued {
		wakeScheduler(work)
	}
	writeJSON(w, 200, j)
}
