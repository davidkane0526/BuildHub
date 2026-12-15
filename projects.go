package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type targetProfile struct {
	Builder string `yaml:"builder" json:"builder"`
	AutoMiB int64  `yaml:"auto_return_max_mib" json:"auto_return_max_mib"`
	Timeout int    `yaml:"timeout_seconds" json:"timeout_seconds"`
	DiskGiB int64  `yaml:"disk_free_gib_min" json:"disk_free_gib_min"`
}

type projectProfile struct {
	Project string                   `yaml:"project" json:"project"`
	Repo    string                   `yaml:"repo_url" json:"repo_url"`
	DepRepo string                   `yaml:"dependency_repo_url" json:"dependency_repo_url"`
	PinFile string                   `yaml:"pin_file" json:"pin_file"`
	Targets map[string]targetProfile `yaml:"targets" json:"-"`
}

var repoURL = regexp.MustCompile(`^https://github\.com/[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+\.git$`)
var gitRef = regexp.MustCompile(`^refs/(heads|tags)/[A-Za-z0-9][A-Za-z0-9._/-]{0,180}$`)
var hash256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func loadProjects(dir string) (map[string]projectProfile, error) {
	profiles := make(map[string]projectProfile)
	if dir == "" {
		return profiles, nil
	}
	for _, name := range []string{"dkts", "dkds"} {
		file, err := os.Open(filepath.Join(dir, name+".yaml"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var p projectProfile
		decoder := yaml.NewDecoder(io.LimitReader(file, 64<<10))
		decoder.KnownFields(true)
		err = decoder.Decode(&p)
		file.Close()
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", name, err)
		}
		if p.Project != name || !repoURL.MatchString(p.Repo) ||
			(name == "dkts" && (!repoURL.MatchString(p.DepRepo) || !validArchivePath(p.PinFile))) ||
			(name == "dkds" && (p.DepRepo != "" || p.PinFile != "")) {
			return nil, fmt.Errorf("invalid repository profile %s", name)
		}
		for target, t := range p.Targets {
			if (target != "android" && target != "linux" && !(target == "dkplugin" && name == "dkts")) ||
				t.Builder != target || t.Timeout < 1 || t.Timeout > 5400 || t.DiskGiB < 3 || t.DiskGiB > 20 ||
				t.AutoMiB < 1 || t.AutoMiB > 150 {
				return nil, fmt.Errorf("invalid target %s/%s", name, target)
			}
		}
		profiles[name] = p
	}
	return profiles, nil
}

func (p projectProfile) resolve(ctx context.Context, ref string) (string, error) {
	if shaPattern.MatchString(ref) {
		return ref, nil
	}
	if ref == "" {
		ref = "main"
	}
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	if !gitRef.MatchString(ref) || strings.Contains(ref, "..") || strings.Contains(ref, "//") {
		return "", errors.New("invalid Git ref")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-c", "credential.helper=", "ls-remote", "--exit-code", "--", p.Repo, ref, ref+"^{}")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	result, err := cmd.Output()
	if err != nil {
		return "", errors.New("cannot resolve Git ref in the configured public repository")
	}
	var direct, peeled string
	for _, line := range strings.Split(string(result), "\n") {
		sha, name, ok := strings.Cut(line, "\t")
		if !ok || !shaPattern.MatchString(sha) {
			continue
		}
		switch name {
		case ref:
			direct = sha
		case ref + "^{}":
			peeled = sha
		}
	}
	if peeled != "" {
		return peeled, nil
	}
	if direct != "" {
		return direct, nil
	}
	return "", errors.New("Git ref not found")
}
