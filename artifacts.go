package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var artifactName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,95}$`)
var errBudget = errors.New("monthly BuildHub transfer budget exhausted")

const monthlyTransferBudget = 20 << 30

type artifactManifest struct {
	Path string `json:"path"`
	SHA  string `json:"sha256"`
	Size int64  `json:"size"`
}

type storedArtifact struct {
	artifactManifest
	Location string `json:"location"`
}

func expectedArtifact(j job) string {
	switch j.Target {
	case "android":
		return j.Project + "-android.apk"
	case "dkplugin":
		return "dkts.dkplugin"
	default:
		return ""
	}
}

func (s *remoteScheduler) beginSource(ctx context.Context, box *instabox, j job) ([]string, error) {
	p, ok := s.profiles[j.Project]
	target, found := p.Targets[j.Target]
	if !ok || !found {
		return nil, errors.New("configured source profile is unavailable")
	}
	base := workerJobs + "/" + j.ID
	for _, file := range []struct{ name, data string }{
		{"build-project.sh", projectBuilder}, {"export.py", artifactExporter},
	} {
		if err := box.putFile(ctx, base+"/"+file.name, strings.NewReader(file.data), int64(len(file.data))); err != nil {
			return nil, err
		}
	}
	if j.SourceType == "dirty" {
		file, err := os.Open(filepath.Join(s.stateDir, "inputs", j.DirtyHash+".tar.gz"))
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if err := reserveTraffic(ctx, s.db, "azure_egress_bytes", info.Size()); err != nil {
			return nil, err
		}
		if err := box.putFile(ctx, base+"/source.tar.gz", file, info.Size()); err != nil {
			return nil, err
		}
	}
	return []string{j.Project, j.SourceType, j.CommitSHA, p.Repo, p.DepRepo, p.PinFile,
		strconv.Itoa(target.Timeout), strconv.FormatInt(target.DiskGiB, 10), j.DirtyHash}, nil
}

func reserveTraffic(ctx context.Context, db *sql.DB, column string, count int64) error {
	if (column != "azure_egress_bytes" && column != "instabox_egress_bytes") || count < 0 || count > monthlyTransferBudget {
		return errBudget
	}
	now := time.Now().UTC()
	result, err := db.ExecContext(ctx, "INSERT INTO usage_monthly(month,"+column+",updated_at) VALUES (?,?,?) "+
		"ON CONFLICT(month) DO UPDATE SET "+column+"="+column+"+excluded."+column+
		",updated_at=excluded.updated_at WHERE "+column+"<=?",
		now.Format("2006-01"), count, now.UnixMilli(), monthlyTransferBudget-count)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errBudget
	}
	return nil
}

func (s *remoteScheduler) collectArtifacts(ctx context.Context, box *instabox, j job, result *workerResult) error {
	name := expectedArtifact(j)
	if (name == "" && len(result.Artifacts) != 0) || (name != "" && len(result.Artifacts) != 1) ||
		(j.Project == "dkts" && !shaPattern.MatchString(result.DependencySHA)) {
		return errors.New("worker returned an unexpected artifact manifest")
	}
	group := j.CommitSHA
	var expires any
	if j.SourceType == "dirty" {
		group = j.ID
		expires = time.Unix(result.EndedAt, 0).Add(72 * time.Hour).UnixMilli()
	}
	for _, entry := range result.Artifacts {
		if entry.Path != name || !hash256.MatchString(entry.SHA) || entry.Size <= 0 {
			return errors.New("invalid worker artifact")
		}
		location := "remote_only"
		if entry.Size <= s.profiles[j.Project].Targets[j.Target].AutoMiB<<20 {
			if err := s.download(ctx, box, j.ID, entry); err != nil {
				return err
			}
			location = "azure"
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO artifacts
			(job_id,version_group,rel_path,sha256,size,location,expires_at) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(job_id,rel_path) DO UPDATE SET location=excluded.location`,
			j.ID, group, entry.Path, entry.SHA, entry.Size, location, expires); err != nil {
			return err
		}
	}
	return nil
}

