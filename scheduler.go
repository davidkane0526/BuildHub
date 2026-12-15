package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"
)

func schedule(ctx context.Context, db *sql.DB, work <-chan struct{}, remote *remoteScheduler) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-work:
		}
		for ctx.Err() == nil {
			if handled, err := remote.next(ctx, work); handled || err != nil {
				if err != nil && ctx.Err() == nil {
					log.Printf("advance InstaBox job: %v", err)
					retryDelay(ctx)
				}
				continue
			}
			remote.slot.Lock()
			j, attemptID, err := claim(ctx, db)
			remote.slot.Unlock()
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				log.Printf("claim mock job: %v", err)
				retryDelay(ctx)
				continue
			}
			if j.remote() {
				continue
			}
			status, code := executeMock(ctx, db, j)
			for ctx.Err() == nil {
				if err := finishAttempt(ctx, db, attemptID, j.ID, status, code, "{}"); err != nil {
					log.Printf("finish mock job %s: %v", j.ID, err)
					retryDelay(ctx)
					continue
				}
				break
			}
		}
	}
}

func retryDelay(ctx context.Context) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func executeMock(ctx context.Context, db *sql.DB, j job) (string, int) {
	duration := 350 * time.Millisecond
	if j.Target == "slow" {
		duration = 4 * time.Second
	}
	finish := time.NewTimer(duration)
	defer finish.Stop()
	check := time.NewTicker(80 * time.Millisecond)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return infraFailed, 7
		case <-finish.C:
			if j.Target == "fail" {
				return failed, 1
			}
			return succeeded, 0
		case <-check.C:
			var requested bool
			err := db.QueryRowContext(ctx, "SELECT cancel_requested FROM jobs WHERE id=?", j.ID).Scan(&requested)
			if err != nil {
				log.Printf("read cancellation for %s: %v", j.ID, err)
				return infraFailed, 7
			}
			if requested {
				return cancelled, 5
			}
		}
	}
}
