package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestSchedulerPersistsProviderBackoff(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		retry      string
		jsonRetry  string
		minSeconds int
	}{
		{name: "provider conflict", status: 409, retry: "32", minSeconds: 31},
		{name: "rate limited", status: 429, retry: "42", minSeconds: 41},
		{name: "retry time header", status: 429, retry: time.Now().UTC().Add(50 * time.Second).Format(http.TimeFormat), minSeconds: 48},
		{name: "provider body delay", status: 409, jsonRetry: `{"error":{"retryAfterSeconds":36}}`, minSeconds: 35},
		{name: "reported free cooldown", minSeconds: 39},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := openStore(ctx, filepath.Join(t.TempDir(), "queue.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tc.status == 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": "m_test", "state": "suspended", "free": true,
						"cooldownUntil": time.Now().Add(40 * time.Second),
					})
					return
				}
				w.Header().Set("Retry-After", tc.retry)
				w.WriteHeader(tc.status)
				if tc.jsonRetry != "" {
					_, _ = fmt.Fprint(w, tc.jsonRetry)
				}
			}))
			defer server.Close()
			box := &instabox{baseURL: server.URL, http: server.Client(), machine: "m_test"}
			request := submission{Project: "worker", Target: "hello", SourceType: "ref", RequestKey: "backoff-test"}
			j, err := saveSubmission(ctx, db, request, queued)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := claim(ctx, db); err != nil {
				t.Fatal(err)
			}
			s := remoteScheduler{db: db, box: box}
			if handled, err := s.next(ctx, nil); !handled || err != nil {
				t.Fatalf("first dispatch handled=%t error=%v", handled, err)
			}
			var status string
			var retryAt int64
			err = db.QueryRow(`SELECT jobs.status,attempts.retry_at FROM jobs JOIN attempts ON jobs.id=attempts.job_id
				WHERE jobs.id=?`, j.ID).Scan(&status, &retryAt)
			if err != nil || status != waitingCooldown || time.Until(time.UnixMilli(retryAt)) < time.Duration(tc.minSeconds)*time.Second {
				t.Fatalf("status=%q retry=%v error=%v", status, time.UnixMilli(retryAt), err)
			}
			restarted := remoteScheduler{db: db, box: box}
			wait, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
			defer cancel()
			if _, err := restarted.next(wait, nil); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 1 {
				t.Fatalf("requested API %d times before retry deadline", requests.Load())
			}
		})
	}
}

func TestSchedulerDoesNotContactIdleWorker(t *testing.T) {
	db, err := openStore(context.Background(), filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	box := &instabox{baseURL: server.URL, http: server.Client(), machine: "m_test"}
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	schedule(ctx, db, wake, &remoteScheduler{db: db, box: box})
	if requests.Load() != 0 {
		t.Fatalf("idle scheduler made %d API requests", requests.Load())
	}
}

func TestReadyRefusesNonFreeMachine(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprint(w, `{"id":"m_test","state":"suspended","free":false}`)
	}))
	defer server.Close()
	box := &instabox{baseURL: server.URL, http: server.Client(), machine: "m_test"}
	ready, _, err := box.ready(context.Background(), job{ID: randomID()})
	if ready || err == nil || requests.Load() != 1 {
		t.Fatalf("ready=%v requests=%d error=%v", ready, requests.Load(), err)
	}
}
