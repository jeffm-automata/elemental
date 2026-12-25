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

// Package bootassessment boots an upgraded snapshot once on trial and keeps it only if it proves healthy.
//
// An upgrade with a trial leaves the default boot entry on the snapshot that runs (the fallback) and makes the next
// boot start the new snapshot once (see bootloader.TrialCtx). On that boot a systemd unit runs 'boot assess': it
// runs a health check until it has held for a while, then confirms the new snapshot (it becomes the default entry),
// or, when the trial timeout expires first, records why and reboots. The boot loader has spent the one-shot entry
// by then, so the fallback boots, and 'boot assess' there finishes the fallback: the trial entry goes and snapper's
// default snapshot is the fallback again. A trial boot that never reaches the unit (kernel, initrd, root device)
// ends the same way at its next reset. A boot that hangs for ever is not handled here.
//
// The state is one JSON file on /var, which all snapshots share. The unit runs a copy of the tool that armed the
// trial, kept next to the state while the trial is pending, so that it does not depend on the tool version of the
// new OS image.
package bootassessment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/selinux"
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	// DefaultDir holds the state and, while a trial is pending, the tool copy the unit runs.
	DefaultDir = "/var/lib/elemental/boot-assessment"

	stateFile    = "state.json"
	binaryName   = "elemental3ctl"
	cmdlinePath  = "/proc/cmdline"
	bootIDPath   = "/proc/sys/kernel/random/boot_id"
	logPrefix    = "ELEMENTAL-BOOT-ASSESSMENT"
	pollInterval = 10 * time.Second
	checkLimit   = time.Minute
	probeTimeout = 2 * time.Minute
	// unfinishedMark is the snapper userdata key a transaction sets on its new snapshot when it creates it and
	// clears when it makes the snapshot the default (pkg/transaction); a snapshot that still carries it is taken for
	// what is left of an interrupted transaction once it is neither the default nor the running one.
	unfinishedMark = "update-in-progress"
	// probeUnit is the transient service that checks, before a trial is armed, that systemd can start the tool copy.
	probeUnit = "elemental-boot-assessment-check.service"
)

// CopyFileType is the SELinux type of the tool copy the unit runs. The copy is on /var, whose policy type var_lib_t
// systemd may not execute (targeted policy: no execute for init_t; the unit then fails with status 203/EXEC). init_t
// may execute bin_t, and the targeted policy runs a service started from a bin_t file as unconfined_service_t, which
// may do what the assessment does: run the health command, write the ESP, call snapper and reboot.
const CopyFileType = "bin_t"

// Manager arms, assesses, confirms and rolls back trial boots.
type Manager struct {
	s          *sys.System
	bl         bootloader.TrialBoot
	espDir     string
	dir        string
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
	setDefault func(snapshot int) error
	// defaultSnapshot returns the default snapshot and whether the given snapshot still carries unfinishedMark.
	defaultSnapshot func(snapshot int) (int, bool, error)
	executable      func() (string, error)
	poll            time.Duration
	foreign         map[string]Foreign
}

// Foreign is a fallback that is not a snapshot of this system, for example the boot loader of the system this one
// was migrated from, which starts this one once on trial. The manager confirms and ends the trial on its own ESP
// as for a snapshot and leaves the rest to the fallback's implementation.
type Foreign interface {
	// Confirm makes the tried system the default of the foreign boot loader.
	Confirm(st *State) error
	// Fail records a failed trial where the fallback can read it; the manager reboots to the fallback after it.
	Fail(st *State, cause string) error
	// RollBack makes the fallback the default of the foreign boot loader again, with the cause.
	RollBack(st *State, cause string) error
}

type Option func(*Manager)

// WithESP sets where the ESP of the running system is mounted.
func WithESP(dir string) Option {
	return func(m *Manager) { m.espDir = dir }
}

// WithDir sets the directory of the state and the tool copy.
func WithDir(dir string) Option {
	return func(m *Manager) { m.dir = dir }
}

