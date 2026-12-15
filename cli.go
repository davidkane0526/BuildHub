package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const defaultSocket = "/run/buildhub/buildhub.sock"

type apiError struct {
	Error string `json:"error"`
}

type client struct {
	http *http.Client
}

type clientError struct {
	code    int
	message string
}

func (e *clientError) Error() string { return e.message }

func newClient(socket string) client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	return client{http: &http.Client{Transport: transport, Timeout: 6 * time.Second}}
}

func (c client) call(ctx context.Context, method, route string, payload, output any) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://buildhub/v1"+route, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	reader := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		info := apiError{Error: resp.Status}
		_ = reader.Decode(&info)
		code := 7
		switch resp.StatusCode {
		case 400, 404, 409:
			code = 2
		case 401, 403, 429:
			code = 6
		}
		return &clientError{code: code, message: info.Error}
	}
	return reader.Decode(output)
}

func newFlags(command string) *flag.FlagSet {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

func extractJSON(args []string) (bool, []string) {
	jsonMode := false
	passthrough := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--json" {
			jsonMode = true
		} else {
			passthrough = append(passthrough, arg)
		}
	}
	return jsonMode, passthrough
}

func runCLI(socket string, args []string) int {
	jsonMode, args := extractJSON(args)
	if len(args) == 0 {
		return printError(jsonMode, 2, errors.New("usage: buildhub {doctor|submit|build|status|logs|wait|cancel|pull|usage}"))
	}
	command, args := args[0], args[1:]
	c := newClient(socket)
	defer c.http.CloseIdleConnections()
	switch command {
	case "snapshot":
		return snapshotCLI(args, jsonMode)
	case "receive":
		return receiveCLI(c, args, jsonMode)
	case "pull":
		return pullCLI(c, args, jsonMode)
	}
	out, code, err := commandResult(c, command, args)
	if err != nil {
		var apiFailure *clientError
		if errors.As(err, &apiFailure) {
			code = apiFailure.code
		}
		return printError(jsonMode, code, err)
	}
	if jsonMode {
		if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
			return printError(false, 7, err)
		}
	} else {
		printHuman(command, out)
	}
	return code
}

func commandResult(c client, command string, args []string) (any, int, error) {
	ctx := context.Background()
	switch command {
	case "doctor", "usage":
		if len(args) != 0 {
			return nil, 2, errors.New("this command takes no arguments")
		}
		var result json.RawMessage
		err := c.call(ctx, http.MethodGet, "/"+command, nil, &result)
		return result, fallbackExit(err), err
	case "submit", "build":
		flags := newFlags(command)
		var request submission
		flags.StringVar(&request.Project, "project", "", "project name")
		flags.StringVar(&request.Target, "target", "", "target name")
		flags.StringVar(&request.SourceType, "source", "ref", "source type")
		flags.StringVar(&request.CommitSHA, "commit", "", "commit SHA")
		flags.StringVar(&request.Ref, "ref", "", "branch, full ref, or commit SHA")
		flags.StringVar(&request.RequestKey, "request-key", "", "idempotency key")
		remoteSSH := flags.String("ssh", "", "BuildHub SSH alias")
		repo := flags.String("repo", ".", "source checkout")
		timeout := flags.Duration("timeout", 2*time.Minute, "wait deadline")
		if err := flags.Parse(args); err != nil {
			return nil, 2, err
		}
		if flags.NArg() != 0 || !validTimeout(*timeout) {
			return nil, 2, errors.New("invalid submit or build arguments")
		}
		if request.RequestKey == "" {
			request.RequestKey = randomID()
		}
		if request.SourceType == "dirty" {
			return submitDirty(c, command, request, *remoteSSH, *repo, *timeout)
		}
		if *remoteSSH != "" || *repo != "." {
			return nil, 2, errors.New("ssh and repo flags are used for dirty submissions")
		}
		if _, err := request.validate(); err != nil {
			return nil, 2, err
		}
		var result job
		if err := c.call(ctx, http.MethodPost, "/jobs", request, &result); err != nil {
			return nil, 7, err
		}
		if code, terminal := statusExit(result.Status); terminal || command == "submit" {
			return result, code, nil
		}
		return waitJob(c, result.ID, *timeout)
	case "status", "logs", "cancel", "wait":
		flags := newFlags(command)
		timeout := flags.Duration("timeout", 2*time.Minute, "wait deadline")
		var offset int64
		if command == "logs" {
			flags.Int64Var(&offset, "offset", 0, "log byte offset")
		}
		if err := flags.Parse(args); err != nil {
			return nil, 2, err
		}
		if flags.NArg() != 1 || !idPattern.MatchString(flags.Arg(0)) || !validTimeout(*timeout) || offset < 0 {
			return nil, 2, errors.New("expected one job ID and optional preceding --timeout")
		}
		id := flags.Arg(0)
		if command == "wait" {
			return waitJob(c, id, *timeout)
		}
		method, route := http.MethodGet, "/jobs/"+id
		if command == "cancel" {
			method, route = http.MethodPost, route+"/cancel"
		}
		var result jobDetail
		if err := c.call(ctx, method, route, nil, &result); err != nil {
			return nil, 7, err
		}
		if command == "logs" && result.job.remote() {
			var page logPage
			err := c.call(ctx, http.MethodGet, route+"/logs?offset="+strconv.FormatInt(offset, 10), nil, &page)
			return page, fallbackExit(err), err
		}
		return result, 0, nil
	default:
		return nil, 2, errors.New("unknown buildhub command")
	}
}

