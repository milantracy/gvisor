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

// Package hvf implements a platform on Apple's Hypervisor.framework for
// darwin/arm64.
//
// The Sentry runs on the host. The guest has the application at EL0 and a
// small EL1 stub. Each vCPU has a state page that the host and the stub
// share. An application exception, including a system call, goes to the
// stub, which saves the application registers and ESR_EL1 and FAR_EL1 to
// the state page and exits to the host with HVC. To resume, the host writes
// the application registers to the state page, and the stub loads them and
// returns to EL0. An exit for another reason leaves the application
// registers in the vCPU.
//
// Hypervisor.framework lets only the thread that created a vCPU use it. A
// thread that calls Context.Switch gets its own vCPU and runs the
// application itself, while the VM has vCPUs left. After that, Context.Switch
// hands the switch to a thread of a fixed pool; each pool thread is locked
// to its vCPU. A vCPU that a thread owns is not released when the thread
// exits.
//
// Application memory is mapped into the IPA space on demand by an
// ipa.Registry. Stage-1 page tables are in registry-mapped memory. A change
// to the page tables of an address space bumps its generation and stops
// vCPUs that run it; the stub invalidates the TLB and the instruction cache
// on entry when the generation changed since the vCPU last ran the address
// space.
//
// The package has code only on darwin/arm64.
package hvf