func verifyBytes(dst io.Writer, src io.Reader, entry artifactManifest) error {
	digest := sha256.New()
	count, err := io.Copy(io.MultiWriter(dst, digest), io.LimitReader(src, entry.Size+1))
	if err != nil {
		return err
	}
	if count < entry.Size {
		return io.ErrUnexpectedEOF
	}
	if count != entry.Size || hex.EncodeToString(digest.Sum(nil)) != entry.SHA {
		return errors.New("artifact SHA-256 or length mismatch")
	}
	return nil
}

func (s *remoteScheduler) download(ctx context.Context, box *instabox, id string, entry artifactManifest) error {
	dir := filepath.Join(s.stateDir, "artifacts", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, entry.Path)
	if existing, err := os.Open(path); err == nil {
		defer existing.Close()
		return verifyBytes(io.Discard, existing, entry)
	}
	if err := reserveDisk(dir, entry.Size); err != nil {
		return err
	}
	if err := reserveTraffic(ctx, s.db, "instabox_egress_bytes", entry.Size); err != nil {
		return err
	}
	resp, err := box.file(ctx, http.MethodGet, workerJobs+"/"+id+"/artifacts/"+entry.Path, nil, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	file, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = verifyBytes(file, resp.Body, entry)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (s *remoteScheduler) prune(ctx context.Context, project string) error {
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `UPDATE artifacts SET expires_at=?
		WHERE pinned=0 AND expires_at IS NULL AND job_id IN (SELECT id FROM jobs WHERE project=? AND source_type='ref' AND status='SUCCEEDED')
		AND version_group NOT IN (SELECT commit_sha FROM jobs WHERE project=? AND source_type='ref' AND status='SUCCEEDED'
			AND EXISTS (SELECT 1 FROM artifacts WHERE job_id=jobs.id)
			GROUP BY commit_sha ORDER BY MAX(updated_at) DESC LIMIT 3)`, now, project, project)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT job_id,rel_path FROM artifacts WHERE expires_at<=? AND pinned=0 AND location='azure'`, now)
	if err != nil {
		return err
	}
	var paths []string
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return err
		}
		if !idPattern.MatchString(id) || !artifactName.MatchString(path) {
			rows.Close()
			return fmt.Errorf("invalid artifact archive path")
		}
		paths = append(paths, filepath.Join(s.stateDir, "artifacts", id, path))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_ = os.Remove(filepath.Dir(path))
	}
	return nil
}

func (s *remoteScheduler) pruneInputs(ctx context.Context) error {
	dir := filepath.Join(s.stateDir, "inputs")
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-72 * time.Hour)
	for _, file := range files {
		hash := strings.TrimSuffix(file.Name(), ".tar.gz")
		if hash == file.Name() || !hash256.MatchString(hash) || !file.Type().IsRegular() {
			continue
		}
		info, err := file.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		var needed bool
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE dirty_hash=?
			AND (updated_at>? OR status IN ('QUEUED','WAITING_COOLDOWN','RUNNING','COLLECTING')))`,
			hash, cutoff.UnixMilli()).Scan(&needed)
		if err != nil {
			return err
		}
		if !needed {
			if err := os.Remove(filepath.Join(dir, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (s *remoteScheduler) cleanRemoteArchives(ctx context.Context, box *instabox) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_id,rel_path FROM artifacts
		WHERE (location='azure' OR (expires_at<=? AND pinned=0))
		AND ?=(SELECT worker_id FROM attempts WHERE job_id=artifacts.job_id ORDER BY id DESC LIMIT 1)
		ORDER BY id LIMIT 64`, time.Now().UnixMilli(), box.machine)
	if err != nil {
		return
	}
	paths := []string{"rm", "-f", "--"}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			break
		}
		if idPattern.MatchString(id) && artifactName.MatchString(name) {
			paths = append(paths, workerJobs+"/"+id+"/artifacts/"+name)
		}
	}
	rows.Close()
	if len(paths) > 3 {
		_, _ = box.exec(ctx, paths, "", true)
	}
	rows, err = s.db.QueryContext(ctx, `SELECT id FROM jobs
		WHERE updated_at<? AND status IN ('SUCCEEDED','FAILED','CANCELLED','INFRA_FAILED','BLOCKED_RESOURCE')
		AND EXISTS (SELECT 1 FROM attempts WHERE job_id=jobs.id AND remote_dir!='' AND worker_id=?)
		AND project!='mock' AND NOT EXISTS (SELECT 1 FROM artifacts WHERE job_id=jobs.id AND location='remote_only'
			AND (pinned=1 OR expires_at IS NULL OR expires_at>?))
		ORDER BY updated_at LIMIT 16`, time.Now().Add(-24*time.Hour).UnixMilli(), box.machine, time.Now().UnixMilli())
	if err != nil {
		return
	}
	directories := []string{"rm", "-rf", "--"}
	var retired []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			break
		}
		if idPattern.MatchString(id) {
			directories = append(directories, workerJobs+"/"+id)
			retired = append(retired, id)
		}
	}
	rows.Close()
	if len(directories) > 3 {
		outcome, err := box.exec(ctx, directories, "", true)
		if err == nil && *outcome.ExitCode == 0 {
			for _, id := range retired {
				_, _ = s.db.ExecContext(ctx, "UPDATE attempts SET remote_dir='' WHERE job_id=? AND worker_id=?", id, box.machine)
			}
		}
	}
}

var errWorkerBusy = errors.New("wait for the current worker queue before retrieving a remote-only artifact")

func (s *remoteScheduler) retrieveArtifact(ctx context.Context, id, name string) error {
	if s.box == nil || !s.slot.TryLock() {
		return errWorkerBusy
	}
	defer s.slot.Unlock()
	var busy bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs
		WHERE status IN ('QUEUED','RUNNING','WAITING_COOLDOWN','COLLECTING'))`).Scan(&busy)
	if err != nil {
		return err
	}
	if busy {
		return errWorkerBusy
	}
	entries, err := s.artifactList(ctx, id)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Path != name {
			continue
		}
		if entry.Location == "azure" {
			return nil
		}
		var workerID string
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(worker_id,'') FROM attempts
			WHERE job_id=? ORDER BY id DESC LIMIT 1`, id).Scan(&workerID); err != nil {
			return err
		}
		box := s.worker(workerID)
		if box == nil {
			return errors.New("artifact's InstaBox is missing from configuration")
		}
		wake := job{ID: randomID()}
		for ctx.Err() == nil {
			ready, delay, err := box.ready(ctx, wake)
			if err != nil {
				return err
			}
			if ready {
				if err := s.download(ctx, box, id, entry.artifactManifest); err != nil {
					return err
				}
				_, err := s.db.ExecContext(ctx, `UPDATE artifacts SET location='azure' WHERE job_id=? AND rel_path=?`, id, name)
				return err
			}
			if delay > 30*time.Second {
				return fmt.Errorf("worker is in cooldown for %s", delay.Round(time.Second))
			}
			timer := time.NewTimer(max(delay, time.Second))
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		return ctx.Err()
	}
	return errNotFound
}

func (s *remoteScheduler) artifactList(ctx context.Context, id string) ([]storedArtifact, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rel_path,sha256,size,location FROM artifacts
		JOIN jobs ON jobs.id=artifacts.job_id WHERE job_id=? AND jobs.status='SUCCEEDED'
		AND (pinned=1 OR expires_at IS NULL OR expires_at>?) ORDER BY rel_path`, id, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	output := []storedArtifact{}
	for rows.Next() {
		var entry storedArtifact
		if err := rows.Scan(&entry.Path, &entry.SHA, &entry.Size, &entry.Location); err != nil {
			return nil, err
		}
		output = append(output, entry)
	}
	return output, rows.Err()
}