func validTimeout(timeout time.Duration) bool {
	return timeout > 0 && timeout <= 2*time.Hour
}

func waitJob(c client, id string, timeout time.Duration) (any, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	check := time.NewTicker(150 * time.Millisecond)
	defer check.Stop()
	for {
		var result jobDetail
		err := c.call(ctx, http.MethodGet, "/jobs/"+id, nil, &result)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return map[string]string{"id": id, "status": "WAIT_TIMEOUT"}, 4, nil
		}
		if err != nil {
			return nil, 7, err
		}
		if code, terminal := statusExit(result.Status); terminal {
			return result, code, nil
		}
		select {
		case <-ctx.Done():
			return map[string]string{"id": id, "status": "WAIT_TIMEOUT"}, 4, nil
		case <-check.C:
		}
	}
}

func fallbackExit(err error) int {
	if err != nil {
		return 7
	}
	return 0
}

func printError(jsonMode bool, code int, err error) int {
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(apiError{Error: err.Error()})
	} else {
		fmt.Fprintln(os.Stderr, err)
	}
	return code
}

func printHuman(command string, out any) {
	switch value := out.(type) {
	case job:
		fmt.Printf("%s %s %s/%s\n", value.ID, value.Status, value.Project, value.Target)
	case jobDetail:
		printHuman(command, value.job)
		if command == "logs" {
			for _, entry := range value.Attempts {
				fmt.Printf("[%s] mock attempt %d %s\n", time.UnixMilli(entry.StartedAt).UTC().Format(time.RFC3339Nano),
					entry.ID, entry.Status)
			}
		}
	case map[string]string:
		fmt.Printf("%s %s\n", value["id"], value["status"])
	case logPage:
		fmt.Print(value.Log)
	default:
		_ = json.NewEncoder(os.Stdout).Encode(out)
	}
}

var gateCommand = regexp.MustCompile(`^[A-Za-z0-9_.:= /-]+$`)

func runGate(original string) int {
	if len(original) > 1024 || !gateCommand.MatchString(original) {
		return printError(false, 6, errors.New("command refused"))
	}
	args := strings.Fields(original)
	if len(args) < 2 || args[0] != "buildhub" {
		return printError(false, 6, errors.New("command refused"))
	}
	for index, arg := range args[2:] {
		flag := strings.TrimLeft(arg, "-")
		name, _, _ := strings.Cut(flag, "=")
		if name == "ssh" || name == "repo" || name == "out" {
			return printError(false, 6, errors.New("local-only options are refused by the gate"))
		}
		if strings.Contains(arg, "/") && !(args[1] == "submit" || args[1] == "build") {
			return printError(false, 6, errors.New("command refused"))
		}
		if strings.Contains(arg, "/") && !(strings.HasPrefix(arg, "--ref=") ||
			(index > 0 && args[index+1] == "--ref")) {
			return printError(false, 6, errors.New("command refused"))
		}
	}
	switch args[1] {
	case "doctor", "submit", "build", "status", "logs", "wait", "cancel", "receive", "usage", "pull":
		return runCLI(defaultSocket, args[1:])
	default:
		return printError(false, 6, errors.New("command refused"))
	}
}
