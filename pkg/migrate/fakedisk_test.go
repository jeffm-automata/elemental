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

package migrate_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// fakePart is one partition of the fake disk. label and fsType belong to the filesystem, name to the partition.
type fakePart struct {
	num, start, size uint64
	name, label      string
	fsType           string
	mounts           []string
	// disk is the parent disk's name when it is not the fake disk's
	disk string
}

// fakeDisk is a GPT disk as sgdisk writes it (table) and as the kernel sees it (kernel), which partx syncs.
type fakeDisk struct {
	fs     vfs.FS
	dev    string
	ptType string
	table  []*fakePart
	kernel []*fakePart
	// fail makes the first command whose words start with the key fail, once.
	fail map[string]error
}

func (d *fakeDisk) path(n uint64) string { return fmt.Sprintf("%s%d", d.dev, n) }

func clonePart(p *fakePart) *fakePart {
	c := *p
	c.mounts = slices.Clone(p.mounts)
	return &c
}

// elemental1Disk is the Elemental 1 layout of a Harvester node: COS_GRUB, COS_OEM, COS_RECOVERY (8 GiB),
// COS_STATE, COS_PERSISTENT.
func elemental1Disk(f vfs.FS) *fakeDisk {
	d := &fakeDisk{fs: f, dev: "/dev/vda", ptType: "gpt", fail: map[string]error{}}
	d.table = []*fakePart{
		{num: 1, start: 2048, size: 131072, name: "efi", label: "COS_GRUB", fsType: "vfat"},
		{num: 2, start: 133120, size: 131072, name: "oem", label: "COS_OEM", fsType: "ext4", mounts: []string{"/oem"}},
		{num: 3, start: 264192, size: 8192 * 2048, name: "recovery", label: "COS_RECOVERY", fsType: "ext4"},
		{num: 4, start: 17041408, size: 30720 * 2048, name: "state", label: "COS_STATE", fsType: "ext4",
			mounts: []string{"/run/initramfs/cos-state"}},
		{num: 5, start: 79955968, size: 61440 * 2048, name: "persistent", label: "COS_PERSISTENT", fsType: "ext4",
			mounts: []string{"/usr/local"}},
	}
	d.sync()
	return d
}

func (d *fakeDisk) byNum(list []*fakePart, n uint64) *fakePart {
	for _, p := range list {
		if p.num == n {
			return p
		}
	}
	return nil
}

func (d *fakeDisk) byPath(path string) *fakePart {
	for _, p := range d.kernel {
		if d.path(p.num) == path {
			return p
		}
	}
	return nil
}

// sync is partx -u: the kernel sees the table; filesystems stay where the partition kept its start.
func (d *fakeDisk) sync() {
	var kernel []*fakePart
	for _, t := range d.table {
		k := clonePart(t)
		if old := d.byNum(d.kernel, t.num); old != nil && old.start == t.start {
			k.label, k.fsType, k.mounts = old.label, old.fsType, old.mounts
		}
		kernel = append(kernel, k)
		t.label, t.fsType = k.label, k.fsType
	}
	d.kernel = kernel
	_ = d.fs.RemoveAll("/sys/class/block")
	for _, p := range d.kernel {
		dir := filepath.Join("/sys/class/block", filepath.Base(d.path(p.num)))
		_ = vfs.MkdirAll(d.fs, dir, vfs.DirPerm)
		_ = d.fs.WriteFile(dir+"/partition", []byte(strconv.FormatUint(p.num, 10)+"\n"), vfs.FilePerm)
		_ = d.fs.WriteFile(dir+"/start", []byte(strconv.FormatUint(p.start, 10)+"\n"), vfs.FilePerm)
		_ = d.fs.WriteFile(dir+"/size", []byte(strconv.FormatUint(p.size, 10)+"\n"), vfs.FilePerm)
	}
	_ = vfs.MkdirAll(d.fs, "/sys/class/block/vda/queue", vfs.DirPerm)
	_ = d.fs.WriteFile("/sys/class/block/vda/queue/logical_block_size", []byte("512\n"), vfs.FilePerm)
}

