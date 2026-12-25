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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// Phases of a migration. A phase names the last sub-step that finished.
const (
	PhaseNone          = "none"
	PhaseRepartitioned = "repartitioned"
	PhasePrepared      = "prepared"
	PhaseInstalled     = "installed"
	PhaseArmed         = "armed"
	PhaseConfirmed     = "confirmed"
	PhaseRolledBack    = "rolled-back"
	PhaseUndone        = "undone"
	PhaseRefused       = "refused"
	PhaseCleared       = "cleared"
)

// CleanupDone is the cleanup phase once the old partitions are gone.
const CleanupDone = "done"

// Sub-steps that change the disk; while one runs it is recorded as pending, so that the next call resumes it.
const (
	StepRepartition = "repartition"
	StepPrepare     = "prepare"
	StepInstall     = "install"
	StepArm         = "arm"
)

// Sources of a status.
const (
	SourceTool   = "tool"
	SourceLegacy = "legacy"
	SourceNone   = "none"
)

const (
	stateFile = "state.json"
	// checkFile holds the outcome of the last check (CheckRecord).
	checkFile = "last-check.json"
)

// State is what is recorded about the migration of this host.
type State struct {
	Phase string `json:"phase"`
	// Pending names a sub-step that started changing the disk and did not finish.
	Pending string `json:"pending,omitempty"`
	// ArmedBootID is the boot that armed the one-shot boot of the new system.
	ArmedBootID string `json:"armedBootID,omitempty"`
	// Cause is one line on why the migration stopped (refused, rolled back).
	Cause string `json:"cause,omitempty"`
	// Plan is the partition plan, recorded before the partition table is changed.
	Plan *Plan `json:"plan,omitempty"`
	// Cleanup is the phase of the removal of the old partitions, empty before it starts.
	Cleanup string `json:"cleanup,omitempty"`
	// Error is the error of the pending sub-step's last attempt, empty if it did not fail (an interruption).
	Error string `json:"error,omitempty"`
	// OSImage is the OS image the new system is installed from.
	OSImage string `json:"osImage,omitempty"`
	// InstallMounts is the directory below which the pending install mounts the new partitions, recorded
	// before it starts: what is mounted below it is the tool's own and is unmounted when install runs again.
	InstallMounts string `json:"installMounts,omitempty"`
	// InstallPID and InstallBootID are the process and the boot that run the pending install.
	InstallPID    int    `json:"installPID,omitempty"`
	InstallBootID string `json:"installBootID,omitempty"`
	// TrialSnapshot is the new system's snapshot that arm started once on trial.
	TrialSnapshot int `json:"trialSnapshot,omitempty"`
	// TrialFailure is the verdict of a failed trial, recorded by the new system before it rebooted to the old one.
	TrialFailure string `json:"trialFailure,omitempty"`
	// CleanupPrepBoot is the boot of the new system that ran cleanup prepare; boots after it are counted.
	CleanupPrepBoot string `json:"cleanupPrepBoot,omitempty"`
	// CleanupPlan is what cleanup run removes and grows, recorded before its first change.
	CleanupPlan *CleanupPlan `json:"cleanupPlan,omitempty"`
	// Reinstall is set when the new partitions may hold an installation made from files that did not verify: the
	// next install makes their filesystems again first, as it does for an interrupted one.
	Reinstall bool   `json:"reinstall,omitempty"`
	Updated   string `json:"updated"`
}

// store keeps the state in one file, replaced as a whole (temporary file, fsync, rename, fsync of the directory).
type store struct {
	fs   vfs.FS
	path string
}

func (st store) load() (*State, error) {
	data, err := st.fs.ReadFile(st.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading '%s': %w", st.path, err)
	}
	state := &State{}
	if err = json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("parsing '%s': %w", st.path, err)
	}
	return state, nil
}

func (st store) save(state *State) (err error) {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err = vfs.MkdirAll(st.fs, filepath.Dir(st.path), vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", filepath.Dir(st.path), err)
	}
	// the temporary file is synced before the rename and the directory after it: the record is durable on return
	return vfs.WriteFileDurable(st.fs, st.path, append(data, '\n'), vfs.FilePerm)
}

// loadLegacy reads the key=value state file of the earlier migration script: phase, boot_id, commit_phase,
// since. Nil if there is none.
func loadLegacy(f vfs.FS, path string) (*State, error) {
	if path == "" {
		return nil, nil
	}
	data, err := f.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading '%s': %w", path, err)
	}
	st := &State{}
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		// a key may be written more than once; the last one counts
		switch k {
		case "phase":
			st.Phase = v
		case "boot_id":
			st.ArmedBootID = v
		case "commit_phase":
			st.Cleanup = v
		case "since":
			st.Updated = v
		}
	}
	return st, nil
}
