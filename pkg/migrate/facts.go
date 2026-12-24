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
	"strconv"
	"strings"
)

// Host kinds, from the kernel command line.
const (
	HostElemental1 = "elemental1"
	HostElemental3 = "elemental3"
	HostUnknown    = "unknown"
)

// Secure Boot states.
const (
	SecureBootEnabled  = "enabled"
	SecureBootDisabled = "disabled"
	SecureBootUnknown  = "unknown"
)

const (
	cmdlinePath    = "/proc/cmdline"
	bootIDPath     = "/proc/sys/kernel/random/boot_id"
	efiDir         = "/sys/firmware/efi"
	secureBootVar  = "/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"
	sysBlock       = "/sys/class/block"
	recoveryCmdArg = "cos-img/filename=/cOS/recovery.img"
)

// Partition is what the migration needs to know about one partition. Sizes and starts are in logical sectors.
type Partition struct {
	Path       string   `json:"path"`
	Disk       string   `json:"disk"`
	Label      string   `json:"label,omitempty"`
	PartLabel  string   `json:"partLabel,omitempty"`
	PartUUID   string   `json:"partUUID,omitempty"`
	FSType     string   `json:"fsType,omitempty"`
	PTType     string   `json:"ptType,omitempty"`
	Number     uint64   `json:"number"`
	Start      uint64   `json:"start"`
	Sectors    uint64   `json:"sectors"`
	MountPoint []string `json:"mountPoints,omitempty"`
}

// Mounted tells whether the partition is mounted anywhere.
func (p *Partition) Mounted() bool { return p != nil && len(p.MountPoint) > 0 }

// Facts are what the checks judge. They are gathered read-only.
type Facts struct {
	HostKind         string `json:"hostKind"`
	EFIBooted        bool   `json:"efiBooted"`
	SecureBoot       string `json:"secureBoot"`
	BootedRecovery   bool   `json:"bootedRecovery"`
	LogicalBlockSize uint64 `json:"logicalBlockSize,omitempty"`
	// Recovery, State, OEM, Persistent, EFI and System are found by filesystem label; EFI and System also by
	// partition name, so that a repartition interrupted before the filesystems were made is found.
	Recovery   *Partition `json:"recovery,omitempty"`
	State      *Partition `json:"state,omitempty"`
	OEM        *Partition `json:"oem,omitempty"`
	Persistent *Partition `json:"persistent,omitempty"`
	EFI        *Partition `json:"efi,omitempty"`
	System     *Partition `json:"system,omitempty"`
	// Grub is the old system's EFI system partition (COS_GRUB), whose boot loader starts either system.
	Grub *Partition `json:"grub,omitempty"`
	// DiskPartitions are the partition numbers in use on the disk of COS_STATE.
	DiskPartitions []uint64 `json:"diskPartitions,omitempty"`
	// EnabledUnits are the units of the configuration's refusals that are enabled.
	EnabledUnits []string `json:"enabledUnits,omitempty"`
	ToolsMissing []string `json:"toolsMissing,omitempty"`
}

type lsblkDevice struct {
	Path        string   `json:"path"`
	PkName      string   `json:"pkname"`
	Label       string   `json:"label"`
	PartLabel   string   `json:"partlabel"`
	PartUUID    string   `json:"partuuid"`
	FSType      string   `json:"fstype"`
	PTType      string   `json:"pttype"`
	Type        string   `json:"type"`
	MountPoints []string `json:"mountpoints"`
}

// partitions lists every partition of the host as lsblk sees it, with the numbers and sectors of sysfs.
func (m *Manager) partitions() ([]*Partition, error) {
	out, err := m.s.Runner().Run("lsblk", "--list", "-p", "-b", "-J", "-o",
		"PATH,PKNAME,LABEL,PARTLABEL,PARTUUID,FSTYPE,PTTYPE,TYPE,MOUNTPOINTS")
	if err != nil {
		return nil, commandError("listing block devices", out, err)
	}
	var list struct {
		Devices []lsblkDevice `json:"blockdevices"`
	}
	if err = json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parsing the block device list: %w", err)
	}
	var parts []*Partition
	for _, d := range list.Devices {
		if d.Type != "part" {
			continue
		}
		p := &Partition{
			Path: d.Path, Disk: d.PkName, Label: d.Label, PartLabel: d.PartLabel,
			PartUUID: d.PartUUID, FSType: d.FSType, PTType: d.PTType,
			MountPoint: slices.DeleteFunc(slices.Clone(d.MountPoints), func(s string) bool { return s == "" }),
		}
		if p.Disk != "" && !strings.HasPrefix(p.Disk, "/") {
			p.Disk = "/dev/" + p.Disk
		}
		base := filepath.Join(sysBlock, filepath.Base(d.Path))
		p.Number = m.readUint(filepath.Join(base, "partition"))
		p.Start = m.readUint(filepath.Join(base, "start"))
		p.Sectors = m.readUint(filepath.Join(base, "size"))
		parts = append(parts, p)
	}
	return parts, nil
}

