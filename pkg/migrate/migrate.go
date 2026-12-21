/*
Copyright © 2022-2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package migrate moves a host from an Elemental 1 (elemental-toolkit) disk layout to Elemental 3 in place.
//
// The Elemental 1 layout has COS_OEM, COS_STATE (the active and passive images and the boot loader's
// configuration), COS_RECOVERY and COS_PERSISTENT. The migration replaces COS_RECOVERY by an EFI system partition
// and a SYSTEM partition, installs Elemental 3 there beside the old system, which stays untouched and remains the
// default boot entry, boots the new system once on trial and makes it the default only once it has proved healthy.
// The old partitions are removed in a separate, explicit step after that.
//
// Every sub-step can be run again: a sub-step that changes the disk is recorded as pending before it starts and
// resumes from what the disk shows. The state is one JSON file on the persistent partition, which both systems
// mount. Product-specific parts (what state the new system adopts, which units refuse a migration) come in through
// the configuration and are not known here.
package migrate

import (
	"os/exec"

	"github.com/suse/elemental/v3/pkg/sys"
)

// Manager checks, runs and reports the migration of the running host.
type Manager struct {
	s        *sys.System
	cfg      Config
	lookPath func(string) (string, error)
}

type Option func(*Manager)

// WithLookPath sets how a program is found on the host. Meant for tests.
func WithLookPath(f func(string) (string, error)) Option {
	return func(m *Manager) { m.lookPath = f }
}

// New returns a migration manager for the running host.
func New(s *sys.System, cfg Config, opts ...Option) *Manager {
	m := &Manager{s: s, cfg: cfg, lookPath: exec.LookPath}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Check gathers the facts and judges them. It changes nothing.
func (m *Manager) Check() (*Report, error) {
	f, err := m.Facts()
	if err != nil {
		return nil, err
	}
	return Evaluate(f, m.cfg), nil
}
