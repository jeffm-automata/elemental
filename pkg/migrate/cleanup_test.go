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
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/migrate"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
)

const (
	cosGrub       = "/run/elemental-migrate/cos-grub"
	cosGrubBoot   = cosGrub + "/EFI/BOOT/grub.cfg"
	cosGrubElem   = cosGrub + "/EFI/ELEMENTAL/grub.cfg"
	cosGrubCfg    = "search --no-floppy --label --set=root COS_STATE\nset prefix=($root)/grub2\nconfigfile ($root)/grub2/grub.cfg\n"
	newLoader     = "/boot/EFI/ELEMENTAL/bootx64.efi"
	bootRecord    = migrate.BootRecordDir + "/boots"
	recordUnit    = "/etc/systemd/system/" + migrate.BootRecordUnit
	recordLink    = "/etc/systemd/system/multi-user.target.wants/" + migrate.BootRecordUnit
	recordScript  = "/etc/elemental-migrate/boot-record.sh"
	cleanupDir    = stateDir + "/manifest/cleanup"
	systemGUID    = "6E1C2F4A-0D3B-4C8E-9F11-0123456789AB"
	systemType    = "4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709"
	sysFirst      = 2361344
	sysLast       = 17041407
	stateFirst    = 17041408
	stateLast     = 79955967
	persistentRef = 79955968
)

// convertedSystem is a host the migration converted and confirmed: the new system runs from SYSTEM (partition 6,
// in COS_RECOVERY's old place), COS_STATE (partition 4) directly follows it, and COS_GRUB still loads COS_STATE's
// configuration, whose default is the new system.
func convertedSystem() {
	bootNew("boot-n0")
	disk.kernel = nil
	disk.table = []*fakePart{
		{num: 1, start: 2048, size: 131072, name: "efi", label: "COS_GRUB", fsType: "vfat"},
		{num: 2, start: 133120, size: 131072, name: "oem", label: "COS_OEM", fsType: "ext4", mounts: []string{"/oem"}},
		{num: 3, start: 264192, size: 1024 * 2048, name: "EFI", label: "EFI", fsType: "vfat", mounts: []string{"/boot"}},
		{num: 4, start: stateFirst, size: stateLast - stateFirst + 1, name: "state", label: "COS_STATE", fsType: "ext4"},
		{num: 5, start: persistentRef, size: 61440 * 2048, name: "persistent", label: "COS_PERSISTENT", fsType: "ext4",
			mounts: []string{"/usr/local"}},
		{num: 6, start: sysFirst, size: sysLast - sysFirst + 1, name: "SYSTEM", label: "SYSTEM", fsType: "btrfs",
			mounts: []string{"/", "/var", "/etc"}},
	}
	disk.sync()
	disk.idsOf(6).typ, disk.idsOf(6).guid = systemType, systemGUID
	disk.idsOf(4).typ, disk.idsOf(4).guid = "0FC63DAF-8483-4772-8E79-3D69D8477DE4", "A1B2C3D4-0000-1111-2222-333344445555"
	disk.mountTable = []fakeMount{
		{"/", "/dev/vda6[/@/.snapshots/1/snapshot]", "btrfs", "ro,relatime,subvol=/@/.snapshots/1/snapshot"},
		{"/var", "/dev/vda6[/@/var]", "btrfs", "rw,relatime,subvol=/@/var"},
		{"/etc", "/dev/vda6[/@/etc]", "btrfs", "rw,relatime,subvol=/@/etc"},
		{"/usr/local", "/dev/vda5", "ext4", "rw,relatime"},
	}
	write(stateFile, `{"phase":"confirmed","trialSnapshot":1}`)
	write(newLoader, "shim")
	write(cosGrubBoot, cosGrubCfg)
	write(cosGrubElem, cosGrubCfg)
	write(cosGrub+"/EFI/BOOT/bootx64.efi", "old shim")
	write(oldGrubEnv, "saved_entry=e3m\n")
	runner.ClearCmds()
}

func setState(mod func(st *migrate.State)) {
	st := readState()
	mod(&st)
	data, _ := json.Marshal(st)
	write(stateFile, string(data))
}

func cleanupPrepare() *migrate.CleanupPrepareResult {
	res, err := m().CleanupPrepare(true, false)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return res
}

// bootTimes reboots the new system n times through the stub, each boot recorded.
func bootTimes(n int) {
	for i := range n {
		bootNew(fmt.Sprintf("boot-n%d", i+1))
		ExpectWithOffset(1, m().RecordBoot()).To(Succeed())
	}
}

func cleanupCheck(flag bool) *migrate.CleanupReport {
	r, err := m().CleanupCheck(flag)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return r
}

