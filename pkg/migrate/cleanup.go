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
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// The removal of the old system, after a confirmed migration. Never automatic.
//
// cleanup prepare (reversible, on the new system): the old boot loader on COS_GRUB, whose configuration loads the
// Elemental 1 grub.cfg from COS_STATE, gets a configuration that chainloads the new ESP's boot loader directly, so
// that no file of COS_STATE is read on the way to the new system; the old system stops being the default behind it;
// a unit records every boot of the new system. cleanup revert puts it back.
//
// cleanup run (the point of no return), after the configured number of recorded boots: COS_STATE is wiped and, in
// one write of the partition table, deleted, and SYSTEM, which COS_STATE directly follows, is made again with the
// same start, GUID, type and name, ending where COS_STATE ended; then the kernel's view and an online btrfs grow.
// The plan is recorded before the first change and every stage after it, so that run resumes from the table on
// disk. No other partition is touched.

// Phases of the cleanup, recorded in State.Cleanup; CleanupDone is the last.
const (
	CleanupPreparing  = "preparing"
	CleanupPrepared   = "prepared"
	CleanupReverted   = "reverted"
	CleanupRemoving   = "removing"
	CleanupGPTWritten = "gpt-written"
)

// Modes of the cleanup check: remove COS_STATE, grow SYSTEM (COS_STATE is gone from the table), or nothing to do.
const (
	CleanupModeRemove = "remove"
	CleanupModeGrow   = "grow"
	CleanupModeDone   = "done"
)

const (
	// LabelGrub is the filesystem label of the old system's EFI system partition.
	LabelGrub = "COS_GRUB"
	// DefaultCleanupMinBoots are the boots of the new system through the stub before the old partitions may go.
	DefaultCleanupMinBoots = 2
	// cosGrubStubMark is the first line of the stub; a grub.cfg that starts with it is in place.
	cosGrubStubMark = "# elemental3ctl migrate cleanup prepare"
	// BootRecordDir holds the boot record on the new system's /var.
	BootRecordDir  = "/var/lib/elemental-migrate"
	bootRecordFile = "boots"
	// BootRecordUnit records each boot of the new system.
	BootRecordUnit   = "elemental-migrate-boot-record.service"
	bootRecordScript = "/etc/elemental-migrate/boot-record.sh"
	cleanupManifest  = "cleanup"
	systemdUnitDir   = "/etc/systemd/system"
)

// cleanupTools are the programs the cleanup runs.
var cleanupTools = []string{"sgdisk", toolSfdisk, "partx", toolWipefs, "btrfs", toolLsblk, "findmnt", "udevadm", "grub2-editenv"}

const (
	toolSfdisk = "sfdisk"
	toolWipefs = "wipefs"
	toolLsblk  = "lsblk"
)

// cosStateKeep are the small files of COS_STATE copied to the manifest before it is removed (not the OS images).
var cosStateKeep = []string{"grub2", "grubcustom", "grub_oem_env", "grub_boot_assessment", "boot_assessment", "state.yaml"}

// growTargets are the mount points through which SYSTEM's btrfs may be grown: the root snapshot is read-only, so
// the filesystem is grown through one of its writable mounts.
var growTargets = []string{"/", "/var", "/etc", "/root", "/home", "/srv"}

// cleanupStarted tells whether the old system can no longer be made the default: from cleanup prepare on, unless it
// was reverted.
func cleanupStarted(phase string) bool { return phase != "" && phase != CleanupReverted }

// cosGrubStub is the old boot loader's configuration from cleanup prepare on.
func cosGrubStub(backup string) string {
	return fmt.Sprintf(`%s: boot the Elemental 3 system on the ESP labelled %s directly.
# No file of %s is read on this path. The previous file is in %s (cleanup revert restores it).
search --no-floppy --label --set=e3esp %s
chainloader ($e3esp)/EFI/ELEMENTAL/bootx64.efi
boot
# The second boot path of that ESP, whole while an upgrade rewrites the first one.
chainloader ($e3esp)/EFI/BOOT/bootx64.efi
boot
# Reached only if both chainloads failed: the Elemental 1 configuration on %s. cleanup prepare unset its saved_entry,
# so it boots the old system: a failed chainload shows as a host that runs the old system again.
search --no-floppy --label --set=root %s
set prefix=($root)/grub2
configfile ($root)/grub2/grub.cfg
`, cosGrubStubMark, LabelEFI, LabelState, backup, LabelEFI, LabelState, LabelState)
}

// bootRecordScriptText records each boot of the new system once, in the format RecordBoot writes.
func bootRecordScriptText() string {
	return fmt.Sprintf(`#!/bin/sh
# Written by elemental3ctl migrate cleanup prepare: record each boot of this system once; cleanup run counts them.
dir=%s
b=$(cat /proc/sys/kernel/random/boot_id)
snap=$(sed -n 's|.*rootflags=subvol=@/\.snapshots/\([0-9][0-9]*\)/snapshot.*|\1|p' /proc/cmdline)
mkdir -p "$dir"
grep -qs "^boot $b " "$dir/%s" || echo "boot $b ${snap:--} $(date -u +%%FT%%TZ)" >> "$dir/%s"
`, BootRecordDir, bootRecordFile, bootRecordFile)
}

// bootRecordUnitText is the unit that runs the boot record script. /bin/sh runs it: the unit needs no tool binary.
func bootRecordUnitText() string {
	return fmt.Sprintf(`# Written by elemental3ctl migrate cleanup prepare.
[Unit]
Description=Record this boot of the migrated system (its old partitions are removed only after recorded boots)
After=local-fs.target

[Service]
Type=oneshot
ExecStart=/bin/sh %s

[Install]
WantedBy=multi-user.target
`, bootRecordScript)
}

func (m *Manager) cleanupDir() string    { return filepath.Join(m.manifestDir(), cleanupManifest) }
func (m *Manager) cosGrubBackup() string { return filepath.Join(m.cleanupDir(), "cos-grub") }
func bootRecordPath() string             { return filepath.Join(BootRecordDir, bootRecordFile) }

