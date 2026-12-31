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

//go:build darwin

package sandbox

import (
	"fmt"

	"gvisor.dev/gvisor/runsc/config"
)

// CheckedPasstBinary is always the zero value: darwin has no passt mode.
type CheckedPasstBinary struct{}

// Path returns "".
func (CheckedPasstBinary) Path() string {
	return ""
}

// verified returns false.
func (CheckedPasstBinary) verified(path string) bool {
	return false
}

// PasstGuestIPv4 returns the fixed IPv4 address assigned to eth0 in passt mode.
func PasstGuestIPv4() [4]byte {
	return [4]byte{10, 0, 2, 15}
}

// ResolvePasstBinary returns "": a sandbox on darwin does not use passt mode.
func ResolvePasstBinary(conf *config.Config) (string, error) {
	if conf.PasstBinary != "" {
		return "", fmt.Errorf("--passt-binary is not supported on darwin")
	}
	return "", nil
}

// CheckPasstVersion returns an error: darwin has no passt mode.
func CheckPasstVersion(passtBinary string) (CheckedPasstBinary, error) {
	return CheckedPasstBinary{}, fmt.Errorf("passt is not supported on darwin")
}
