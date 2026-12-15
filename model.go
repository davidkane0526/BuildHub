package main

import (
	"errors"
	"regexp"
	"strings"
)

const (
	queued          = "QUEUED"
	waitingCooldown = "WAITING_COOLDOWN"
	noWorker        = "BLOCKED_NO_WORKER"
	blockedResource = "BLOCKED_RESOURCE"
	running         = "RUNNING"
	collecting      = "COLLECTING"
	succeeded       = "SUCCEEDED"
	failed          = "FAILED"
	cancelled       = "CANCELLED"
	infraFailed     = "INFRA_FAILED"
)

var (
	errNotFound = errors.New("job not found")
	errConflict = errors.New("request_key already belongs to a different submission")
	shaPattern  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	keyPattern  = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	idPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	targetName  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
)

type submission struct {
	Project    string `json:"project"`
	Target     string `json:"target"`
	SourceType string `json:"source_type"`
	CommitSHA  string `json:"commit_sha,omitempty"`
	Ref        string `json:"ref,omitempty"`
	DirtyHash  string `json:"dirty_hash,omitempty"`
	RequestKey string `json:"request_key"`
}

type job struct {
	ID string `json:"id"`
	submission
	Status          string `json:"status"`
	CancelRequested bool   `json:"cancel_requested"`
	CreatedAt       int64  `json:"created_at_ms"`
	UpdatedAt       int64  `json:"updated_at_ms"`
}

type attempt struct {
	ID        int64  `json:"id"`
	Status    string `json:"status"`
	StartedAt int64  `json:"started_at_ms"`
	EndedAt   *int64 `json:"ended_at_ms,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	RemoteDir string `json:"remote_dir,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
}

type jobDetail struct {
	job
	Attempts       []attempt         `json:"attempts"`
	DependencySHAs map[string]string `json:"dependency_shas,omitempty"`
}

type usage struct {
	Month            string `json:"month"`
	AzureEgressBytes int64  `json:"azure_egress_bytes"`
	BoxEgressBytes   int64  `json:"instabox_egress_bytes"`
}

func (request submission) validate() (string, error) {
	switch request.Project {
	case "dkts", "dkds", "mock", "worker":
	default:
		return "", errors.New("unknown project")
	}
	if !keyPattern.MatchString(request.RequestKey) || !targetName.MatchString(request.Target) {
		return "", errors.New("invalid request key or target")
	}
	if request.SourceType != "ref" && request.SourceType != "dirty" {
		return "", errors.New("invalid source type")
	}
	if request.CommitSHA != "" && !shaPattern.MatchString(request.CommitSHA) {
		return "", errors.New("commit_sha must be a full lowercase Git SHA")
	}
	platform, _, _ := strings.Cut(strings.ReplaceAll(request.Target, "_", "-"), "-")
	switch platform {
	case "win", "win32", "win64", "windows", "mac", "macos", "darwin", "osx":
		return noWorker, nil
	}
	if request.SourceType == "dirty" {
		if request.Project != "dkts" && request.Project != "dkds" {
			return "", errors.New("dirty snapshots require a real project")
		}
		if request.Ref != "" || !shaPattern.MatchString(request.CommitSHA) || !hash256.MatchString(request.DirtyHash) {
			return "", errors.New("dirty snapshot requires a checkout SHA and snapshot hash")
		}
	} else if request.DirtyHash != "" || (request.Ref != "" && request.CommitSHA != "") {
		return "", errors.New("ref submission accepts one source reference")
	}
	if request.Project == "mock" {
		switch request.Target {
		case "hello", "fail", "slow":
			return queued, nil
		}
	}
	if request.Project == "worker" && (request.Target == "hello" || request.Target == "long") {
		return queued, nil
	}
	if (request.Project == "dkts" || request.Project == "dkds") &&
		(request.Target == "android" || request.Target == "linux" || request.Target == "dkplugin") {
		return queued, nil
	}
	return "", errors.New("unknown project target")
}

func (j job) remote() bool { return j.Project != "mock" }

func (j job) buildsSource() bool { return j.Project == "dkts" || j.Project == "dkds" }

func statusExit(status string) (int, bool) {
	switch status {
	case succeeded:
		return 0, true
	case failed:
		return 3, true
	case cancelled:
		return 5, true
	case noWorker, blockedResource:
		return 6, true
	case infraFailed:
		return 7, true
	default:
		return 0, false
	}
}