func (d *fakeDisk) lsblkJSON() []byte {
	type dev struct {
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
	list := []dev{{Path: d.dev, Type: "disk", PTType: d.ptType, MountPoints: []string{""}}}
	for _, p := range d.kernel {
		mounts := p.mounts
		if len(mounts) == 0 {
			mounts = []string{""}
		}
		pk := filepath.Base(d.dev)
		if p.disk != "" {
			pk = p.disk
		}
		list = append(list, dev{
			Path: d.path(p.num), PkName: pk, Label: p.label, PartLabel: p.name,
			PartUUID: fmt.Sprintf("uuid-%d-%d", p.num, p.start), FSType: p.fsType, PTType: d.ptType, Type: "part",
			MountPoints: mounts,
		})
	}
	data, _ := json.Marshal(map[string]any{"blockdevices": list})
	return data
}

func (d *fakeDisk) sfdiskJSON() []byte {
	type entry struct {
		Node  string `json:"node"`
		Start uint64 `json:"start"`
		Size  uint64 `json:"size"`
		Name  string `json:"name"`
	}
	var parts []entry
	for _, p := range d.table {
		parts = append(parts, entry{Node: d.path(p.num), Start: p.start, Size: p.size, Name: p.name})
	}
	data, _ := json.Marshal(map[string]any{"partitiontable": map[string]any{"label": d.ptType, "partitions": parts}})
	return data
}

// sgdisk applies the options in sgdisk's order: deletions, then new partitions, then type codes and names.
func (d *fakeDisk) sgdisk(args []string) error {
	split := func(v string) (uint64, []string) {
		f := strings.Split(v, ":")
		n, _ := strconv.ParseUint(f[0], 10, 64)
		return n, f[1:]
	}
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--delete="); ok {
			n, _ := split(v)
			d.table = slices.DeleteFunc(d.table, func(p *fakePart) bool { return p.num == n })
		}
	}
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--new="); ok {
			n, f := split(v)
			if d.byNum(d.table, n) != nil {
				return fmt.Errorf("could not create partition %d", n)
			}
			s, _ := strconv.ParseUint(f[0], 10, 64)
			e, _ := strconv.ParseUint(f[1], 10, 64)
			d.table = append(d.table, &fakePart{num: n, start: s, size: e - s + 1})
		}
	}
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--change-name="); ok {
			n, f := split(v)
			if p := d.byNum(d.table, n); p != nil {
				p.name = f[0]
			}
		}
	}
	slices.SortFunc(d.table, func(a, b *fakePart) int { return int(a.num) - int(b.num) })
	return nil
}

// injected returns the error injected for a command, once.
func (d *fakeDisk) injected(cmd string, args ...string) error {
	words := strings.Join(append([]string{cmd}, args...), " ")
	for k, err := range d.fail {
		if strings.HasPrefix(words, k) {
			delete(d.fail, k)
			return err
		}
	}
	return nil
}

// run is the runner's side effect for the disk commands.
func (d *fakeDisk) run(cmd string, args ...string) ([]byte, error) {
	if err := d.injected(cmd, args...); err != nil {
		return nil, err
	}
	words := strings.Join(append([]string{cmd}, args...), " ")
	switch cmd {
	case "lsblk":
		if slices.Contains(args, "-J") {
			return d.lsblkJSON(), nil
		}
		return []byte("NAME SIZE FSTYPE LABEL\n"), nil
	case "sfdisk":
		if args[0] == "-J" {
			return d.sfdiskJSON(), nil
		}
		return []byte("label: gpt\n"), nil
	case "sgdisk":
		if v, ok := strings.CutPrefix(args[0], "--backup="); ok {
			return nil, d.fs.WriteFile(v, []byte("gpt"), vfs.FilePerm)
		}
		return nil, d.sgdisk(args)
	case "partx":
		d.sync()
		return nil, nil
	case "wipefs":
		for _, a := range args[1:] {
			if p := d.byPath(a); p != nil {
				p.label, p.fsType = "", ""
			}
		}
		return nil, nil
	case "mkfs.vfat", "mkfs.btrfs":
		p := d.byPath(args[len(args)-1])
		if p == nil {
			return nil, fmt.Errorf("no device %s", args[len(args)-1])
		}
		p.fsType = map[string]string{"mkfs.vfat": "vfat", "mkfs.btrfs": "btrfs"}[cmd]
		p.label = args[len(args)-2]
		return nil, nil
	case "udevadm", "cp":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %s", words)
}