// WithClock sets the clock and the wait between health checks. Meant for tests.
func WithClock(now func() time.Time, sleep func(context.Context, time.Duration) error) Option {
	return func(m *Manager) {
		m.now = now
		m.sleep = sleep
	}
}

// WithSetDefault sets how the default snapshot is changed.
func WithSetDefault(f func(snapshot int) error) Option {
	return func(m *Manager) { m.setDefault = f }
}

// WithDefaultSnapshot sets how the default snapshot is read, together with whether the given snapshot still carries
// the mark of a transaction that did not finish. Meant for tests.
func WithDefaultSnapshot(f func(snapshot int) (int, bool, error)) Option {
	return func(m *Manager) { m.defaultSnapshot = f }
}

// WithForeign registers the implementation of a kind of foreign fallback.
func WithForeign(kind string, f Foreign) Option {
	return func(m *Manager) { m.foreign[kind] = f }
}

// WithExecutable sets how the path of the running tool is found. Meant for tests.
func WithExecutable(f func() (string, error)) Option {
	return func(m *Manager) { m.executable = f }
}

// New returns a manager of trial boots for the running system.
func New(s *sys.System, bl bootloader.TrialBoot, opts ...Option) *Manager {
	m := &Manager{
		s:      s,
		bl:     bl,
		espDir: "/boot",
		dir:    DefaultDir,
		now:    time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		},
		setDefault: func(snapshot int) error { return setDefaultSnapshot(s, snapshot) },
		defaultSnapshot: func(snapshot int) (int, bool, error) {
			snaps, err := snapper.New(s).ListSnapshots("/", "root")
			if err != nil {
				return 0, false, err
			}
			unfinished := false
			for _, snap := range snaps {
				if snap.Number == snapshot && snap.UserData[unfinishedMark] == "yes" {
					unfinished = true
				}
			}
			return snaps.GetDefault(), unfinished, nil
		},
		executable: os.Executable,
		poll:       pollInterval,
		foreign:    map[string]Foreign{},
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

// setDefaultSnapshot makes the snapshot snapper's default, and the btrfs default subvolume, on stable storage: btrfs
// keeps a new default in memory until its next commit. The snapshot loses the mark of an unfinished transaction, as
// at a transaction's commit.
func setDefaultSnapshot(s *sys.System, snapshot int) error {
	if err := snapper.New(s).SetDefault("/", snapshot, snapper.Metadata{unfinishedMark: ""}); err != nil {
		return err
	}
	return btrfs.Sync(s, "/")
}

func (m *Manager) store() store         { return store{fs: m.s.FS(), path: filepath.Join(m.dir, stateFile)} }
func (m *Manager) binaryPath() string   { return filepath.Join(m.dir, "bin", binaryName) }
func (m *Manager) timestamp() string    { return m.now().UTC().Format(time.RFC3339) }
func (m *Manager) log(st, text string)  { m.s.Logger().Info("%s: %s: %s", logPrefix, st, text) }
func (m *Manager) save(st *State) error { st.Updated = m.timestamp(); return m.store().save(st) }

// bootedSnapshot returns the snapshot the running system booted, 0 if it cannot tell.
func (m *Manager) bootedSnapshot() int {
	data, err := m.s.FS().ReadFile(cmdlinePath)
	if err != nil {
		return 0
	}
	return bootloader.SnapshotOfCmdline(string(data))
}

func (m *Manager) bootID() string {
	data, err := m.s.FS().ReadFile(bootIDPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Prepare checks that a trial can be armed now, installs the tool copy the unit runs and checks that systemd can start
// it, installs the unit in the running system, and returns the fallback snapshot: the one that runs. A fallback or a confirm whose finish is pending is finished
// first. Nothing is changed if it fails.
func (m *Manager) Prepare(cfg Config) (int, error) {
	if err := cfg.Validate(); err != nil {
		return 0, err
	}
	st, err := m.store().load()
	if err != nil {
		return 0, err
	}
	booted := m.bootedSnapshot()
	if st != nil {
		act, cause := decide(st, booted, m.bootID())
		switch act {
		case actRollback:
			err = m.finishRollback(st, cause)
		case actConfirm:
			err = m.finishConfirm(st)
		case actCleanup:
			err = m.removeCopy()
		default:
			err = fmt.Errorf("the trial of snapshot %d is still pending (state %s)", st.TrialSnapshot, st.State)
		}
		if err != nil {
			return 0, fmt.Errorf("a new trial cannot be armed: %w", err)
		}
	}
	if booted == 0 {
		return 0, fmt.Errorf("cannot tell which snapshot runs from %s", cmdlinePath)
	}
	state, err := m.bl.BootState(m.espDir)
	if err != nil {
		return 0, err
	}
	if state.ActiveSnapshot != booted {
		return 0, fmt.Errorf("snapshot %d runs, but the default boot entry starts snapshot %d: a trial must fall back to the running snapshot", booted, state.ActiveSnapshot)
	}
	if err = m.installCopy(); err != nil {
		return 0, err
	}
	if err = m.makeCopyRunnable(); err != nil {
		if rErr := m.removeCopy(); rErr != nil {
			m.s.Logger().Warn("%s", rErr.Error())
		}
		return 0, fmt.Errorf("no trial is armed: the boot assessment would give no verdict: %w", err)
	}
	if err = m.InstallUnit("/"); err != nil {
		return 0, err
	}
	return booted, nil
}

// makeCopyRunnable gives the tool copy the SELinux type systemd may execute and then has systemd start it, as the
// unit will on the trial boot. It fails if systemd cannot.
func (m *Manager) makeCopyRunnable() error {
	if err := m.LabelCopy(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	out, err := m.s.Runner().RunContext(ctx, "systemd-run", "--wait", "--collect", "--quiet", "--service-type=oneshot",
		"--unit="+probeUnit, "--property=DefaultDependencies=no", m.binaryPath(), "version")
	if err != nil {
		return fmt.Errorf("systemd could not start the tool copy '%s' (SELinux type %s where SELinux is enabled): %w: %s",
			m.binaryPath(), CopyFileType, err, lastLine(string(out)))
	}
	return nil
}

// CheckCopy labels the tool copy that is already in the manager's directory and has systemd start it, as Prepare
// does with the copy it installs. A migration calls it before it arms the trial boot of the new system, whose /var
// holds the copy, so that a copy systemd cannot start refuses the trial instead of giving no verdict.
func (m *Manager) CheckCopy() error {
	ok, err := vfs.Exists(m.s.FS(), m.binaryPath())
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the tool copy '%s' is missing", m.binaryPath())
	}
	return m.makeCopyRunnable()
}

// LabelCopy gives the tool copy the SELinux type CopyFileType where SELinux is enabled. The upgrade calls it again
// after it has relabelled the shared RW paths, which puts the policy's type of /var/lib back on the copy.
func (m *Manager) LabelCopy() error {
	if !selinux.Enabled(m.s) {
		return nil
	}
	return selinux.SetFileType(m.s, m.binaryPath(), CopyFileType)
}

// InstallUnit writes the unit and its enablement below root.
func (m *Manager) InstallUnit(root string) error {
	unit, link := unitPaths(root)
	if err := vfs.MkdirAll(m.s.FS(), filepath.Dir(link), vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", filepath.Dir(link), err)
	}
	if err := m.s.FS().WriteFile(unit, []byte(unitText(m.binaryPath())), vfs.FilePerm); err != nil {
		return fmt.Errorf("writing '%s': %w", unit, err)
	}
	if err := m.s.FS().Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing '%s': %w", link, err)
	}
	if err := m.s.FS().Symlink(filepath.Join("..", UnitName), link); err != nil {
		return fmt.Errorf("enabling '%s': %w", unit, err)
	}
	return nil
}

// installCopy copies the running tool to where the unit runs it.
func (m *Manager) installCopy() error {
	return m.installCopyAt(m.binaryPath())
}

// InstallCopyTo copies the running tool below root, to where the unit written by InstallUnit(root) runs it.
func (m *Manager) InstallCopyTo(root string) error {
	return m.installCopyAt(filepath.Join(root, m.binaryPath()))
}

func (m *Manager) installCopyAt(target string) error {
	exe, err := m.executable()
	if err != nil {
		return fmt.Errorf("finding the running tool: %w", err)
	}
	if exe == target {
		return nil
	}
	if err = vfs.MkdirAll(m.s.FS(), filepath.Dir(target), vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", filepath.Dir(target), err)
	}
	tmp := target + ".new"
	if err = vfs.CopyFile(m.s.FS(), exe, tmp); err != nil {
		return fmt.Errorf("copying the running tool '%s': %w", exe, err)
	}
	if err = m.s.FS().Chmod(tmp, 0o755); err != nil {
		return fmt.Errorf("setting the permissions of '%s': %w", tmp, err)
	}
	// the copy is complete on stable storage before its name is: a power loss leaves the old copy or the new one
	if err = vfs.SyncFile(m.s.FS(), tmp); err != nil {
		return err
	}
	if err = m.s.FS().Rename(tmp, target); err != nil {
		return fmt.Errorf("replacing '%s': %w", target, err)
	}
	return vfs.SyncDir(m.s.FS(), filepath.Dir(target))
}

// removeCopy removes the tool copy; the unit does not start without it.
func (m *Manager) removeCopy() error {
	if err := m.s.FS().RemoveAll(filepath.Dir(m.binaryPath())); err != nil {
		return fmt.Errorf("removing the tool copy of the boot assessment: %w", err)
	}
	return nil
}

// Begin records that the trial of snapshot trial, falling back to snapshot fallback, is being armed.
func (m *Manager) Begin(trial, fallback int, cfg Config) error {
	st := &State{
		State:            StateArmed,
		Pending:          PendingArm,
		TrialSnapshot:    trial,
		FallbackSnapshot: fallback,
		ArmedBootID:      m.bootID(),
		Config:           cfg,
	}
	return m.save(st)
}

// ArmForeign records a trial of snapshot trial whose fallback is of a foreign kind, armed. data is recorded for the
// fallback's implementation. The state goes into the manager's directory, which may be the tried system's, mounted.
// The caller makes the next boot start the snapshot once, after the record and in the foreign boot loader, and then
// calls ForeignArmed: nothing says "armed" before that last write has succeeded.
func (m *Manager) ArmForeign(trial int, kind, name string, data any, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if kind == "" {
		return fmt.Errorf("a foreign fallback needs a kind")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	st := &State{
		State:         StateArmed,
		TrialSnapshot: trial,
		ArmedBootID:   m.bootID(),
		Config:        cfg,
		Fallback:      kind,
		FallbackName:  name,
		FallbackData:  raw,
	}
	return m.save(st)
}

// ForeignArmed logs that the trial ArmForeign recorded is armed. The caller calls it once the next boot starts the
// snapshot once, that is after its last write succeeded.
func (m *Manager) ForeignArmed(trial int, name string) {
	m.log(StateArmed, fmt.Sprintf("the next boot starts snapshot %d once on trial; %s stays the default", trial, name))
}

// foreignOf returns the implementation of the state's foreign fallback, nil for a snapshot fallback.
func (m *Manager) foreignOf(st *State) (Foreign, error) {
	if st.Fallback == "" {
		return nil, nil
	}
	f, ok := m.foreign[st.Fallback]
	if !ok {
		return nil, fmt.Errorf("no fallback of kind %s is known to this tool", st.Fallback)
	}
	return f, nil
}

// Armed records that the trial is armed: the next boot starts the tried snapshot once.
func (m *Manager) Armed() error {
	st, err := m.store().load()
	if err != nil {
		return err
	}
	if st == nil || st.Pending != PendingArm {
		return fmt.Errorf("no trial is being armed")
	}
	st.Pending = ""
	if err = m.save(st); err != nil {
		return err
	}
	m.log(StateArmed, fmt.Sprintf("the next boot starts snapshot %d once on trial; the default boot entry starts %s",
		st.TrialSnapshot, fallbackName(st)))
	return nil
}

// Abort forgets a trial whose arm failed before the upgrade was committed. The boot entries are put back by the
// upgrade itself.
func (m *Manager) Abort() error {
	return errors.Join(m.store().remove(), m.removeCopy())
}

type action int

const (
	actNone       action = iota // nothing to do on this boot
	actCleanup                  // the trial is over; the tool copy may be left
	actTrial                    // assess this boot of the tried snapshot
	actConfirm                  // finish a confirm
	actRollback                 // finish a fallback or a rollback, with the cause
	actFailReboot               // the tried snapshot failed: record the cause and reboot to the fallback
)

// decide says what to do about the recorded state on the given boot of the given snapshot, and why.
//
//nolint:gocyclo
func decide(st *State, booted int, bootID string) (action, string) {
	trial, fallback, name := st.TrialSnapshot, st.FallbackSnapshot, fallbackName(st)
	switch st.Pending {
	case PendingRollback:
		return actRollback, st.Cause
	case PendingConfirm:
		if booted == trial {
			return actConfirm, ""
		}
		return actRollback, fmt.Sprintf("the confirm of snapshot %d did not finish and snapshot %d started; the node goes back to %s",
			trial, booted, name)
	case PendingArm:
		if bootID == st.ArmedBootID {
			return actNone, ""
		}
		cause := fmt.Sprintf("the arm of the trial of snapshot %d did not finish; the node goes back to %s", trial, name)
		if booted == trial {
			return actFailReboot, cause
		}
		return actRollback, cause
	}
	switch st.State {
	case StateConfirmed, StateRolledBack:
		return actCleanup, ""
	case StateArmed:
		switch {
		case bootID == st.ArmedBootID:
			return actNone, ""
		case booted == trial:
			return actTrial, ""
		case booted == fallback:
			return actRollback, fmt.Sprintf("snapshot %d never reached its boot assessment (kernel, initrd or root device failure, "+
				"or a reset during the trial boot); the node came back on %s", trial, name)
		}
	case StateTrial:
		switch {
		case booted == trial && st.Failure != "":
			return actFailReboot, st.Failure
		case booted == trial && bootID == st.TrialBootID:
			return actTrial, ""
		case booted == trial:
			return actFailReboot, fmt.Sprintf("snapshot %d started again after its trial boot without a verdict", trial)
		case booted == fallback && st.Failure != "":
			return actRollback, st.Failure
		case booted == fallback:
			return actRollback, fmt.Sprintf("snapshot %d started its trial boot but it ended before a verdict (crash, reset or power cut); "+
				"the node came back on %s", trial, name)
		}
	}
	return actNone, ""
}

// Assess does what the recorded state asks for on this boot: on the tried snapshot it runs the trial (health check,
// confirm or fallback), on the fallback it finishes the fallback. It is what the unit runs at every boot while a
// trial is pending.
func (m *Manager) Assess(ctx context.Context) error {
	st, err := m.store().load()
	if err != nil || st == nil {
		return err
	}
	booted, bootID := m.bootedSnapshot(), m.bootID()
	act, cause := decide(st, booted, bootID)
	switch act {
	case actCleanup:
		return m.removeCopy()
	case actConfirm:
		return m.finishConfirm(st)
	case actRollback:
		return m.finishRollback(st, cause)
	case actFailReboot:
		return m.failTrial(st, cause)
	case actTrial:
		return m.runTrial(ctx, st, bootID)
	default:
		m.s.Logger().Info("Nothing to assess on this boot of snapshot %d (trial of snapshot %d: %s)", booted, st.TrialSnapshot, st.State)
		return nil
	}
}

// runTrial runs the health check until it held for the stable time (then confirms) or the trial timeout expires
// (then fails the trial).
func (m *Manager) runTrial(ctx context.Context, st *State, bootID string) error {
	cfg := st.Config
	started, err := time.Parse(time.RFC3339, st.TrialStarted)
	if st.State != StateTrial || err != nil {
		started = m.now()
		st.State = StateTrial
		st.TrialBootID = bootID
		st.TrialStarted = started.UTC().Format(time.RFC3339)
		if err = m.save(st); err != nil {
			return err
		}
		m.log(StateTrial, fmt.Sprintf("trial boot of snapshot %d: the health check must hold for %d s within %d s, else the node goes back to %s",
			st.TrialSnapshot, cfg.Stable, cfg.Timeout, fallbackName(st)))
	}
	deadline := started.Add(time.Duration(cfg.Timeout) * time.Second)
	stable := time.Duration(cfg.Stable) * time.Second

	var healthySince time.Time
	last := "no health check finished"
	for now := m.now(); now.Before(deadline); now = m.now() {
		ok, out := m.healthy(ctx, cfg, min(deadline.Sub(now), checkLimit))
		if out != "" {
			last = out
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		now = m.now()
		switch {
		case !ok:
			healthySince = time.Time{}
		case healthySince.IsZero():
			healthySince = now
		}
		if ok && now.Sub(healthySince) >= stable {
			return m.finishConfirm(st)
		}
		if err = m.sleep(ctx, min(m.poll, max(deadline.Sub(now), 0))); err != nil {
			return err
		}
	}
	return m.failTrial(st, fmt.Sprintf("snapshot %d failed its trial boot: the health check did not hold for %d s within %d s (last result: %s)",
		st.TrialSnapshot, cfg.Stable, cfg.Timeout, last))
}

// healthy runs the health check once.
func (m *Manager) healthy(ctx context.Context, cfg Config, limit time.Duration) (bool, string) {
	cctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var out []byte
	var err error
	if cfg.HealthCommand == "" {
		out, err = m.s.Runner().RunContext(cctx, "systemctl", "is-active", "multi-user.target")
	} else {
		out, err = m.s.Runner().RunContext(cctx, "/bin/sh", "-c", cfg.HealthCommand)
	}
	text := lastLine(string(out))
	if err != nil {
		if text == "" {
			return false, err.Error()
		}
		return false, fmt.Sprintf("%s (%v)", text, err)
	}
	return true, text
}

func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// failTrial records the verdict and reboots: the boot loader starts the fallback.
func (m *Manager) failTrial(st *State, cause string) error {
	st.Failure = cause
	if err := m.save(st); err != nil {
		m.s.Logger().Error("Could not record the failed trial: %v", err)
	}
	if f, err := m.foreignOf(st); err != nil {
		m.s.Logger().Error("Could not record the failed trial for %s: %v", fallbackName(st), err)
	} else if f != nil {
		if err = f.Fail(st, cause); err != nil {
			m.s.Logger().Error("Could not record the failed trial for %s: %v", fallbackName(st), err)
		}
	}
	m.log("failed", cause+fmt.Sprintf("; rebooting to %s", fallbackName(st)))
	if _, err := m.s.Runner().Run("systemctl", "reboot", "--force"); err != nil {
		return fmt.Errorf("%s; the reboot to %s failed: %w", cause, fallbackName(st), err)
	}
	return errors.New(cause)
}

// finishConfirm makes the tried snapshot the default entry, and the default of a foreign fallback's boot loader.
func (m *Manager) finishConfirm(st *State) error {
	foreign, err := m.foreignOf(st)
	if err != nil {
		return err
	}
	st.Pending = PendingConfirm
	if err = m.save(st); err != nil {
		return err
	}
	if err = m.bl.ConfirmTrial(m.espDir, strconv.Itoa(st.TrialSnapshot)); err != nil {
		return fmt.Errorf("confirming snapshot %d: %w", st.TrialSnapshot, err)
	}
	if foreign != nil {
		if err = foreign.Confirm(st); err != nil {
			return fmt.Errorf("confirming snapshot %d instead of %s: %w", st.TrialSnapshot, fallbackName(st), err)
		}
	}
	// A foreign fallback's trial is of a new installation, whose only snapshot has been the default since its install.
	if foreign == nil {
		if err = m.agreeDefault(st.TrialSnapshot); err != nil {
			return fmt.Errorf("confirming snapshot %d: %w", st.TrialSnapshot, err)
		}
	}
	st.State, st.Pending, st.Failure, st.Cause = StateConfirmed, "", "", ""
	if err := m.save(st); err != nil {
		return err
	}
	m.log(StateConfirmed, fmt.Sprintf("snapshot %d passed its trial and is the default boot entry; %s stays in the boot menu",
		st.TrialSnapshot, fallbackName(st)))
	return m.removeCopy()
}

// agreeDefault makes the confirmed snapshot the default snapshot where it is not, and clears the mark of an
// unfinished transaction on it. The upgrade made it the default when it committed, but btrfs keeps that change in
// memory until its next commit, while the boot entries written after it are on disk at once: a power loss shortly
// after the commit can boot and confirm the new snapshot with the old one still the default (L46 3b). The next
// upgrade would then start from the old snapshot, and a snapshot left with the mark would be removed as the
// leftover of an interrupted transaction once it is neither the default nor the running one.
func (m *Manager) agreeDefault(snapshot int) error {
	def, unfinished, err := m.defaultSnapshot(snapshot)
	if err != nil {
		return fmt.Errorf("reading the default snapshot: %w", err)
	}
	if def == snapshot && !unfinished {
		return nil
	}
	if err = m.setDefault(snapshot); err != nil {
		return fmt.Errorf("making snapshot %d the default snapshot: %w", snapshot, err)
	}
	was := fmt.Sprintf("it was snapshot %d", def)
	if def == snapshot {
		was = "it was already, but still marked as the snapshot of an unfinished upgrade"
	}
	m.log("default", fmt.Sprintf("snapshot %d is the default snapshot now (%s; the change of the upgrade's commit had not reached the disk)", snapshot, was))
	return nil
}

// finishRollback makes the fallback the default boot entry and the default snapshot. For a foreign fallback the
// trial entry goes, this system keeps its own default, and the fallback's boot loader is made to start the
// fallback.
func (m *Manager) finishRollback(st *State, cause string) error {
	foreign, err := m.foreignOf(st)
	if err != nil {
		return err
	}
	st.Pending, st.Cause = PendingRollback, cause
	if err = m.save(st); err != nil {
		return err
	}
	if foreign != nil {
		if err = m.bl.EndTrial(m.espDir, strconv.Itoa(st.TrialSnapshot)); err != nil {
			return fmt.Errorf("removing the trial entry of snapshot %d: %w", st.TrialSnapshot, err)
		}
		if err = foreign.RollBack(st, cause); err != nil {
			return fmt.Errorf("making %s the default again: %w", fallbackName(st), err)
		}
	} else {
		if err = m.bl.EndTrial(m.espDir, strconv.Itoa(st.FallbackSnapshot)); err != nil {
			return fmt.Errorf("making snapshot %d the default boot entry: %w", st.FallbackSnapshot, err)
		}
		if err = m.setDefault(st.FallbackSnapshot); err != nil {
			return fmt.Errorf("making snapshot %d the default snapshot: %w", st.FallbackSnapshot, err)
		}
	}
	st.State, st.Pending = StateRolledBack, ""
	if err := m.save(st); err != nil {
		return err
	}
	m.log(StateRolledBack, cause)
	return m.removeCopy()
}

// Confirm makes the snapshot on trial the default, on the trial boot itself. An integrator that checks the health
// of the node on its own calls it; the unit calls it when the health check held.
func (m *Manager) Confirm() error {
	st, err := m.store().load()
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("no trial to confirm")
	}
	booted := m.bootedSnapshot()
	if st.State == StateConfirmed && st.Pending == "" {
		m.s.Logger().Info("Snapshot %d is confirmed already", st.TrialSnapshot)
		// a snapshot confirmed by an earlier tool may still have the old default (see agreeDefault)
		if booted == st.TrialSnapshot && st.Fallback == "" {
			return m.agreeDefault(st.TrialSnapshot)
		}
		return nil
	}
	if booted != st.TrialSnapshot {
		return fmt.Errorf("a confirm runs on the snapshot on trial, %d; this boot runs snapshot %d", st.TrialSnapshot, booted)
	}
	act, cause := decide(st, booted, m.bootID())
	switch act {
	case actTrial, actConfirm:
		return m.finishConfirm(st)
	case actFailReboot:
		return fmt.Errorf("the trial cannot be confirmed: %s", cause)
	default:
		return fmt.Errorf("no trial to confirm on this boot (state %s)", st.State)
	}
}

// Rollback makes the fallback of the last trial the default boot entry and the default snapshot: before the trial
// boot (it is not started then), during it, or after the confirm. With reboot it reboots unless the fallback runs.
func (m *Manager) Rollback(reboot bool) error {
	st, err := m.store().load()
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("nothing to roll back: no trial was armed")
	}
	booted := m.bootedSnapshot()
	if st.State == StateRolledBack && st.Pending == "" {
		m.s.Logger().Info("The trial of snapshot %d is rolled back already (%s)", st.TrialSnapshot, st.Cause)
	} else {
		was := st.State
		if st.Pending != "" {
			was += " (" + st.Pending + " not finished)"
		}
		cause := fmt.Sprintf("rolled back to %s by the operator; the trial of snapshot %d was %s, snapshot %d was running",
			fallbackName(st), st.TrialSnapshot, was, booted)
		if err = m.finishRollback(st, cause); err != nil {
			return err
		}
	}
	if reboot && (booted != st.FallbackSnapshot || st.Fallback != "") {
		m.s.Logger().Info("Rebooting to %s", fallbackName(st))
		if _, err = m.s.Runner().Run("systemctl", "reboot"); err != nil {
			return fmt.Errorf("rebooting to %s: %w", fallbackName(st), err)
		}
	}
	return nil
}

// Status is what 'boot status' reports.
type Status struct {
	State            string                `json:"state"`
	Pending          string                `json:"pending,omitempty"`
	TrialSnapshot    int                   `json:"trialSnapshot,omitempty"`
	FallbackSnapshot int                   `json:"fallbackSnapshot,omitempty"`
	BootedSnapshot   int                   `json:"bootedSnapshot"`
	Cause            string                `json:"cause,omitempty"`
	Updated          string                `json:"updated,omitempty"`
	Config           *Config               `json:"config,omitempty"`
	BootEntries      *bootloader.BootState `json:"bootEntries,omitempty"`
}

// Status reports the state of the last trial as of this boot. It only reads: a fallback that is not finished yet
// shows as rolled back, with its cause and the pending finish.
func (m *Manager) Status() (Status, error) {
	status := Status{State: StateNone, BootedSnapshot: m.bootedSnapshot()}
	if state, err := m.bl.BootState(m.espDir); err == nil {
		status.BootEntries = &state
	} else {
		m.s.Logger().Debug("Could not read the boot entries: %v", err)
	}
	st, err := m.store().load()
	if err != nil || st == nil {
		return status, err
	}
	status.State, status.Pending, status.Cause = st.State, st.Pending, st.Cause
	status.TrialSnapshot, status.FallbackSnapshot = st.TrialSnapshot, st.FallbackSnapshot
	status.Updated = st.Updated
	cfg := st.Config
	status.Config = &cfg
	act, cause := decide(st, status.BootedSnapshot, m.bootID())
	switch act {
	case actRollback:
		status.State, status.Pending, status.Cause = StateRolledBack, PendingRollback, cause
	case actFailReboot:
		status.State, status.Pending, status.Cause = StateTrial, PendingRollback, cause
	case actConfirm:
		status.State, status.Pending = StateTrial, PendingConfirm
	}
	return status, nil
}
