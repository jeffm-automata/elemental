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
	"slices"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// The trial boot of the new system.
//
// The old system's boot loader (elemental-toolkit's GRUB on COS_GRUB, with its grubenv on COS_OEM) gets a menu
// entry that chainloads the new ESP's boot loader, through the 'grubcustom' file on COS_STATE that it reads, and
// starts it once (next_entry). The new ESP's boot loader starts the new system once with a bounded early boot (a
// trial entry). On the new system the boot assessment of an upgrade's trial runs, with the old system as its
// fallback: it confirms (the old boot loader's default becomes the new system: saved_entry) or records the cause in
// the migration state and reboots, and the old boot loader, its one-shot spent, starts the old system.

const (
	// FallbackKind is the kind of the boot assessment's fallback in a migration: the old system.
	FallbackKind = "elemental1"
	// FallbackName names it in the boot assessment's texts.
	FallbackName = "the old system (Elemental 1)"
	// GrubEntryID is the id of the old boot loader's menu entry that starts the new system.
	GrubEntryID = "e3m"

	grubCustomFile = "grubcustom"
	grubEnvFile    = "grubenv"
	// mountBase holds the mount points of the new partitions while arm writes to them.
	mountBase = "/run/elemental-migrate"
	// varSubvolume is the new system's /var.
	varSubvolume = "@/var"
)

// grubCustomEntry is the old boot loader's menu entry that chainloads the new ESP's boot loader: EFI/ELEMENTAL, and if
// that cannot be started (an upgrade of the new system was cut while it rewrote it) the second boot path EFI/BOOT,
// which the upgrade rewrites before it (pkg/bootloader espfiles.go).
var grubCustomEntry = fmt.Sprintf(`menuentry "Elemental 3 (migrated system)" --id %s {
  search --no-floppy --label --set=e3esp %s
  chainloader ($e3esp)/EFI/ELEMENTAL/bootx64.efi
  boot
  chainloader ($e3esp)/EFI/BOOT/bootx64.efi
}
`, GrubEntryID, LabelEFI)

// trialData is what the migration's fallback needs on the new system; arm records it in the boot assessment's state.
type trialData struct {
	// GrubEnv is the old boot loader's grubenv (on COS_OEM) as the new system mounts it.
	GrubEnv string `json:"grubEnv"`
	// StateDir is the migration's state directory (on COS_PERSISTENT), the same path on both systems.
	StateDir string `json:"stateDir"`
	// Entry is the old boot loader's menu entry of the new system.
	Entry string `json:"entry"`
}

// ArmResult tells what arm did.
type ArmResult struct {
	TrialSnapshot int                   `json:"trialSnapshot"`
	Trial         bootassessment.Config `json:"trial"`
	Entry         string                `json:"entry"`
}

// grubEnv runs grub2-editenv on a grubenv file.
func (m *Manager) grubEnv(path string, args ...string) error {
	_, err := m.run("grub2-editenv", append([]string{path}, args...)...)
	return err
}

// mountNew mounts a new partition at a fixed place below mountBase and returns how to unmount it.
func (m *Manager) mountNew(dev, name, fsType string, opts ...string) (string, func(), error) {
	dir := filepath.Join(mountBase, name)
	if err := vfs.MkdirAll(m.s.FS(), dir, vfs.DirPerm); err != nil {
		return "", nil, fmt.Errorf("creating '%s': %w", dir, err)
	}
	if err := m.s.Mounter().Mount(dev, dir, fsType, opts); err != nil {
		return "", nil, fmt.Errorf("mounting %s at %s: %w", dev, dir, err)
	}
	return dir, func() {
		if err := m.s.Mounter().Unmount(dir); err != nil {
			m.s.Logger().Error("Could not unmount %s: %v", dir, err)
			return
		}
		_ = m.s.FS().Remove(dir)
	}, nil
}

