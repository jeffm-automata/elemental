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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/migrate"
)

const osImage = "oci://registry.example/os:1.0"

var _ = Describe("Migration", Label("migrate"), func() {
	Describe("install", func() {
		var installed []*deployment.Deployment
		var installErr error
		installFn := func(d *deployment.Deployment) error {
			installed = append(installed, d)
			return installErr
		}
		prepared := func() {
			repartitioned()
			prepare()
			runner.ClearCmds()
		}
		BeforeEach(func() {
			installed, installErr = nil, nil
			// the deployment's disk must exist
			write("/dev/vda", "")
			cfg.Cmdline = "console=tty1 rd.emergency=reboot"
		})

		It("installs what prepare described into the new partitions, beside the old system", func() {
			prepared()
			res, err := m().Install(osImage, installFn)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(&migrate.InstallResult{OSImage: osImage, EFI: "/dev/vda3", System: "/dev/vda6"}))
			Expect(installed).To(HaveLen(1))
			d := installed[0]
			Expect(d.SourceOS.String()).To(Equal(osImage))
			Expect(d.OverlayTree.String()).To(Equal("dir://" + overlay))
			Expect(d.CfgScript).To(Equal(stateDir + "/config.sh"))
			Expect(d.BootConfig.Bootloader).To(Equal("grub"))
			Expect(d.BootConfig.KernelCmdline).To(Equal("console=tty1 rd.emergency=reboot"))
			Expect(d.Firmware.BootEntries).To(BeEmpty())
			Expect(d.Disks[0].Device).To(Equal("/dev/vda"))
			Expect(d.GetEfiPartition().UUID).To(Equal("uuid-3-264192"))
			Expect(d.GetSystemPartition().UUID).To(Equal("uuid-6-2361344"))
			// nothing but the installation itself touched a disk: no filesystem was made, the old partitions are as they were
			Expect(changes()).To(BeEmpty())
			for _, n := range []uint64{1, 2, 4, 5} {
				Expect(disk.byPath(fmt.Sprintf("/dev/vda%d", n)).label).To(HavePrefix("COS_"))
			}
			st := readState()
			Expect(st.Phase).To(Equal(migrate.PhaseInstalled))
			Expect(st.Pending).To(BeEmpty())
			Expect(st.OSImage).To(Equal(osImage))
			Expect(exists(stateDir + "/manifest/lsblk-after-install.txt")).To(BeTrue())
			Expect(status().Next).To(Equal("arm"))
			Expect(status().OSImage).To(Equal(osImage))
		})
		DescribeTable("refuses, changing nothing, when it cannot run",
			func(setup func(), image, msg string) {
				setup()
				_, err := m().Install(image, installFn)
				Expect(err).To(MatchError(ContainSubstring(msg)))
				Expect(installed).To(BeEmpty())
				Expect(changes()).To(BeEmpty())
			},
			Entry("before prepare", func() { repartitioned() }, osImage, "the migration is in phase repartitioned: install runs after prepare"),
			Entry("once installed", func() { write(stateFile, `{"phase":"installed"}`) }, osImage, "the migration is in phase installed"),
			Entry("while prepare is pending", func() {
				prepared()
				write(stateFile, `{"phase":"repartitioned","pending":"prepare"}`)
			}, osImage, "the sub-step prepare did not finish; run it first"),
			Entry("without an OS image", prepared, "", "the OS image to install is not given"),
			Entry("with an OS image it cannot read", prepared, "ftp://x/os", "parsing the OS image URI"),
			Entry("on the new system", func() { prepared(); write("/proc/cmdline", e3Cmdline) }, osImage, "this host is elemental3"),
			Entry("when the description is gone", func() { prepared(); Expect(tfs.Remove(stateDir + "/deployment.yaml")).To(Succeed()) },
				osImage, "reading the description prepare wrote"),
			Entry("when the EFI partition is mounted", func() { prepared(); disk.byPath("/dev/vda3").mounts = []string{"/boot"} },
				osImage, "is mounted"),
			Entry("when the script converted the host", func() {
				cfg.LegacyStateFile = legacyFile
				write(legacyFile, "phase=armed\n")
			}, osImage, "the earlier migration script left this host in phase armed: install cannot run now"),
		)
		It("records a failed installation, keeps the old system the default and does it again from scratch", func() {
			prepared()
			installErr = fmt.Errorf("unpacking the OS image: no space left on device")
			_, err := m().Install(osImage, installFn)
			Expect(err).To(MatchError("installing the new system: unpacking the OS image: no space left on device"))
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhasePrepared))
			Expect(st.Pending).To(Equal(migrate.StepInstall))
			Expect(st.Next).To(Equal(migrate.StepInstall))
			Expect(st.Cause).To(Equal("the sub-step install failed on 2026-12-21T10:00:00Z: installing the new system: " +
				"unpacking the OS image: no space left on device; run it again"))
			Expect(changes()).To(BeEmpty())

			installErr = nil
			res, err := m().Install(osImage, installFn)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Resumed).To(BeTrue())
			Expect(changes()).To(Equal([][]string{
				{"wipefs", "-a", "/dev/vda3", "/dev/vda6"},
				{"mkfs.vfat", "-F", "32", "-n", "EFI", "/dev/vda3"},
				{"mkfs.btrfs", "-f", "-L", "SYSTEM", "/dev/vda6"},
			}))
			Expect(installed).To(HaveLen(2))
			Expect(readState().Phase).To(Equal(migrate.PhaseInstalled))
			Expect(status().Cause).To(BeEmpty())
		})
		It("does an interrupted installation again from scratch", func() {
			prepared()
			write(stateFile, `{"phase":"prepared","pending":"install","osImage":"`+osImage+`","updated":"2026-12-21T09:00:00Z"}`)
			Expect(status().Cause).To(Equal("the sub-step install started on 2026-12-21T09:00:00Z and did not finish; run it again"))
			res, err := m().Install(osImage, installFn)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Resumed).To(BeTrue())
			Expect(changes()).To(HaveLen(3))
			Expect(readState().Phase).To(Equal(migrate.PhaseInstalled))
		})
		It("stops when the filesystems cannot be made again, with the step still pending", func() {
			prepared()
			write(stateFile, `{"phase":"prepared","pending":"install"}`)
			disk.fail["mkfs.btrfs"] = fmt.Errorf("device busy")
			_, err := m().Install(osImage, installFn)
			Expect(err).To(MatchError(ContainSubstring("device busy")))
			Expect(installed).To(BeEmpty())
			Expect(readState().Pending).To(Equal(migrate.StepInstall))
			Expect(readState().Error).To(ContainSubstring("device busy"))
		})
		It("refuses a description that is not valid", func() {
			prepared()
			write(stateDir+"/deployment.yaml", "disks: [{target: /dev/vda, partitions: [{role: system, fileSystem: btrfs}, {role: system, fileSystem: btrfs}]}]\n")
			_, err := m().Install(osImage, installFn)
			Expect(err).To(MatchError(ContainSubstring("the deployment prepare described is not valid")))
			Expect(installed).To(BeEmpty())
			Expect(readState().Pending).To(BeEmpty())
		})
	})
})
