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

package bootassessment

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// States of a trial, as status reports them.
const (
	StateNone       = "none"
	StateArmed      = "armed"
	StateTrial      = "trial"
	StateConfirmed  = "confirmed"
	StateRolledBack = "rolled-back"
)

// Steps that change several things; a state names the one that did not finish.
const (
	PendingArm      = "arm"
	PendingConfirm  = "confirm"
	PendingRollback = "rollback"
)

// Defaults of a trial.
const (
	DefaultTimeout  = 600
	DefaultRootWait = 300
	DefaultStable   = 60
)

// Config is what a trial checks and for how long. It is recorded when the trial is armed, so that the boot side
// needs no configuration of its own.
type Config struct {
	// Timeout is the time in seconds the tried snapshot has to pass its health check before it falls back.
	Timeout int `json:"timeout"`
	// RootWait is the time in seconds the initrd of the trial boot waits for the root device.
	RootWait int `json:"rootWait"`
	// Stable is the time in seconds the health check must hold without a break.
	Stable int `json:"stable"`
	// HealthCommand is run by /bin/sh -c; exit code 0 means healthy. Empty: multi-user.target is active.
	HealthCommand string `json:"healthCommand,omitempty"`
}

// DefaultConfig returns the default trial settings.
func DefaultConfig() Config {
	return Config{Timeout: DefaultTimeout, RootWait: DefaultRootWait, Stable: DefaultStable}
}

// Validate fails for settings a trial cannot work with.
func (c Config) Validate() error {
	if c.Timeout <= 0 || c.RootWait <= 0 || c.Stable < 0 {
		return fmt.Errorf("trial timeout (%d s) and root device wait (%d s) must be positive and the stable time (%d s) not negative",
			c.Timeout, c.RootWait, c.Stable)
	}
	if c.Stable >= c.Timeout {
		return fmt.Errorf("the stable time of the health check (%d s) must be shorter than the trial timeout (%d s)", c.Stable, c.Timeout)
	}
	return nil
}

// State is what is recorded about the last trial.
type State struct {
	State   string `json:"state"`
	Pending string `json:"pending,omitempty"`
	// TrialSnapshot is the snapshot on trial; FallbackSnapshot the one that runs when the trial fails.
	TrialSnapshot    int `json:"trialSnapshot"`
	FallbackSnapshot int `json:"fallbackSnapshot"`
	// ArmedBootID is the boot that armed the trial, TrialBootID the boot of the trial.
	ArmedBootID string `json:"armedBootID,omitempty"`
	TrialBootID string `json:"trialBootID,omitempty"`
	// TrialStarted is when the assessment of the trial boot started (RFC 3339).
	TrialStarted string `json:"trialStarted,omitempty"`
	// Failure is the verdict of a failed trial, recorded before the reboot to the fallback.
	Failure string `json:"failure,omitempty"`
	// Cause says why the trial ended rolled back.
	Cause   string `json:"cause,omitempty"`
	Updated string `json:"updated"`
	Config  Config `json:"config"`
	// Fallback is the kind of a fallback that is not a snapshot of this system (see Foreign); empty for a
	// snapshot. FallbackName names it in texts; FallbackData is what its implementation needs.
	Fallback     string          `json:"fallback,omitempty"`
	FallbackName string          `json:"fallbackName,omitempty"`
	FallbackData json.RawMessage `json:"fallbackData,omitempty"`
}

// fallbackName names the fallback in texts: the snapshot, or what the foreign fallback recorded.
func fallbackName(st *State) string {
	if st.FallbackName != "" {
		return st.FallbackName
	}
	return fmt.Sprintf("snapshot %d", st.FallbackSnapshot)
}

// store keeps the state in one file, replaced as a whole.
type store struct {
	fs   vfs.FS
	path string
}

// load returns the recorded state, or nil if there is none.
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

// save writes the state to a temporary file, syncs it and renames it over the state file.
func (st store) save(state *State) (err error) {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err = vfs.MkdirAll(st.fs, filepath.Dir(st.path), vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", filepath.Dir(st.path), err)
	}
	tmp := st.path + ".new"
	f, err := st.fs.Create(tmp)
	if err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	if _, err = f.Write(append(data, '\n')); err == nil {
		err = f.Sync()
	}
	if cErr := f.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	if err = st.fs.Rename(tmp, st.path); err != nil {
		return fmt.Errorf("replacing '%s': %w", st.path, err)
	}
	return nil
}

// remove removes the state file.
func (st store) remove() error {
	if err := st.fs.Remove(st.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing '%s': %w", st.path, err)
	}
	return nil
}