// Arm makes the next boot start the new system once on trial, with the old system staying the default: a trial
// entry on the new ESP (bounded early boot), the boot assessment's state in the new system's /var, the old boot
// loader's menu entry of the new system and its one-shot boot, in that order. Until the last write the next boot
// is the old system's; every write can be repeated, and each is synced before the next. The files prepare wrote and
// their copies in the new /var are verified first: if one is damaged, or an earlier version of the tool prepared
// the host without recording them, the one-shot boot is unset and the migration goes back to prepare, with the new
// system to be installed again.
//
//nolint:gocyclo
func (m *Manager) Arm(trial bootassessment.Config) (*ArmResult, error) {
	if err := trial.Validate(); err != nil {
		return nil, err
	}
	st, err := m.loadState(nil, StepArm)
	if err != nil {
		return nil, err
	}
	if kind := m.hostKind(); kind != HostElemental1 {
		return nil, fmt.Errorf("arm runs on the old system; this host is %s", kind)
	}
	boot := m.bootID()
	switch {
	case st.TrialFailure != "":
		return nil, fmt.Errorf("the last trial of the new system failed (%s); run clear and install again for a new attempt", st.TrialFailure)
	case st.Pending != "" && st.Pending != StepArm:
		return nil, fmt.Errorf("the sub-step %s did not finish; run it first", st.Pending)
	case st.Phase == PhaseArmed && st.ArmedBootID != boot:
		return nil, fmt.Errorf("the new system was armed on boot %s and the old system runs: the trial ended; run clear for a new attempt",
			st.ArmedBootID)
	case st.Phase != PhaseInstalled && st.Phase != PhaseArmed:
		return nil, fmt.Errorf("the migration is in phase %s: arm runs after install", st.Phase)
	}
	f, err := m.Facts()
	if err != nil {
		return nil, err
	}
	efi, system, err := newPartitionsOf(f, StepArm)
	if err != nil {
		return nil, err
	}
	if !f.State.Mounted() || !f.OEM.Mounted() {
		return nil, fmt.Errorf("%s and %s must be mounted, as the old system mounts them", LabelState, LabelOEM)
	}
	oldGrubEnv := filepath.Join(f.OEM.MountPoint[0], grubEnvFile)

	// the files prepare wrote, which install copied into the new system, are checked first; damaged or unrecorded
	// ones send the migration back to prepare, and install is done again
	man, err := m.verifyPrepared()
	if err != nil {
		return nil, m.disarmAndRedo(st, oldGrubEnv, err)
	}

	st.ArmedBootID = boot
	if err = m.begin(st, StepArm); err != nil {
		return nil, err
	}
	snapshot, err := m.armNewESP(efi.Path, trial.RootWait)
	if err != nil {
		return nil, m.failed(st, err)
	}
	if err = m.armAssessment(system.Path, snapshot, trial, man); err != nil {
		var damaged *damagedError
		if errors.As(err, &damaged) {
			return nil, m.disarmAndRedo(st, oldGrubEnv, err)
		}
		return nil, m.failed(st, err)
	}
	if err = m.addGrubCustomEntry(f.State.MountPoint[0]); err != nil {
		return nil, m.failed(st, err)
	}
	// the last write: from here the next boot starts the new system once
	if err = m.grubEnv(oldGrubEnv, "set", "next_entry="+GrubEntryID); err != nil {
		return nil, m.failed(st, err)
	}
	if err = m.sync().SyncFS(oldGrubEnv); err != nil {
		return nil, m.failed(st, err)
	}
	st.TrialSnapshot = snapshot
	if err = m.finish(st, PhaseArmed); err != nil {
		return nil, err
	}
	// only now, with the one-shot boot written and synced, the boot assessment's "armed" line
	bootassessment.New(m.s, nil).ForeignArmed(snapshot, FallbackName)
	m.s.Logger().Info("armed: the next boot starts the new system (snapshot %d) once on trial; the old system stays the default", snapshot)
	return &ArmResult{TrialSnapshot: snapshot, Trial: trial, Entry: GrubEntryID}, nil
}

