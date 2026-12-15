package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func snapshotCLI(args []string, jsonMode bool) int {
	flags := newFlags("snapshot")
	repo := flags.String("repo", ".", "source checkout")
	output := flags.String("out", "", "new tar.gz file")
	if err := flags.Parse(args); err != nil {
		return printError(jsonMode, 2, err)
	}
	if flags.NArg() != 0 || *output == "" {
		return printError(jsonMode, 2, errors.New("snapshot requires --out"))
	}
	file, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return printError(jsonMode, 7, err)
	}
	head, hash, err := packSnapshot(*repo, file)
	err = errors.Join(err, file.Close())
	if err != nil {
		_ = os.Remove(*output)
		return printError(jsonMode, 7, err)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"commit_sha": head, "sha256": hash, "file": *output})
	return 0
}

func receiveCLI(c client, args []string, jsonMode bool) int {
	flags := newFlags("receive")
	request := submission{SourceType: "dirty"}
	flags.StringVar(&request.Project, "project", "", "project")
	flags.StringVar(&request.Target, "target", "", "target")
	flags.StringVar(&request.CommitSHA, "commit", "", "checkout HEAD")
	flags.StringVar(&request.DirtyHash, "sha256", "", "snapshot SHA-256")
	flags.StringVar(&request.RequestKey, "request-key", "", "idempotency key")
	if err := flags.Parse(args); err != nil {
		return printError(jsonMode, 2, err)
	}
	if flags.NArg() != 0 {
		return printError(jsonMode, 2, errors.New("receive accepts flags only"))
	}
	if _, err := request.validate(); err != nil {
		return printError(jsonMode, 2, err)
	}
	j, err := sendSnapshot(c, request, os.Stdin)
	if err != nil {
		var response *clientError
		if errors.As(err, &response) {
			return printError(jsonMode, response.code, err)
		}
		return printError(jsonMode, 7, err)
	}
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(j)
	} else {
		printHuman("submit", j)
	}
	code, _ := statusExit(j.Status)
	return code
}

func sendSnapshot(c client, request submission, file io.Reader) (job, error) {
	params := url.Values{
		"project": {request.Project}, "target": {request.Target}, "commit": {request.CommitSHA},
		"sha256": {request.DirtyHash}, "request_key": {request.RequestKey},
	}
	req, err := http.NewRequest(http.MethodPost, "http://buildhub/v1/dirty?"+params.Encode(), file)
	if err != nil {
		return job{}, err
	}
	httpClient := *c.http
	httpClient.Timeout = 10 * time.Minute
	resp, err := httpClient.Do(req)
	if err != nil {
		return job{}, err
	}
	defer resp.Body.Close()
	reader := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		failure := apiError{Error: resp.Status}
		_ = reader.Decode(&failure)
		code := 7
		if resp.StatusCode == 400 || resp.StatusCode == 409 {
			code = 2
		}
		return job{}, &clientError{code: code, message: failure.Error}
	}
	var j job
	err = reader.Decode(&j)
	return j, err
}

