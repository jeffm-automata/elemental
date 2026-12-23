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
	"os"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/mount-utils"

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
			// C45: a file prepare wrote that is gone sends the migration back to prepare (see "goes back to prepare" below)
			Entry("when the description is gone", func() { prepared(); Expect(tfs.Remove(stateDir + "/deployment.yaml")).To(Succeed()) },
				osImage, "'"+stateDir+"/deployment.yaml' is missing; prepare and install run again"),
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
		Describe("after an install that did not finish on this boot", func() {
			const root = "/tmp/elemental-migrate-install-t1"
			const sysMnt = root + "/elemental_system1"
			const snap = sysMnt + "/@/.snapshots/1/snapshot"
			var unmounted []string
			pending := func(extra string) {
				write(stateFile, `{"phase":"prepared","pending":"install","osImage":"`+osImage+`","installMounts":"`+root+
					`","installPID":999999,"installBootID":"boot-a"`+extra+`,"updated":"2026-12-21T09:00:00Z"}`)
			}
			// leftovers are the mounts of a dead install (L38: the SYSTEM filesystem, its subvolumes and the ESP below
			// the snapshot), plus a bind the configuration script's chroot had, and the given foreign mounts.
			leftovers := func(foreign ...fakeMount) {
				write(root+"/elemental_system1/.keep", "")
				disk.mountTable = append([]fakeMount{
					{target: "/", source: "/dev/loop0", fsType: "ext2", options: "ro"},
					{target: sysMnt, source: "/dev/vda6", fsType: "btrfs", options: "rw"},
					{target: snap + "/boot", source: "/dev/vda3", fsType: "vfat", options: "rw"},
					{target: snap + "/var", source: "/dev/vda6[/@/var]", fsType: "btrfs", options: "rw"},
					{target: snap + "/proc", source: "proc", fsType: "proc", options: "rw"},
				}, foreign...)
				disk.byPath("/dev/vda6").mounts = []string{sysMnt, snap + "/var"}
				disk.byPath("/dev/vda3").mounts = []string{snap + "/boot"}
				for _, f := range foreign {
					if p := disk.byPath(f.source); p != nil {
						p.mounts = append(p.mounts, f.target)
					}
				}
				unmounted = nil
				fm := &mount.FakeMounter{UnmountFunc: func(target string) error {
					unmounted = append(unmounted, target)
					disk.mountTable = slices.DeleteFunc(disk.mountTable, func(e fakeMount) bool { return e.target == target })
					for _, p := range disk.kernel {
						p.mounts = slices.DeleteFunc(p.mounts, func(t string) bool { return t == target })
					}
					return nil
				}}
				for _, e := range disk.mountTable {
					fm.MountPoints = append(fm.MountPoints, mount.MountPoint{Device: e.source, Path: e.target, Type: e.fsType})
				}
				mounter.FakeMounter = fm
			}

			It("unmounts what the earlier attempt left below its recorded directory, the deepest first, and resumes", func() {
				prepared()
				pending("")
				leftovers()
				Expect(status().Cause).To(Equal("the sub-step install started on 2026-12-21T09:00:00Z and did not finish; run it again; " +
					"install unmounts what the earlier attempt left mounted below " + root + " first"))
				Expect(status().Next).To(Equal(migrate.StepInstall))
				Expect(unmounted).To(BeEmpty())

				res, err := m().Install(osImage, installFn)
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Resumed).To(BeTrue())
				Expect(unmounted).To(Equal([]string{snap + "/boot", snap + "/var", snap + "/proc", sysMnt}))
				Expect(exists(root)).To(BeFalse())
				Expect(changes()).To(HaveLen(3))
				Expect(installed).To(HaveLen(1))
				st := readState()
				Expect(st.Phase).To(Equal(migrate.PhaseInstalled))
				Expect(st.InstallMounts).To(BeEmpty())
			})
			It("refuses, unmounting nothing, when something else has a new partition mounted; status says the same", func() {
				prepared()
				pending("")
				leftovers(fakeMount{target: "/mnt/x", source: "/dev/vda6", fsType: "btrfs", options: "rw"})
				msg := "/dev/vda6 is mounted at /mnt/x, which this tool did not mount: unmount it (umount /mnt/x) " +
					"or reboot the host, then run install again"
				_, err := m().Install(osImage, installFn)
				Expect(err).To(MatchError(msg))
				Expect(status().Cause).To(Equal(msg))
				Expect(status().Next).To(Equal(migrate.StepInstall))
				Expect(unmounted).To(BeEmpty())
				Expect(installed).To(BeEmpty())
				Expect(changes()).To(BeEmpty())
				Expect(readState().InstallMounts).To(Equal(root))
			})
			It("refuses the mounts of an attempt that recorded no directory, whatever their names", func() {
				prepared()
				// L38: the attempt of a tool that did not record where it mounted
				write(stateFile, `{"phase":"prepared","pending":"install","osImage":"`+osImage+`","updated":"2026-12-21T09:00:00Z"}`)
				disk.byPath("/dev/vda6").mounts = []string{"/tmp/elemental_system972506598"}
				disk.byPath("/dev/vda3").mounts = []string{"/tmp/elemental_system972506598/@/.snapshots/1/snapshot/boot"}
				msg := "/dev/vda3 is mounted at /tmp/elemental_system972506598/@/.snapshots/1/snapshot/boot, " +
					"/dev/vda6 is mounted at /tmp/elemental_system972506598, which this tool did not mount: unmount it " +
					"(umount /tmp/elemental_system972506598/@/.snapshots/1/snapshot/boot /tmp/elemental_system972506598) " +
					"or reboot the host, then run install again"
				_, err := m().Install(osImage, installFn)
				Expect(err).To(MatchError(msg))
				Expect(status().Cause).To(Equal(msg))
				Expect(installed).To(BeEmpty())
				Expect(changes()).To(BeEmpty())
			})
			It("does not touch the mounts of an install that still runs on this boot", func() {
				prepared()
				pending("")
				write(stateFile, `{"phase":"prepared","pending":"install","installMounts":"`+root+
					`","installPID":4242,"installBootID":"boot-a","updated":"2026-12-21T09:00:00Z"}`)
				write("/proc/4242/cmdline", "/usr/local/bin/elemental3ctl\x00migrate\x00install\x00--os-image\x00"+osImage+"\x00")
				leftovers()
				msg := "the install started earlier still runs (process 4242, mounts below " + root +
					"): wait until it ends, then run install again if it did not finish"
				_, err := m().Install(osImage, installFn)
				Expect(err).To(MatchError(msg))
				Expect(status().Cause).To(Equal(msg))
				Expect(unmounted).To(BeEmpty())
				Expect(installed).To(BeEmpty())

				// the same process number on another boot, or another program, is not that install
				write("/proc/sys/kernel/random/boot_id", "boot-b\n")
				Expect(status().Cause).To(HaveSuffix("first"))
				write("/proc/sys/kernel/random/boot_id", "boot-a\n")
				write("/proc/4242/cmdline", "/usr/bin/sleep\x00600\x00")
				_, err = m().Install(osImage, installFn)
				Expect(err).NotTo(HaveOccurred())
				Expect(unmounted).To(HaveLen(4))
			})
			It("stops, with the step still pending, when it cannot unmount its own leftovers", func() {
				prepared()
				pending("")
				leftovers()
				mounter.ErrorOnUnmount = true
				_, err := m().Install(osImage, installFn)
				Expect(err).To(MatchError(ContainSubstring("unmounting " + snap + "/boot, which the earlier install left mounted: " +
					"unmount error; reboot the host, then run install again")))
				Expect(installed).To(BeEmpty())
				Expect(changes()).To(BeEmpty())
				Expect(readState().Pending).To(Equal(migrate.StepInstall))
			})
		})
		It("records where the installation mounts before it starts, installs below it, and forgets it once installed", func() {
			prepared()
			tmpBefore, hadTmp := os.LookupEnv("TMPDIR")
			var during migrate.State
			var tmpDuring string
			res, err := m().Install(osImage, func(d *deployment.Deployment) error {
				during, tmpDuring = readState(), os.Getenv("TMPDIR")
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Resumed).To(BeFalse())
			Expect(during.Pending).To(Equal(migrate.StepInstall))
			Expect(during.InstallMounts).To(HavePrefix(os.TempDir() + "/elemental-migrate-install-"))
			Expect(during.InstallPID).To(Equal(os.Getpid()))
			Expect(during.InstallBootID).To(Equal("boot-a"))
			// everything the installation mounts or unpacks in a temporary directory is below the recorded one
			Expect(tmpDuring).To(Equal(during.InstallMounts))
			tmpAfter, hasTmp := os.LookupEnv("TMPDIR")
			Expect(hasTmp).To(Equal(hadTmp))
			Expect(tmpAfter).To(Equal(tmpBefore))
			Expect(exists(during.InstallMounts)).To(BeFalse())
			st := readState()
			Expect(st.InstallMounts).To(BeEmpty())
			Expect(st.InstallPID).To(BeZero())
			Expect(st.InstallBootID).To(BeEmpty())

			// a failed installation keeps the record: its mounts are the tool's own on the next attempt
			write(stateFile, `{"phase":"prepared"}`)
			installErr = fmt.Errorf("unpacking the OS image: no space left on device")
			_, err = m().Install(osImage, installFn)
			Expect(err).To(HaveOccurred())
			Expect(readState().InstallMounts).To(HavePrefix(os.TempDir() + "/elemental-migrate-install-"))
		})
		It("refuses a description that is not valid", func() {
			prepared()
			write(stateDir+"/deployment.yaml", "disks: [{target: /dev/vda, partitions: [{role: system, fileSystem: btrfs}, {role: system, fileSystem: btrfs}]}]\n")
			// C45: install checks the files against prepare's record first; the description is validated when it is read
			_, err := m().Deployment(osImage)
			Expect(err).To(MatchError(ContainSubstring("the deployment prepare described is not valid")))
			_, err = m().Install(osImage, installFn)
			Expect(err).To(MatchError(ContainSubstring("deployment.yaml' has")))
			Expect(installed).To(BeEmpty())
			Expect(readState().Pending).To(BeEmpty())
		})
	})
})
