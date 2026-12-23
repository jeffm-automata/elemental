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

package migrate

import (
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// Durability of the sub-steps.
//
// A sub-step records its phase in the state file only once everything it wrote is on stable storage, so that a
// power loss right after the record cannot leave a phase whose files are not there. Files the tool writes itself
// into its state directory and files a hook or a program it runs writes there (the overlay, the host extension the
// prepare hook downloads, copies made with cp) are made durable together, by syncfs(2) of the filesystem that holds
// the state directory: one call that covers every file and directory written on it, whoever wrote it, and that
// reports write-back errors. New filesystems the tool makes or mounts are synced before they are unmounted and their
// block devices flushed after. The state file itself is replaced with fsync of the file and of its directory.

// Syncer makes what was written durable. The default one calls the kernel; tests record the calls.
type Syncer interface {
	// SyncFS writes everything of the filesystem that holds path to stable storage.
	SyncFS(path string) error
	// SyncDevice flushes a block device: what was written to it and through filesystems that are unmounted now.
	SyncDevice(dev string) error
}

// WithSyncer sets how written data is made durable. Meant for tests.
func WithSyncer(s Syncer) Option {
	return func(m *Manager) { m.syncer = s }
}

type kernelSyncer struct{ fs vfs.FS }

func (k kernelSyncer) SyncFS(path string) error    { return vfs.SyncFS(k.fs, path) }
func (k kernelSyncer) SyncDevice(dev string) error { return vfs.SyncFile(k.fs, dev) }

func (m *Manager) sync() Syncer {
	if m.syncer != nil {
		return m.syncer
	}
	return kernelSyncer{fs: m.s.FS()}
}

// syncState makes everything written on the filesystem of the state directory durable.
func (m *Manager) syncState() error { return m.sync().SyncFS(m.cfg.StateDir) }
