package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	workerJobs    = "/data/buildhub/jobs"
	starting      = "STARTING"
	dispatching   = "DISPATCHING"
	workerPoll    = 15 * time.Second
	workerTimeout = 90 * time.Minute
	remoteLogSize = 16384
)

//go:embed worker/worker-wrap.sh
var workerWrapper string

//go:embed worker/launch.sh
var workerLaunch string

//go:embed worker/probe.py
var workerProbe string

//go:embed worker/build-project.sh
var projectBuilder string

//go:embed worker/export.py
var artifactExporter string

var (
	keyFormat     = regexp.MustCompile(`^ibk_[A-Za-z0-9_-]+$`)
	machineFormat = regexp.MustCompile(`^m_[a-z0-9]+$`)
)

type instabox struct {
	http      *http.Client
	baseURL   string
	machine   string
	key       string
	allowPaid bool
}

type providerError struct {
	status int
	retry  time.Duration
}

func (e *providerError) Error() string { return fmt.Sprintf("InstaBox HTTP %d", e.status) }

func loadInstaBoxes(dir string) ([]*instabox, error) {
	if dir == "" {
		return nil, nil
	}
	key, err := os.ReadFile(filepath.Join(dir, "instabox.key"))
	if err != nil {
		return nil, err
	}
	machine, err := os.ReadFile(filepath.Join(dir, "instabox.machine"))
	if err != nil {
		return nil, err
	}
	settings := instabox{
		baseURL: "https://api.instabox.sh/v1",
		key:     strings.TrimSpace(string(key)),
		http: &http.Client{
			Timeout: 25 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if !keyFormat.MatchString(settings.key) {
		return nil, errors.New("invalid InstaBox credential configuration")
	}
	var boxes []*instabox
	for _, line := range strings.Split(string(machine), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(boxes) == 2 || !machineFormat.MatchString(fields[0]) || len(fields) > 2 ||
			(len(fields) == 2 && fields[1] != "paid") || (len(boxes) == 1 && boxes[0].machine == fields[0]) {
			return nil, errors.New("expected one or two distinct InstaBox machine IDs, each optionally followed by paid")
		}
		box := settings
		box.machine, box.allowPaid = fields[0], len(fields) == 2
		boxes = append(boxes, &box)
	}
	if len(boxes) == 0 {
		return nil, errors.New("InstaBox machine configuration is empty")
	}
	return boxes, nil
}

func retryAfter(header string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(header, 10, 32); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 0
}

func (b *instabox) call(ctx context.Context, method, path, requestKey string, body, output any) error {
	var data io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		data = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+"/machines/"+b.machine+path, data)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if requestKey != "" {
		req.Header.Set("Idempotency-Key", requestKey)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	reader := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var detail struct {
			RetryAfterSeconds int64 `json:"retryAfterSeconds"`
			Error             struct {
				RetryAfterSeconds int64 `json:"retryAfterSeconds"`
			} `json:"error"`
		}
		_ = reader.Decode(&detail)
		delay := retryAfter(resp.Header.Get("Retry-After"), time.Now())
		if delay == 0 {
			seconds := max(detail.RetryAfterSeconds, detail.Error.RetryAfterSeconds)
			if seconds > 0 && seconds < 1<<32 {
				delay = time.Duration(seconds) * time.Second
			}
		}
		return &providerError{status: resp.StatusCode, retry: delay}
	}
	if output == nil {
		_, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return err
	}
	return reader.Decode(output)
}

type machineInfo struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"orgId"`
	State         string    `json:"state"`
	Free          *bool     `json:"free"`
	CooldownUntil time.Time `json:"cooldownUntil"`
}

func (b *instabox) inspect(ctx context.Context) (machineInfo, error) {
	var guest machineInfo
	if err := b.call(ctx, http.MethodGet, "", "", nil, &guest); err != nil {
		return guest, err
	}
	if guest.ID != b.machine || guest.Free == nil || (!*guest.Free && !b.allowPaid) {
		return guest, errors.New("InstaBox identity or billing mode is not authorized")
	}
	return guest, nil
}

func (g machineInfo) readiness() (ready bool, action string, delay time.Duration, err error) {
	switch g.State {
	case "running":
		return true, "", 0, nil
	case "suspended", "stopped":
		if delay := time.Until(g.CooldownUntil); delay > 0 {
			return false, "", delay, nil
		}
		action := "/resume"
		if g.State == "stopped" {
			action = "/start"
		}
		return false, action, 0, nil
	case "suspending", "resuming", "starting", "queued", "stopping":
		return false, "", 3 * time.Second, nil
	default:
		return false, "", 0, errors.New("configured InstaBox is in an unavailable state")
	}
}

func (b *instabox) wake(ctx context.Context, j job, action string) error {
	return b.call(ctx, http.MethodPost, action,
		"buildhub-"+j.ID+"-"+b.machine+"-"+strings.TrimPrefix(action, "/"), struct{}{}, nil)
}

func (b *instabox) ready(ctx context.Context, j job) (bool, time.Duration, error) {
	guest, err := b.inspect(ctx)
	if err != nil {
		return false, 0, err
	}
	ready, action, delay, err := guest.readiness()
	if action != "" {
		return false, 3 * time.Second, b.wake(ctx, j, action)
	}
	return ready, delay, err
}

type execResult struct {
	ExitCode  *int   `json:"exitCode"`
	Stdout    string `json:"stdout"`
	TimedOut  bool   `json:"timedOut"`
	Truncated bool   `json:"truncated"`
}

func (b *instabox) exec(ctx context.Context, argv []string, stdin string, quiet bool) (execResult, error) {
	request := struct {
		Argv           []string `json:"argv"`
		Stdin          string   `json:"stdin,omitempty"`
		NoHistory      bool     `json:"noHistory,omitempty"`
		HistoryCommand string   `json:"historyCommand,omitempty"`
		Timeout        int      `json:"timeoutSeconds"`
	}{Argv: argv, Stdin: stdin, NoHistory: quiet, Timeout: 12}
	if !quiet {
		request.HistoryCommand = "BuildHub start detached worker"
	}
	var result execResult
	err := b.call(ctx, http.MethodPost, "/exec", "", request, &result)
	if err == nil && (result.TimedOut || result.Truncated || result.ExitCode == nil) {
		err = errors.New("InstaBox returned an incomplete exec response")
	}
	return result, err
}

type workerResult struct {
	JobID         string             `json:"job_id"`
	PID           int                `json:"pid"`
	StartedAt     int64              `json:"started_at"`
	EndedAt       int64              `json:"ended_at"`
	ExitCode      int                `json:"exit_code"`
	Artifacts     []artifactManifest `json:"artifacts"`
	DependencySHA string             `json:"dependency_sha"`
}

type workerState struct {
	Started bool          `json:"started"`
	Alive   bool          `json:"alive"`
	Result  *workerResult `json:"result"`
	Log     []byte        `json:"log"`
	Size    int64         `json:"size"`
}

func (b *instabox) startWorker(ctx context.Context, j job, args ...string) (int, error) {
	argv := append([]string{"bash", "-c", workerLaunch, "--", j.ID, j.Target}, args...)
	result, err := b.exec(ctx, argv, workerWrapper, false)
	if err != nil {
		return 0, err
	}
	return *result.ExitCode, nil
}

func (b *instabox) readWorker(ctx context.Context, j job, offset int64) (workerState, error) {
	result, err := b.exec(ctx, []string{"python3", "-c", workerProbe, workerJobs + "/" + j.ID,
		strconv.FormatInt(offset, 10), strconv.FormatBool(j.CancelRequested)}, "", true)
	if err != nil {
		return workerState{}, err
	}
	if *result.ExitCode != 0 {
		return workerState{}, fmt.Errorf("worker probe exited %d", *result.ExitCode)
	}
	var state workerState
	if err := json.Unmarshal([]byte(result.Stdout), &state); err != nil {
		return workerState{}, errors.New("invalid worker probe response")
	}
	if state.Size < offset+int64(len(state.Log)) || len(state.Log) > remoteLogSize {
		return workerState{}, errors.New("remote log shrank or returned an invalid offset")
	}
	if state.Result != nil &&
		(state.Result.JobID != j.ID || state.Result.PID < 2 ||
			state.Result.StartedAt <= 0 || state.Result.EndedAt < state.Result.StartedAt ||
			state.Result.ExitCode < 0 || state.Result.ExitCode > 255 ||
			len(state.Result.Artifacts) > 16 ||
			(state.Result.DependencySHA != "" && !shaPattern.MatchString(state.Result.DependencySHA))) {
		return workerState{}, errors.New("invalid worker result")
	}
	return state, nil
}

func (b *instabox) file(ctx context.Context, method, remote string, input io.Reader, size int64) (*http.Response, error) {
	endpoint := "/files/content?"
	query := url.Values{"path": {remote}}
	if method == http.MethodPut {
		endpoint = "/files?"
		query.Set("mode", "0600")
		query.Set("parents", "true")
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+"/machines/"+b.machine+endpoint+query.Encode(), input)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = size
	}
	client := *b.http
	client.Timeout = 5 * time.Minute
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, &providerError{status: resp.StatusCode, retry: retryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	return resp, nil
}

func (b *instabox) putFile(ctx context.Context, remote string, input io.Reader, size int64) error {
	resp, err := b.file(ctx, http.MethodPut, remote, input, size)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 32<<10))
	return err
}
