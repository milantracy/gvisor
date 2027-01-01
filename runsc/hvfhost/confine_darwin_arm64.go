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
)

// confine applies a Seatbelt profile to this process. Main calls it before
// the first vCPU runs, thus no code of the guest runs in a process that is
// not confined. The profile denies all access to files by path, the start
// of programs, the network and IPC, and it allows only the system calls,
// Mach traps and kernel MIG routines in the lists of this package. Open
// file descriptors continue to work, and the Sentry gets more from the
// gofer.
//
// Seatbelt checks fstat of a file descriptor that is not open for reading
// as file-read-metadata of its path. Thus the profile allows that
// operation, and no other, for the files that the guest has from the start
// and for the directories in HVF_GOFER_DIRS (one real path on each line),
// which the gofer serves.
//
// HVF_NO_CONFINE in the environment is the only way to run without the
// profile. runsc does not set it.
func confine() {
	if os.Getenv("HVF_NO_CONFINE") != "" {
		fmt.Fprintf(os.Stderr, "SECURITY: gvisor_hvf_host: HVF_NO_CONFINE is set. This process has no Seatbelt profile, and the guest has the file access of the user.\n")
		return
	}
	var profile strings.Builder
	profile.WriteString("(version 1)\n(deny default)\n")
	for _, f := range fds {
		if f == nil || f.host < 0 {
			continue
		}
		if path, err := seatbelt.FDPath(f.host); err == nil && strings.HasPrefix(path, "/") {
			fmt.Fprintf(&profile, "(allow file-read-metadata (literal %s))\n", seatbelt.Quote(path))
		}
	}
	for _, dir := range strings.Split(os.Getenv("HVF_GOFER_DIRS"), "\n") {
		if strings.HasPrefix(dir, "/") && len(dir) < unix.PathMax {
			fmt.Fprintf(&profile, "(allow file-read-metadata (subpath %s))\n", seatbelt.Quote(dir))
		}
	}
	writeFilter(&profile, "syscall-unix", "syscall-number", unixCalls)
	writeFilter(&profile, "syscall-mach", "machtrap-number", machTraps)
	writeFilter(&profile, "syscall-mig", "kernel-mig-routine", migRoutines)
	if err := seatbelt.Init(profile.String()); err != nil {
		die(fmt.Sprintf("cannot apply the Seatbelt profile: %v", err))
	}
	// Checks that the profile has effect: no open of a file by path, no
	// connection of the network, and no system call that is not in the list.
	if fd, err := unix.Openat(unix.AT_FDCWD, "/etc/hosts", unix.O_RDONLY, 0); err != unix.EPERM {
		die(fmt.Sprintf("the Seatbelt profile does not deny the open of a file: %v, fd %d", err, fd))
	}
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0); err == nil {
		// Seatbelt denies the use of this socket, not the socket itself.
		err := unix.Connect(fd, &unix.SockaddrInet4{Port: 1, Addr: [4]byte{127, 0, 0, 1}})
		unix.Close(fd)
		if err != unix.EPERM {
			die(fmt.Sprintf("the Seatbelt profile does not deny a connection of the network: %v", err))
		}
	}
	if _, err := unix.Getpgid(0); err != unix.EPERM {
		die(fmt.Sprintf("the Seatbelt profile does not deny a system call that is not in its list: %v", err))
	}
}

// writeFilter adds to profile the rules that deny all calls of one kind
// (operation), but those with the numbers in allowed.
func writeFilter(profile *strings.Builder, operation, filter string, allowed []int) {
	fmt.Fprintf(profile, "(deny %s)\n(allow %s (%s", operation, operation, filter)
	for _, n := range allowed {
		fmt.Fprintf(profile, " %d", n)
	}
	profile.WriteString("))\n")
}
