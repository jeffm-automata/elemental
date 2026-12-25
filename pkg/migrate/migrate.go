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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// Manager checks, runs and reports the migration of the running host.
type Manager struct {
	s          *sys.System
	cfg        Config
	now        func() time.Time
	lookPath   func(string) (string, error)
	executable func() (string, error)
	syncer     Syncer
}

type Option func(*Manager)

// WithClock sets the clock. Meant for tests.
func WithClock(now func() time.Time) Option {
	return func(m *Manager) { m.now = now }
}

// WithExecutable sets how the path of the running tool is found. Meant for tests.
func WithExecutable(f func() (string, error)) Option {
	return func(m *Manager) { m.executable = f }
}

// WithLookPath sets how a program is found on the host. Meant for tests.
func WithLookPath(f func(string) (string, error)) Option {
	return func(m *Manager) { m.lookPath = f }
}

// New returns a migration manager for the running host.
func New(s *sys.System, cfg Config, opts ...Option) *Manager {
	m := &Manager{s: s, cfg: cfg, now: time.Now, lookPath: exec.LookPath, executable: os.Executable}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Config returns the configuration the manager works with.
func (m *Manager) Config() Config { return m.cfg }

func (m *Manager) store() store {
	return store{fs: m.s.FS(), path: filepath.Join(m.cfg.StateDir, stateFile)}
}
func (m *Manager) manifestDir() string  { return filepath.Join(m.cfg.StateDir, "manifest") }
func (m *Manager) timestamp() string    { return m.now().UTC().Format(time.RFC3339) }
func (m *Manager) save(st *State) error { st.Updated = m.timestamp(); return m.store().save(st) }

// begin records that a sub-step starts changing something; a failure or an interruption leaves it pending.
func (m *Manager) begin(st *State, step string) error {
	st.Pending, st.Error = step, ""
	return m.save(st)
}

// failed records the error of the pending sub-step and returns it.
func (m *Manager) failed(st *State, err error) error {
	st.Error = err.Error()
	if sErr := m.save(st); sErr != nil {
		m.s.Logger().Error("Could not record the failure of %s: %v", st.Pending, sErr)
	}
	return err
}

// finish records that the pending sub-step finished with the given phase.
func (m *Manager) finish(st *State, phase string) error {
	st.Phase, st.Pending, st.Error, st.Cause = phase, "", "", ""
	return m.save(st)
}

// loadState returns the tool's state, or a new one, refusing a host the earlier script carried past the given
// phases.
func (m *Manager) loadState(allowed []string, step string) (*State, error) {
	st, err := m.store().load()
	if err != nil || st != nil {
		return st, err
	}
	legacy, err := loadLegacy(m.s.FS(), m.cfg.LegacyStateFile)
	if err != nil {
		return nil, err
	}
	if legacy != nil && !slices.Contains(allowed, legacy.Phase) {
		return nil, fmt.Errorf("the earlier migration script left this host in phase %s: %s cannot run now", legacy.Phase, step)
	}
	return &State{Phase: PhaseNone}, nil
}

// Check gathers the facts and judges them. It changes nothing.
func (m *Manager) Check() (*Report, error) {
	f, err := m.Facts()
	if err != nil {
		return nil, err
	}
	return Evaluate(f, m.cfg), nil
}

// RefusalNote says what a refused check means for the host and what to do about it.
const RefusalNote = "a refused check changes nothing on this host and needs no clear: remove the cause and run the check again"

// CheckRecord is the outcome of the last 'migrate check'. It is kept apart from the migration's state: a check
// changes nothing of the migration, and a refusal leaves the phase as it was.
type CheckRecord struct {
	Time string `json:"time"`
	Pass bool   `json:"pass"`
	Mode string `json:"mode"`
	// Failures are the refusing checks, as "<id>: <message>".
	Failures []string `json:"failures,omitempty"`
	BootID   string   `json:"bootID,omitempty"`
}

// Refusal is one line on a refused check, with what it means; empty for a check that passed.
func (r *CheckRecord) Refusal() string {
	if r == nil || r.Pass {
		return ""
	}
	return fmt.Sprintf("the check on %s refused this host: %s; %s", r.Time, strings.Join(r.Failures, "; "), RefusalNote)
}

func (m *Manager) checkFile() string { return filepath.Join(m.cfg.StateDir, checkFile) }

// RecordCheck keeps the outcome of a check where 'migrate status' reads it, replacing the one before. It does not
// touch the migration's state. A failure is logged as well as returned.
func (m *Manager) RecordCheck(r *Report) (err error) {
	defer func() {
		if err != nil {
			m.s.Logger().Warn("Could not record the outcome of the check: %v", err)
		}
	}()
	rec := CheckRecord{Time: m.timestamp(), Pass: r.Pass, Mode: r.Mode, BootID: m.bootID()}
	for _, c := range r.Checks {
		if c.Result == ResultFail {
			rec.Failures = append(rec.Failures, c.ID+": "+c.Message)
		}
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err = vfs.MkdirAll(m.s.FS(), m.cfg.StateDir, vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", m.cfg.StateDir, err)
	}
	return vfs.WriteFileDurable(m.s.FS(), m.checkFile(), append(data, '\n'), vfs.FilePerm)
}

// lastCheck returns the recorded outcome of the last check, nil if there is none or it cannot be read.
func (m *Manager) lastCheck() *CheckRecord {
	data, err := m.s.FS().ReadFile(m.checkFile())
	if err != nil {
		return nil
	}
	rec := &CheckRecord{}
	if err = json.Unmarshal(data, rec); err != nil {
		m.s.Logger().Warn("Ignoring the record of the last check '%s': %v", m.checkFile(), err)
		return nil
	}
	return rec
}

// Status is what 'migrate status' reports.
type Status struct {
	// Phase is the last finished sub-step's phase; rolled-back also when the host came back on the old system
	// after it was armed, even if nothing recorded that yet.
	Phase   string `json:"phase"`
	Pending string `json:"pending,omitempty"`
	// Next is the sub-step to run next ("" when there is nothing to do).
	Next string `json:"next,omitempty"`
	// Cause is one line on why the migration stopped or what did not finish; empty otherwise.
	Cause       string `json:"cause,omitempty"`
	HostKind    string `json:"hostKind"`
	BootID      string `json:"bootID,omitempty"`
	ArmedBootID string `json:"armedBootID,omitempty"`
	Cleanup     string `json:"cleanup,omitempty"`
	Plan        *Plan  `json:"plan,omitempty"`
	OSImage     string `json:"osImage,omitempty"`
	// Source tells where the state came from: the tool's state file, the earlier script's, or none.
	Source  string `json:"source"`
	Updated string `json:"updated,omitempty"`
	// LastCheck is the outcome of the last 'migrate check', which records no phase.
	LastCheck *CheckRecord `json:"lastCheck,omitempty"`
}

// Status reports the state of the migration. It only reads.
func (m *Manager) Status() (status Status, err error) {
	status = Status{Phase: PhaseNone, Source: SourceNone, HostKind: m.hostKind(), BootID: m.bootID(), LastCheck: m.lastCheck()}
	defer func() {
		// a refused check is the reason a migration that has not started does not go on
		if status.Pending == "" && status.Cause == "" && slices.Contains(startPhases, status.Phase) {
			status.Cause = status.LastCheck.Refusal()
		}
	}()
	var st *State
	st, err = m.store().load()
	if err != nil {
		return status, err
	}
	if st != nil {
		status.Source = SourceTool
	} else {
		st, err = loadLegacy(m.s.FS(), m.cfg.LegacyStateFile)
		if err != nil {
			return status, err
		}
		if st != nil {
			status.Source = SourceLegacy
		}
	}
	if st == nil {
		status.Next = nextStep(status.Phase, status.HostKind)
		return status, nil
	}
	if st.Phase != "" {
		status.Phase = st.Phase
	}
	status.Pending, status.Cause, status.ArmedBootID = st.Pending, st.Cause, st.ArmedBootID
	status.Cleanup, status.Plan, status.Updated, status.OSImage = st.Cleanup, st.Plan, st.Updated, st.OSImage

	status.Cause = cause(&status, st)
	if status.Pending == StepInstall && status.HostKind == HostElemental1 {
		status.Cause = m.pendingInstallCause(st, status.Cause)
	}
	status.Next = nextStep(status.Phase, status.HostKind)
	if status.Phase == PhaseConfirmed && status.Cleanup == CleanupDone {
		status.Next = ""
		if status.HostKind == HostElemental3 && m.bootRecordInstalled() {
			status.Next, status.Cause = "cleanup", bootRecordLeftMsg
		}
	}
	if status.Pending != "" {
		status.Next = status.Pending
	}
	return status, nil
}

// startPhases are the phases in which a migration has not started (again): the next sub-step is the check.
var startPhases = []string{PhaseNone, PhaseCleared, PhaseUndone}

// cause derives the phase a recorded state means on this boot, and its cause: an armed host that runs the old
// system on another boot, or whose trial failed, has fallen back; a pending sub-step did not finish.
func cause(status *Status, st *State) string {
	fellBack := status.HostKind == HostElemental1 && (status.Phase == PhaseArmed && st.ArmedBootID != "" &&
		st.ArmedBootID != status.BootID || status.Pending == StepArm && st.TrialFailure != "")
	switch {
	case fellBack && st.TrialFailure != "":
		status.Phase, status.Pending = PhaseRolledBack, ""
		return st.TrialFailure + "; the host runs the old system"
	case fellBack:
		status.Phase, status.Pending = PhaseRolledBack, ""
		return fmt.Sprintf("the host was armed on boot %s and runs the old system on boot %s: "+
			"the new system did not pass its trial boot", st.ArmedBootID, status.BootID)
	case status.Pending != "" && st.Error != "":
		return fmt.Sprintf("the sub-step %s failed on %s: %s; run it again", status.Pending, st.Updated, st.Error)
	case status.Pending != "":
		return fmt.Sprintf("the sub-step %s started on %s and did not finish; run it again", status.Pending, st.Updated)
	}
	return st.Cause
}

// nextStep is the sub-step that follows a phase.
func nextStep(phase, hostKind string) string {
	switch phase {
	case PhaseNone, PhaseCleared, PhaseUndone:
		if hostKind == HostElemental3 {
			return ""
		}
		return "check"
	case PhaseRepartitioned:
		return "prepare"
	case PhasePrepared:
		return "install"
	case PhaseInstalled:
		return "arm"
	case PhaseArmed:
		if hostKind == HostElemental3 {
			return "confirm"
		}
		return "reboot"
	case PhaseConfirmed:
		return "cleanup"
	case PhaseRolledBack, PhaseRefused:
		return "clear"
	}
	return ""
}
