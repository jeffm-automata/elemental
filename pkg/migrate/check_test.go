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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/migrate"
)

var _ = Describe("Migration", Label("migrate"), func() {
	Describe("check", func() {
		It("passes a pristine Elemental 1 disk and plans EFI and SYSTEM in place of COS_RECOVERY", func() {
			r := check()
			Expect(failed(r)).To(BeEmpty())
			Expect(r.Pass).To(BeTrue())
			Expect(r.Mode).To(Equal(migrate.ModeFirst))
			Expect(r.Plan).To(Equal(&migrate.Plan{
				Disk: "/dev/vda", RecoveryPath: "/dev/vda3", RecoveryNumber: 3,
				RecoveryStart: recStart, RecoverySectors: recSectors,
				EFIStart: recStart, EFIEnd: recStart + 1024*2048 - 1,
				SystemNumber: 6, SystemStart: recStart + 1024*2048, SystemEnd: recStart + recSectors - 1,
			}))
			Expect(r.Plan.EFIMiB()).To(BeEquivalentTo(1024))
			Expect(r.Plan.SystemMiB()).To(BeEquivalentTo(7168))
			Expect(r.Facts.State.Path).To(Equal("/dev/vda4"))
			Expect(r.Facts.SecureBoot).To(Equal(migrate.SecureBootDisabled))
			Expect(result(r, "secure-boot").Result).To(Equal(migrate.ResultInfo))
			Expect(result(r, "esp-space").Message).To(ContainSubstring("holds 7 sets"))
			Expect(changes()).To(BeEmpty())
		})

		DescribeTable("refuses what the migration cannot handle, before anything changes",
			func(setup func(), id, message string) {
				setup()
				r := check()
				Expect(r.Pass).To(BeFalse())
				Expect(failed(r)).To(ContainElement(id))
				Expect(result(r, id).Message).To(ContainSubstring(message))
				Expect(r.Plan).To(BeNil())
				Expect(changes()).To(BeEmpty())
			},
			Entry("BIOS boot", func() { Expect(tfs.RemoveAll("/sys/firmware/efi")).To(Succeed()) },
				"uefi", "not booted in UEFI mode"),
			Entry("an unknown system", func() { write("/proc/cmdline", "root=/dev/sda2") },
				"host", "cannot tell the OS of this host"),
			Entry("no COS_RECOVERY", func() { disk.kernel[2].label = "" }, "layout", "COS_RECOVERY or COS_STATE not found"),
			Entry("no COS_STATE", func() { disk.kernel[3].label = "" }, "layout", "COS_RECOVERY or COS_STATE not found"),
			Entry("COS_STATE on another disk", func() {
				disk.kernel[3].disk = "vdb"
			}, "same-disk", "on different disks"),
			Entry("MBR", func() { disk.ptType = "dos" }, "gpt", "/dev/vda is not GPT"),
			Entry("4K sectors", func() { write("/sys/class/block/vda/queue/logical_block_size", "4096") },
				"sector-size", "only 512-byte logical sectors"),
			Entry("COS_RECOVERY mounted", func() { disk.kernel[2].mounts = []string{"/run/cos/recovery"} },
				"recovery-unmounted", "COS_RECOVERY is mounted"),
			Entry("booted from the recovery image",
				func() { write("/proc/cmdline", "root=LABEL=COS_RECOVERY cos-img/filename=/cOS/recovery.img") },
				"not-recovery", "booted from the recovery image"),
			Entry("unreadable geometry", func() { Expect(tfs.Remove("/sys/class/block/vda3/start")).To(Succeed()) },
				"geometry", "unreadable"),
			Entry("a gap between COS_RECOVERY and COS_STATE", func() {
				write("/sys/class/block/vda4/start", fmt.Sprint(recStart+recSectors+2048))
			}, "adjacent", "COS_STATE does not directly follow COS_RECOVERY"),
			Entry("a small COS_RECOVERY", func() {
				write("/sys/class/block/vda3/size", fmt.Sprint(4096*2048))
				write("/sys/class/block/vda4/start", fmt.Sprint(recStart+4096*2048))
			}, "recovery-size", "COS_RECOVERY has 4096 MiB; EFI (1024 MiB) and SYSTEM (at least 7168 MiB) need 8192 MiB"),
			Entry("no COS_OEM", func() { disk.kernel[1].label = "" }, "oem-persistent", "COS_OEM or COS_PERSISTENT not found"),
			Entry("no COS_PERSISTENT", func() { disk.kernel[4].label = "" }, "oem-persistent", "not found"),
			Entry("a missing tool", func() { missing = []string{"sgdisk", "mkfs.btrfs"} },
				"tools", "tools missing on the host: sgdisk mkfs.btrfs"),
			Entry("a refused unit enabled", func() {
				cfg.RefuseEnabledUnits = []migrate.UnitRefusal{{Unit: "multipathd.service", Reason: "multipath is not carried"}}
				enabled = []string{"multipathd.service"}
			}, "unit:multipathd.service", "multipathd.service is enabled: multipath is not carried"),
			Entry("an ESP too small for two boot sets", func() { cfg.ESPSizeMiB = 256 },
				"esp-space", "an ESP of 256 MiB holds 1 sets"),
		)

		It("passes a refused unit that is not enabled and an integrator's extra tools", func() {
			cfg.RefuseEnabledUnits = []migrate.UnitRefusal{{Unit: "multipathd.service"}}
			cfg.RequiredTools = append(slices.Clone(cfg.RequiredTools), "curl")
			r := check()
			Expect(r.Pass).To(BeTrue())
			Expect(result(r, "unit:multipathd.service").Result).To(Equal(migrate.ResultPass))
			Expect(runner.IncludesCmds([][]string{{"systemctl", "is-enabled", "multipathd.service"}})).To(Succeed())
		})
		It("reports Secure Boot without refusing it", func() {
			write(secureVar, "\x06\x00\x00\x00\x01")
			r := check()
			Expect(r.Pass).To(BeTrue())
			Expect(r.Facts.SecureBoot).To(Equal(migrate.SecureBootEnabled))
			Expect(result(r, "secure-boot").Message).To(ContainSubstring("chainload"))
		})
		It("refuses a host that runs Elemental 3", func() {
			write("/proc/cmdline", e3Cmdline)
			r := check()
			Expect(r.Mode).To(Equal(migrate.ModeConverted))
			Expect(failed(r)).To(Equal([]string{"host"}))
		})
		It("judges facts gathered elsewhere the same way", func() {
			r := check()
			data, err := json.Marshal(r.Facts)
			Expect(err).NotTo(HaveOccurred())
			f := &migrate.Facts{}
			Expect(json.Unmarshal(data, f)).To(Succeed())
			again := migrate.Evaluate(f, cfg)
			Expect(again.Checks).To(Equal(r.Checks))
			Expect(again.Plan).To(Equal(r.Plan))
			Expect(again.Pass).To(BeTrue())
		})
	})

	Describe("configuration", func() {
		It("has defaults for a plain Elemental 1 system", func() {
			c, err := migrate.LoadConfig(tfs, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(c).To(Equal(migrate.DefaultConfig()))
			Expect(c.RefuseEnabledUnits).To(BeEmpty())
		})
		It("reads an integrator's settings over the defaults", func() {
			write("/etc/migrate.yaml", "legacyStateFile: /usr/local/e3-migration/state\n"+
				"refuseEnabledUnits:\n- unit: multipathd.service\n  reason: external storage\n")
			c, err := migrate.LoadConfig(tfs, "/etc/migrate.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(c.LegacyStateFile).To(Equal(legacyFile))
			Expect(c.RefuseEnabledUnits).To(Equal([]migrate.UnitRefusal{{Unit: "multipathd.service", Reason: "external storage"}}))
			Expect(c.ESPSizeMiB).To(BeEquivalentTo(1024))
		})
		It("fails for a missing file and unusable settings", func() {
			_, err := migrate.LoadConfig(tfs, "/etc/none.yaml")
			Expect(err).To(MatchError(ContainSubstring("not found")))
			write("/etc/bad.yaml", "espSizeMiB: 0\n")
			_, err = migrate.LoadConfig(tfs, "/etc/bad.yaml")
			Expect(err).To(MatchError(ContainSubstring("must be positive")))
			write("/etc/bad.yaml", "refuseEnabledUnits:\n- reason: x\n")
			_, err = migrate.LoadConfig(tfs, "/etc/bad.yaml")
			Expect(err).To(MatchError(ContainSubstring("has no name")))
			write("/etc/bad.yaml", "stateDir: ''\n")
			_, err = migrate.LoadConfig(tfs, "/etc/bad.yaml")
			Expect(err).To(MatchError(ContainSubstring("state directory")))
		})
	})
})
