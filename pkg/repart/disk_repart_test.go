/*
Copyright © 2025-2027 SUSE LLC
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

package repart_test

import (
	"bytes"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/repart"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

func TestRepartSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Repart test suite")
}

const systemdRepartJson = `[
	{"uuid" : "c60d1845-7b04-4fc4-8639-8c49eb7277d5", "file" : "/tmp/elemental-repart.d/0-efi.conf"},
	{"uuid" : "ddb334a8-48a2-c4de-ddb3-849eb2443e92", "file" : "/tmp/elemental-repart.d/1-system.conf"}
]`

var _ = Describe("Systemd-repart tests", Label("systemd-repart"), func() {
	var runner *sysmock.Runner
	var fs vfs.FS
	var cleanup func()
	var s *sys.System
	var tempDir string

	BeforeEach(func() {
		var err error
		runner = sysmock.NewRunner()
		fs, cleanup, err = sysmock.TestFS(nil)
		Expect(err).ToNot(HaveOccurred())
		s, err = sys.NewSystem(
			sys.WithRunner(runner), sys.WithFS(fs),
			sys.WithLogger(log.New(log.WithDiscardAll())),
		)
		Expect(err).NotTo(HaveOccurred())
		tempDir = "/temp/dir"
		Expect(vfs.MkdirAll(fs, tempDir, vfs.DirPerm)).To(Succeed())
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "systemd-repart" {
				return []byte(systemdRepartJson), runner.ReturnError
			}
			return []byte{}, runner.ReturnError
		}
		Expect(vfs.MkdirAll(fs, "/dev", vfs.DirPerm)).To(Succeed())
		Expect(fs.WriteFile("/dev/device", []byte{}, vfs.FilePerm)).To(Succeed())
	})

	AfterEach(func() {
		cleanup()
	})

	It("creates a partition configuration", func() {
		var buffer bytes.Buffer
		part := &deployment.Partition{
			Label: "SYSTEM",
			Role:  deployment.System,
		}

		s.Platform().Arch = "aarch64"
		Expect(repart.CreatePartitionConf(s, &buffer, repart.Partition{Partition: part})).To(Succeed())
		Expect(buffer.String()).To(ContainSubstring("Type=root-aarch64"))
		Expect(buffer.String()).ToNot(ContainSubstring("Format"))
		Expect(buffer.String()).ToNot(ContainSubstring("CopyFiles"))
		Expect(buffer.String()).ToNot(ContainSubstring("ExcludeFiles"))
		Expect(buffer.String()).ToNot(ContainSubstring("SizeMinBytes"))
		Expect(buffer.String()).ToNot(ContainSubstring("UUID"))
		Expect(buffer.String()).ToNot(ContainSubstring("ReadOnly"))

		buffer.Reset()
		part.Size = 1024
		part.FileSystem = deployment.Btrfs
		part.MountOpts = []string{"ro=vfs"}

		s.Platform().Arch = "x86_64"
		Expect(repart.CreatePartitionConf(
			s, &buffer, repart.Partition{
				Partition: part,
				CopyFiles: []string{"/some/root:/", "/some/other/root"},
				Excludes:  []string{"/some/root/excludeme"},
			},
		)).To(Succeed())

		Expect(buffer.String()).To(ContainSubstring("Type=root-x86_64"))
		Expect(buffer.String()).To(ContainSubstring("SizeMinBytes=1024M"))
		Expect(buffer.String()).To(ContainSubstring("SizeMaxBytes=1024M"))
		Expect(buffer.String()).To(ContainSubstring("Format=btrfs"))
		Expect(buffer.String()).To(ContainSubstring("CopyFiles=/some/root:/"))
		Expect(buffer.String()).To(ContainSubstring("CopyFiles=/some/other/root"))
		Expect(buffer.String()).To(ContainSubstring("ExcludeFiles=/some/root/excludeme"))
		Expect(buffer.String()).To(ContainSubstring("ReadOnly=on"))
		Expect(buffer.String()).ToNot(ContainSubstring("UUID"))
	})

	It("creates a partition configuration file", func() {
		part := &deployment.Partition{
			Label: "SYSTEM",
			Role:  deployment.System,
		}
		configFile := filepath.Join(tempDir, "01-partition.conf")
		Expect(repart.CreatePartitionConfFile(s, configFile, repart.Partition{Partition: part})).To(Succeed())
		Expect(vfs.Exists(fs, configFile)).To(BeTrue())
	})

	It("creates a disk image with the given partitions", func() {
		diskImg := filepath.Join(tempDir, "image.raw")
		parts := []repart.Partition{
			{
				Partition: &deployment.Partition{
					Label: "EFI",
					Role:  deployment.EFI,
				},
				CopyFiles: []string{"/efi/path/in/host:/"},
			}, {
				Partition: &deployment.Partition{
					Label: "SYSTEM",
					Role:  deployment.System,
				},
				CopyFiles: []string{"/system/path/in/host:/"},
			},
		}

		Expect(repart.CreateDiskImage(s, diskImg, 1024, parts)).To(Succeed())
		Expect(runner.CmdsMatch([][]string{{
			"systemd-repart", "--json=pretty", "--definitions=/tmp/elemental-repart.d",
			"--dry-run=no", "--empty=create", "--size=1024M", "/temp/dir/image.raw",
		}}))
		runner.ClearCmds()

		// Disk size set to auto if size is set to 0
		Expect(repart.CreateDiskImage(s, diskImg, 0, parts)).To(Succeed())
		Expect(runner.CmdsMatch([][]string{{
			"systemd-repart", "--json=pretty", "--definitions=/tmp/elemental-repart.d",
			"--dry-run=no", "--empty=create", "--size=auto", "/temp/dir/image.raw",
		}}))
	})

	It("reparts a disk with force flag and feeds partition UUIDs", func() {
		d := deployment.DefaultDeployment()
		Expect(len(d.Disks)).To(Equal(1))
		Expect(len(d.Disks[0].Partitions)).To(Equal(2))
		d.Disks[0].Device = "/dev/device"
		Expect(repart.PartitionAndFormatDevice(s, d.Disks[0])).To(Succeed())
		Expect(d.Disks[0].Partitions[0].UUID).To(Equal("c60d1845-7b04-4fc4-8639-8c49eb7277d5"))
		Expect(d.Disks[0].Partitions[1].UUID).To(Equal("ddb334a8-48a2-c4de-ddb3-849eb2443e92"))
		Expect(runner.MatchMilestones([][]string{{
			"systemd-repart", "--json=pretty", "--definitions=/tmp/elemental-repart.d",
			"--dry-run=no", "--empty=force", "/dev/device",
		}}))
	})

	It("fails if systemd-repart reports partitions not matching the deployment", func() {
		d := deployment.DefaultDeployment()
		deployment.WithConfigPartition(0, "configLabel")(d)
		Expect(len(d.Disks)).To(Equal(1))
		d.Disks[0].Device = "/dev/device"
		Expect(repart.PartitionAndFormatDevice(s, d.Disks[0])).To(
			MatchError(ContainSubstring("matching partitions and systemd-repart JSON output")),
		)
	})

	It("reparts a disk with allow flag", func() {
		d := deployment.DefaultDeployment()
		Expect(len(d.Disks)).To(Equal(1))
		Expect(len(d.Disks[0].Partitions)).To(Equal(2))
		d.Disks[0].Device = "/dev/device"
		Expect(repart.ReconcileDevicePartitions(s, d.Disks[0])).To(Succeed())
		Expect(runner.MatchMilestones([][]string{{
			"systemd-repart", "--json=pretty", "--definitions=/tmp/elemental-repart.d",
			"--dry-run=no", "--empty=allow", "/dev/device",
		}}))
	})

	It("marks a partition for factory reset only when asked", func() {
		var buffer bytes.Buffer
		part := &deployment.Partition{Label: "SYSTEM", Role: deployment.System, FileSystem: deployment.Btrfs}
		Expect(repart.CreatePartitionConf(s, &buffer, repart.Partition{Partition: part})).To(Succeed())
		Expect(buffer.String()).NotTo(ContainSubstring("FactoryReset"))

		buffer.Reset()
		Expect(repart.CreatePartitionConf(s, &buffer, repart.Partition{Partition: part, FactoryReset: true})).To(Succeed())
		Expect(buffer.String()).To(ContainSubstring("\nFactoryReset=yes\n"))
		Expect(buffer.String()).To(ContainSubstring("Format=btrfs"))
	})

	It("resets the given partitions with systemd-repart's factory reset and keeps the others", func() {
		definitions := map[string]string{}
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "systemd-repart" {
				entries, err := fs.ReadDir("/tmp/elemental-repart.d")
				Expect(err).NotTo(HaveOccurred())
				for _, e := range entries {
					data, err := fs.ReadFile(filepath.Join("/tmp/elemental-repart.d", e.Name()))
					Expect(err).NotTo(HaveOccurred())
					definitions[e.Name()] = string(data)
				}
				return []byte(systemdRepartJson), nil
			}
			return []byte{}, nil
		}
		d := deployment.DefaultDeployment()
		d.Disks[0].Device = "/dev/device"
		Expect(repart.ResetDevicePartitions(s, d.Disks[0], d.Disks[0].Partitions[1])).To(Succeed())
		Expect(runner.CmdsMatch([][]string{
			{
				"systemd-repart", "--json=pretty", "--definitions=/tmp/elemental-repart.d",
				"--dry-run=no", "--empty=allow", "--discard=no", "--factory-reset=yes", "/dev/device",
			},
			{"partx", "-u", "/dev/device"},
			{"udevadm", "settle"},
		})).To(Succeed())
		Expect(definitions).To(HaveLen(2))
		Expect(definitions["1-system.conf"]).To(ContainSubstring("FactoryReset=yes"))
		Expect(definitions["0-efi.conf"]).NotTo(ContainSubstring("FactoryReset"))

		// without partitions to reset there is no factory reset
		runner.ClearCmds()
		definitions = map[string]string{}
		Expect(repart.ResetDevicePartitions(s, d.Disks[0])).To(Succeed())
		Expect(runner.GetCmds()[0]).NotTo(ContainElement(ContainSubstring("factory-reset")))
		Expect(definitions["1-system.conf"]).NotTo(ContainSubstring("FactoryReset"))
	})

	It("refuses to reset a partition that is not part of the disk", func() {
		d := deployment.DefaultDeployment()
		d.Disks[0].Device = "/dev/device"
		other := &deployment.Partition{Label: "SYSTEM", Role: deployment.System}
		Expect(repart.ResetDevicePartitions(s, d.Disks[0], other)).To(
			MatchError(ContainSubstring("partition to reset (system) is not a partition of disk '/dev/device'")),
		)
		Expect(runner.GetCmds()).To(BeEmpty())
	})

	It("returns the GPT type UUID systemd-repart gives each partition role", func() {
		s.Platform().Arch = "x86_64"
		for role, want := range map[deployment.PartRole]string{
			deployment.EFI:      "c12a7328-f81f-11d2-ba4b-00a0c93ec93b",
			deployment.System:   "4f68bce3-e8cd-4db1-96e7-fbcaf984b709",
			deployment.Recovery: "3265f37b-3105-4777-bd97-cfcd9cc7cf99",
			deployment.Config:   "2ecf8b13-6846-4e8a-9bc3-284ff5e2ac22",
			deployment.Generic:  "0fc63daf-8483-4772-8e79-3d69d8477de4",
		} {
			got, err := repart.PartitionTypeUUID(s, role)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want), role.String())
		}
		s.Platform().Arch = "arm64"
		Expect(repart.PartitionTypeUUID(s, deployment.System)).To(Equal("b921b045-1df0-41c3-af44-4c6f280d3fae"))
		s.Platform().Arch = "riscv64"
		Expect(repart.PartitionTypeUUID(s, deployment.System)).To(Equal("72ec70a6-cf74-40e6-bd49-4bda08e8f224"))
		s.Platform().Arch = "mips"
		_, err := repart.PartitionTypeUUID(s, deployment.System)
		Expect(err).To(MatchError(ContainSubstring("no known system partition type for architecture 'mips'")))
		_, err = repart.PartitionTypeUUID(s, deployment.PartRole(0))
		Expect(err).To(MatchError(ContainSubstring("invalid partition role")))
	})

	It("fails if systemd-repart does not return a valid json", func() {
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			return []byte{}, runner.ReturnError
		}
		d := deployment.DefaultDeployment()
		Expect(len(d.Disks)).To(Equal(1))
		Expect(len(d.Disks[0].Partitions)).To(Equal(2))
		d.Disks[0].Device = "/dev/device"
		Expect(repart.ReconcileDevicePartitions(s, d.Disks[0])).To(
			MatchError(ContainSubstring("failed parsing systemd-repart JSON")),
		)
	})

	It("fails to create partition configuration with invalid data", func() {
		var buffer bytes.Buffer
		part := &deployment.Partition{
			Label: "SYSTEM",
		}
		Expect(repart.CreatePartitionConf(s, &buffer, repart.Partition{Partition: part})).To(
			MatchError(ContainSubstring("invalid partition role")),
		)

		part.Role = deployment.Generic
		Expect(repart.CreatePartitionConf(
			s, &buffer, repart.Partition{
				Partition: part,
				CopyFiles: []string{"relative/path:/"},
			},
		)).To(
			MatchError(ContainSubstring("requires an absolute path")),
		)
	})
})