// appendRecord adds one line to the boot record.
func (m *Manager) appendRecord(line string) error {
	if err := vfs.MkdirAll(m.s.FS(), BootRecordDir, vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", BootRecordDir, err)
	}
	data, err := m.s.FS().ReadFile(bootRecordPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading '%s': %w", bootRecordPath(), err)
	}
	data = append(data, []byte(line+"\n")...)
	// replaced as a whole and durable: a power loss must not cut the record of the earlier boots short
	if err = vfs.WriteFileDurable(m.s.FS(), bootRecordPath(), data, vfs.FilePerm); err != nil {
		return fmt.Errorf("writing '%s': %w", bootRecordPath(), err)
	}
	return nil
}

// RecordBoot records this boot of the new system once; the unit of cleanup prepare does the same at every boot.
func (m *Manager) RecordBoot() error {
	if kind := m.hostKind(); kind != HostElemental3 {
		return fmt.Errorf("the boots of the new system are recorded on it; this host is %s", kind)
	}
	boot := m.bootID()
	data, _ := m.s.FS().ReadFile(bootRecordPath())
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "boot "+boot+" ") {
			return nil
		}
	}
	snap := "-"
	if n := bootloader.SnapshotOfCmdline(m.readString(cmdlinePath)); n > 0 {
		snap = strconv.Itoa(n)
	}
	return m.appendRecord(fmt.Sprintf("boot %s %s %s", boot, snap, m.timestamp()))
}

// bootsSincePrepare counts the recorded boots after the last "prepared" line, other than the boot that prepared.
func (m *Manager) bootsSincePrepare(prepBoot string) int {
	data, err := m.s.FS().ReadFile(bootRecordPath())
	if err != nil {
		return 0
	}
	n, seen := 0, false
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) < 2:
		case f[0] == "prepared":
			n, seen = 0, true
		case seen && f[0] == "boot" && f[1] != prepBoot:
			n++
		}
	}
	return n
}

// GPTEntry is a partition as the table on disk has it.
type GPTEntry struct {
	Node  string `json:"node"`
	First uint64 `json:"first"`
	Last  uint64 `json:"last"`
	Type  string `json:"type,omitempty"`
	GUID  string `json:"guid,omitempty"`
	Name  string `json:"name,omitempty"`
	Attrs string `json:"attrs,omitempty"`
}

func gptEntry(e tableEntry) *GPTEntry {
	g := &GPTEntry{Node: e.Node, First: e.Start, Type: e.Type, GUID: e.UUID, Name: e.Name, Attrs: e.Attrs}
	if e.Size > 0 {
		g.Last = e.Start + e.Size - 1
	}
	return g
}

// CleanupPlan is what cleanup run removes and grows. Sectors are 512-byte logical sectors.
type CleanupPlan struct {
	Disk         string `json:"disk"`
	StateDev     string `json:"stateDev"`
	StateNumber  uint64 `json:"stateNumber"`
	StateFirst   uint64 `json:"stateFirst"`
	StateLast    uint64 `json:"stateLast"`
	SystemDev    string `json:"systemDev"`
	SystemNumber uint64 `json:"systemNumber"`
	SystemFirst  uint64 `json:"systemFirst"`
	SystemLast   uint64 `json:"systemLast"`
	SystemGUID   string `json:"systemGUID"`
	SystemType   string `json:"systemType"`
	SystemName   string `json:"systemName"`
}

// SystemMiB is the size of SYSTEM once it is grown.
func (p CleanupPlan) SystemMiB() uint64 { return (p.StateLast - p.SystemFirst + 1) / sectorsPerMiB }

// StateMiB is the size of COS_STATE.
func (p CleanupPlan) StateMiB() uint64 { return (p.StateLast - p.StateFirst + 1) / sectorsPerMiB }

// Summary says in one line what run removes and grows.
func (p CleanupPlan) Summary() string {
	return fmt.Sprintf("%s (partition %d of %s, sectors %d-%d, %d MiB) is wiped and deleted; %s (partition %d, sectors "+
		"%d-%d) is made again with the same start, GUID, type and name up to sector %d (%d MiB) and its btrfs grown; "+
		"no other partition is changed", LabelState, p.StateNumber, p.Disk, p.StateFirst, p.StateLast, p.StateMiB(),
		LabelSystem, p.SystemNumber, p.SystemFirst, p.SystemLast, p.StateLast, p.SystemMiB())
}

// CleanupFacts are what the cleanup check judges. Gathering them changes nothing; COS_GRUB is mounted read-only to
// read its configuration.
type CleanupFacts struct {
	HostKind     string `json:"hostKind"`
	Source       string `json:"source"`
	Phase        string `json:"phase"`
	Cleanup      string `json:"cleanup,omitempty"`
	TrialPending bool   `json:"trialPending"`
	Boots        int    `json:"boots"`
	// RecordedPlan is the plan run recorded before its first change.
	RecordedPlan     *CleanupPlan `json:"recordedPlan,omitempty"`
	ToolsMissing     []string     `json:"toolsMissing,omitempty"`
	System           *Partition   `json:"system,omitempty"`
	State            *Partition   `json:"state,omitempty"`
	Grub             *Partition   `json:"grub,omitempty"`
	LogicalBlockSize uint64       `json:"logicalBlockSize,omitempty"`
	SystemEntry      *GPTEntry    `json:"systemEntry,omitempty"`
	StateEntry       *GPTEntry    `json:"stateEntry,omitempty"`
	// StateMounted tells whether the partition planned for removal is mounted (found by label or by the plan).
	StateMounted bool `json:"stateMounted"`
	// NextFirst is the first sector of the partition after COS_STATE (after SYSTEM once COS_STATE is gone).
	NextFirst  uint64 `json:"nextFirst,omitempty"`
	RootSource string `json:"rootSource,omitempty"`
	RootFSType string `json:"rootFSType,omitempty"`
	// StubsInPlace are COS_GRUB's grub.cfg files that start with the stub; Unstubbed those that still load COS_STATE.
	StubsInPlace []string `json:"stubsInPlace,omitempty"`
	Unstubbed    []string `json:"unstubbed,omitempty"`
	GrubError    string   `json:"grubError,omitempty"`
	// BootRecordEnabled tells whether the boot record unit is still installed or enabled on the running system.
	BootRecordEnabled bool `json:"bootRecordEnabled,omitempty"`
	// RollbackWindowClosed is the operator's flag.
	RollbackWindowClosed bool `json:"rollbackWindowClosed"`
}

