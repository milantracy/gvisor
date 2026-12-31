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

package cgroup

import (
	"fmt"
	"strconv"
)

// DeviceAny matches any device major or minor number in a DeviceRule.
const DeviceAny = -1

// DeviceRule allows access to a device from a cgroup that otherwise denies
// access to all devices.
type DeviceRule struct {
	// Type is "c" for character devices or "b" for block devices.
	Type string `json:"type"`
	// Major is the device's major number, or DeviceAny.
	Major int64 `json:"major"`
	// Minor is the device's minor number, or DeviceAny.
	Minor int64 `json:"minor"`
	// Access is any combination of 'r' (read), 'w' (write) and 'm' (mknod).
	Access string `json:"access"`
}

// String returns the rule in the devices cgroup's "type major:minor access"
// format.
func (r DeviceRule) String() string {
	num := func(n int64) string {
		if n == DeviceAny {
			return "*"
		}
		return strconv.FormatInt(n, 10)
	}
	return fmt.Sprintf("%s %s:%s %s", r.Type, num(r.Major), num(r.Minor), r.Access)
}
