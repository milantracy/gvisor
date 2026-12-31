// Copyright 2026 The gVisor Authors.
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

//go:build darwin && arm64

package hvfhost

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/seatbelt"
	"gvisor.dev/gvisor/pkg/sync"
)

var (
	confineMu   sync.Mutex
	confineDone bool
)

// confine applies a Seatbelt profile to this process, at the time when the
// Sentry installs its seccomp filter on Linux. The profile denies all
// access to files by path, the start of programs, the network and IPC.
// Open file descriptors continue to work, and the Sentry gets more from
// the gofer.
//
// Seatbelt checks fstat of a file descriptor that is not open for reading
// as file-read-metadata of its path. Thus the profile allows that
// operation, and no other, for the files that are open now and for the
// directories in HVF_GOFER_DIRS (one real path on each line), which the
// gofer serves.
func confine() int64 {
	confineMu.Lock()
	defer confineMu.Unlock()
	if confineDone {
		return 0
	}
	var profile strings.Builder
	profile.WriteString("(version 1)\n(deny default)\n")
	for fd := 0; fd < 4096; fd++ {
		if path, err := seatbelt.FDPath(fd); err == nil && strings.HasPrefix(path, "/") {
			fmt.Fprintf(&profile, "(allow file-read-metadata (literal %s))\n", seatbelt.Quote(path))
		}
	}
	for _, dir := range strings.Split(os.Getenv("HVF_GOFER_DIRS"), "\n") {
		if strings.HasPrefix(dir, "/") && len(dir) < unix.PathMax {
			fmt.Fprintf(&profile, "(allow file-read-metadata (subpath %s))\n", seatbelt.Quote(dir))
		}
	}
	if err := seatbelt.Init(profile.String()); err != nil {
		fmt.Fprintf(os.Stderr, "gvisor_hvf_host: cannot apply the Seatbelt profile: %v\n", err)
		return lEPERM
	}
	// A check that the profile has effect.
	if fd, err := unix.Open("/etc/hosts", unix.O_RDONLY, 0); err != unix.EPERM {
		if err == nil {
			unix.Close(fd)
		}
		die("the Seatbelt profile does not deny the open of a file")
	}
	confineDone = true
	return 0
}