// CleanupReport is the verdict of the cleanup check.
type CleanupReport struct {
	Pass   bool          `json:"pass"`
	Mode   string        `json:"mode"`
	Checks []Check       `json:"checks"`
	Plan   *CleanupPlan  `json:"plan,omitempty"`
	Facts  *CleanupFacts `json:"facts"`
}

// Failures returns the messages of the failed checks.
func (r *CleanupReport) Failures() []string {
	return (&Report{Checks: r.Checks}).Failures()
}

type mountEntry struct {
	Target  string `json:"target"`
	Source  string `json:"source"`
	FSType  string `json:"fstype"`
	Options string `json:"options"`
}

// mounts lists the mounts of the host.
func (m *Manager) mounts() ([]mountEntry, error) {
	out, err := m.run("findmnt", "-J", "-l", "-o", "TARGET,SOURCE,FSTYPE,OPTIONS")
	if err != nil {
		return nil, err
	}
	var list struct {
		Filesystems []mountEntry `json:"filesystems"`
	}
	if err = json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parsing the mount list: %w", err)
	}
	return list.Filesystems, nil
}

// device is a mount's source without its btrfs subvolume ("/dev/vda7[/@/.snapshots/1/snapshot]").
func (e mountEntry) device() string {
	d, _, _ := strings.Cut(e.Source, "[")
	return d
}

func (e mountEntry) writable() bool {
	return slices.Contains(strings.Split(e.Options, ","), "rw")
}

// growTarget is a writable mount of dev through which its btrfs can be grown.
func growTarget(mounts []mountEntry, dev string) (string, error) {
	for _, t := range growTargets {
		for _, e := range mounts {
			if e.Target == t && e.device() == dev && e.writable() {
				return t, nil
			}
		}
	}
	return "", fmt.Errorf("no writable mount of %s found among %s to grow its btrfs through", dev, strings.Join(growTargets, " "))
}