func cleanupFailed(r *migrate.CleanupReport) []string {
	var ids []string
	for _, c := range r.Checks {
		if c.Result == migrate.ResultFail {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// diskChanges lists the commands of the cleanup that change a disk or a filesystem's size.
func diskChanges() [][]string {
	var out [][]string
	for _, c := range runner.GetCmds() {
		switch c[0] {
		case "wipefs", "btrfs":
			out = append(out, c)
		case "sgdisk":
			if !strings.HasPrefix(c[1], "--backup=") {
				out = append(out, c)
			}
		}
	}
	return out
}

func noMounts() {
	mounts, err := mounter.List()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, mounts).To(BeEmpty())
}

var _ = Describe("Cleanup", Label("migrate", "cleanup"), func() {
	BeforeEach(func() {
		cfg.OEMMountPoint = "/oem"
		convertedSystem()
	})

	Describe("prepare", func() {
		It("makes COS_GRUB boot the new system directly, keeps the old files and has the boots recorded", func() {
			res := cleanupPrepare()
			Expect(res.Stubs).To(Equal([]string{"EFI/BOOT/grub.cfg", "EFI/ELEMENTAL/grub.cfg"}))
			Expect(res.MinBoots).To(BeEquivalentTo(2))
			for _, f := range []string{cosGrubBoot, cosGrubElem} {
				stub := read(f)
				Expect(strings.SplitN(stub, "\n", 2)[0]).To(HavePrefix("# elemental3ctl migrate cleanup prepare"))
				Expect(stub).To(ContainSubstring("\nsearch --no-floppy --label --set=e3esp EFI\nchainloader ($e3esp)/EFI/ELEMENTAL/bootx64.efi\nboot\n"))
				// a failed chainload falls back to COS_STATE's configuration, whose default is then the old system
				Expect(stub).To(HaveSuffix("search --no-floppy --label --set=root COS_STATE\nset prefix=($root)/grub2\nconfigfile ($root)/grub2/grub.cfg\n"))
				Expect(stub).To(ContainSubstring(cleanupDir + "/cos-grub"))
			}
			Expect(read(cleanupDir + "/cos-grub/EFI/BOOT/grub.cfg")).To(Equal(cosGrubCfg))
			Expect(read(cleanupDir + "/cos-grub/EFI/ELEMENTAL/grub.cfg")).To(Equal(cosGrubCfg))
			Expect(read(cosGrub + "/EFI/BOOT/bootx64.efi")).To(Equal("old shim"))
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("saved_entry"))

			Expect(read(recordUnit)).To(ContainSubstring("\nExecStart=/bin/sh " + recordScript + "\n"))
			Expect(read(recordUnit)).To(ContainSubstring("\nType=oneshot\n"))
			Expect(read(recordUnit)).To(ContainSubstring("\nWantedBy=multi-user.target\n"))
			link, err := tfs.Readlink(recordLink)
			Expect(err).NotTo(HaveOccurred())
			Expect(link).To(Equal("../" + migrate.BootRecordUnit))
			Expect(mode(recordScript).Perm()).To(BeEquivalentTo(0o755))
			script := read(recordScript)
			Expect(script).To(HavePrefix("#!/bin/sh\n"))
			Expect(script).To(ContainSubstring("dir=" + migrate.BootRecordDir + "\n"))
			Expect(script).To(ContainSubstring(`grep -qs "^boot $b " "$dir/boots" || echo "boot $b ${snap:--} $(date -u +%FT%TZ)" >> "$dir/boots"`))
			Expect(read(bootRecord)).To(Equal("prepared boot-n0 2026-12-21T10:00:00Z\n"))

			st := readState()
			Expect(st.Cleanup).To(Equal(migrate.CleanupPrepared))
			Expect(st.CleanupPrepBoot).To(Equal("boot-n0"))
			Expect(st.Phase).To(Equal(migrate.PhaseConfirmed))
			Expect(diskChanges()).To(BeEmpty())
			noMounts()
		})
		It("replaces each grub.cfg of COS_GRUB as a whole and durably before the next, the other one untouched on disk", func() {
			// at every sync on COS_GRUB, at most one of its two boot paths differs from what it was: the other is whole
			onSync = func(call string) {
				if !strings.HasPrefix(call, "fs "+cosGrub+"/") {
					return
				}
				unchanged := 0
				for _, f := range []string{cosGrubBoot, cosGrubElem} {
					if read(f) == cosGrubCfg {
						unchanged++
					}
				}
				stubs := 0
				for _, f := range []string{cosGrubBoot, cosGrubElem} {
					if strings.HasPrefix(read(f), "# elemental3ctl migrate cleanup prepare") {
						stubs++
					}
				}
				Expect(unchanged + stubs).To(Equal(2), call)
			}
			cleanupPrepare()
			var grubSyncs []string
			for _, c := range syncs {
				if strings.HasPrefix(c, "fs "+cosGrub) {
					grubSyncs = append(grubSyncs, c)
				}
			}
			// per file: the new file before the rename, the file after it, after the replaced one is let go; then
			// COS_GRUB before it is unmounted
			Expect(grubSyncs).To(Equal([]string{
				"fs " + cosGrubBoot + ".new", "fs " + cosGrubBoot, "fs " + cosGrubBoot,
				"fs " + cosGrubElem + ".new", "fs " + cosGrubElem, "fs " + cosGrubElem,
				"fs " + cosGrub,
			}))
			// the copy that cleanup revert restores from is durable before the first file is replaced
			Expect(slices.Index(syncs, "fs "+cfg.StateDir)).To(BeNumerically("<", slices.Index(syncs, "fs "+cosGrubBoot+".new")))
			for _, f := range []string{cosGrubBoot, cosGrubElem} {
				_, err := tfs.Stat(f + ".new")
				Expect(err).To(HaveOccurred())
			}
		})
		It("tries the new ESP's second boot path before the old system's configuration", func() {
			cleanupPrepare()
			stub := read(cosGrubBoot)
			first := strings.Index(stub, "chainloader ($e3esp)/EFI/ELEMENTAL/bootx64.efi\nboot\n")
			second := strings.Index(stub, "chainloader ($e3esp)/EFI/BOOT/bootx64.efi\nboot\n")
			old := strings.Index(stub, "configfile ($root)/grub2/grub.cfg")
			Expect(first).To(BeNumerically(">", 0))
			Expect(second).To(BeNumerically(">", first))
			Expect(old).To(BeNumerically(">", second))
		})
		It("can be run again: the stubs stay, the first copies are kept, the count starts again", func() {
			cleanupPrepare()
			bootTimes(1)
			cleanupPrepare()
			Expect(read(cleanupDir + "/cos-grub/EFI/BOOT/grub.cfg")).To(Equal(cosGrubCfg))
			Expect(strings.Count(read(bootRecord), "prepared ")).To(Equal(2))
			Expect(cleanupCheck(true).Facts.Boots).To(Equal(0))
		})
		It("changes nothing on a dry run and says which files it would replace", func() {
			res, err := m().CleanupPrepare(true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DryRun).To(BeTrue())
			Expect(res.Stubs).To(ConsistOf("EFI/BOOT/grub.cfg", "EFI/ELEMENTAL/grub.cfg"))
			Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
			Expect(exists(recordUnit)).To(BeFalse())
			Expect(readState().Cleanup).To(BeEmpty())
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
			noMounts()
		})
		DescribeTable("refuses, changing nothing",
			func(setup func(), msg string) {
				setup()
				before, _ := tfs.ReadFile(stateFile)
				_, err := m().CleanupPrepare(true, false)
				Expect(err).To(MatchError(ContainSubstring(msg)))
				after, _ := tfs.ReadFile(stateFile)
				Expect(after).To(Equal(before))
				Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
				Expect(exists(recordUnit)).To(BeFalse())
				Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
				noMounts()
			},
			Entry("on the old system", func() { bootOld("boot-o") }, "cleanup prepare runs on the new system; this host is elemental1"),
			Entry("before the confirm", func() { setState(func(st *migrate.State) { st.Phase = migrate.PhaseArmed }) },
				"the migration is not confirmed (phase armed)"),
			Entry("after a rollback", func() { setState(func(st *migrate.State) { st.Phase = migrate.PhaseRolledBack }) },
				"the migration is not confirmed (phase rolled-back)"),
			Entry("without the tool's state (a host the earlier script converted)", func() {
				Expect(tfs.Remove(stateFile)).To(Succeed())
				write(legacyFile, "phase=confirmed\n")
				cfg.LegacyStateFile = legacyFile
			}, "no migration recorded by this tool"),
			Entry("once cleanup run started", func() { setState(func(st *migrate.State) { st.Cleanup = migrate.CleanupRemoving }) },
				"cleanup run has started (cleanup removing)"),
			Entry("while an upgrade's trial boot is pending", func() { write("/var/lib/elemental/boot-assessment/bin/elemental3ctl", "copy") },
				"a trial boot of an upgrade is pending"),
			Entry("when the new ESP has no boot loader", func() { Expect(tfs.Remove(newLoader)).To(Succeed()) },
				"the new ESP has no /boot/EFI/ELEMENTAL/bootx64.efi"),
			Entry("without COS_STATE", func() { disk.byPath("/dev/vda4").label = "" }, "COS_STATE not found: nothing to prepare for"),
			Entry("without COS_GRUB", func() { disk.byPath("/dev/vda1").label = "" }, "COS_GRUB not found"),
			Entry("when COS_GRUB is mounted", func() { disk.byPath("/dev/vda1").mounts = []string{"/mnt"} }, "COS_GRUB is mounted at /mnt"),
			Entry("when COS_OEM is not mounted", func() { disk.byPath("/dev/vda2").mounts = nil }, "COS_OEM is not mounted"),
		)
		It("refuses, changing nothing, when no grub.cfg of COS_GRUB loads COS_STATE", func() {
			write(cosGrubBoot, "configfile /EFI/other.cfg\n")
			write(cosGrubElem, "configfile /EFI/other.cfg\n")
			before := read(stateFile)
			_, err := m().CleanupPrepare(true, false)
			Expect(err).To(MatchError(ContainSubstring("no grub.cfg on COS_GRUB loads COS_STATE: not the layout cleanup prepare knows (nothing changed)")))
			Expect(read(stateFile)).To(Equal(before))
			Expect(read(cosGrubBoot)).To(Equal("configfile /EFI/other.cfg\n"))
			Expect(exists(recordUnit)).To(BeFalse())
			noMounts()
		})
		It("refuses without the operator's flag", func() {
			_, err := m().CleanupPrepare(false, false)
			Expect(err).To(MatchError(ContainSubstring("needs --rollback-window-closed")))
			Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
		})
		It("leaves the phase preparing when a stub cannot be written, which revert undoes", func() {
			Expect(tfs.Chmod(cosGrub+"/EFI/ELEMENTAL", 0o555)).To(Succeed())
			_, err := m().CleanupPrepare(true, false)
			Expect(tfs.Chmod(cosGrub+"/EFI/ELEMENTAL", 0o755)).To(Succeed())
			if err == nil {
				Skip("the test runs as root: the directory stays writable")
			}
			Expect(readState().Cleanup).To(Equal(migrate.CleanupPreparing))
			noMounts()
			Expect(m().CheckTrialStep("rollback")).To(MatchError(ContainSubstring("there is no way back")))
			Expect(m().CleanupRevert()).To(Succeed())
			Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
			Expect(readState().Cleanup).To(Equal(migrate.CleanupReverted))
		})
	})

	Describe("boot record", func() {
		It("records each boot of the new system once", func() {
			cleanupPrepare()
			bootTimes(2)
			Expect(m().RecordBoot()).To(Succeed())
			Expect(read(bootRecord)).To(Equal("prepared boot-n0 2026-12-21T10:00:00Z\n" +
				"boot boot-n1 1 2026-12-21T10:00:00Z\nboot boot-n2 1 2026-12-21T10:00:00Z\n"))
			Expect(cleanupCheck(true).Facts.Boots).To(Equal(2))
		})
		It("does not count the boot that prepared, nor boots before the last prepare", func() {
			write(bootRecord, "boot boot-x 1 t\nprepared boot-n0 t\nboot boot-n0 1 t\nboot boot-y 1 t\n")
			setState(func(st *migrate.State) { st.Cleanup, st.CleanupPrepBoot = migrate.CleanupPrepared, "boot-n0" })
			Expect(cleanupCheck(true).Facts.Boots).To(Equal(1))
		})
		It("runs on the new system only", func() {
			bootOld("boot-o")
			Expect(m().RecordBoot()).To(MatchError(ContainSubstring("this host is elemental1")))
		})
	})

	Describe("revert", func() {
		It("puts COS_GRUB's files back, makes the new system the default again and stops the boot record", func() {
			cleanupPrepare()
			Expect(m().CleanupRevert()).To(Succeed())
			Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
			Expect(read(cosGrubElem)).To(Equal(cosGrubCfg))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
			Expect(exists(recordUnit)).To(BeFalse())
			Expect(exists(recordLink)).To(BeFalse())
			Expect(readState().Cleanup).To(Equal(migrate.CleanupReverted))
			noMounts()
			Expect(m().CleanupRevert()).To(Succeed())
			// the old system can be made the default again
			Expect(m().CheckTrialStep("rollback")).To(Succeed())
			// and a new prepare starts from the reverted files
			cleanupPrepare()
			Expect(readState().Cleanup).To(Equal(migrate.CleanupPrepared))
		})
		It("also runs on the old system (after a failed chainload booted it)", func() {
			cleanupPrepare()
			bootOld("boot-o")
			Expect(m().CleanupRevert()).To(Succeed())
			Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
		})
		DescribeTable("refuses",
			func(cleanup, msg string) {
				setState(func(st *migrate.State) { st.Cleanup = cleanup })
				Expect(m().CleanupRevert()).To(MatchError(ContainSubstring(msg)))
				Expect(read(cosGrubBoot)).To(Equal(cosGrubCfg))
			},
			Entry("before prepare", "", "cleanup revert works between cleanup prepare and cleanup run (cleanup '')"),
			Entry("once run started", migrate.CleanupRemoving, "(cleanup 'removing')"),
			Entry("once the table is written", migrate.CleanupGPTWritten, "(cleanup 'gpt-written')"),
			Entry("once done", migrate.CleanupDone, "(cleanup 'done')"),
		)
	})

	Describe("check", func() {
		It("passes after prepare and the boots, with the plan, and changes nothing", func() {
			cleanupPrepare()
			bootTimes(2)
			runner.ClearCmds()
			r := cleanupCheck(true)
			Expect(cleanupFailed(r)).To(BeEmpty())
			Expect(r.Pass).To(BeTrue())
			Expect(r.Mode).To(Equal(migrate.CleanupModeRemove))
			Expect(r.Plan).To(Equal(&migrate.CleanupPlan{Disk: "/dev/vda", StateDev: "/dev/vda4", StateNumber: 4,
				StateFirst: stateFirst, StateLast: stateLast, SystemDev: "/dev/vda6", SystemNumber: 6, SystemFirst: sysFirst,
				SystemLast: sysLast, SystemGUID: systemGUID, SystemType: systemType, SystemName: "SYSTEM"}))
			Expect(r.Plan.SystemMiB()).To(BeEquivalentTo(7168 + 30720))
			Expect(r.Plan.Summary()).To(Equal("COS_STATE (partition 4 of /dev/vda, sectors 17041408-79955967, 30720 MiB) " +
				"is wiped and deleted; SYSTEM (partition 6, sectors 2361344-17041407) is made again with the same start, GUID, " +
				"type and name up to sector 79955967 (37888 MiB) and its btrfs grown; no other partition is changed"))
			Expect(r.Facts.SystemEntry).To(Equal(&migrate.GPTEntry{Node: "/dev/vda6", First: sysFirst, Last: sysLast,
				Type: systemType, GUID: systemGUID, Name: "SYSTEM"}))
			Expect(r.Facts.NextFirst).To(BeEquivalentTo(persistentRef))
			Expect(r.Facts.StubsInPlace).To(Equal([]string{"EFI/BOOT/grub.cfg", "EFI/ELEMENTAL/grub.cfg"}))
			Expect(r.Facts.RootSource).To(Equal("/dev/vda6"))
			Expect(diskChanges()).To(BeEmpty())
			Expect(readState().CleanupPlan).To(BeNil())
			noMounts()
		})
		It("judges facts gathered elsewhere the same way", func() {
			cleanupPrepare()
			bootTimes(2)
			r := cleanupCheck(true)
			data, err := json.Marshal(r.Facts)
			Expect(err).NotTo(HaveOccurred())
			f := &migrate.CleanupFacts{}
			Expect(json.Unmarshal(data, f)).To(Succeed())
			again := migrate.EvaluateCleanup(f, 2)
			Expect(again.Checks).To(Equal(r.Checks))
			Expect(again.Plan).To(Equal(r.Plan))
			Expect(again.Mode).To(Equal(r.Mode))
			Expect(again.Pass).To(BeTrue())
		})
		DescribeTable("refuses with its own check",
			func(setup func(), id, msg string) {
				cleanupPrepare()
				bootTimes(2)
				setup()
				r := cleanupCheck(true)
				Expect(r.Pass).To(BeFalse())
				Expect(cleanupFailed(r)).To(ContainElement(id))
				Expect(r.Failures()).To(ContainElement(ContainSubstring(msg)))
			},
			Entry("on the old system", func() { bootOld("boot-o") }, "host", "this host does not run Elemental 3 (kind elemental1)"),
			Entry("not confirmed", func() { setState(func(st *migrate.State) { st.Phase = migrate.PhaseRolledBack }) },
				"confirmed", "the migration is not confirmed (phase rolled-back)"),
			Entry("a host only the earlier script recorded", func() {
				Expect(tfs.Remove(stateFile)).To(Succeed())
				write(legacyFile, "phase=confirmed\ncommit_phase=prepared\n")
				cfg.LegacyStateFile = legacyFile
			}, "source", "not recorded by this tool (source legacy)"),
			Entry("an upgrade's trial pending", func() { write("/var/lib/elemental/boot-assessment/bin/elemental3ctl", "copy") },
				"trial", "a trial boot of an upgrade is pending"),
			Entry("prepare reverted", func() { setState(func(st *migrate.State) { st.Cleanup = migrate.CleanupReverted }) },
				"prepared", "cleanup prepare has not run (cleanup 'reverted')"),
			Entry("too few boots", func() { cfg.CleanupMinBoots = 3 }, "boots", "2 boot(s) of the new system recorded since cleanup prepare; 3 needed"),
			Entry("a tool missing", func() { missing = []string{"btrfs"} }, "tools", "tools missing on the host: btrfs"),
			Entry("not GPT", func() { disk.ptType = "dos" }, "gpt", "/dev/vda is not GPT (dos)"),
			Entry("4096-byte sectors", func() { write("/sys/class/block/vda/queue/logical_block_size", "4096\n") },
				"sector-size", "logical sectors of 4096 bytes"),
			Entry("/ not on SYSTEM", func() { disk.mountTable[0].source = "/dev/vda5" }, "root", "/ is not the btrfs on SYSTEM"),
			Entry("SYSTEM's GUID unreadable", func() { disk.idsOf(6).guid = "" }, "system-entry", "SYSTEM's sectors or GUIDs are unreadable"),
			Entry("SYSTEM with attribute flags", func() { disk.idsOf(6).attrs = "RequiredPartition" }, "attrs",
				"SYSTEM has attribute flags 'RequiredPartition'"),
			Entry("a grub.cfg of COS_GRUB still loads COS_STATE", func() { write(cosGrubElem, cosGrubCfg) }, "stub",
				"COS_GRUB does not boot the new system without COS_STATE"),
			Entry("COS_GRUB mounted", func() { disk.byPath("/dev/vda1").mounts = []string{"/mnt"} }, "stub", "COS_GRUB is mounted at /mnt"),
			Entry("COS_STATE mounted", func() { disk.byPath("/dev/vda4").mounts = []string{"/mnt"} }, "state-unmounted", "COS_STATE is mounted"),
			Entry("COS_STATE not right after SYSTEM", func() {
				p := disk.byNum(disk.table, 6)
				p.size -= 2048
				disk.sync()
			}, "state-adjacent", "COS_STATE (sectors 17041408-79955967) does not directly follow SYSTEM (sectors 2361344-17039359)"),
			Entry("COS_STATE overlaps the next partition", func() {
				disk.byNum(disk.table, 4).size += 2048
				disk.sync()
			}, "state-next", "overlaps the partition starting at sector 79955968"),
			Entry("SYSTEM missing", func() {
				disk.byPath("/dev/vda6").label, disk.byPath("/dev/vda6").name, disk.byNum(disk.table, 6).name = "", "", ""
			}, "system", "SYSTEM not found"),
		)
		It("refuses without the operator's flag", func() {
			cleanupPrepare()
			bootTimes(2)
			r := cleanupCheck(false)
			Expect(cleanupFailed(r)).To(Equal([]string{"rollback-window"}))
		})
		It("refuses a layout it does not know: COS_STATE gone, SYSTEM not grown by a recorded plan", func() {
			cleanupPrepare()
			bootTimes(2)
			disk.table = slices.DeleteFunc(disk.table, func(p *fakePart) bool { return p.num == 4 })
			disk.sync()
			Expect(cleanupFailed(cleanupCheck(true))).To(Equal([]string{"layout"}))
		})
	})

	Describe("run", func() {
		BeforeEach(func() {
			cleanupPrepare()
			bootTimes(2)
			runner.ClearCmds()
		})
		It("removes COS_STATE and grows SYSTEM into its space, touching no other partition", func() {
			res, err := m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Mode).To(Equal(migrate.CleanupModeRemove))
			Expect(res.Cleanup).To(Equal(migrate.CleanupDone))
			Expect(res.Summary).To(HavePrefix("COS_STATE (partition 4 of /dev/vda"))
			Expect(runner.MatchMilestones([][]string{
				{"sgdisk", "--backup=" + cleanupDir + "/gpt-before.bin", "/dev/vda"},
				{"sfdisk", "-d", "/dev/vda"},
				{"wipefs", "-a", "--backup", "/dev/vda4"},
				{"sgdisk", "--delete=4", "--delete=6", fmt.Sprintf("--new=6:%d:%d", sysFirst, stateLast), "--typecode=6:" + systemType,
					"--change-name=6:SYSTEM", "--partition-guid=6:" + systemGUID, "/dev/vda"},
				{"partx", "-u", "/dev/vda"},
				{"btrfs", "filesystem", "resize", "max", "/var"},
			})).To(Succeed())
			Expect(diskChanges()).To(HaveLen(3))

			// the table: COS_STATE gone; SYSTEM with its start, GUID, type and name, ending where COS_STATE ended;
			// every other partition as it was
			Expect(disk.byNum(disk.table, 4)).To(BeNil())
			sys := disk.byNum(disk.table, 6)
			Expect(sys.start).To(BeEquivalentTo(sysFirst))
			Expect(sys.start + sys.size - 1).To(BeEquivalentTo(stateLast))
			Expect(sys.name).To(Equal("SYSTEM"))
			Expect(*disk.ids[6]).To(Equal(gptIDs{typ: systemType, guid: systemGUID}))
			for n, start := range map[uint64]uint64{1: 2048, 2: 133120, 3: 264192, 5: persistentRef} {
				Expect(disk.byNum(disk.table, n).start).To(Equal(start))
			}
			Expect(disk.byPath("/dev/vda6").label).To(Equal("SYSTEM"))

			st := readState()
			Expect(st.Cleanup).To(Equal(migrate.CleanupDone))
			Expect(st.CleanupPlan).To(Equal(res.Plan))
			Expect(exists(cleanupDir + "/cos-state")).To(BeTrue())
			Expect(exists(cleanupDir + "/sfdisk-before.txt")).To(BeTrue())
			Expect(status().Next).To(BeEmpty())
			noMounts()

			// done: nothing more to do, nothing changed
			runner.ClearCmds()
			res, err = m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Mode).To(Equal(migrate.CleanupModeDone))
			Expect(diskChanges()).To(BeEmpty())
			// and there is no way back
			Expect(m().CheckTrialStep("rollback")).To(MatchError(ContainSubstring("there is no way back")))
		})
		It("has wipefs keep its backup of COS_STATE's signatures in the manifest", func() {
			er := &envRunner{Runner: runner, env: map[string][]string{}}
			es, err := sys.NewSystem(sys.WithFS(tfs), sys.WithRunner(er), sys.WithLogger(log.New(log.WithDiscardAll())),
				sys.WithMounter(mounter), sys.WithSyscall(&sysmock.Syscall{}))
			Expect(err).NotTo(HaveOccurred())
			_, err = migrate.New(es, cfg, migrate.WithClock(func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }),
				migrate.WithLookPath(func(name string) (string, error) { return "/usr/sbin/" + name, nil })).CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(er.env["wipefs"]).To(Equal([]string{"HOME=" + cleanupDir}))
		})
		It("says why wipefs failed: what it printed on its standard error", func() {
			disk.fail["wipefs"] = failedCommand("wipefs: error: /dev/vda4: probing initialization failed: Device or resource busy")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("wipefs of /dev/vda4 failed (cleanup removing; run cleanup run again): exit status 1: " +
				"wipefs: error: /dev/vda4: probing initialization failed: Device or resource busy")))
		})
		It("records the plan before its first change", func() {
			disk.fail["wipefs"] = fmt.Errorf("device busy")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("wipefs of /dev/vda4 failed (cleanup removing; run cleanup run again)")))
			st := readState()
			Expect(st.Cleanup).To(Equal(migrate.CleanupRemoving))
			Expect(st.CleanupPlan.StateNumber).To(BeEquivalentTo(4))
			Expect(disk.byNum(disk.table, 4)).NotTo(BeNil())
			Expect(m().CleanupRevert()).To(MatchError(ContainSubstring("cleanup 'removing'")))

			_, err = m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(readState().Cleanup).To(Equal(migrate.CleanupDone))
		})
		It("resumes from the table on disk after the table write, once COS_STATE's label is wiped", func() {
			disk.fail["sgdisk --delete"] = fmt.Errorf("could not write")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("writing the partition table failed (cleanup removing")))
			Expect(disk.byPath("/dev/vda4").label).To(BeEmpty())
			r := cleanupCheck(true)
			Expect(r.Pass).To(BeTrue())
			Expect(r.Mode).To(Equal(migrate.CleanupModeRemove))
			_, err = m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(disk.byNum(disk.table, 4)).To(BeNil())
		})
		It("asks for a reboot when the kernel keeps SYSTEM's old size, and grows after it", func() {
			disk.partxKeeps = []uint64{6}
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("the kernel still has the old size of SYSTEM (14680064 sectors, want 77594624)")))
			Expect(err).To(MatchError(ContainSubstring("reboot the host, then run cleanup run again")))
			Expect(readState().Cleanup).To(Equal(migrate.CleanupGPTWritten))
			Expect(diskChanges()).NotTo(ContainElement(HaveExactElements("btrfs", "filesystem", "resize", "max", "/var")))

			// the reboot: the kernel reads the table
			disk.partxKeeps = nil
			disk.sync()
			bootNew("boot-n3")
			r := cleanupCheck(true)
			Expect(r.Mode).To(Equal(migrate.CleanupModeGrow))
			Expect(r.Pass).To(BeTrue())
			runner.ClearCmds()
			res, err := m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Mode).To(Equal(migrate.CleanupModeGrow))
			Expect(diskChanges()).To(Equal([][]string{{"btrfs", "filesystem", "resize", "max", "/var"}}))
			Expect(readState().Cleanup).To(Equal(migrate.CleanupDone))
		})
		It("finishes the grow when it failed", func() {
			disk.fail["btrfs"] = fmt.Errorf("resize failed")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("growing the btrfs of /dev/vda6 through /var failed (cleanup gpt-written")))
			_, err = m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(readState().Cleanup).To(Equal(migrate.CleanupDone))
		})
		It("fails without a writable mount of SYSTEM to grow through", func() {
			disk.mountTable = disk.mountTable[:1]
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("no writable mount of /dev/vda6 found")))
			Expect(readState().Cleanup).To(Equal(migrate.CleanupGPTWritten))
		})
		It("changes nothing on a dry run and states the plan", func() {
			res, err := m().CleanupRun(true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DryRun).To(BeTrue())
			Expect(res.Summary).To(ContainSubstring("no other partition is changed"))
			Expect(diskChanges()).To(BeEmpty())
			Expect(readState().Cleanup).To(Equal(migrate.CleanupPrepared))
			Expect(readState().CleanupPlan).To(BeNil())
		})
		It("refuses, changing nothing, when a check fails", func() {
			_, err := m().CleanupRun(false, false)
			Expect(err).To(MatchError(ContainSubstring("cleanup refused (nothing was changed): the rollback window is not declared closed")))
			Expect(diskChanges()).To(BeEmpty())
			Expect(readState().Cleanup).To(Equal(migrate.CleanupPrepared))
			Expect(exists(cleanupDir + "/gpt-before.bin")).To(BeFalse())
		})
		It("refuses to delete a partition that is not the one planned", func() {
			disk.fail["wipefs"] = fmt.Errorf("device busy")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(HaveOccurred())
			// COS_STATE's place now holds another partition (someone repartitioned by hand)
			p := disk.byNum(disk.table, 4)
			p.start += 2048
			p.size -= 2048
			disk.sync()
			runner.ClearCmds()
			_, err = m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("cleanup refused (nothing was changed)")))
			Expect(diskChanges()).To(BeEmpty())
		})
		It("refuses when the partition at the planned start no longer ends where the plan says", func() {
			disk.fail["wipefs"] = fmt.Errorf("device busy")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(HaveOccurred())
			disk.byNum(disk.table, 4).size -= 2048
			disk.sync()
			runner.ClearCmds()
			r := cleanupCheck(true)
			Expect(cleanupFailed(r)).To(Equal([]string{"state-plan"}))
			_, err = m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("refusing to delete a partition that was not planned")))
			Expect(diskChanges()).To(BeEmpty())
		})
		It("refuses to wipe a device that is no longer the planned partition", func() {
			disk.fail["wipefs"] = fmt.Errorf("device busy")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(HaveOccurred())
			setState(func(st *migrate.State) { st.CleanupPlan.StateNumber = 7 })
			runner.ClearCmds()
			_, err = m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("refusing to wipe it")))
			Expect(diskChanges()).To(BeEmpty())
		})
	})

	Describe("boot record after the cleanup", func() {
		BeforeEach(func() {
			cleanupPrepare()
			bootTimes(2)
			runner.ClearCmds()
		})
		It("is disabled and removed when the cleanup is done; the record of the boots stays", func() {
			Expect(exists(recordLink)).To(BeTrue())
			records := read(bootRecord)
			_, err := m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(readState().Cleanup).To(Equal(migrate.CleanupDone))
			Expect(exists(recordLink)).To(BeFalse())
			Expect(exists(recordUnit)).To(BeFalse())
			Expect(exists(recordScript)).To(BeFalse())
			Expect(read(bootRecord)).To(Equal(records))
			r := cleanupCheck(false)
			Expect(r.Mode).To(Equal(migrate.CleanupModeDone))
			Expect(r.Facts.BootRecordEnabled).To(BeFalse())
			Expect(r.Checks).NotTo(ContainElement(HaveField("ID", "boot-record")))
			Expect(status().Next).To(BeEmpty())
			Expect(status().Cause).To(BeEmpty())
		})
		It("is disabled and removed when the cleanup finishes after a reboot for the kernel's view", func() {
			disk.partxKeeps = []uint64{6}
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("reboot the host, then run cleanup run again")))
			// not done yet: the unit still records boots
			Expect(exists(recordLink)).To(BeTrue())
			disk.partxKeeps = nil
			disk.sync()
			bootNew("boot-n3")
			_, err = m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(exists(recordLink)).To(BeFalse())
			Expect(exists(recordUnit)).To(BeFalse())
		})
		It("left by an earlier tool: check and status name it, check changes nothing, a later run removes it", func() {
			// the state an earlier tool left: cleanup done, the unit still enabled (L39 O1)
			_, err := m().CleanupRun(true, false)
			Expect(err).NotTo(HaveOccurred())
			write(recordScript, "#!/bin/sh\n")
			write(recordUnit, "[Unit]\n")
			Expect(tfs.Symlink("../"+migrate.BootRecordUnit, recordLink)).To(Succeed())

			r := cleanupCheck(false)
			Expect(r.Pass).To(BeTrue())
			Expect(r.Mode).To(Equal(migrate.CleanupModeDone))
			Expect(r.Facts.BootRecordEnabled).To(BeTrue())
			Expect(r.Checks).To(ContainElement(migrate.Check{ID: "boot-record", Result: migrate.ResultInfo,
				Message: "the cleanup is done, but the boot record unit " + migrate.BootRecordUnit +
					" is still installed: run cleanup run once more to remove it"}))
			Expect(exists(recordLink)).To(BeTrue())
			st := status()
			Expect(st.Next).To(Equal("cleanup"))
			Expect(st.Cause).To(ContainSubstring("is still installed: run cleanup run once more to remove it"))
			Expect(exists(recordLink)).To(BeTrue())

			// a dry run changes nothing
			_, err = m().CleanupRun(false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(exists(recordLink)).To(BeTrue())

			runner.ClearCmds()
			res, err := m().CleanupRun(false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Mode).To(Equal(migrate.CleanupModeDone))
			Expect(diskChanges()).To(BeEmpty())
			Expect(exists(recordLink)).To(BeFalse())
			Expect(exists(recordUnit)).To(BeFalse())
			Expect(exists(recordScript)).To(BeFalse())
			Expect(status().Next).To(BeEmpty())
			// and again: nothing to do
			_, err = m().CleanupRun(false, false)
			Expect(err).NotTo(HaveOccurred())
		})
		It("records the cleanup done when the unit cannot be removed, and a later run removes it", func() {
			// the link is a directory that is not empty: removing it fails
			Expect(tfs.Remove(recordLink)).To(Succeed())
			write(recordLink+"/x", "x")
			_, err := m().CleanupRun(true, false)
			Expect(err).To(MatchError(ContainSubstring("cleanup done (COS_STATE removed), but the boot record unit could not be removed")))
			Expect(err).To(MatchError(ContainSubstring("run cleanup run again")))
			Expect(readState().Cleanup).To(Equal(migrate.CleanupDone))
			Expect(disk.byNum(disk.table, 4)).To(BeNil())
			Expect(status().Next).To(Equal("cleanup"))

			_, err = m().CleanupRun(false, false)
			Expect(err).To(MatchError(ContainSubstring("the cleanup is done, but the boot record unit could not be removed")))
			Expect(tfs.RemoveAll(recordLink)).To(Succeed())
			runner.ClearCmds()
			_, err = m().CleanupRun(false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(diskChanges()).To(BeEmpty())
			Expect(exists(recordUnit)).To(BeFalse())
			Expect(status().Next).To(BeEmpty())
		})
	})

	Describe("configuration", func() {
		It("defaults to two boots and refuses none", func() {
			Expect(migrate.DefaultConfig().CleanupMinBoots).To(BeEquivalentTo(2))
			write("/etc/migrate.yaml", "cleanupMinBoots: 0\n")
			_, err := migrate.LoadConfig(tfs, "/etc/migrate.yaml")
			Expect(err).To(MatchError(ContainSubstring("cleanupMinBoots must be at least 1")))
		})
	})

	Describe("status", func() {
		It("names cleanup as the next step after the confirm and nothing once it is done", func() {
			Expect(status().Next).To(Equal("cleanup"))
			setState(func(st *migrate.State) { st.Cleanup = migrate.CleanupDone })
			Expect(status().Next).To(BeEmpty())
			Expect(status().Cleanup).To(Equal(migrate.CleanupDone))
		})
	})
})
