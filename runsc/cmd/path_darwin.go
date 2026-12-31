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

//go:build darwin

package cmd

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// checkSymlinkFreeDir fails if `path` is not a directory that the kernel
// reaches without symlink resolution.
func checkSymlinkFreeDir(path string) error {
	fd, err := ignoringEINTR(func() (int, error) {
		return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW_ANY|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		return err
	}
	_ = unix.Close(fd)
	return nil
}

// checkSameFile fails if `resolved` is not the file that `path` refers to.
// Does not follow symlinks at the end of `resolved`.
func checkSameFile(resolved, path string) error {
	var resolvedStat, pathStat unix.Stat_t
	if _, err := ignoringEINTR(func() (struct{}, error) {
		return struct{}{}, unix.Fstatat(unix.AT_FDCWD, resolved, &resolvedStat, unix.AT_SYMLINK_NOFOLLOW)
	}); err != nil {
		return fmt.Errorf("stat %q: %w", resolved, err)
	}
	if _, err := ignoringEINTR(func() (struct{}, error) {
		return struct{}{}, unix.Fstatat(unix.AT_FDCWD, path, &pathStat, 0)
	}); err != nil {
		return fmt.Errorf("stat %q: %w", path, err)
	}
	if resolvedStat.Dev != pathStat.Dev || resolvedStat.Ino != pathStat.Ino {
		return fmt.Errorf("%q and %q are not the same file", resolved, path)
	}
	return nil
}