// readCosGrub lists COS_GRUB's grub.cfg files below dir: those with the stub and those that load COS_STATE.
func (m *Manager) readCosGrub(dir string) (stubbed, unstubbed []string, err error) {
	entries, err := m.s.FS().ReadDir(filepath.Join(dir, "EFI"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading '%s': %w", filepath.Join(dir, "EFI"), err)
	}
	for _, e := range entries {
		f := filepath.Join(dir, "EFI", e.Name(), "grub.cfg")
		if !e.IsDir() {
			continue
		}
		if ok, _ := vfs.Exists(m.s.FS(), f); !ok {
			continue
		}
		data, err := m.s.FS().ReadFile(f)
		if err != nil {
			return nil, nil, fmt.Errorf("reading '%s': %w", f, err)
		}
		rel, _ := filepath.Rel(dir, f)
		switch {
		case strings.HasPrefix(string(data), cosGrubStubMark):
			stubbed = append(stubbed, rel)
		case strings.Contains(string(data), LabelState):
			unstubbed = append(unstubbed, rel)
		}
	}
	return stubbed, unstubbed, nil
}

// withCosGrub runs f with COS_GRUB mounted below the migration's mount base, and unmounts it in any case.
func (m *Manager) withCosGrub(grub *Partition, readOnly bool, f func(dir string) error) error {
	var opts []string
	if readOnly {
		opts = []string{"ro"}
	}
	dir, unmount, err := m.mountNew(grub.Path, "cos-grub", "vfat", opts...)
	if err != nil {
		return err
	}
	defer unmount()
	if err = f(dir); err != nil || readOnly {
		return err
	}
	return m.sync().SyncFS(dir)
}

// CleanupFacts gathers what the cleanup check judges.
//
//nolint:gocyclo
func (m *Manager) CleanupFacts(rollbackWindowClosed bool) (*CleanupFacts, error) {
	f := &CleanupFacts{HostKind: m.hostKind(), Source: SourceNone, Phase: PhaseNone, RollbackWindowClosed: rollbackWindowClosed}
	st, err := m.store().load()
	if err != nil {
		return nil, err
	}
	if st != nil {
		f.Source, f.Phase, f.Cleanup, f.RecordedPlan = SourceTool, st.Phase, st.Cleanup, st.CleanupPlan
		f.Boots = m.bootsSincePrepare(st.CleanupPrepBoot)
	} else if legacy, err := loadLegacy(m.s.FS(), m.cfg.LegacyStateFile); err != nil {
		return nil, err
	} else if legacy != nil {
		f.Source, f.Phase, f.Cleanup = SourceLegacy, legacy.Phase, legacy.Cleanup
	}
	f.TrialPending, _ = vfs.Exists(m.s.FS(), filepath.Join(bootassessment.DefaultDir, "bin", "elemental3ctl"))
	f.BootRecordEnabled = m.bootRecordInstalled()
	for _, t := range cleanupTools {
		if _, err := m.lookPath(t); err != nil {
			f.ToolsMissing = append(f.ToolsMissing, t)
		}
	}
	parts, err := m.partitions()
	if err != nil {
		return nil, err
	}
	f.System = byLabel(parts, LabelSystem, true)
	f.State = byLabel(parts, LabelState, false)
	f.Grub = byLabel(parts, LabelGrub, false)
	if f.System == nil {
		return f, nil
	}
	disk := f.System.Disk
	f.LogicalBlockSize = m.readUint(filepath.Join(sysBlock, filepath.Base(disk), "queue", "logical_block_size"))

	table, err := m.table(disk)
	if err != nil {
		return nil, err
	}
	for _, e := range table {
		switch {
		case e.Node == f.System.Path:
			f.SystemEntry = gptEntry(e)
		case f.RecordedPlan != nil && e.Start == f.RecordedPlan.StateFirst:
			f.StateEntry = gptEntry(e)
		case f.RecordedPlan == nil && f.State != nil && f.State.Disk == disk && e.Node == f.State.Path:
			f.StateEntry = gptEntry(e)
		}
	}
	stateDev := ""
	switch {
	case f.RecordedPlan != nil:
		stateDev = f.RecordedPlan.StateDev
	case f.State != nil:
		stateDev = f.State.Path
	}
	for _, p := range parts {
		if p.Path == stateDev && p.Mounted() {
			f.StateMounted = true
		}
	}
	// the next partition is the first that starts after COS_STATE starts (after SYSTEM starts once COS_STATE is
	// gone), so that a partition starting inside COS_STATE counts as an overlap
	var ref uint64
	switch {
	case f.StateEntry != nil:
		ref = f.StateEntry.First
	case f.SystemEntry != nil:
		ref = f.SystemEntry.First
	}
	for _, e := range table {
		if e.Start > ref && (f.NextFirst == 0 || e.Start < f.NextFirst) {
			f.NextFirst = e.Start
		}
	}

	mounts, err := m.mounts()
	if err != nil {
		return nil, err
	}
	for _, e := range mounts {
		if e.Target == "/" {
			f.RootSource, f.RootFSType = e.device(), e.FSType
		}
	}
	if f.Grub != nil && !f.Grub.Mounted() {
		err = m.withCosGrub(f.Grub, true, func(dir string) error {
			var err error
			f.StubsInPlace, f.Unstubbed, err = m.readCosGrub(dir)
			return err
		})
		if err != nil {
			f.GrubError = err.Error()
		}
	} else if f.Grub != nil {
		f.GrubError = fmt.Sprintf("%s is mounted at %s", LabelGrub, f.Grub.MountPoint[0])
	}
	return f, nil
}

// EvaluateCleanup judges the cleanup facts. It changes nothing.
//
//nolint:gocyclo
func EvaluateCleanup(f *CleanupFacts, minBoots uint) *CleanupReport {
	r := &CleanupReport{Pass: true, Facts: f}
	c := checker{r: &Report{Pass: true}}
	defer func() {
		r.Checks, r.Pass = c.r.Checks, c.r.Pass
	}()
	if f.Cleanup == CleanupDone {
		r.Mode = CleanupModeDone
		c.info("done", fmt.Sprintf("the old partitions are removed and %s is grown already", LabelSystem))
		if f.BootRecordEnabled {
			c.info("boot-record", bootRecordLeftMsg)
		}
		return r
	}
	c.add("rollback-window", f.RollbackWindowClosed, "the operator declared the rollback window closed",
		"the rollback window is not declared closed (--rollback-window-closed): afterwards there is no way back to the old system")
	c.add("host", f.HostKind == HostElemental3, "the new system runs",
		fmt.Sprintf("this host does not run Elemental 3 (kind %s): the cleanup runs on the new system", f.HostKind))
	c.add("source", f.Source == SourceTool, "the migration is recorded by this tool",
		fmt.Sprintf("the migration of this host is not recorded by this tool (source %s): its cleanup is not done here", f.Source))
	c.add("confirmed", f.Phase == PhaseConfirmed, "the migration is confirmed",
		fmt.Sprintf("the migration is not confirmed (phase %s)", f.Phase))
	c.add("trial", !f.TrialPending, "no trial boot is pending",
		"a trial boot of an upgrade is pending (the boot assessment's tool copy exists): confirm or roll it back first")
	c.add("prepared", slices.Contains([]string{CleanupPrepared, CleanupRemoving, CleanupGPTWritten}, f.Cleanup),
		"cleanup prepare ran", fmt.Sprintf("cleanup prepare has not run (cleanup '%s')", f.Cleanup))
	c.add("boots", f.Boots >= int(minBoots), fmt.Sprintf("%d boot(s) of the new system recorded since cleanup prepare", f.Boots),
		fmt.Sprintf("%d boot(s) of the new system recorded since cleanup prepare; %d needed", f.Boots, minBoots))
	c.add("tools", len(f.ToolsMissing) == 0, "every tool the cleanup runs is there",
		"tools missing on the host: "+strings.Join(f.ToolsMissing, " "))
	if f.System == nil {
		c.add("system", false, "", LabelSystem+" not found")
		r.Mode = ""
		return r
	}
	c.add("system", true, fmt.Sprintf("%s is %s", LabelSystem, f.System.Path), "")
	c.add("gpt", f.System.PTType == "gpt", f.System.Disk+" is GPT", fmt.Sprintf("%s is not GPT (%s)", f.System.Disk, f.System.PTType))
	c.add("sector-size", f.LogicalBlockSize == 512, "512-byte logical sectors",
		fmt.Sprintf("logical sectors of %d bytes: only 512 bytes handled", f.LogicalBlockSize))
	c.add("root", f.RootSource == f.System.Path && f.RootFSType == "btrfs", "/ is the btrfs on "+LabelSystem,
		fmt.Sprintf("/ is not the btrfs on %s (%s, %s)", LabelSystem, f.RootSource, f.RootFSType))
	se := f.SystemEntry
	c.add("system-entry", se != nil && se.Last > se.First && se.GUID != "" && se.Type != "",
		"the table on disk has SYSTEM's sectors and GUIDs", "SYSTEM's sectors or GUIDs are unreadable from the table on disk")
	if se == nil {
		return r
	}
	c.add("attrs", se.Attrs == "", "SYSTEM has no attribute flags", fmt.Sprintf("SYSTEM has attribute flags '%s' (not handled)", se.Attrs))
	c.add("stub", f.GrubError == "" && len(f.StubsInPlace) > 0 && len(f.Unstubbed) == 0,
		fmt.Sprintf("%s boots the new system directly (%s)", LabelGrub, strings.Join(f.StubsInPlace, " ")),
		fmt.Sprintf("%s does not boot the new system without %s (stubs %v, still loading %s %v, %s)", LabelGrub, LabelState,
			f.StubsInPlace, LabelState, f.Unstubbed, f.GrubError))

	p := f.RecordedPlan
	switch {
	case f.StateEntry != nil:
		r.Mode = CleanupModeRemove
		st := f.StateEntry
		c.add("state-unmounted", !f.StateMounted, LabelState+" is not mounted", LabelState+" is mounted")
		c.add("state-adjacent", se.Last+1 == st.First, LabelState+" directly follows "+LabelSystem,
			fmt.Sprintf("%s (sectors %d-%d) does not directly follow %s (sectors %d-%d)", LabelState, st.First, st.Last,
				LabelSystem, se.First, se.Last))
		c.add("state-next", st.Last > st.First && (f.NextFirst == 0 || st.Last < f.NextFirst), LabelState+" overlaps no other partition",
			fmt.Sprintf("%s (sectors %d-%d) overlaps the partition starting at sector %d", LabelState, st.First, st.Last, f.NextFirst))
		c.add("state-plan", p == nil || p.StateFirst == st.First && p.StateLast == st.Last && p.SystemFirst == se.First,
			"the partition to remove is the one planned",
			"the table on disk does not match the plan recorded before the first change: refusing to delete a partition that was not planned")
		c.add("gpt-written", f.Cleanup != CleanupGPTWritten, "the table on disk still has "+LabelState,
			"the cleanup recorded the table written, but "+LabelState+" is still in it")
		plan := p
		if plan == nil {
			plan = &CleanupPlan{Disk: f.System.Disk, StateFirst: st.First, StateLast: st.Last, SystemDev: f.System.Path,
				SystemNumber: f.System.Number, SystemFirst: se.First, SystemLast: se.Last, SystemGUID: se.GUID,
				SystemType: se.Type, SystemName: se.Name}
			if f.State != nil {
				plan.StateDev, plan.StateNumber = f.State.Path, f.State.Number
			}
		}
		c.add("state-number", plan.StateNumber > 0 && plan.StateNumber != plan.SystemNumber,
			fmt.Sprintf("%s is partition %d", LabelState, plan.StateNumber), "the partition number of "+LabelState+" is unknown")
		r.Plan = plan
	case p != nil && se.Last == p.StateLast:
		r.Mode = CleanupModeGrow
		r.Plan = p
		c.add("grow-phase", f.Cleanup == CleanupRemoving || f.Cleanup == CleanupGPTWritten,
			fmt.Sprintf("%s ends where %s ended; its btrfs is grown", LabelSystem, LabelState),
			fmt.Sprintf("%s ends where %s ended, but the cleanup is '%s'", LabelSystem, LabelState, f.Cleanup))
	default:
		c.add("layout", false, "", fmt.Sprintf("%s is not in the table on disk and %s does not end where it ended (SYSTEM's "+
			"last sector %d): not a layout the cleanup knows", LabelState, LabelSystem, se.Last))
	}
	return r
}

// CleanupCheck gathers the cleanup facts and judges them.
func (m *Manager) CleanupCheck(rollbackWindowClosed bool) (*CleanupReport, error) {
	f, err := m.CleanupFacts(rollbackWindowClosed)
	if err != nil {
		return nil, err
	}
	return EvaluateCleanup(f, m.cfg.CleanupMinBoots), nil
}

// CleanupPrepareResult tells what cleanup prepare did or, on a dry run, would do.
type CleanupPrepareResult struct {
	DryRun bool `json:"dryRun"`
	// Stubs are COS_GRUB's grub.cfg files that boot the new system directly (or would).
	Stubs []string `json:"stubs"`
	// Backup is where the replaced files are kept.
	Backup   string `json:"backup"`
	Unit     string `json:"unit"`
	MinBoots uint   `json:"minBoots"`
}

// CleanupPrepare makes the old boot loader boot the new system directly, without COS_STATE, and has the boots of
// the new system recorded. Reversible with CleanupRevert.
//
//nolint:gocyclo
func (m *Manager) CleanupPrepare(rollbackWindowClosed, dryRun bool) (*CleanupPrepareResult, error) {
	if !rollbackWindowClosed {
		return nil, fmt.Errorf("cleanup prepare needs --rollback-window-closed: afterwards a failed boot of the new " +
			"system no longer falls back to the old system")
	}
	if kind := m.hostKind(); kind != HostElemental3 {
		return nil, fmt.Errorf("cleanup prepare runs on the new system; this host is %s", kind)
	}
	st, err := m.store().load()
	if err != nil {
		return nil, err
	}
	switch {
	case st == nil:
		return nil, fmt.Errorf("no migration recorded by this tool in %s", m.cfg.StateDir)
	case st.Phase != PhaseConfirmed:
		return nil, fmt.Errorf("the migration is not confirmed (phase %s)", st.Phase)
	case !slices.Contains([]string{"", CleanupPreparing, CleanupPrepared, CleanupReverted}, st.Cleanup):
		return nil, fmt.Errorf("cleanup run has started (cleanup %s): prepare is behind it", st.Cleanup)
	}
	if ok, _ := vfs.Exists(m.s.FS(), filepath.Join(bootassessment.DefaultDir, "bin", "elemental3ctl")); ok {
		return nil, fmt.Errorf("a trial boot of an upgrade is pending (the boot assessment's tool copy exists): confirm or roll it back first")
	}
	loader := filepath.Join(deployment.EfiMnt, "EFI", "ELEMENTAL", "bootx64.efi")
	if ok, _ := vfs.Exists(m.s.FS(), loader); !ok {
		return nil, fmt.Errorf("the new ESP has no %s: the stub would chainload nothing", loader)
	}
	f, err := m.Facts()
	if err != nil {
		return nil, err
	}
	grub := f.Grub
	switch {
	case f.State == nil:
		return nil, fmt.Errorf("%s not found: nothing to prepare for", LabelState)
	case grub == nil:
		return nil, fmt.Errorf("%s not found: not the layout cleanup knows", LabelGrub)
	case grub.Mounted():
		return nil, fmt.Errorf("%s is mounted at %s", LabelGrub, grub.MountPoint[0])
	case !f.OEM.Mounted():
		return nil, fmt.Errorf("%s is not mounted", LabelOEM)
	}
	res := &CleanupPrepareResult{DryRun: dryRun, Backup: m.cosGrubBackup(), Unit: BootRecordUnit, MinBoots: m.cfg.CleanupMinBoots}
	// read COS_GRUB first, read-only: what is replaced, and whether there is anything
	err = m.withCosGrub(grub, true, func(dir string) error {
		stubbed, unstubbed, err := m.readCosGrub(dir)
		res.Stubs = slices.Concat(stubbed, unstubbed)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(res.Stubs) == 0 {
		return nil, fmt.Errorf("no grub.cfg on %s loads %s: not the layout cleanup prepare knows (nothing changed)", LabelGrub, LabelState)
	}
	slices.Sort(res.Stubs)
	if dryRun {
		return res, nil
	}

	st.Cleanup = CleanupPreparing
	if err = m.save(st); err != nil {
		return nil, err
	}
	err = m.withCosGrub(grub, false, func(dir string) error {
		var err error
		res.Stubs, err = m.installStubs(dir)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("writing the stub on %s: %w (cleanup revert restores what was replaced)", LabelGrub, err)
	}
	if err = m.installBootRecord(); err != nil {
		return nil, err
	}
	boot := m.bootID()
	if err = m.appendRecord(fmt.Sprintf("prepared %s %s", boot, m.timestamp())); err != nil {
		return nil, err
	}
	env := filepath.Join(f.OEM.MountPoint[0], grubEnvFile)
	if err = m.grubEnv(env, "unset", "saved_entry"); err != nil {
		return nil, err
	}
	// the boot record unit and the old boot loader's environment are durable before the cleanup says prepared
	for _, p := range []string{bootRecordScript, env} {
		if err = m.sync().SyncFS(p); err != nil {
			return nil, err
		}
	}
	st.Cleanup, st.CleanupPrepBoot = CleanupPrepared, boot
	if err = m.save(st); err != nil {
		return nil, err
	}
	m.s.Logger().Info("cleanup prepared: %d stub(s) on %s; the old system is no longer the default behind them. Reboot "+
		"the host %d times, check that it runs the new system each time, then run cleanup run --rollback-window-closed",
		len(res.Stubs), LabelGrub, m.cfg.CleanupMinBoots)
	return res, nil
}

// installStubs replaces every grub.cfg of COS_GRUB that loads COS_STATE by the stub, keeping the first copy of
// each, and returns the files that hold the stub.
func (m *Manager) installStubs(dir string) ([]string, error) {
	stubbed, unstubbed, err := m.readCosGrub(dir)
	if err != nil {
		return nil, err
	}
	for _, rel := range unstubbed {
		src := filepath.Join(dir, rel)
		bk := filepath.Join(m.cosGrubBackup(), rel)
		if ok, _ := vfs.Exists(m.s.FS(), bk); !ok {
			if err = vfs.MkdirAll(m.s.FS(), filepath.Dir(bk), vfs.DirPerm); err != nil {
				return nil, fmt.Errorf("creating '%s': %w", filepath.Dir(bk), err)
			}
			if err = vfs.CopyFile(m.s.FS(), src, bk); err != nil {
				return nil, fmt.Errorf("keeping a copy of '%s': %w", src, err)
			}
			// cleanup revert restores from the copy: it is on stable storage before the original is replaced
			if err = m.syncState(); err != nil {
				return nil, err
			}
		}
		if err = m.replaceFile(src, []byte(cosGrubStub(m.cosGrubBackup()))); err != nil {
			return nil, err
		}
		stubbed = append(stubbed, rel)
	}
	slices.Sort(stubbed)
	return stubbed, nil
}

// replaceFile replaces a file of COS_GRUB (FAT) as a whole and makes it durable before it returns: a temporary file
// next to it, synced, then put in its place with vfs.ReplaceFile, which keeps the replaced file's clusters allocated
// until the new directory entry is on disk. After a power loss the file is its old or its new version, and the
// grub.cfg files are changed one at a time: while one is replaced, the others are as they were on disk.
func (m *Manager) replaceFile(path string, data []byte) error {
	tmp := path + ".new"
	if err := m.s.FS().WriteFile(tmp, data, vfs.FilePerm); err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	return vfs.ReplaceFile(m.s.FS(), tmp, path, m.sync().SyncFS, nil)
}

// bootRecordLeftMsg says that the boot record unit outlived a finished cleanup (an earlier tool left it, or its
// removal failed) and how to remove it.
const bootRecordLeftMsg = "the cleanup is done, but the boot record unit " + BootRecordUnit + " is still installed: " +
	"run cleanup run once more to remove it"

func bootRecordPaths() (unit, link string) {
	unit = filepath.Join(systemdUnitDir, BootRecordUnit)
	link = filepath.Join(systemdUnitDir, "multi-user.target.wants", BootRecordUnit)
	return unit, link
}

// installBootRecord writes the boot record script and its unit into the running system and enables the unit.
func (m *Manager) installBootRecord() error {
	unit, link := bootRecordPaths()
	for _, d := range []string{filepath.Dir(bootRecordScript), filepath.Dir(link)} {
		if err := vfs.MkdirAll(m.s.FS(), d, vfs.DirPerm); err != nil {
			return fmt.Errorf("creating '%s': %w", d, err)
		}
	}
	if err := m.s.FS().WriteFile(bootRecordScript, []byte(bootRecordScriptText()), 0o755); err != nil {
		return fmt.Errorf("writing '%s': %w", bootRecordScript, err)
	}
	if err := m.s.FS().WriteFile(unit, []byte(bootRecordUnitText()), vfs.FilePerm); err != nil {
		return fmt.Errorf("writing '%s': %w", unit, err)
	}
	if err := m.s.FS().Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing '%s': %w", link, err)
	}
	if err := m.s.FS().Symlink(filepath.Join("..", BootRecordUnit), link); err != nil {
		return fmt.Errorf("enabling '%s': %w", unit, err)
	}
	return nil
}

// bootRecordInstalled tells whether the boot record unit or its enablement link is on the running system.
func (m *Manager) bootRecordInstalled() bool {
	unit, link := bootRecordPaths()
	for _, p := range []string{link, unit} {
		if _, err := m.s.FS().Lstat(p); err == nil {
			return true
		}
	}
	return false
}

// removeBootRecord disables the boot record unit and removes it and its script from the running system. The
// record of the boots stays, as evidence. Removing what is not there is no error.
func (m *Manager) removeBootRecord() error {
	unit, link := bootRecordPaths()
	for _, p := range []string{link, unit, bootRecordScript} {
		if err := m.s.FS().Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing '%s': %w", p, err)
		}
	}
	return nil
}

// CleanupRevert undoes cleanup prepare: COS_GRUB loads COS_STATE's configuration again, whose default is the new
// system, the old system is in its menu, and the boots are no longer recorded. Refused once cleanup run started.
func (m *Manager) CleanupRevert() error {
	st, err := m.store().load()
	if err != nil {
		return err
	}
	switch {
	case st == nil:
		return fmt.Errorf("no migration recorded by this tool in %s", m.cfg.StateDir)
	case st.Cleanup == CleanupReverted:
		m.s.Logger().Info("cleanup prepare is reverted already")
		return nil
	case st.Cleanup != CleanupPrepared && st.Cleanup != CleanupPreparing:
		return fmt.Errorf("cleanup revert works between cleanup prepare and cleanup run (cleanup '%s')", st.Cleanup)
	}
	f, err := m.Facts()
	if err != nil {
		return err
	}
	switch {
	case f.Grub == nil:
		return fmt.Errorf("%s not found", LabelGrub)
	case f.Grub.Mounted():
		return fmt.Errorf("%s is mounted at %s", LabelGrub, f.Grub.MountPoint[0])
	case !f.OEM.Mounted():
		return fmt.Errorf("%s is not mounted", LabelOEM)
	}
	if err = m.withCosGrub(f.Grub, false, m.restoreCosGrub); err != nil {
		return fmt.Errorf("restoring %s: %w", LabelGrub, err)
	}
	env := filepath.Join(f.OEM.MountPoint[0], grubEnvFile)
	if err = m.grubEnv(env, "set", "saved_entry="+GrubEntryID); err != nil {
		return err
	}
	if err = m.sync().SyncFS(env); err != nil {
		return err
	}
	if m.hostKind() == HostElemental3 {
		if err = m.removeBootRecord(); err != nil {
			return err
		}
	}
	st.Cleanup = CleanupReverted
	if err = m.save(st); err != nil {
		return err
	}
	m.s.Logger().Info("cleanup prepare reverted: %s loads %s's configuration again, whose default is the new system", LabelGrub, LabelState)
	return nil
}

// restoreCosGrub puts the kept copies back on COS_GRUB, mounted at dir.
func (m *Manager) restoreCosGrub(dir string) error {
	bk := m.cosGrubBackup()
	if ok, _ := vfs.Exists(m.s.FS(), bk); !ok {
		return nil
	}
	return vfs.WalkDirFs(m.s.FS(), bk, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(bk, path)
		data, err := m.s.FS().ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading '%s': %w", path, err)
		}
		return m.replaceFile(filepath.Join(dir, rel), data)
	})
}