// readUint reads a number from a sysfs file, 0 if it cannot.
func (m *Manager) readUint(path string) uint64 {
	data, err := m.s.FS().ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func byLabel(parts []*Partition, label string, partLabel bool) *Partition {
	var found *Partition
	for _, p := range parts {
		if p.Label == label || (partLabel && p.PartLabel == label) {
			if found == nil || (!found.Mounted() && p.Mounted()) {
				found = p
			}
		}
	}
	return found
}

// HostKind tells from the kernel command line which system runs.
func HostKind(cmdline string) string {
	c := " " + strings.TrimSpace(cmdline) + " "
	switch {
	case strings.Contains(c, " cos-img/filename="):
		return HostElemental1
	case strings.Contains(c, " root=LABEL=SYSTEM "), strings.Contains(c, " rootflags=subvol=@/.snapshots/"):
		return HostElemental3
	}
	return HostUnknown
}

func (m *Manager) readString(path string) string {
	data, err := m.s.FS().ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (m *Manager) bootID() string { return m.readString(bootIDPath) }

func (m *Manager) hostKind() string { return HostKind(m.readString(cmdlinePath)) }

// secureBoot reads the SecureBoot EFI variable: four bytes of attributes, then the value.
func (m *Manager) secureBoot() string {
	data, err := m.s.FS().ReadFile(secureBootVar)
	if err != nil || len(data) < 5 {
		return SecureBootUnknown
	}
	if data[4] == 1 {
		return SecureBootEnabled
	}
	return SecureBootDisabled
}

// Facts gathers what the checks judge, without changing anything.
func (m *Manager) Facts() (*Facts, error) {
	f := &Facts{HostKind: m.hostKind(), SecureBoot: SecureBootUnknown}
	if ok, _ := existsDir(m, efiDir); ok {
		f.EFIBooted = true
		f.SecureBoot = m.secureBoot()
	}
	cmdline := m.readString(cmdlinePath)
	f.BootedRecovery = slices.Contains(strings.Fields(cmdline), recoveryCmdArg)

	parts, err := m.partitions()
	if err != nil {
		return nil, err
	}
	f.Recovery = byLabel(parts, LabelRecovery, false)
	f.State = byLabel(parts, LabelState, false)
	f.OEM = byLabel(parts, LabelOEM, false)
	f.Persistent = byLabel(parts, LabelPersistent, false)
	f.EFI = byLabel(parts, LabelEFI, true)
	f.System = byLabel(parts, LabelSystem, true)
	f.Grub = byLabel(parts, LabelGrub, false)
	disk := ""
	switch {
	case f.State != nil:
		disk = f.State.Disk
	case f.Recovery != nil:
		disk = f.Recovery.Disk
	case f.System != nil:
		disk = f.System.Disk
	}
	if disk != "" {
		for _, p := range parts {
			if p.Disk == disk && p.Number > 0 {
				f.DiskPartitions = append(f.DiskPartitions, p.Number)
			}
		}
		slices.Sort(f.DiskPartitions)
		f.LogicalBlockSize = m.readUint(filepath.Join(sysBlock, filepath.Base(disk), "queue", "logical_block_size"))
	}

	for _, u := range m.cfg.RefuseEnabledUnits {
		out, _ := m.s.Runner().Run("systemctl", "is-enabled", u.Unit)
		if strings.HasPrefix(strings.TrimSpace(string(out)), "enabled") {
			f.EnabledUnits = append(f.EnabledUnits, u.Unit)
		}
	}
	for _, t := range m.cfg.RequiredTools {
		if _, err := m.lookPath(t); err != nil {
			f.ToolsMissing = append(f.ToolsMissing, t)
		}
	}
	return f, nil
}

func existsDir(m *Manager, path string) (bool, error) {
	info, err := m.s.FS().Stat(path)
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}
