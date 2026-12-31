// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/log"
)

// absBundleDir returns `bundleDir` as an absolute, symlink-resolved path.
// If `bundleDir` is empty, return current working directory.
func absBundleDir(bundleDir string) (string, error) {
	if bundleDir != "" {
		if fastErr := checkSymlinkFreeDir(bundleDir); fastErr != nil {
			resolved, err := evalSymlinks(bundleDir)
			if err != nil {
				return "", fmt.Errorf("resolving bundle directory %q: %w", bundleDir, err)
			}
			log.Warningf("PERF: Slow resolution of bundle directory path %q to %q, because the fast check failed: %v. This slows down gVisor startup.", bundleDir, resolved, fastErr)
			bundleDir = resolved
		}
	}
	if filepath.IsAbs(bundleDir) {
		return filepath.Clean(bundleDir), nil
	}
	// Using `unix.Getwd` here over the `os.*` version to return the raw
	// path without symlinks.
	wd, err := ignoringEINTR(unix.Getwd)
	if err != nil {
		return "", fmt.Errorf("getting current working directory: %w", err)
	}
	// If there is a mount over the working directory or over an ancestor of it, `wd`'s path refers to another file, or the same file through a symlink in that mount.
	if err := checkSymlinkFreeDir(wd); err != nil {
		return "", fmt.Errorf("checking that current working directory path %q is a directory reached without a symlink: %w", wd, err)
	}
	if err := checkSameFile(wd, "."); err != nil {
		return "", fmt.Errorf("checking current working directory: %w", err)
	}
	return filepath.Join(wd, bundleDir), nil
}

// ignoringEINTR calls `f` until it returns something else than `EINTR`.
func ignoringEINTR[T any](f func() (T, error)) (T, error) {
	for {
		v, err := f()
		if err != unix.EINTR {
			return v, err
		}
	}
}

// evalSymlinks is like `filepath.EvalSymlinks` but safer and with
// fewer syscalls.
// Fails if the returned path is not the file that `path` refers to.
func evalSymlinks(path string) (string, error) {
	dest := "."
	if filepath.IsAbs(path) {
		dest = "/"
	}
	var links int
	for rest := path; rest != ""; {
		var name string
		name, rest, _ = strings.Cut(rest, "/")
		switch name {
		case "", ".":
			continue
		case "..":
			// `dest` has no symlinks.
			// Its parent directory is its parent in the text.
			dest = filepath.Join(dest, "..")
			continue
		}
		next := filepath.Join(dest, name)
		target, err := os.Readlink(next)
		if errors.Is(err, unix.EINVAL) { // Not a symlink.
			dest = next
			continue
		}
		if err != nil {
			return "", fmt.Errorf("readlink %q: %w", next, errors.Unwrap(err))
		}
		if links++; links > 40 { // The kernel's limit.
			return "", fmt.Errorf("readlink %q: %w", next, unix.ELOOP)
		}
		rest = target + "/" + rest
		if filepath.IsAbs(target) {
			dest = "/"
		}
		// One call resolves the remaining path if it has no more symlinks.
		if left := dest + "/" + rest; checkSymlinkFreeDir(left) == nil {
			dest = filepath.Clean(left)
			break
		}
	}
	if err := checkSameFile(dest, path); err != nil {
		return "", err
	}
	return dest, nil
}