// CleanupRunResult tells what cleanup run did or, on a dry run, would do.
type CleanupRunResult struct {
	DryRun  bool         `json:"dryRun"`
	Mode    string       `json:"mode"`
	Plan    *CleanupPlan `json:"plan,omitempty"`
	Summary string       `json:"summary,omitempty"`
	Cleanup string       `json:"cleanup"`
}

// CleanupRun removes COS_STATE and grows SYSTEM into its space: the point of no return. Every check of the cleanup
// check must pass; the plan is recorded and stated before the first change, and every stage after it, so that a
// run that did not finish resumes from the table on disk.
//
//nolint:gocyclo
func (m *Manager) CleanupRun(rollbackWindowClosed, dryRun bool) (*CleanupRunResult, error) {
	report, err := m.CleanupCheck(rollbackWindowClosed)
	if err != nil {
		return nil, err
	}
	if !report.Pass {
		return nil, fmt.Errorf("cleanup refused (nothing was changed): %s", strings.Join(report.Failures(), "; "))
	}
	res := &CleanupRunResult{DryRun: dryRun, Mode: report.Mode, Plan: report.Plan, Cleanup: report.Facts.Cleanup}
	if report.Plan != nil {
		res.Summary = report.Plan.Summary()
	}
	if report.Mode == CleanupModeDone {
		m.s.Logger().Info("the cleanup is done already")
		if report.Facts.BootRecordEnabled && report.Facts.HostKind == HostElemental3 && !dryRun {
			if err = m.removeBootRecord(); err != nil {
				return nil, fmt.Errorf("the cleanup is done, but the boot record unit could not be removed: %w; run cleanup run again", err)
			}
			m.s.Logger().Info("the boot record unit %s is removed", BootRecordUnit)
		}
		return res, nil
	}
	if dryRun {
		m.s.Logger().Info("dry run, nothing changed: %s", res.Summary)
		return res, nil
	}
	st, err := m.store().load()
	if err != nil {
		return nil, err
	}
	p := report.Plan
	if report.Mode == CleanupModeRemove {
		if st.CleanupPlan == nil {
			st.CleanupPlan = p
			if err = m.save(st); err != nil {
				return nil, err
			}
		}
		if err = m.removeState(st, p); err != nil {
			return nil, err
		}
	}
	if err = m.growSystem(st, p); err != nil {
		return nil, err
	}
	res.Cleanup = st.Cleanup
	return res, nil
}

