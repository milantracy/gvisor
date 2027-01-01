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

// Package hvfhost is the program gvisor_hvf_host. It runs the Linux build
// of the Sentry at EL1 of a Hypervisor.framework virtual machine, with all
// memory of the Sentry in the virtual machine. The application of the
// Sentry runs at EL0 of the same virtual machine.
//
// The package is a small Linux process layer. The Sentry has a 48-bit
// address space with 4 KiB pages. The package makes the stage-1 page tables
// of the Sentry, and gives pages from the guest RAM when the Sentry touches
// them. An SVC of the Sentry goes to the EL1 vector, which exits with HVC,
// and the package does the system call on the host. Each thread of the
// Sentry is a host thread with its own vCPU.
//
// The Sentry is not trusted. Each address that comes from the Sentry, or
// from memory that the Sentry can write (which includes the page tables),
// is an index into one slice that has all guest-physical memory.
//
// Before the first instruction of the Sentry runs, the program applies a
// Seatbelt profile to itself: no access to files by path, no network, and
// an allow-list of the calls of the host kernel.
//
// Environment:
//
//	HVF_FDS=N          the parent gives the files 3 to N-1 to the Sentry.
//	HVF_GOFER_DIRS=... the directories that the gofer serves, one on each line.
//	HVF_TRACE=FILE     write each system call to FILE.
//	HVF_STATS=1        write the counters of the program at the end.
//	HVF_KEEP_RAM=1     do not give memory of the guest RAM back to the host.
//	HVF_RAM_DEBUG=1    stop at an access to memory that went back to the host.
//	HVF_NO_CONFINE=1   do not apply the Seatbelt profile. The program prints a
//	                   warning. runsc does not set this.
//
// The package has code only on darwin/arm64.
package hvfhost