// armNewESP adds the trial entry of the new system's default snapshot on the new ESP and returns the snapshot.
func (m *Manager) armNewESP(efi string, rootWait int) (int, error) {
	dir, unmount, err := m.mountNew(efi, "esp", "vfat")
	if err != nil {
		return 0, err
	}
	defer unmount()
	grub := bootloader.NewGrub(m.s)
	state, err := grub.BootState(dir)
	if err != nil {
		return 0, fmt.Errorf("reading the boot entries of the new system: %w", err)
	}
	if state.ActiveSnapshot == 0 {
		return 0, fmt.Errorf("the default boot entry of the new system starts no snapshot; install it again")
	}
	if err = grub.ArmTrial(dir, strconv.Itoa(state.ActiveSnapshot), rootWait); err != nil {
		return 0, fmt.Errorf("arming the trial boot of the new system: %w", err)
	}
	if err = m.sync().SyncFS(dir); err != nil {
		return 0, err
	}
	return state.ActiveSnapshot, nil
}

// armAssessment records the trial in the new system's /var, where its boot assessment reads it.
func (m *Manager) armAssessment(system string, snapshot int, trial bootassessment.Config, man *preparedManifest) error {
	dir, unmount, err := m.mountNew(system, "var", "btrfs", "subvol="+varSubvolume)
	if err != nil {
		return err
	}
	defer unmount()
	assessDir := filepath.Join(dir, strings.TrimPrefix(bootassessment.DefaultDir, "/var"))
	if ok, _ := vfs.Exists(m.s.FS(), filepath.Join(assessDir, "bin")); !ok {
		return fmt.Errorf("the new system has no boot assessment (%s/bin is missing): it was installed by an earlier version; "+
			"run clear, then repartition, prepare and install again", bootassessment.DefaultDir)
	}
	// the copies of the overlay's /var files in the new system (the boot assessment's tool copy, an integrator's
	// files such as a host extension) must be the files prepare wrote
	n, err := verifyCopies(m.s.FS(), man, "/var", dir)
	if err != nil {
		return err
	}
	m.s.Logger().Info("the new system's copies of the %d files prepare wrote below /var match what it wrote", n)
	ba := bootassessment.New(m.s, nil, bootassessment.WithDir(assessDir))
	// The new system's unit runs this copy. The new system cannot be asked before it runs; systemd of the old one
	// can start the copy where it is, with the type the unit needs, which the copy keeps until a relabel (the unit
	// sets it again before every start). The trial is not armed if it cannot: no one-shot boot of the new system.
	if err = ba.CheckCopy(); err != nil {
		return fmt.Errorf("no trial is armed: the boot assessment of the new system would give no verdict: %w", err)
	}
	data := trialData{GrubEnv: filepath.Join(m.cfg.OEMMountPoint, grubEnvFile), StateDir: m.cfg.StateDir, Entry: GrubEntryID}
	if err = ba.ArmForeign(snapshot, FallbackKind, FallbackName, data, trial); err != nil {
		return err
	}
	return m.sync().SyncFS(dir)
}

// disarmAndRedo makes sure the next boot is the old system's (an earlier arm may have set the one-shot boot of the
// new system) and sends the migration back to prepare, with the new partitions to be made again.
func (m *Manager) disarmAndRedo(st *State, oldGrubEnv string, cause error) error {
	if err := m.grubEnv(oldGrubEnv, "unset", "next_entry"); err != nil {
		return m.failed(st, fmt.Errorf("%s; unsetting the one-shot boot of the new system failed: %w", m.preparedCause(cause), err))
	}
	if err := m.sync().SyncFS(oldGrubEnv); err != nil {
		return m.failed(st, err)
	}
	return m.redoPrepare(st, StepArm, true, cause)
}

// addGrubCustomEntry adds the menu entry of the new system to the old boot loader's grubcustom on COS_STATE, once.
// COS_STATE is mounted read-only; it is remounted writable only for the write.
func (m *Manager) addGrubCustomEntry(stateMount string) error {
	path := filepath.Join(stateMount, grubCustomFile)
	data, err := m.s.FS().ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading '%s': %w", path, err)
	}
	if strings.Contains(string(data), "--id "+GrubEntryID+" ") {
		return nil
	}
	if _, err = m.run("mount", "-o", "remount,rw", stateMount); err != nil {
		return err
	}
	defer func() {
		if _, err := m.run("mount", "-o", "remount,ro", stateMount); err != nil {
			m.s.Logger().Error("Could not make %s read-only again: %v", stateMount, err)
		}
	}()
	text := string(data)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	tmp := path + ".new"
	if err = m.s.FS().WriteFile(tmp, []byte(text+grubCustomEntry), vfs.FilePerm); err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	if err = m.s.FS().Rename(tmp, path); err != nil {
		return fmt.Errorf("replacing '%s': %w", path, err)
	}
	return m.sync().SyncFS(path)
}