// keepCleanupCopies keeps the partition table and COS_STATE's small files, once, before anything is removed.
func (m *Manager) keepCleanupCopies(p *CleanupPlan, stateMounted bool) error {
	dir := m.cleanupDir()
	if err := vfs.MkdirAll(m.s.FS(), dir, vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", dir, err)
	}
	exists := func(name string) bool {
		ok, _ := vfs.Exists(m.s.FS(), filepath.Join(dir, name))
		return ok
	}
	if !exists("gpt-before.bin") {
		if _, err := m.run("sgdisk", "--backup="+filepath.Join(dir, "gpt-before.bin"), p.Disk); err != nil {
			return err
		}
	}
	if !exists("sfdisk-before.txt") {
		out, err := m.run("sfdisk", "-d", p.Disk)
		if err != nil {
			return err
		}
		if err = m.s.FS().WriteFile(filepath.Join(dir, "sfdisk-before.txt"), out, vfs.FilePerm); err != nil {
			return fmt.Errorf("writing 'sfdisk-before.txt': %w", err)
		}
	}
	if exists("cos-state") || !stateMounted {
		return nil
	}
	mnt, unmount, err := m.mountNew(p.StateDev, "cos-state", "", "ro")
	if err != nil {
		return fmt.Errorf("mounting %s read-only for the copy (nothing changed): %w", LabelState, err)
	}
	defer unmount()
	tmp := filepath.Join(dir, "cos-state.new")
	if err = vfs.MkdirAll(m.s.FS(), tmp, vfs.DirPerm); err != nil {
		return fmt.Errorf("creating '%s': %w", tmp, err)
	}
	for _, name := range cosStateKeep {
		if ok, _ := vfs.Exists(m.s.FS(), filepath.Join(mnt, name)); !ok {
			continue
		}
		if _, err = m.run("cp", "-a", filepath.Join(mnt, name), tmp+"/"); err != nil {
			return fmt.Errorf("copying %s from %s (nothing changed): %w", name, LabelState, err)
		}
	}
	if err = m.s.FS().Rename(tmp, filepath.Join(dir, "cos-state")); err != nil {
		return err
	}
	return m.syncState()
}

