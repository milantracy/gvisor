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

//go:build linux

package cmd

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// checkSymlinkFreeDir fails if `path` is not a directory that the kernel
// reaches without symlink resolution.
func checkSymlinkFreeDir(path string) error {
	// This open never succeeds, but we use its return code:
	// - `O_WRONLY` fails with `EISDIR` on a directory.
	// - `O_DIRECTORY` fails with `ENOTDIR` on other files.
	how := unix.OpenHow{Flags: unix.O_WRONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	fd, err := ignoringEINTR(func() (int, error) { return unix.Openat2(unix.AT_FDCWD, path, &how) })
	if err == unix.EISDIR {
		return nil
	}
	if err == nil {
		_ = unix.Close(fd)
		return fmt.Errorf("open for writing succeeded")
	}
	return err
}

// statx returns the fields of `path` that identify a file.
func statx(path string, flags int) (*unix.Statx_t, error) {
	const mask = unix.STATX_INO | unix.STATX_MNT_ID
	stat, err := ignoringEINTR(func() (*unix.Statx_t, error) {
		var stat unix.Statx_t
		return &stat, unix.Statx(unix.AT_FDCWD, path, flags|unix.AT_NO_AUTOMOUNT, mask, &stat)
	})
	if err != nil {
		return nil, fmt.Errorf("statx %q: %w", path, err)
	}
	if stat.Mask&mask != mask {
		return nil, fmt.Errorf("statx of %q gives no inode number or mount ID", path)
	}
	return stat, nil
}

// checkSameFile fails if `resolved` is not the file that `path` refers to.
// This happens when a mount hides the file that `path` names, and with some
// `/proc` links such as `/proc/<pid>/root` which can be wrong when crossing
// mount namespaces.
// Does not follow symlinks at the end of `resolved`.
func checkSameFile(resolved, path string) error {
	resolvedStat, err := statx(resolved, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		return err
	}
	pathStat, err := statx(path, 0)
	if err != nil {
		return err
	}
	if resolvedStat.Mnt_id != pathStat.Mnt_id || resolvedStat.Ino != pathStat.Ino || resolvedStat.Dev_major != pathStat.Dev_major || resolvedStat.Dev_minor != pathStat.Dev_minor {
		return fmt.Errorf("%q and %q are not the same file on the same mount", resolved, path)
	}
	return nil
}
