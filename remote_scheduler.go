package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type remoteScheduler struct {
	db       *sql.DB
	box      *instabox
	backup   *instabox
	logDir   string
	stateDir string
	profiles map[string]projectProfile
	slot     sync.Mutex
	ingress  chan struct{}
}

type remoteAttempt struct {
	ID        int64
	Stage     string
	Offset    int64
	StartedAt int64
	RetryAt   int64
	WorkerID  string
}

func (s *remoteScheduler) worker(id string) *instabox {
	for _, box := range []*instabox{s.box, s.backup} {
		if box != nil && box.machine == id {
			return box
		}
	}
	return nil
}

func (s *remoteScheduler) workerCount() int {
	if s.backup != nil {
		return 2
	}
	if s.box != nil {
		return 1
	}
	return 0
}

func (s *remoteScheduler) selectWorker(ctx context.Context, j job) (*instabox, time.Duration, error) {
	if s.backup == nil {
		ready, delay, err := s.box.ready(ctx, j)
		if ready {
			return s.box, delay, err
		}
		return nil, delay, err
	}
	var wakeBox *instabox
	var action, org string
	var delay, transition time.Duration
	var firstErr error
	for _, box := range []*instabox{s.box, s.backup} {
		guest, err := box.inspect(ctx)
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if guest.OrgID != "" {
			if org != "" && guest.OrgID != org {
				return nil, 0, errors.New("InstaBox workers must belong to the same workspace")
			}
			org = guest.OrgID
		}
		if err == nil {
			var ready bool
			var command string
			var wait time.Duration
			ready, command, wait, err = guest.readiness()
			if ready {
				// Provider state can lag a reboot. A read-only check is safe
				// to retry elsewhere, before recording any dispatch intent.
				argv := []string{"python3", "-c", "pass"}
				if j.buildsSource() {
					argv = []string{"python3", "-c", "import pwd; pwd.getpwnam('buildhub-run')"}
				}
				var check execResult
				check, err = box.exec(ctx, argv, "", true)
				if err == nil && *check.ExitCode == 0 {
					return box, 0, nil
				}
				if err == nil {
					err = errors.New("InstaBox worker prerequisites check failed")
				}
				if ctx.Err() != nil {
					return nil, 0, ctx.Err()
				}
			}
			if command != "" && wakeBox == nil {
				wakeBox, action = box, command
			}
			if wait > 0 && (delay == 0 || wait < delay) {
				delay = wait
			}
			if guest.State == "starting" || guest.State == "resuming" || guest.State == "queued" {
				transition = wait
			}
		}
		if err != nil {
			var response *providerError
			if errors.As(err, &response) && response.status == 429 {
				return nil, 0, err
			}
			if wait := retryWorker(err); wait > 0 && (delay == 0 || wait < delay) {
				delay = wait
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if transition > 0 {
		return nil, transition, nil
	}
	if wakeBox != nil {
		return nil, 3 * time.Second, wakeBox.wake(ctx, j, action)
	}
	if delay > 0 {
		return nil, delay, nil
	}
	return nil, 0, firstErr
}

func (s *remoteScheduler) next(ctx context.Context, wake <-chan struct{}) (bool, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx, "SELECT "+jobColumns+` FROM jobs
		WHERE project!='mock' AND status IN ('WAITING_COOLDOWN','RUNNING','COLLECTING') LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var a remoteAttempt
	err = s.db.QueryRowContext(ctx, `SELECT id,status,log_offset,started_at,retry_at,COALESCE(worker_id,'')
		FROM attempts WHERE job_id=? AND ended_at IS NULL`, j.ID).
		Scan(&a.ID, &a.Stage, &a.Offset, &a.StartedAt, &a.RetryAt, &a.WorkerID)
	if err != nil {
		return true, err
	}
	if j.CancelRequested && a.Stage == starting {
		return true, s.finish(ctx, j, a, cancelled, 0, nil)
	}
	if delay := time.Until(time.UnixMilli(a.RetryAt)); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-wake:
		case <-timer.C:
		}
		return true, nil
	}
	if s.box == nil {
		return true, s.finish(ctx, j, a, infraFailed, 0, nil)
	}
	s.slot.Lock()
	defer s.slot.Unlock()
	return true, s.advance(ctx, j, a)
}

func (s *remoteScheduler) advance(ctx context.Context, j job, a remoteAttempt) error {
	if a.Stage == starting {
		box, delay, err := s.selectWorker(ctx, j)
		if err != nil {
			return s.handleError(ctx, j, a, err)
		}
		if box == nil {
			return s.update(ctx, j, a, waitingCooldown, starting, a.Offset, delay)
		}
		// Persist dispatch intent before the first exec. Recovery can probe before
		// dispatching again, and the worker's own lock and marker guard the race.
		a.WorkerID = box.machine
		if err := s.update(ctx, j, a, running, dispatching, a.Offset, 0); err != nil {
			return err
		}
		a.Stage = dispatching
		a.StartedAt = time.Now().UnixMilli()
	}
	box := s.worker(a.WorkerID)
	if box == nil {
		return s.handleError(ctx, j, a, errors.New("assigned InstaBox is missing from configuration"))
	}

	timedOut := time.Since(time.UnixMilli(a.StartedAt)) > workerTimeout
	probeJob := j
	probeJob.CancelRequested = j.CancelRequested || timedOut
	state, err := box.readWorker(ctx, probeJob, a.Offset)
	if err != nil {
		return s.handleError(ctx, j, a, err)
	}
	if len(state.Log) != 0 {
		if err := s.appendLog(j.ID, a.Offset, state.Log); err != nil {
			return err
		}
		a.Offset += int64(len(state.Log))
	}
	if state.Result != nil {
		if err := s.update(ctx, j, a, collecting, collecting, a.Offset, 0); err != nil {
			return err
		}
		if a.Offset < state.Size {
			return nil
		}
		status := succeeded
		if state.Result.ExitCode != 0 {
			status = failed
		}
		if state.Result.ExitCode == 75 && j.buildsSource() {
			status = blockedResource
		}
		if timedOut {
			status = infraFailed
		}
		if status == succeeded && j.buildsSource() && !j.CancelRequested {
			if err := s.collectArtifacts(ctx, box, j, state.Result); err != nil {
				a.Stage = collecting
				return s.handleError(ctx, j, a, err)
			}
		}
		if err := s.finish(ctx, j, a, status, state.Result.ExitCode, state.Result); err != nil {
			return err
		}
		if j.buildsSource() {
			if err := s.prune(ctx, j.Project); err != nil {
				return err
			}
			if err := s.pruneInputs(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	if state.Started {
		if !state.Alive {
			if err := s.update(ctx, j, a, running, running, a.Offset, 0); err != nil {
				return err
			}
			return s.finish(ctx, j, a, infraFailed, 0, nil)
		}
		return s.update(ctx, j, a, running, running, a.Offset, workerPoll)
	}
	if a.Stage != dispatching {
		return s.finish(ctx, j, a, infraFailed, 0, nil)
	}
	if j.CancelRequested {
		return s.finish(ctx, j, a, cancelled, 0, nil)
	}
	if timedOut {
		return s.finish(ctx, j, a, infraFailed, 0, nil)
	}
	var args []string
	if j.buildsSource() {
		s.cleanRemoteArchives(ctx, box)
		args, err = s.beginSource(ctx, box, j)
		if err != nil {
			return s.handleError(ctx, j, a, err)
		}
	}
	code, err := box.startWorker(ctx, j, args...)
	if err != nil {
		return s.handleError(ctx, j, a, err)
	}
	switch code {
	case 0:
		return s.update(ctx, j, a, running, dispatching, a.Offset, 2*time.Second)
	case 6:
		return s.finish(ctx, j, a, blockedResource, 0, nil)
	default:
		log.Printf("launch job %s: worker bootstrap exited %d", j.ID, code)
		return s.finish(ctx, j, a, infraFailed, 0, nil)
	}
}

func retryWorker(err error) time.Duration {
	var response *providerError
	var network net.Error
	switch {
	case errors.As(err, &response) && (response.status == 409 || response.status == 429 || response.status >= 500):
		if response.retry > 0 {
			return response.retry
		}
		return workerPoll
	case errors.As(err, &network), errors.Is(err, io.ErrUnexpectedEOF):
		return workerPoll
	default:
		return 0
	}
}

func (s *remoteScheduler) handleError(ctx context.Context, j job, a remoteAttempt, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	log.Printf("InstaBox job %s (%s): %v", j.ID, a.Stage, err)
	var response *providerError
	if errors.Is(err, errBudget) || (errors.As(err, &response) && (response.status == 402 || response.status == 403)) {
		return s.finish(ctx, j, a, blockedResource, 0, nil)
	}
	delay := retryWorker(err)
	if delay == 0 || (a.Stage != starting && time.Since(time.UnixMilli(a.StartedAt)) >= workerTimeout) {
		return s.finish(ctx, j, a, infraFailed, 0, nil)
	}
	status := running
	if a.Stage == starting || a.Stage == dispatching {
		status = waitingCooldown
	} else if a.Stage == collecting {
		status = collecting
	}
	return s.update(ctx, j, a, status, a.Stage, a.Offset, delay)
}

func (s *remoteScheduler) update(ctx context.Context, j job, a remoteAttempt, status, stage string, offset int64, delay time.Duration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET status=?,updated_at=? WHERE id=?", status, now.UnixMilli(), j.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status=?,log_offset=?,retry_at=?,worker_id=?,
		started_at=CASE WHEN status='STARTING' AND ?='DISPATCHING' THEN ? ELSE started_at END
		WHERE id=? AND ended_at IS NULL`,
		stage, offset, now.Add(delay).UnixMilli(), a.WorkerID, stage, now.UnixMilli(), a.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *remoteScheduler) finish(ctx context.Context, j job, a remoteAttempt, status string, code int, result *workerResult) error {
	manifest := "{}"
	if result != nil {
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		manifest = string(data)
		if result.DependencySHA != "" {
			encoded, err := json.Marshal(map[string]string{"dkds": result.DependencySHA})
			if err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET dep_shas_json=? WHERE id=?", string(encoded), j.ID); err != nil {
				return err
			}
		}
	}
	return finishAttempt(ctx, s.db, a.ID, j.ID, status, code, manifest)
}

func (s *remoteScheduler) appendLog(id string, offset int64, data []byte) error {
	file, err := os.OpenFile(filepath.Join(s.logDir, id+".log"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return err
	}
	if st.Size() < offset {
		return fmt.Errorf("missing local log bytes before offset %d", offset)
	}
	if _, err := file.WriteAt(data, offset); err != nil {
		return err
	}
	return file.Sync()
}

type logPage struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Log        string `json:"log"`
	NextOffset int64  `json:"next_offset"`
}

func (s *remoteScheduler) logPage(ctx context.Context, id string, offset int64) (logPage, error) {
	var page logPage
	var committed int64
	err := s.db.QueryRowContext(ctx, `SELECT jobs.id,jobs.status,
		COALESCE((SELECT log_offset FROM attempts WHERE job_id=jobs.id ORDER BY id DESC LIMIT 1),0)
		FROM jobs WHERE jobs.id=?`, id).Scan(&page.ID, &page.Status, &committed)
	if errors.Is(err, sql.ErrNoRows) {
		return page, errNotFound
	}
	if err != nil {
		return page, err
	}
	page.NextOffset = min(offset, committed)
	length := min(committed-page.NextOffset, 65536)
	if length == 0 {
		return page, nil
	}
	file, err := os.Open(filepath.Join(s.logDir, id+".log"))
	if err != nil {
		return page, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.NewSectionReader(file, page.NextOffset, length))
	if err != nil {
		return page, err
	}
	page.Log = string(data)
	page.NextOffset += int64(len(data))
	return page, nil
}