// removeState wipes COS_STATE and writes the table without it, SYSTEM ending where it ended.
func (m *Manager) removeState(st *State, p *CleanupPlan) error {
	parts, err := m.partitions()
	if err != nil {
		return err
	}
	var dev *Partition
	for _, part := range parts {
		if part.Path == p.StateDev {
			dev = part
		}
	}
	// the device to wipe must still be the planned partition: same number, same start
	if dev != nil && (dev.Number != p.StateNumber || dev.Start != p.StateFirst) {
		return fmt.Errorf("%s is partition %d at sector %d, not the planned %s (partition %d at sector %d): refusing to wipe it",
			p.StateDev, dev.Number, dev.Start, LabelState, p.StateNumber, p.StateFirst)
	}
	if dev != nil && dev.Mounted() {
		return fmt.Errorf("%s is mounted at %s", p.StateDev, dev.MountPoint[0])
	}
	if err = m.keepCleanupCopies(p, dev != nil && dev.Label == LabelState); err != nil {
		return err
	}
	// the copies of the table (and of COS_STATE's files) are on stable storage before anything is removed
	if err = m.syncState(); err != nil {
		return err
	}
	m.s.Logger().Info("removing the old system: %s", p.Summary())
	st.Cleanup = CleanupRemoving
	if err = m.save(st); err != nil {
		return err
	}
	if dev != nil {
		if out, werr := m.s.Runner().RunEnv("wipefs", []string{"HOME=" + m.cleanupDir()}, "-a", "--backup", p.StateDev); werr != nil {
			return commandError(fmt.Sprintf("wipefs of %s failed (cleanup %s; run cleanup run again)", p.StateDev, st.Cleanup), out, werr)
		}
		// wipefs keeps the signatures it erased in the cleanup directory: durable before the table changes
		if err = m.syncState(); err != nil {
			return err
		}
	}
	n := p.SystemNumber
	if _, err = m.run("sgdisk", fmt.Sprintf("--delete=%d", p.StateNumber), fmt.Sprintf("--delete=%d", n),
		fmt.Sprintf("--new=%d:%d:%d", n, p.SystemFirst, p.StateLast), fmt.Sprintf("--typecode=%d:%s", n, p.SystemType),
		fmt.Sprintf("--change-name=%d:%s", n, p.SystemName), fmt.Sprintf("--partition-guid=%d:%s", n, p.SystemGUID),
		p.Disk); err != nil {
		return fmt.Errorf("writing the partition table failed (cleanup %s; run cleanup run again, it reads the table on disk): %w",
			st.Cleanup, err)
	}
	st.Cleanup = CleanupGPTWritten
	return m.save(st)
}

