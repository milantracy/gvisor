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
	"os"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
)

// parkedFDs are files for an FD parking sidecar to inherit and hold.
type parkedFDs []*os.File

// close closes the files in this process.
func (p parkedFDs) close() {
	for _, f := range p {
		_ = f.Close()
	}
}

// slowLinkFiles returns nil: no file of a link on darwin is slow to release.
func slowLinkFiles(args *sentryapi.CreateLinksAndRoutesArgs) parkedFDs {
	return nil
}

// startFDParking starts nothing: a sandbox on darwin has no FD parking
// sidecar.
func (s *Sandbox) startFDParking(conf *config.Config, spec *specs.Spec, files parkedFDs) (*os.File, func()) {
	return nil, func() {}
}
