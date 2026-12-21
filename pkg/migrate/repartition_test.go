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

func readState() migrate.State {
	data, err := tfs.ReadFile(stateFile)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	st := migrate.State{}
	ExpectWithOffset(1, json.Unmarshal(data, &st)).To(Succeed())
	return st
}

var _ = Describe("Migration", Label("migrate"), func() {
	Describe("repartition", func() {
		It("changes nothing on a dry run", func() {
			res, err := m().Repartition(true)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DryRun).To(BeTrue())
			Expect(res.Plan.SystemStart).To(BeEquivalentTo(recStart + 1024*2048))
			Expect(changes()).To(BeEmpty())
			Expect(exists(stateFile)).To(BeFalse())
		})
		It("replaces COS_RECOVERY by EFI and SYSTEM, as the conversion script does", func() {
			res, err := m().Repartition(false)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.EFI).To(Equal("/dev/vda3"))
			Expect(res.System).To(Equal("/dev/vda6"))
			Expect(runner.MatchMilestones([][]string{
				{"sgdisk", "--backup=" + stateDir + "/manifest/gpt-before.bin", "/dev/vda"},
				{"sfdisk", "-d", "/dev/vda"},
				{"lsblk", "-o", "NAME,SIZE,FSTYPE,LABEL,PARTLABEL,PARTUUID,MOUNTPOINTS", "/dev/vda"},
				{"cp", "-a", "/oem", stateDir + "/manifest/oem-before"},
				{"sfdisk", "-J", "/dev/vda"},
				{"wipefs", "-a", "/dev/vda3"},
				{"sgdisk", "--delete=3", "--new=3:264192:2361343", "--typecode=3:ef00", "--change-name=3:EFI", "/dev/vda"},
				{"sgdisk", "--new=6:2361344:17041407", "--typecode=6:8304", "--change-name=6:SYSTEM", "/dev/vda"},
				{"partx", "-u", "/dev/vda"},
				{"wipefs", "-a", "/dev/vda3", "/dev/vda6"},
				{"mkfs.vfat", "-F", "32", "-n", "EFI", "/dev/vda3"},
				{"mkfs.btrfs", "-f", "-L", "SYSTEM", "/dev/vda6"},
			})).To(Succeed())
			Expect(disk.byPath("/dev/vda3")).To(Equal(&fakePart{num: 3, start: 264192, size: 1024 * 2048, name: "EFI", label: "EFI", fsType: "vfat"}))
			Expect(disk.byPath("/dev/vda6")).To(Equal(&fakePart{num: 6, start: 2361344, size: 7168 * 2048, name: "SYSTEM", label: "SYSTEM", fsType: "btrfs"}))
			Expect(disk.byPath("/dev/vda4").label).To(Equal("COS_STATE"))
			st := readState()
			Expect(st.Phase).To(Equal(migrate.PhaseRepartitioned))
			Expect(st.Pending).To(BeEmpty())
			Expect(st.Plan).To(Equal(res.Plan))
			for _, f := range []string{"gpt-before.bin", "sfdisk-before.txt", "lsblk-before.txt", "lsblk-after-repartition.txt"} {
				Expect(exists(stateDir+"/manifest/"+f)).To(BeTrue(), f)
			}
		})
		It("refuses, changing nothing, when the check refuses", func() {
			disk.ptType = "dos"
			_, err := m().Repartition(false)
			Expect(err).To(MatchError("the migration check refused this host (nothing was changed): /dev/vda is not GPT"))
			Expect(changes()).To(BeEmpty())
			Expect(exists(stateFile)).To(BeFalse())
		})
		DescribeTable("resumes from the table on disk after an interruption",
			func(failOn string, rewritesEFI bool) {
				disk.fail[failOn] = fmt.Errorf("power cut")
				_, err := m().Repartition(false)
				Expect(err).To(MatchError(ContainSubstring("power cut")))
				st := readState()
				Expect(st.Pending).To(Equal(migrate.StepRepartition))
				Expect(st.Plan).NotTo(BeNil())
				runner.ClearCmds()

				res, err := m().Repartition(false)
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Resumed).To(BeTrue())
				wroteEFI := slices.ContainsFunc(changes(), func(c []string) bool { return slices.Contains(c, "--change-name=3:EFI") })
				Expect(wroteEFI).To(Equal(rewritesEFI))
				Expect(slices.ContainsFunc(changes(), func(c []string) bool { return c[0] == "cp" })).To(BeFalse())
				Expect(disk.byPath("/dev/vda3").label).To(Equal("EFI"))
				Expect(disk.byPath("/dev/vda6").label).To(Equal("SYSTEM"))
				Expect(readState().Phase).To(Equal(migrate.PhaseRepartitioned))
				Expect(readState().Pending).To(BeEmpty())
			},
			Entry("before COS_RECOVERY was wiped", "wipefs -a /dev/vda3", true),
			Entry("before the EFI partition was written", "sgdisk --delete=3", true),
			Entry("before the SYSTEM partition was written", "sgdisk --new=6", false),
			Entry("before the kernel saw the new table", "partx", false),
			Entry("before the filesystems were made", "mkfs.vfat", false),
		)
		It("only makes the filesystems again on a retry", func() {
			_, err := m().Repartition(false)
			Expect(err).NotTo(HaveOccurred())
			runner.ClearCmds()
			res, err := m().Repartition(false)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Mode).To(Equal(migrate.ModeRetry))
			Expect(changes()).To(Equal([][]string{
				{"wipefs", "-a", "/dev/vda3", "/dev/vda6"},
				{"mkfs.vfat", "-F", "32", "-n", "EFI", "/dev/vda3"},
				{"mkfs.btrfs", "-f", "-L", "SYSTEM", "/dev/vda6"},
			}))
			Expect(readState().Phase).To(Equal(migrate.PhaseRepartitioned))
		})
		DescribeTable("refuses once the new system is installed",
			func(state, legacy string) {
				if state != "" {
					write(stateFile, state)
				}
				if legacy != "" {
					cfg.LegacyStateFile = legacyFile
					write(legacyFile, legacy)
				}
				_, err := m().Repartition(false)
				Expect(err).To(MatchError(ContainSubstring("would erase the installed system")))
				Expect(changes()).To(BeEmpty())
			},
			Entry("installed", `{"phase":"installed"}`, ""),
			Entry("armed", `{"phase":"armed"}`, ""),
			Entry("confirmed", `{"phase":"confirmed"}`, ""),
			Entry("armed by the earlier script", "", "phase=armed\n"),
			Entry("confirmed by the earlier script", "", "phase=confirmed\n"),
		)
		It("runs again after an undo", func() {
			write(stateFile, `{"phase":"undone"}`)
			_, err := m().Repartition(false)
			Expect(err).NotTo(HaveOccurred())
			Expect(readState().Phase).To(Equal(migrate.PhaseRepartitioned))
		})
		It("checks a retry when EFI and SYSTEM exist and are not mounted", func() {
			Expect(m().Repartition(false)).NotTo(BeNil())
			r := check()
			Expect(r.Mode).To(Equal(migrate.ModeRetry))
			Expect(r.Pass).To(BeTrue())
			Expect(result(r, "efi-size").Message).To(Equal("/dev/vda3 has 1024 MiB; 1024 MiB wanted"))
			disk.byPath("/dev/vda6").mounts = []string{"/mnt"}
			r = check()
			Expect(r.Pass).To(BeFalse())
			Expect(result(r, "system-unmounted").Message).To(Equal("/dev/vda6 is mounted"))
		})
		It("is reported by status while it has not finished, from the tool's state before the script's", func() {
			cfg.LegacyStateFile = legacyFile
			write(legacyFile, "phase=undone\n")
			disk.fail["partx"] = fmt.Errorf("power cut")
			_, err := m().Repartition(false)
			Expect(err).To(MatchError(ContainSubstring("power cut")))
			st := status()
			Expect(st.Source).To(Equal(migrate.SourceTool))
			Expect(st.Phase).To(Equal(migrate.PhaseNone))
			Expect(st.Pending).To(Equal(migrate.StepRepartition))
			Expect(st.Next).To(Equal(migrate.StepRepartition))
			Expect(st.Cause).To(Equal("the sub-step repartition started on 2026-12-21T10:00:00Z and did not finish; run it again"))
			Expect(st.Plan.SystemNumber).To(BeEquivalentTo(6))
		})
	})
})