// growSystem makes the kernel see SYSTEM's new size and grows its btrfs.
func (m *Manager) growSystem(st *State, p *CleanupPlan) error {
	// other partitions of the disk are mounted, SYSTEM too: partx may fail to update it; the size check tells
	_, _ = m.s.Runner().Run("partx", "-u", p.Disk)
	_, _ = m.s.Runner().Run("udevadm", "settle")
	want := p.StateLast - p.SystemFirst + 1
	if got := m.readUint(filepath.Join(sysBlock, filepath.Base(p.SystemDev), "size")); got != want {
		return fmt.Errorf("the kernel still has the old size of %s (%d sectors, want %d); the table on disk is written: "+
			"reboot the host, then run cleanup run again", LabelSystem, got, want)
	}
	mounts, err := m.mounts()
	if err != nil {
		return err
	}
	target, err := growTarget(mounts, p.SystemDev)
	if err != nil {
		return fmt.Errorf("%w (cleanup %s; run cleanup run again)", err, st.Cleanup)
	}
	if _, err = m.run("btrfs", "filesystem", "resize", "max", target); err != nil {
		return fmt.Errorf("growing the btrfs of %s through %s failed (cleanup %s; run cleanup run again): %w",
			p.SystemDev, target, st.Cleanup, err)
	}
	st.Cleanup = CleanupDone
	if err = m.save(st); err != nil {
		return err
	}
	// the boots were recorded only to allow the cleanup; with the old system gone, nothing reads them any more
	if err = m.removeBootRecord(); err != nil {
		return fmt.Errorf("cleanup done (%s removed), but the boot record unit could not be removed: %w; run cleanup run again",
			LabelState, err)
	}
	m.s.Logger().Info("cleanup done: %s removed, %s is %d MiB; boot record unit %s removed", LabelState, LabelSystem,
		want/sectorsPerMiB, BootRecordUnit)
	return nil
}