// TrialFallback is the boot assessment's fallback of a migration: the old system, started by the old boot loader.
// The boot assessment of the new system calls it.
type TrialFallback struct {
	s    *sys.System
	opts []Option
}

var _ bootassessment.Foreign = (*TrialFallback)(nil)

// NewTrialFallback returns the migration's fallback for the boot assessment of the running (new) system.
func NewTrialFallback(s *sys.System, opts ...Option) *TrialFallback {
	return &TrialFallback{s: s, opts: opts}
}

// open returns what the trial recorded and the migration manager of its state directory.
func (t *TrialFallback) open(st *bootassessment.State) (trialData, *Manager, *State, error) {
	var d trialData
	if err := json.Unmarshal(st.FallbackData, &d); err != nil {
		return d, nil, nil, fmt.Errorf("reading the trial's fallback data: %w", err)
	}
	if d.GrubEnv == "" || d.StateDir == "" || d.Entry == "" {
		return d, nil, nil, fmt.Errorf("the trial's fallback data is incomplete: %s", string(st.FallbackData))
	}
	cfg := DefaultConfig()
	cfg.StateDir = d.StateDir
	m := New(t.s, cfg, t.opts...)
	ms, err := m.store().load()
	if err != nil {
		return d, nil, nil, err
	}
	if ms == nil {
		return d, nil, nil, fmt.Errorf("no migration state in %s (is %s mounted?)", d.StateDir, LabelPersistent)
	}
	return d, m, ms, nil
}

// Confirm makes the new system the old boot loader's default and records the migration confirmed.
func (t *TrialFallback) Confirm(st *bootassessment.State) error {
	d, m, ms, err := t.open(st)
	if err != nil {
		return err
	}
	if err = m.grubEnv(d.GrubEnv, "set", "saved_entry="+d.Entry); err != nil {
		return err
	}
	if err = m.sync().SyncFS(d.GrubEnv); err != nil {
		return err
	}
	ms.TrialFailure = ""
	if err = m.finish(ms, PhaseConfirmed); err != nil {
		return err
	}
	m.s.Logger().Info("the new system is the default of the old boot loader; the old system stays in its menu")
	return nil
}

// Fail records the verdict of the failed trial, for the old system to report.
func (t *TrialFallback) Fail(st *bootassessment.State, cause string) error {
	_, m, ms, err := t.open(st)
	if err != nil {
		return err
	}
	ms.TrialFailure = cause
	return m.save(ms)
}

// RollBack makes the old system the old boot loader's default again and records why. Refused once the removal of
// the old partitions started.
func (t *TrialFallback) RollBack(st *bootassessment.State, cause string) error {
	d, m, ms, err := t.open(st)
	if err != nil {
		return err
	}
	return m.rollBackGrub(ms, d.GrubEnv, cause)
}

// rollBackGrub unsets the old boot loader's default and its one-shot boot of the new system, and records the
// migration rolled back with the cause.
func (m *Manager) rollBackGrub(st *State, grubEnv, cause string) error {
	if cleanupStarted(st.Cleanup) {
		return fmt.Errorf("the removal of the old partitions started (cleanup %s): there is no way back", st.Cleanup)
	}
	if err := m.grubEnv(grubEnv, "unset", "saved_entry", "next_entry"); err != nil {
		return err
	}
	if err := m.sync().SyncFS(grubEnv); err != nil {
		return err
	}
	st.Phase, st.Pending, st.Error, st.Cause = PhaseRolledBack, "", "", cause
	return m.save(st)
}

