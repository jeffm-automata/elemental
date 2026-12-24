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
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/runner"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// GPT type codes of the new partitions (sgdisk short codes): EFI system, Linux root (x86-64).
const (
	typeEFI    = "ef00"
	typeSystem = "8304"
)

// phases from which a repartition may run: nothing installed yet, or the old system is the default again.
var repartitionFrom = []string{"", PhaseNone, PhaseRepartitioned, PhasePrepared, PhaseUndone, PhaseCleared}

// RepartitionResult tells what a repartition did or, with a dry run, would do.
type RepartitionResult struct {
	Mode    string `json:"mode"`
	Plan    *Plan  `json:"plan,omitempty"`
	DryRun  bool   `json:"dryRun"`
	Resumed bool   `json:"resumed"`
	EFI     string `json:"efi,omitempty"`
	System  string `json:"system,omitempty"`
}

// Repartition replaces COS_RECOVERY by an EFI system partition and a SYSTEM partition and makes their
// filesystems. The old system boots from COS_STATE and is not touched. When EFI and SYSTEM exist already (a retry
// after a failed install) only their filesystems are made again. The plan is recorded before the partition table
// changes; a repartition that did not finish resumes from the table on disk.
func (m *Manager) Repartition(dryRun bool) (*RepartitionResult, error) {
	st, err := m.store().load()
	if err != nil {
		return nil, err
	}
	if st == nil {
		// a host the earlier script worked on: its phase decides whether the partitions may be made again
		legacy, err := loadLegacy(m.s.FS(), m.cfg.LegacyStateFile)
		if err != nil {
			return nil, err
		}
		st = &State{Phase: PhaseNone}
		if legacy != nil && !slices.Contains(repartitionFrom, legacy.Phase) {
			return nil, fmt.Errorf("the earlier migration script left this host in phase %s: a repartition now would "+
				"erase the installed system", legacy.Phase)
		}
	}
	if st.Pending == StepRepartition && st.Plan != nil {
		res := &RepartitionResult{Mode: ModeFirst, Plan: st.Plan, DryRun: dryRun, Resumed: true}
		if dryRun {
			return res, nil
		}
		return res, m.runPlan(st, res)
	}
	if !slices.Contains(repartitionFrom, st.Phase) {
		return nil, fmt.Errorf("the migration is in phase %s: a repartition now would erase the installed system", st.Phase)
	}
	report, err := m.Check()
	if err != nil {
		return nil, err
	}
	if !report.Pass {
		return nil, fmt.Errorf("the migration check refused this host (nothing was changed): %s",
			strings.Join(report.Failures(), "; "))
	}
	res := &RepartitionResult{Mode: report.Mode, Plan: report.Plan, DryRun: dryRun}
	if dryRun {
		return res, nil
	}
	if report.Mode == ModeRetry {
		res.EFI, res.System = report.Facts.EFI.Path, report.Facts.System.Path
		st.Pending = StepRepartition
		if err = m.save(st); err != nil {
			return nil, err
		}
		if err = m.makeFilesystems(res.EFI, res.System); err != nil {
			return nil, err
		}
		return res, m.finishRepartition(st)
	}

	st.Pending, st.Plan = StepRepartition, report.Plan
	if err = m.save(st); err != nil {
		return nil, err
	}
	if err = m.backupLayout(report.Plan.Disk, report.Facts.OEM); err != nil {
		return nil, err
	}
	return res, m.runPlan(st, res)
}

func (m *Manager) finishRepartition(st *State) error {
	st.Phase, st.Pending, st.Cause = PhaseRepartitioned, "", ""
	return m.save(st)
}

func (m *Manager) run(cmd string, args ...string) ([]byte, error) {
	out, err := m.s.Runner().Run(cmd, args...)
	if err != nil {
		return out, commandError(cmd+" "+strings.Join(args, " "), out, err)
	}
	return out, nil
}

