package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

const snapshotLimit = 128 << 20
const snapshotExpanded = 512 << 20
const snapshotEntries = 50000

func validArchivePath(name string) bool {
	if !fs.ValidPath(name) || name == "." || len(name) > 1024 || strings.ContainsAny(name, "\\:\x00") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func gitOutput(root string, args ...string) (string, error) {
	data, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
	return string(data), err
}

func packSnapshot(repo string, output io.Writer) (string, string, error) {
	root, err := gitOutput(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", errors.New("cannot locate the Git checkout")
	}
	root = strings.TrimSpace(root)
	head, err := gitOutput(root, "rev-parse", "HEAD")
	if err != nil || !shaPattern.MatchString(strings.TrimSpace(head)) {
		return "", "", errors.New("cannot read checkout HEAD")
	}
	names, err := gitOutput(root, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", "", err
	}
	index, err := gitOutput(root, "ls-files", "--stage", "-z")
	if err != nil {
		return "", "", err
	}
	modes := make(map[string]string)
	for _, entry := range strings.Split(index, "\x00") {
		fields, name, ok := strings.Cut(entry, "\t")
		mode, _, found := strings.Cut(fields, " ")
		if ok && found {
			modes[name] = mode
		}
	}
	digest := sha256.New()
	zipped := gzip.NewWriter(io.MultiWriter(output, digest))
	archive := tar.NewWriter(zipped)
	seen := make(map[string]bool)
	var consumed int64
	for _, name := range strings.Split(names, "\x00") {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if !validArchivePath(name) || len(seen) > snapshotEntries {
			return "", "", fmt.Errorf("unsupported snapshot path %q", name)
		}
		if modes[name] == "160000" || modes[name] == "120000" {
			return "", "", fmt.Errorf("snapshot cannot contain Git submodule or symbolic link %q", name)
		}
		resolved := filepath.Join(root, filepath.FromSlash(name))
		info, err := os.Lstat(resolved)
		if errors.Is(err, os.ErrNotExist) {
			continue // The missing tracked file is a deletion in this full snapshot.
		}
		if err != nil {
			return "", "", err
		}
		actual, err := filepath.EvalSymlinks(resolved)
		realRoot, rootErr := filepath.EvalSymlinks(root)
		if err != nil || rootErr != nil || actual != filepath.Join(realRoot, filepath.FromSlash(name)) || !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("snapshot path is not a regular file within the checkout: %q", name)
		}
		consumed += info.Size()
		if consumed > snapshotExpanded {
			return "", "", errors.New("snapshot exceeds expanded size limit")
		}
		header := &tar.Header{Name: name, Mode: 0644, Size: info.Size(), Typeflag: tar.TypeReg}
		if modes[name] == "100755" || info.Mode().Perm()&0111 != 0 {
			header.Mode = 0755
		}
		if err := archive.WriteHeader(header); err != nil {
			return "", "", err
		}
		file, err := os.Open(actual)
		if err != nil {
			return "", "", err
		}
		_, copyErr := io.CopyN(archive, file, info.Size())
		file.Close()
		if copyErr != nil {
			return "", "", copyErr
		}
	}
	if err := archive.Close(); err != nil {
		return "", "", err
	}
	if err := zipped.Close(); err != nil {
		return "", "", err
	}
	return strings.TrimSpace(head), hex.EncodeToString(digest.Sum(nil)), nil
}

func validateSnapshot(reader io.Reader) error {
	zipped, err := gzip.NewReader(reader)
	if err != nil {
		return err
	}
	defer zipped.Close()
	archive := tar.NewReader(zipped)
	seen := make(map[string]bool)
	folders := make(map[string]bool)
	var expanded int64
	for {
		h, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !validArchivePath(h.Name) || h.Typeflag != tar.TypeReg || seen[h.Name] || folders[h.Name] ||
			h.Size < 0 || h.Size > snapshotExpanded-expanded || len(seen) == snapshotEntries ||
			(h.Mode != 0644 && h.Mode != 0755) {
			return errors.New("invalid or oversized tar entry")
		}
		for parent := path.Dir(h.Name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return errors.New("archive path descends through a file")
			}
			folders[parent] = true
		}
		seen[h.Name] = true
		expanded += h.Size
		if _, err := io.Copy(io.Discard, archive); err != nil {
			return err
		}
	}
	if len(seen) == 0 {
		return errors.New("empty snapshot")
	}
	var extra [1]byte
	if _, err := zipped.Read(extra[:]); err != io.EOF {
		return errors.New("snapshot contains trailing data")
	}
	return nil
}
