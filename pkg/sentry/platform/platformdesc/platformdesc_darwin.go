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

package platformdesc

func init() {
	// hvf uses Hypervisor.framework, which has no device file. The Sentry
	// binary needs the com.apple.security.hypervisor entitlement.
	descs["hvf"] = Desc{}
	// el1 is the platform of a Linux Sentry that runs at EL1 of a virtual
	// machine. runsc starts that Sentry with the host layer.
	descs["el1"] = Desc{}
}
