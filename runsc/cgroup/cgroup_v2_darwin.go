// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin

package cgroup

import "golang.org/x/sys/unix"

// cannotCloneIntoCgroupReason returns the reason why
// `clone3(CLONE_INTO_CGROUP)` doesn't work.
func cannotCloneIntoCgroupReason() string {
	return "darwin has no cgroups"
}

// AllowDevices implements Cgroup.AllowDevices.
func (c *cgroupV1) AllowDevices(rules []DeviceRule) error {
	return unix.ENOTSUP
}

// AllowDevices implements Cgroup.AllowDevices.
func (c *cgroupV2) AllowDevices(rules []DeviceRule) error {
	return unix.ENOTSUP
}
