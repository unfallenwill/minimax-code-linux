package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// resolveSnapshotRoot validates the directory that an upload reads from.
// The host passes an approved snapshot root; refuse anything that is not an
// existing directory so we never silently upload the wrong tree.
func resolveSnapshotRoot(localPath string) (string, error) {
	if localPath == "" {
		return "", fmt.Errorf("unable to resolve snapshot roots")
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return "", fmt.Errorf("unable to resolve snapshot root: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("unable to resolve snapshot root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("unable to resolve snapshot root: %s is not a directory", abs)
	}
	return abs, nil
}

// resolveDownloadRoot prepares the destination for a download. The root is
// created when it does not exist yet and refused when it is a symlink or not a
// directory.
func resolveDownloadRoot(localPath string) (string, error) {
	if localPath == "" {
		return "", validationErrorf("download root invalid")
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return "", fmt.Errorf("unable to resolve download root: %w", err)
	}
	info, err := os.Lstat(abs)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", validationErrorf("download root invalid")
		}
		if !info.IsDir() {
			return "", validationErrorf("download root invalid")
		}
		return abs, nil
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("unable to resolve download root: %w", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", fmt.Errorf("unable to prepare download root: %w", err)
	}
	return abs, nil
}

func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }

// validateSnapshotPath applies the official's path rules: a non-empty relative
// path without backslashes or colons, unchanged by filepath.Clean, that does
// not escape its root and is at most 4096 bytes long.
func validateSnapshotPath(path string) error {
	if path == "" {
		return validationErrorf("path invalid")
	}
	if len(path) > 4096 {
		return validationErrorf("path invalid")
	}
	if strings.ContainsAny(path, "\\:") {
		return validationErrorf("path invalid")
	}
	if filepath.Clean(path) != path {
		return validationErrorf("path invalid")
	}
	if path == ".." || strings.HasPrefix(path, "../") {
		return validationErrorf("path invalid")
	}
	if path == "." || strings.HasPrefix(path, "./") {
		return validationErrorf("path invalid")
	}
	return nil
}