// commandError is the error of a failed command: what it was, how it ended and what it printed, its standard error
// first (the runner returns only the standard output; a command such as grub2-editenv says why it failed on its
// standard error).
func commandError(what string, out []byte, err error) error {
	if text := runner.OutputOf(out, err); text != "" {
		return fmt.Errorf("%s: %w: %s", what, err, text)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// backupLayout keeps copies of the partition table and of COS_OEM's content as they were before the change.
// Copies already there are kept: they are the ones from before the first attempt.
func (m *Manager) backupLayout(disk string, oem *Partition) error {
	dir := m.manifestDir()
	if err := vfs.MkdirAll(m.s.FS(), dir, vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", dir, err)
	}
	exists := func(name string) bool {
		ok, _ := vfs.Exists(m.s.FS(), filepath.Join(dir, name))
		return ok
	}
	if !exists("gpt-before.bin") {
		if _, err := m.run("sgdisk", "--backup="+filepath.Join(dir, "gpt-before.bin"), disk); err != nil {
			return err
		}
	}
	for _, c := range []struct {
		name string
		cmd  []string
	}{
		{"sfdisk-before.txt", []string{"sfdisk", "-d", disk}},
		{"lsblk-before.txt", []string{"lsblk", "-o", "NAME,SIZE,FSTYPE,LABEL,PARTLABEL,PARTUUID,MOUNTPOINTS", disk}},
	} {
		if exists(c.name) {
			continue
		}
		out, err := m.run(c.cmd[0], c.cmd[1:]...)
		if err != nil {
			return err
		}
		if err = m.s.FS().WriteFile(filepath.Join(dir, c.name), out, vfs.FilePerm); err != nil {
			return fmt.Errorf("writing '%s': %w", c.name, err)
		}
	}
	if oem.Mounted() && !exists("oem-before") {
		if _, err := m.run("cp", "-a", oem.MountPoint[0], filepath.Join(dir, "oem-before")); err != nil {
			return err
		}
	}
	// the copies are what restores the old layout by hand: on stable storage before the table changes
	return m.syncState()
}

type tableEntry struct {
	Node  string `json:"node"`
	Start uint64 `json:"start"`
	Size  uint64 `json:"size"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	UUID  string `json:"uuid"`
	Attrs string `json:"attrs"`
}

// table reads the partition table on disk (not the kernel's view, which lags behind until partx runs).
func (m *Manager) table(disk string) ([]tableEntry, error) {
	out, err := m.run("sfdisk", "-J", disk)
	if err != nil {
		return nil, err
	}
	var t struct {
		Table struct {
			Partitions []tableEntry `json:"partitions"`
		} `json:"partitiontable"`
	}
	if err = json.Unmarshal(out, &t); err != nil {
		return nil, fmt.Errorf("parsing the partition table of %s: %w", disk, err)
	}
	return t.Table.Partitions, nil
}

func hasEntry(t []tableEntry, name string, start uint64) bool {
	return slices.ContainsFunc(t, func(e tableEntry) bool { return e.Name == name && e.Start == start })
}

// runPlan writes what of the plan the table on disk lacks, then makes the kernel see it and makes the filesystems.
func (m *Manager) runPlan(st *State, res *RepartitionResult) error {
	p := st.Plan
	m.s.Logger().Info("disk %s: partition %d (%s, sectors %d-%d) becomes EFI (sectors %d-%d, %d MiB) and SYSTEM "+
		"(partition %d, sectors %d-%d, %d MiB)", p.Disk, p.RecoveryNumber, LabelRecovery, p.RecoveryStart, p.SystemEnd,
		p.EFIStart, p.EFIEnd, p.EFIMiB(), p.SystemNumber, p.SystemStart, p.SystemEnd, p.SystemMiB())
	if err := m.writeTable(p); err != nil {
		return err
	}
	// Other partitions of the disk are mounted, so a full re-read is refused; partx updates one at a time.
	if _, err := m.run("partx", "-u", p.Disk); err != nil {
		return err
	}
	_, _ = m.s.Runner().Run("udevadm", "settle")
	efi, system, err := m.newPartitions(p)
	if err != nil {
		return err
	}
	res.EFI, res.System = efi, system
	if err = m.makeFilesystems(efi, system); err != nil {
		return err
	}
	if out, err := m.s.Runner().Run("lsblk", "-o", "NAME,SIZE,FSTYPE,LABEL,PARTLABEL,PARTUUID,MOUNTPOINTS", p.Disk); err == nil {
		_ = m.s.FS().WriteFile(filepath.Join(m.manifestDir(), "lsblk-after-repartition.txt"), out, vfs.FilePerm)
	}
	m.s.Logger().Info("repartition done: EFI=%s SYSTEM=%s", efi, system)
	return m.finishRepartition(st)
}

// writeTable writes the EFI and SYSTEM partitions of the plan unless the table on disk has them already.
func (m *Manager) writeTable(p *Plan) error {
	t, err := m.table(p.Disk)
	if err != nil {
		return err
	}
	if !hasEntry(t, LabelEFI, p.EFIStart) {
		// drop the COS_RECOVERY signature first: nothing may find the old filesystem in the new partition
		if slices.ContainsFunc(t, func(e tableEntry) bool { return e.Node == p.RecoveryPath && e.Start == p.RecoveryStart }) {
			if _, err = m.run("wipefs", "-a", p.RecoveryPath); err != nil {
				return err
			}
		}
		n := p.RecoveryNumber
		if _, err = m.run("sgdisk", fmt.Sprintf("--delete=%d", n),
			fmt.Sprintf("--new=%d:%d:%d", n, p.EFIStart, p.EFIEnd), fmt.Sprintf("--typecode=%d:%s", n, typeEFI),
			fmt.Sprintf("--change-name=%d:%s", n, LabelEFI), p.Disk); err != nil {
			return err
		}
	}
	if !hasEntry(t, LabelSystem, p.SystemStart) {
		n := p.SystemNumber
		if _, err = m.run("sgdisk", fmt.Sprintf("--new=%d:%d:%d", n, p.SystemStart, p.SystemEnd),
			fmt.Sprintf("--typecode=%d:%s", n, typeSystem), fmt.Sprintf("--change-name=%d:%s", n, LabelSystem),
			p.Disk); err != nil {
			return err
		}
	}
	return nil
}

// newPartitions finds the EFI and SYSTEM partitions in the kernel's view and checks them against the plan.
func (m *Manager) newPartitions(p *Plan) (string, string, error) {
	parts, err := m.partitions()
	if err != nil {
		return "", "", err
	}
	var efi, system *Partition
	for _, part := range parts {
		if part.Disk != p.Disk {
			continue
		}
		switch part.PartLabel {
		case LabelEFI:
			efi = part
		case LabelSystem:
			system = part
		}
	}
	switch {
	case efi == nil || system == nil:
		return "", "", fmt.Errorf("the new partitions did not appear on %s; run repartition again", p.Disk)
	case efi.Start != p.EFIStart || system.Start != p.SystemStart:
		return "", "", fmt.Errorf("the kernel's view of %s does not match the plan (EFI at %d, SYSTEM at %d; planned %d and %d)",
			p.Disk, efi.Start, system.Start, p.EFIStart, p.SystemStart)
	case efi.Mounted() || system.Mounted():
		return "", "", fmt.Errorf("%s or %s is mounted; refusing to make filesystems on it", efi.Path, system.Path)
	}
	return efi.Path, system.Path, nil
}

// makeFilesystems makes the filesystems of the new partitions, whatever they held.
func (m *Manager) makeFilesystems(efi, system string) error {
	for _, c := range [][]string{
		{"wipefs", "-a", efi, system},
		{"mkfs.vfat", "-F", "32", "-n", LabelEFI, efi},
		{"mkfs.btrfs", "-f", "-L", LabelSystem, system},
	} {
		if _, err := m.run(c[0], c[1:]...); err != nil {
			return err
		}
	}
	_, _ = m.s.Runner().Run("udevadm", "settle")
	// the new filesystems are on the devices before a phase records them
	return m.flushDevices(efi, system)
}
