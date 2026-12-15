package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSnapshotRejectsUnsafeEntries(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0644},
		{Name: ".git/config", Typeflag: tar.TypeReg, Mode: 0644},
		{Name: "file", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0644},
		{Name: "file", Typeflag: tar.TypeReg, Mode: 04755},
	} {
		t.Run(h.Name, func(t *testing.T) {
			var buffer bytes.Buffer
			zipped := gzip.NewWriter(&buffer)
			writer := tar.NewWriter(zipped)
			if err := writer.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := zipped.Close(); err != nil {
				t.Fatal(err)
			}
			if err := validateSnapshot(&buffer); err == nil {
				t.Fatal("accepted unsafe entry")
			}
		})
	}
}

func TestRefRetentionAndDirtyExpiry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := openStore(ctx, filepath.Join(root, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := remoteScheduler{db: db, stateDir: root}
	type sample struct {
		id, location string
		active       bool
	}
	var results []sample
	for i := 0; i < 6; i++ {
		source := "ref"
		status := succeeded
		sha := fmt.Sprintf("%040x", i+1)
		var expire any
		active := i > 0
		switch i {
		case 4:
			source = "dirty"
			expire = time.Now().Add(time.Hour).UnixMilli()
		case 5:
			source = "dirty"
			expire = time.Now().Add(-time.Hour).UnixMilli()
			active = false
		}
		req := submission{Project: "dkts", Target: "android", SourceType: source, CommitSHA: sha, RequestKey: sha}
		j, err := saveSubmission(ctx, db, req, status)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE jobs SET updated_at=? WHERE id=?", i+10, j.ID); err != nil {
			t.Fatal(err)
		}
		manifest := artifactManifest{Path: "dkts-android.apk", Size: 3, SHA: fmt.Sprintf("%x", sha256.Sum256([]byte("apk")))}
		if _, err := db.Exec(`INSERT INTO artifacts(job_id,version_group,rel_path,sha256,size,location,expires_at)
			VALUES(?,?,?,?,?,'azure',?)`, j.ID, sha, manifest.Path, manifest.SHA, manifest.Size, expire); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "artifacts", j.ID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, manifest.Path)
		if err := os.WriteFile(file, []byte("apk"), 0600); err != nil {
			t.Fatal(err)
		}
		results = append(results, sample{j.ID, file, active})
	}
	if err := s.prune(ctx, "dkts"); err != nil {
		t.Fatal(err)
	}
	for _, job := range results {
		list, err := s.artifactList(ctx, job.id)
		if err != nil || (len(list) != 0) != job.active {
			t.Fatalf("job %s: list=%v wanted active=%v err=%v", job.id, list, job.active, err)
		}
		if _, err := os.Stat(job.location); (err == nil) != job.active {
			t.Fatalf("job %s: unexpected physical retention %v", job.id, err)
		}
	}
}

func TestArtifactValidationRejectsChangedBytes(t *testing.T) {
	entry := artifactManifest{Size: 3, SHA: fmt.Sprintf("%x", sha256.Sum256([]byte("apk")))}
	if err := verifyBytes(&bytes.Buffer{}, strings.NewReader("apk"), entry); err != nil {
		t.Fatal(err)
	}
	if err := verifyBytes(&bytes.Buffer{}, strings.NewReader("BAD"), entry); err == nil {
		t.Fatal("accepted incorrect digest")
	}
	if err := verifyBytes(&bytes.Buffer{}, strings.NewReader("ap"), entry); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated transfer cannot be identified for retry: %v", err)
	}
}
