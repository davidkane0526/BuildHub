package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

const jobColumns = "id,project,target,source_type,commit_sha,dirty_hash,status,request_key,cancel_requested,created_at,updated_at"

func openStore(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA foreign_keys = ON",
		schema,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			db.Close()
			return nil, err
		}
	}
	for _, column := range []struct{ name, definition string }{
		{"retry_at", "INTEGER NOT NULL DEFAULT 0"}, {"worker_id", "TEXT"},
	} {
		if err := addAttemptColumn(ctx, db, column.name, column.definition); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

func addAttemptColumn(ctx context.Context, db *sql.DB, name, definition string) error {
	var count int
	err := db.QueryRowContext(ctx, "SELECT count(*) FROM pragma_table_info('attempts') WHERE name=?", name).Scan(&count)
	if err != nil || count != 0 {
		return err
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE attempts ADD COLUMN "+name+" "+definition)
	return err
}

func assignLegacyWorker(ctx context.Context, db *sql.DB, machine string) error {
	_, err := db.ExecContext(ctx, `UPDATE attempts SET worker_id=? WHERE worker_id IS NULL
		AND job_id IN (SELECT id FROM jobs WHERE project!='mock')`, machine)
	return err
}

type rowScanner interface{ Scan(...any) error }

func scanJob(row rowScanner) (job, error) {
	var j job
	err := row.Scan(&j.ID, &j.Project, &j.Target, &j.SourceType, &j.CommitSHA, &j.DirtyHash,
		&j.Status, &j.RequestKey, &j.CancelRequested, &j.CreatedAt, &j.UpdatedAt)
	return j, err
}

func randomID() string {
	var bytes [16]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}

func saveSubmission(ctx context.Context, db *sql.DB, request submission, status string) (job, error) {
	now := time.Now().UnixMilli()
	_, err := db.ExecContext(ctx, `INSERT INTO jobs
		(id,project,target,source_type,commit_sha,dirty_hash,status,request_key,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(request_key) DO NOTHING`,
		randomID(), request.Project, request.Target, request.SourceType, request.CommitSHA, request.DirtyHash,
		status, request.RequestKey, now, now)
	if err != nil {
		return job{}, err
	}
	j, err := scanJob(db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE request_key=?", request.RequestKey))
	if err == nil && j.submission != request {
		err = errConflict
	}
	return j, err
}

func getDetail(ctx context.Context, db *sql.DB, id string) (jobDetail, error) {
	read, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return jobDetail{}, err
	}
	defer read.Rollback()
	j, err := scanJob(read.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return jobDetail{}, errNotFound
	}
	if err != nil {
		return jobDetail{}, err
	}
	detail := jobDetail{job: j, Attempts: []attempt{}}
	var pins string
	if err := read.QueryRowContext(ctx, "SELECT dep_shas_json FROM jobs WHERE id=?", id).Scan(&pins); err != nil {
		return jobDetail{}, err
	}
	if err := json.Unmarshal([]byte(pins), &detail.DependencySHAs); err != nil {
		return jobDetail{}, err
	}
	rows, err := read.QueryContext(ctx, "SELECT id,status,started_at,ended_at,exit_code,remote_dir,COALESCE(worker_id,'') FROM attempts WHERE job_id=? ORDER BY id", id)
	if err != nil {
		return jobDetail{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry attempt
		if err := rows.Scan(&entry.ID, &entry.Status, &entry.StartedAt, &entry.EndedAt, &entry.ExitCode, &entry.RemoteDir, &entry.WorkerID); err != nil {
			return jobDetail{}, err
		}
		detail.Attempts = append(detail.Attempts, entry)
	}
	if err := rows.Err(); err != nil {
		return jobDetail{}, err
	}
	return detail, read.Commit()
}

func cancelJob(ctx context.Context, db *sql.DB, id string) (jobDetail, error) {
	now := time.Now().UnixMilli()
	_, err := db.ExecContext(ctx, `UPDATE jobs SET cancel_requested=1, updated_at=?,
		status=CASE WHEN status='QUEUED' THEN 'CANCELLED' ELSE status END
		WHERE id=? AND cancel_requested=0 AND status IN ('QUEUED','WAITING_COOLDOWN','RUNNING','COLLECTING')`, now, id)
	if err != nil {
		return jobDetail{}, err
	}
	return getDetail(ctx, db, id)
}

func claim(ctx context.Context, db *sql.DB) (job, int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return job{}, 0, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET status='RUNNING',updated_at=?
		WHERE id=(SELECT id FROM jobs WHERE status='QUEUED' ORDER BY created_at,rowid LIMIT 1)
		AND NOT EXISTS (SELECT 1 FROM jobs WHERE status IN ('WAITING_COOLDOWN','RUNNING','COLLECTING'))
		RETURNING `+jobColumns, now))
	if err != nil {
		return job{}, 0, err
	}
	var attemptID int64
	stage, remoteDir := running, ""
	if j.remote() {
		stage, remoteDir = starting, workerJobs+"/"+j.ID
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO attempts(job_id,status,started_at,remote_dir,worker_id) VALUES (?,?,?,?,'') RETURNING id`,
		j.ID, stage, now, remoteDir).Scan(&attemptID)
	if err != nil {
		return job{}, 0, err
	}
	return j, attemptID, tx.Commit()
}

func finishAttempt(ctx context.Context, db *sql.DB, attemptID int64, id, status string, code int, manifest string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	var finalStatus string
	err = tx.QueryRowContext(ctx, `UPDATE jobs SET updated_at=?,
		status=CASE WHEN cancel_requested=1 THEN 'CANCELLED' ELSE ? END
		WHERE id=? AND status IN ('WAITING_COOLDOWN','RUNNING','COLLECTING') RETURNING status`, now, status, id).Scan(&finalStatus)
	if err != nil {
		return err
	}
	var exitCode any = code
	if finalStatus == cancelled || finalStatus == infraFailed || finalStatus == blockedResource {
		exitCode = nil
	}
	result, err := tx.ExecContext(ctx, "UPDATE attempts SET status=?,ended_at=?,exit_code=?,manifest_json=? WHERE id=? AND job_id=? AND ended_at IS NULL",
		finalStatus, now, exitCode, manifest, attemptID, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("active attempt missing")
	}
	return tx.Commit()
}

func recoverMockAttempts(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	for _, stmt := range []string{
		`UPDATE attempts SET status=CASE WHEN (SELECT cancel_requested FROM jobs WHERE id=attempts.job_id)=1 THEN 'CANCELLED' ELSE 'INFRA_FAILED' END,
		ended_at=? WHERE ended_at IS NULL AND job_id IN (SELECT id FROM jobs WHERE project='mock')`,
		`UPDATE jobs SET status=CASE WHEN cancel_requested=1 THEN 'CANCELLED' ELSE 'INFRA_FAILED' END, updated_at=?
		WHERE project='mock' AND status IN ('RUNNING','COLLECTING')`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