func submitDirty(c client, command string, request submission, sshAlias, repo string, timeout time.Duration) (any, int, error) {
	if request.Ref != "" || request.CommitSHA != "" || (sshAlias != "" && !targetName.MatchString(sshAlias)) {
		return nil, 2, errors.New("dirty submission uses the checkout HEAD and a simple SSH alias")
	}
	file, err := os.CreateTemp("", "buildhub-*.tar.gz")
	if err != nil {
		return nil, 7, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	request.CommitSHA, request.DirtyHash, err = packSnapshot(repo, file)
	if err != nil {
		return nil, 7, err
	}
	if _, err := request.validate(); err != nil {
		return nil, 2, err
	}
	length, err := file.Seek(0, io.SeekEnd)
	if err != nil || length > snapshotLimit {
		return nil, 7, errors.New("snapshot exceeds compressed size limit")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, 7, err
	}
	var j job
	if sshAlias == "" {
		j, err = sendSnapshot(c, request, file)
	} else {
		args := []string{"-T", "-o", "BatchMode=yes", sshAlias, "buildhub", "receive", "--json",
			"--project=" + request.Project, "--target=" + request.Target, "--commit=" + request.CommitSHA,
			"--sha256=" + request.DirtyHash, "--request-key=" + request.RequestKey}
		ssh := exec.Command("ssh", args...)
		ssh.Stdin = file
		output, callErr := ssh.Output()
		err = json.Unmarshal(output, &j)
		if j.ID == "" && callErr != nil {
			var failure apiError
			_ = json.Unmarshal(output, &failure)
			return nil, 7, fmt.Errorf("snapshot SSH submission failed: %v %s", callErr, failure.Error)
		}
	}
	if err != nil {
		return nil, 7, err
	}
	if code, terminal := statusExit(j.Status); terminal || command == "submit" {
		return j, code, nil
	}
	if sshAlias == "" {
		return waitJob(c, j.ID, timeout)
	}
	output, err := exec.Command("ssh", "-T", "-o", "BatchMode=yes", sshAlias, "buildhub", "wait",
		"--timeout="+timeout.String(), j.ID, "--json").Output()
	if err == nil {
		return json.RawMessage(output), 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && json.Valid(output) {
		return json.RawMessage(output), exit.ExitCode(), nil
	}
	return nil, 7, fmt.Errorf("wait for job %s: %w", j.ID, err)
}

func pullCLI(c client, args []string, jsonMode bool) int {
	flags := newFlags("pull")
	output := flags.String("out", "", "new destination file")
	stdout := flags.Bool("stdout", false, "stream raw bytes")
	wake := flags.Bool("wake", false, "allow retrieval from InstaBox")
	if err := flags.Parse(args); err != nil {
		return printError(jsonMode, 2, err)
	}
	if flags.NArg() < 1 || flags.NArg() > 2 || !idPattern.MatchString(flags.Arg(0)) ||
		(*stdout && (*output != "" || jsonMode)) {
		return printError(jsonMode, 2, errors.New("pull accepts JOB_ID [ARTIFACT] with --out or --stdout before the ID"))
	}
	id := flags.Arg(0)
	route := "/jobs/" + id + "/artifacts"
	var list []storedArtifact
	if err := c.call(context.Background(), http.MethodGet, route, nil, &list); err != nil {
		return printError(jsonMode, 7, err)
	}
	if *output == "" && !*stdout {
		_ = json.NewEncoder(os.Stdout).Encode(list)
		if len(list) == 0 {
			return 6
		}
		return 0
	}
	for _, entry := range list {
		if (flags.NArg() == 1 && len(list) != 1) || (flags.NArg() == 2 && entry.Path != flags.Arg(1)) {
			continue
		}
		if !artifactName.MatchString(entry.Path) {
			return printError(jsonMode, 7, errors.New("invalid artifact name in archive"))
		}
		if entry.Location != "azure" && !*wake {
			return printError(jsonMode, 6, errors.New("artifact requires an explicit remote retrieval"))
		}
		if entry.Location != "azure" {
			httpClient := *c.http
			httpClient.Timeout = 7 * time.Minute
			var reply json.RawMessage
			if err := (client{http: &httpClient}).call(context.Background(), http.MethodPost,
				route+"/"+url.PathEscape(entry.Path)+"/retrieve", nil, &reply); err != nil {
				return printError(jsonMode, 6, err)
			}
			entry.Location = "azure"
		}
		if err := pullArtifact(c, route, entry, *output); err != nil {
			return printError(jsonMode, 7, err)
		}
		if !*stdout {
			_ = json.NewEncoder(os.Stdout).Encode(entry)
		}
		return 0
	}
	return printError(jsonMode, 2, errors.New("select an available artifact"))
}

func pullArtifact(c client, route string, entry storedArtifact, output string) error {
	httpClient := *c.http
	httpClient.Timeout = 10 * time.Minute
	resp, err := httpClient.Get("http://buildhub/v1" + route + "/" + url.PathEscape(entry.Path))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New(resp.Status)
	}
	if output == "" {
		return verifyBytes(os.Stdout, resp.Body, entry.artifactManifest)
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".artifact-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = errors.Join(verifyBytes(file, resp.Body, entry.artifactManifest), file.Close())
	if err != nil {
		return err
	}
	if err := os.Link(file.Name(), output); err != nil {
		return err
	}
	return nil
}