// CheckTrialStep fails unless the migration's trial can be confirmed or rolled back from the new system now.
func (m *Manager) CheckTrialStep(step string) error {
	if kind := m.hostKind(); kind != HostElemental3 {
		return fmt.Errorf("%s runs on the new system during its trial or after it; this host is %s", step, kind)
	}
	st, err := m.store().load()
	if err != nil {
		return err
	}
	if st == nil || !slices.Contains([]string{PhaseArmed, PhaseConfirmed, PhaseRolledBack}, st.Phase) {
		return fmt.Errorf("no migration trial to %s on this host", step)
	}
	if step == "rollback" && cleanupStarted(st.Cleanup) {
		return fmt.Errorf("the removal of the old partitions started (cleanup %s): there is no way back", st.Cleanup)
	}
	return nil
}

// RollBackOld ends the migration's trial on the old system: before the trial boot it disarms the one-shot boot of
// the new system, after a confirm it makes the old system the default again, after a failed trial it records it.
func (m *Manager) RollBackOld() error {
	if kind := m.hostKind(); kind != HostElemental1 {
		return fmt.Errorf("this is the old system's rollback; this host is %s", kind)
	}
	status, err := m.Status()
	if err != nil {
		return err
	}
	st, err := m.store().load()
	if err != nil {
		return err
	}
	var cause string
	switch {
	case st == nil:
		return fmt.Errorf("nothing to roll back: the migration is in phase %s", status.Phase)
	case status.Phase == PhaseRolledBack && st.Phase == PhaseRolledBack:
		m.s.Logger().Info("rolled back already: %s", st.Cause)
		return nil
	case status.Phase == PhaseRolledBack:
		cause = status.Cause
	case status.Phase == PhaseArmed || st.Pending == StepArm:
		cause = "the trial boot of the new system was disarmed by the operator before it started"
	case status.Phase == PhaseConfirmed:
		cause = "rolled back to the old system by the operator, on the old system, after the confirm"
	default:
		return fmt.Errorf("nothing to roll back: the migration is in phase %s", status.Phase)
	}
	f, err := m.Facts()
	if err != nil {
		return err
	}
	if !f.OEM.Mounted() {
		return fmt.Errorf("%s must be mounted, as the old system mounts it", LabelOEM)
	}
	if err = m.rollBackGrub(st, filepath.Join(f.OEM.MountPoint[0], grubEnvFile), cause); err != nil {
		return err
	}
	m.s.Logger().Info("the old system is the default: %s", cause)
	return nil
}

// clearFrom are the phases from which clear makes a new attempt possible.
var clearFrom = []string{PhaseRolledBack, PhaseRefused, PhaseUndone}

// Clear ends a migration that stopped (rolled back or refused), so that a new attempt can start; it runs on the
// old system. The partition plan is kept; the new partitions are made again by the next repartition.
func (m *Manager) Clear() error {
	if kind := m.hostKind(); kind != HostElemental1 {
		return fmt.Errorf("clear runs on the old system; this host is %s", kind)
	}
	status, err := m.Status()
	if err != nil {
		return err
	}
	if !slices.Contains(clearFrom, status.Phase) {
		msg := fmt.Sprintf("the migration is in phase %s: clear runs after a rollback or a refusal", status.Phase)
		if slices.Contains(startPhases, status.Phase) {
			// a refused check records no phase: there is nothing to clear after it
			msg += "; nothing has started on this host, so there is nothing to clear"
			if r := status.LastCheck.Refusal(); r != "" {
				msg += "; " + r
			}
		}
		return errors.New(msg)
	}
	st, err := m.loadState(clearFrom, "clear")
	if err != nil {
		return err
	}
	if status.Phase == PhaseRolledBack {
		// a trial that ended by itself may have left the one-shot boot of the new system set
		f, err := m.Facts()
		if err != nil {
			return err
		}
		if f.OEM.Mounted() {
			env := filepath.Join(f.OEM.MountPoint[0], grubEnvFile)
			if err = m.grubEnv(env, "unset", "next_entry", "saved_entry"); err != nil {
				return err
			}
			if err = m.sync().SyncFS(env); err != nil {
				return err
			}
		}
	}
	plan := st.Plan
	*st = State{Plan: plan}
	if err = m.finish(st, PhaseCleared); err != nil {
		return err
	}
	m.s.Logger().Info("cleared: a new attempt starts with check and repartition")
	return nil
}
