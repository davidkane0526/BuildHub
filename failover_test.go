package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFailoverKeepsAttemptOnStandbyAfterLaunchError(t *testing.T) {
	for _, primary := range []string{"paused", "unreachable", "rebooting"} {
		t.Run(primary, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			db, err := openStore(ctx, filepath.Join(dir, "queue.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			j, err := saveSubmission(ctx, db, submission{
				Project: "worker", Target: "hello", SourceType: "ref", RequestKey: "failover-test",
			}, queued)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := claim(ctx, db); err != nil {
				t.Fatal(err)
			}
			var standbyLaunches, primaryReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/machines/m_primary":
					primaryReads.Add(1)
					switch primary {
					case "paused":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"id": "m_primary", "orgId": "workspace", "state": "suspended", "free": true,
							"cooldownUntil": time.Now().Add(time.Minute),
						})
					case "unreachable":
						w.WriteHeader(http.StatusServiceUnavailable)
					case "rebooting":
						_, _ = fmt.Fprint(w, `{"id":"m_primary","orgId":"workspace","state":"running","free":true}`)
					}
				case "/machines/m_primary/exec":
					if primary != "rebooting" || standbyLaunches.Load() != 0 {
						t.Error("unexpected primary exec")
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				case "/machines/m_standby":
					_, _ = fmt.Fprint(w, `{"id":"m_standby","orgId":"workspace","state":"running","free":false}`)
				case "/machines/m_standby/exec":
					var request struct{ Argv []string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Argv) < 3 {
						t.Errorf("invalid exec request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if request.Argv[2] == "pass" {
						_, _ = fmt.Fprint(w, `{"exitCode":0}`)
						return
					}
					var owner string
					if err := db.QueryRow("SELECT worker_id FROM attempts WHERE job_id=?", j.ID).Scan(&owner); err != nil || owner != "m_standby" {
						t.Errorf("dispatch before durable assignment: owner=%q error=%v", owner, err)
					}
					if request.Argv[0] == "bash" {
						standbyLaunches.Add(1)
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					state := workerState{}
					if standbyLaunches.Load() > 0 {
						now := time.Now().Unix()
						state.Result = &workerResult{JobID: j.ID, PID: 42, StartedAt: now, EndedAt: now}
					}
					stdout, _ := json.Marshal(state)
					_ = json.NewEncoder(w).Encode(map[string]any{"exitCode": 0, "stdout": string(stdout)})
				default:
					t.Errorf("unexpected action: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			first := &instabox{baseURL: server.URL, http: server.Client(), machine: "m_primary"}
			standby := &instabox{baseURL: server.URL, http: server.Client(), machine: "m_standby", allowPaid: true}
			s := remoteScheduler{db: db, box: first, backup: standby}
			if handled, err := s.next(ctx, nil); !handled || err != nil {
				t.Fatalf("dispatch handled=%v error=%v", handled, err)
			}
			if _, err := db.Exec("UPDATE attempts SET retry_at=0 WHERE job_id=?", j.ID); err != nil {
				t.Fatal(err)
			}
			restarted := remoteScheduler{db: db, box: first, backup: standby}
			if handled, err := restarted.next(ctx, nil); !handled || err != nil {
				t.Fatalf("recovery handled=%v error=%v", handled, err)
			}
			detail, err := getDetail(ctx, db, j.ID)
			if err != nil || detail.Status != succeeded || len(detail.Attempts) != 1 || detail.Attempts[0].WorkerID != standby.machine {
				t.Fatalf("recovered detail=%+v error=%v", detail, err)
			}
			if primaryReads.Load() != 1 || standbyLaunches.Load() != 1 {
				t.Fatalf("primary reads=%d standby launches=%d", primaryReads.Load(), standbyLaunches.Load())
			}
		})
	}
}

func TestSelectWorkerRespectsRateLimitAndWakesOne(t *testing.T) {
	for _, rateLimited := range []bool{true, false} {
		var backupReads, wakes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rateLimited {
				if r.URL.Path != "/machines/m_primary" || r.Method != http.MethodGet {
					t.Errorf("unexpected request after 429: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Retry-After", "45")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if r.Method == http.MethodGet {
				id := strings.TrimPrefix(r.URL.Path, "/machines/")
				if id == "m_standby" {
					backupReads.Add(1)
				}
				_, _ = fmt.Fprintf(w, `{"id":%q,"orgId":"workspace","state":"suspended","free":true}`, id)
				return
			}
			wakes.Add(1)
			if r.URL.Path != "/machines/m_primary/resume" || r.Header.Get("Idempotency-Key") == "" {
				t.Errorf("unexpected wake: %s", r.URL.Path)
			}
		}))
		j := job{ID: randomID()}
		s := remoteScheduler{
			box:    &instabox{baseURL: server.URL, http: server.Client(), machine: "m_primary"},
			backup: &instabox{baseURL: server.URL, http: server.Client(), machine: "m_standby"},
		}
		box, delay, err := s.selectWorker(context.Background(), j)
		server.Close()
		if rateLimited {
			if box != nil || retryWorker(err) != 45*time.Second || wakes.Load() != 0 || backupReads.Load() != 0 {
				t.Fatalf("worker=%v retry=%s wakes=%d backupReads=%d", box, retryWorker(err), wakes.Load(), backupReads.Load())
			}
		} else if box != nil || delay <= 0 || err != nil || wakes.Load() != 1 || backupReads.Load() != 1 {
			t.Fatalf("worker=%v delay=%s error=%v wakes=%d backupReads=%d", box, delay, err, wakes.Load(), backupReads.Load())
		}
	}
}

func TestWorkerConfigAndLegacyAssignment(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for file, content := range map[string]string{
		"instabox.key": "ibk_test", "instabox.machine": "m_primary\r\n\r\nm_standby paid\r\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	boxes, err := loadInstaBoxes(dir)
	if err != nil || len(boxes) != 2 || boxes[0].allowPaid || !boxes[1].allowPaid || boxes[1].machine != "m_standby" {
		t.Fatalf("invalid worker configuration result: %v", err)
	}
	db, err := openStore(ctx, filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j, err := saveSubmission(ctx, db, submission{
		Project: "worker", Target: "hello", SourceType: "ref", RequestKey: "legacy-test",
	}, queued)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := claim(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := assignLegacyWorker(ctx, db, boxes[0].machine); err != nil {
		t.Fatal(err)
	}
	detail, err := getDetail(ctx, db, j.ID)
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].WorkerID != "" {
		t.Fatalf("unexpected assignment to new job: %+v %v", detail, err)
	}
	if _, err := db.Exec("UPDATE attempts SET worker_id=NULL, status='DISPATCHING' WHERE job_id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if err := assignLegacyWorker(ctx, db, boxes[0].machine); err != nil {
		t.Fatal(err)
	}
	detail, err = getDetail(ctx, db, j.ID)
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].WorkerID != boxes[0].machine {
		t.Fatalf("missing legacy owner: %+v %v", detail, err)
	}
}

func TestRemoteArtifactRetrievalUsesAttemptOwner(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("controller disk reservation requires Linux")
	}
	ctx := context.Background()
	dir := t.TempDir()
	db, err := openStore(ctx, filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j, err := saveSubmission(ctx, db, submission{
		Project: "dkds", Target: "android", SourceType: "ref", RequestKey: "artifact-owner-test",
	}, queued)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := claim(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE attempts SET worker_id='m_standby', status='SUCCEEDED', ended_at=1 WHERE job_id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE jobs SET status='SUCCEEDED' WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	name, content := expectedArtifact(j), "test artifact"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	if _, err := db.Exec(`INSERT INTO artifacts(job_id,version_group,rel_path,sha256,size,location)
		VALUES (?,?,?,?,?,'remote_only')`, j.ID, j.ID, name, digest, len(content)); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machines/m_standby":
			_, _ = fmt.Fprint(w, `{"id":"m_standby","state":"running","free":true}`)
		case "/machines/m_standby/files/content":
			if path := r.URL.Query().Get("path"); path != workerJobs+"/"+j.ID+"/artifacts/"+name {
				t.Errorf("unexpected path %s", path)
			}
			_, _ = fmt.Fprint(w, content)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	s := remoteScheduler{db: db, stateDir: dir,
		box:    &instabox{baseURL: server.URL, http: server.Client(), machine: "m_primary"},
		backup: &instabox{baseURL: server.URL, http: server.Client(), machine: "m_standby"}}
	if err := s.retrieveArtifact(ctx, j.ID, name); err != nil {
		t.Fatal(err)
	}
	items, err := s.artifactList(ctx, j.ID)
	if err != nil || len(items) != 1 || items[0].Location != "azure" {
		t.Fatalf("retrieved items=%+v error=%v", items, err)
	}
}
