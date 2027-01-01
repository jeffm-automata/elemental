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

package install_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/install"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"go.yaml.in/yaml/v3"
)

func TestInstallSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Install test suite")
}

const systemdRepartJson = `[
	{"uuid" : "c60d1845-7b04-4fc4-8639-8c49eb7277d5", "file" : "/tmp/elemental-repart.d/0-efi.conf"},
	{"uuid" : "ddb334a8-48a2-c4de-ddb3-849eb2443e92", "file" : "/tmp/elemental-repart.d/1-recovery.conf"},
	{"uuid" : "34a8abb8-ddb3-48a2-8ecc-2443e92c7510", "file" : "/tmp/elemental-repart.d/2-system.conf"}
]`

const sectorSizeJson = `{
   "blockdevices": [
      {
         "name": "device",
         "phy-sec": 512
      }
   ]
}`

const lsblkJson = `{
	"blockdevices": [
	   {
		  "label": "EFI",
		  "partlabel": "EFI",
		  "partuuid": "c60d1845-7b04-4fc4-8639-8c49eb7277d5",
		  "size": 272629760,
		  "fstype": "vfat",
		  "mountpoints": [
			  "/boot"
		  ],
		  "path": "/dev/device1",
		  "pkname": "/dev/device",
		  "type": "part"
	   },{
	      "label": "RECOVERY",
		  "partlabel": "RECOVERY",
		  "partuuid": "ddb334a8-48a2-c4de-ddb3-849eb2443e92",
		  "size": 2726297600,
		  "fstype": "btrfs",
		  "mountpoints": [],
		  "path": "/dev/device2",
		  "pkname": "/dev/device",
		  "type": "part"
	   },{
		  "label": "SYSTEM",
		  "partlabel": "SYSTEM",
		  "partuuid": "34a8abb8-ddb3-48a2-8ecc-2443e92c7510",
		  "size": 2726297600,
		  "fstype": "btrfs",
		  "mountpoints": [
			  "/some/root"
		  ],
		  "path": "/dev/device3",
		  "pkname": "/dev/device",
		  "type": "part"
	   }
	]
 }`

// inspectMounter records every mount and, on mount, makes the files a test declares for a
// device appear in the mount point; unmounting removes them again.
type inspectMounter struct {
	*sysmock.Mounter
	fs       vfs.FS
	content  map[string][]string
	mounts   []mountCall
	unmounts []string
}

type mountCall struct {
	source, target string
	options        []string
}

func (m *inspectMounter) Mount(source string, target string, fstype string, options []string) error {
	if err := m.Mounter.Mount(source, target, fstype, options); err != nil {
		return err
	}
	m.mounts = append(m.mounts, mountCall{source: source, target: target, options: options})
	for _, name := range m.content[source] {
		if err := vfs.MkdirAll(m.fs, target+"/"+name, vfs.DirPerm); err != nil {
			return err
		}
	}
	return nil
}

func (m *inspectMounter) Unmount(target string) error {
	if err := m.Mounter.Unmount(target); err != nil {
		return err
	}
	m.unmounts = append(m.unmounts, target)
	for _, call := range m.mounts {
		if call.target != target {
			continue
		}
		for _, name := range m.content[call.source] {
			if err := m.fs.RemoveAll(target + "/" + name); err != nil {
				return err
			}
		}
	}
	return nil
}

type upgraderMock struct {
	Error error
	// OnUpgrade, if set, is called with the deployment handed to the upgrader
	OnUpgrade func(*deployment.Deployment)
}

func (u upgraderMock) Upgrade(d *deployment.Deployment) error {
	if u.OnUpgrade != nil {
		u.OnUpgrade(d)
	}
	return u.Error
}

// lsblkPart is one partition of a mocked 'lsblk -J' output
type lsblkPart struct {
	Label       string   `json:"label,omitempty"`
	PartUUID    string   `json:"partuuid,omitempty"`
	PartType    string   `json:"parttype,omitempty"`
	Size        uint64   `json:"size"`
	FSType      string   `json:"fstype,omitempty"`
	MountPoints []string `json:"mountpoints"`
	Path        string   `json:"path"`
	PKName      string   `json:"pkname"`
	Type        string   `json:"type"`
}

func lsblkOutput(parts ...lsblkPart) []byte {
	GinkgoHelper()
	for i := range parts {
		if parts[i].MountPoints == nil {
			parts[i].MountPoints = []string{}
		}
	}
	out, err := json.Marshal(map[string][]lsblkPart{"blockdevices": parts})
	Expect(err).NotTo(HaveOccurred())
	return out
}

const mib = 1024 * 1024

var _ = Describe("Install", Label("install"), func() {
	var runner *sysmock.Runner
	var mounter *sysmock.Mounter
	var fs vfs.FS
	var cleanup func()
	var s *sys.System
	var d *deployment.Deployment
	var i *install.Installer
	var upgrader *upgraderMock
	var sideEffects map[string]func(...string) ([]byte, error)
	BeforeEach(func() {
		var err error
		upgrader = &upgraderMock{}
		runner = sysmock.NewRunner()
		mounter = sysmock.NewMounter()
		sideEffects = map[string]func(...string) ([]byte, error){}

		fs, cleanup, err = sysmock.TestFS(map[string]any{
			"/dev/device":  []byte{},
			"/dev/device1": []byte{},
			"/dev/device2": []byte{},
		})
		Expect(err).ToNot(HaveOccurred())
		s, err = sys.NewSystem(
			sys.WithMounter(mounter), sys.WithRunner(runner),
			sys.WithFS(fs), sys.WithLogger(log.New(log.WithDiscardAll())),
		)
		Expect(err).NotTo(HaveOccurred())
		d = deployment.DefaultDeployment()
		d.Disks[0].Device = "/dev/device"
		d.SourceOS = deployment.NewDirSrc("/some/dir")
		Expect(d.Sanitize(s)).To(Succeed())
		i = install.New(context.Background(), s, install.WithUpgrader(upgrader))

		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if f := sideEffects[cmd]; f != nil {
				return f(args...)
			}
			return runner.ReturnValue, runner.ReturnError
		}
		sideEffects["systemd-repart"] = func(args ...string) ([]byte, error) {
			return []byte(systemdRepartJson), runner.ReturnError
		}
		sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
			if slices.Contains(args, "NAME,PHY-SEC") {
				return []byte(sectorSizeJson), runner.ReturnError
			}
			if slices.Contains(args, "/dev/device") {
				return []byte(`{"blockdevices": []}`), runner.ReturnError
			}
			return []byte(lsblkJson), runner.ReturnError
		}
	})
	AfterEach(func() {
		cleanup()
	})
	It("installs the given deployment including a recovery partition", func() {
		deployment.WithRecoveryPartition(0)(d)
		Expect(i.Install(d)).To(Succeed())
		Expect(runner.MatchMilestones([][]string{
			{"systemd-repart"},
			{"btrfs", "subvolume", "create"},
			{"chattr", "+C"},
			{"mksquashfs"},
		}))
	})
	It("records the size the recovery partition really has, not a larger size for its content", func() {
		// systemd-repart created RECOVERY with the 128 MiB of the deployment; the estimate for its
		// content (PartitionSizeFor) is larger. A reset must be able to recreate the recorded layout.
		deployment.WithRecoveryPartition(0)(d)
		d.GetRecoveryPartition().Size = 128
		sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
			if slices.Contains(args, "/dev/device") {
				return []byte(`{"blockdevices": []}`), nil
			}
			return lsblkOutput(
				lsblkPart{Label: "EFI", PartUUID: "c60d1845-7b04-4fc4-8639-8c49eb7277d5", Size: 1024 * mib,
					FSType: "vfat", Path: "/dev/device1", PKName: "/dev/device", Type: "part"},
				lsblkPart{Label: "RECOVERY", PartUUID: "ddb334a8-48a2-c4de-ddb3-849eb2443e92", Size: 128 * mib,
					FSType: "ext4", Path: "/dev/device2", PKName: "/dev/device", Type: "part"},
				lsblkPart{Label: "SYSTEM", PartUUID: "34a8abb8-ddb3-48a2-8ecc-2443e92c7510", Size: 20480 * mib,
					FSType: "btrfs", Path: "/dev/device3", PKName: "/dev/device", Type: "part"},
			), nil
		}
		var kept *deployment.Deployment
		upgrader.OnUpgrade = func(ud *deployment.Deployment) {
			// the description kept on RECOVERY, next to the squashfs image the upgrader installs
			desc := filepath.Join(filepath.Dir(filepath.Dir(ud.SourceOS.URI())), "Install", "install.yaml")
			data, err := fs.ReadFile(desc)
			Expect(err).NotTo(HaveOccurred())
			kept = &deployment.Deployment{}
			Expect(yaml.Unmarshal(data, kept)).To(Succeed())
		}
		Expect(deployment.PartitionSizeFor(0, deployment.Ext4)).To(BeNumerically(">", 128))

		Expect(i.Install(d)).To(Succeed())
		Expect(kept).NotTo(BeNil())
		Expect(kept.GetRecoveryPartition().Size).To(Equal(deployment.MiB(128)))
		// the deployment handed to the upgrader (stored on the system) says the same
		Expect(d.GetRecoveryPartition().Size).To(Equal(deployment.MiB(128)))
	})
	It("fails if lsblk can't get target device data", func() {
		sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
			return nil, fmt.Errorf("lsblk failed")
		}
		Expect(i.Install(d)).To(MatchError(ContainSubstring("lsblk failed")))
	})
	It("fails if lsblk lists mountpoints for target device", func() {
		sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
			return []byte(lsblkJson), nil
		}
		Expect(i.Install(d)).To(MatchError(ContainSubstring("has active mountpoints")))
	})
	It("fails if systemd-repart partitions do not match deployment", func() {
		// systemd-repart reports a recovery partition that is not part of the deployment
		Expect(i.Install(d)).To(MatchError(ContainSubstring("matching partitions and systemd-repart JSON output")))
	})
	It("fails creating subvolumes", func() {
		sideEffects["btrfs"] = func(args ...string) ([]byte, error) {
			if slices.Contains(args, "subvolume") {
				return nil, fmt.Errorf("failed creating subvolume")
			}
			return []byte{}, nil
		}
		deployment.WithRecoveryPartition(0)(d)
		Expect(i.Install(d)).To(MatchError(ContainSubstring("failed creating subvolume")))
	})
	It("fails installing recovery partition", func() {
		sideEffects["mksquashfs"] = func(args ...string) ([]byte, error) {
			return nil, fmt.Errorf("mksquasfs call failed")
		}
		deployment.WithRecoveryPartition(0)(d)
		Expect(i.Install(d)).To(MatchError(ContainSubstring("mksquasfs call failed")))
	})
	It("fails if upgrader errors out", func() {
		deployment.WithRecoveryPartition(0)(d)
		upgrader.Error = fmt.Errorf("transaction failed")
		err := i.Install(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("executing transaction: transaction failed"))
		Expect(runner.MatchMilestones([][]string{
			{"systemd-repart"},
			{"btrfs", "subvolume", "create"},
			{"mksquashfs"},
		}))
	})
	Describe("into existing partitions", func() {
		// A disk that carries another system: its own partitions are mounted, two new ones wait
		// for the installation and a data partition is in use.
		const existingLsblkJson = `{
			"blockdevices": [
			   {"label": "COS_STATE", "partlabel": "state", "partuuid": "11111111-7b04-4fc4-8639-8c49eb7277d5",
				"size": 16106127360, "fstype": "ext4", "mountpoints": ["/run/initramfs/cos-state"],
				"path": "/dev/device1", "pkname": "/dev/device", "type": "part"},
			   {"label": "%[5]s", "partlabel": "EFI", "partuuid": "c60d1845-7b04-4fc4-8639-8c49eb7277d5",
				"size": %[3]d, "fstype": "%[4]s", "mountpoints": [null],
				"path": "/dev/device2", "pkname": "/dev/device", "type": "part"},
			   {"label": "SYSTEM", "partlabel": "SYSTEM", "partuuid": "34a8abb8-ddb3-48a2-8ecc-2443e92c7510",
				"size": 7515144192, "fstype": "%[1]s", "mountpoints": [%[2]s],
				"path": "/dev/device3", "pkname": "/dev/device", "type": "part"},
			   {"label": "COS_PERSISTENT", "partlabel": "persistent", "partuuid": "22222222-7b04-4fc4-8639-8c49eb7277d5",
				"size": 161061273600, "fstype": "ext4", "mountpoints": ["/usr/local"],
				"path": "/dev/device4", "pkname": "/dev/device", "type": "part"}
			]
		}`
		const efiUUID = "c60d1845-7b04-4fc4-8639-8c49eb7277d5"
		const sysUUID = "34a8abb8-ddb3-48a2-8ecc-2443e92c7510"
		var sysFS, sysMnt, efiFS, efiLabel string
		var efiBytes uint64
		var mnt *inspectMounter
		// Commands that create, delete, resize, wipe or format a partition or change a label
		destructive := []string{
			"systemd-repart", "blkdiscard", "wipefs", "sgdisk", "sfdisk", "parted", "partx", "mkfs.vfat", "mkfs.btrfs",
			"mkfs.ext4", "mkfs.xfs", "mkfs", "fatlabel", "e2label", "tune2fs", "dd",
		}
		noDestructiveCommand := func() {
			GinkgoHelper()
			for _, cmd := range runner.GetCmds() {
				Expect(destructive).NotTo(ContainElement(cmd[0]), fmt.Sprintf("%v", cmd))
				if cmd[0] == "btrfs" {
					Expect(cmd).NotTo(ContainElement("label"), fmt.Sprintf("%v", cmd))
				}
			}
		}
		BeforeEach(func() {
			var err error
			sysFS, sysMnt, efiFS, efiLabel = "btrfs", "null", "vfat", deployment.EfiLabel
			efiBytes = uint64(deployment.EfiSize) * 1024 * 1024
			mnt = &inspectMounter{Mounter: mounter, fs: fs, content: map[string][]string{}}
			s, err = sys.NewSystem(
				sys.WithMounter(mnt), sys.WithRunner(runner),
				sys.WithFS(fs), sys.WithLogger(log.New(log.WithDiscardAll())),
			)
			Expect(err).NotTo(HaveOccurred())
			d.Disks[0].Partitions[0].UUID = efiUUID
			d.Disks[0].Partitions[1].UUID = sysUUID
			i = install.New(context.Background(), s, install.WithUpgrader(upgrader), install.WithExistingPartitions())
			sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
				return []byte(fmt.Sprintf(existingLsblkJson, sysFS, sysMnt, efiBytes, efiFS, efiLabel)), runner.ReturnError
			}
		})
		refused := func(msg string) {
			GinkgoHelper()
			err := i.Install(d)
			Expect(err).To(MatchError(ContainSubstring("cannot install to existing partitions")))
			Expect(err).To(MatchError(ContainSubstring(msg)))
			// a refusal comes before anything is written: no volume is created, nothing is formatted
			Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "create"}})).NotTo(Succeed())
			noDestructiveCommand()
			for _, m := range mnt.mounts {
				Expect(m.options).To(Equal([]string{"ro"}), m.source)
			}
		}

		It("installs without partitioning or formatting while other partitions of the disk are mounted", func() {
			Expect(i.Install(d)).To(Succeed())
			Expect(runner.MatchMilestones([][]string{
				{"btrfs", "subvolume", "create"},
				{"chattr", "+C"},
			})).To(Succeed())
			noDestructiveCommand()
			// the system partition is looked into read-only first and is mounted read-write only after all checks
			Expect(mnt.mounts).NotTo(BeEmpty())
			Expect(mnt.mounts[0].source).To(Equal("/dev/device3"))
			Expect(mnt.mounts[0].options).To(Equal([]string{"ro"}))
			for _, m := range mnt.mounts {
				// partitions the deployment does not list are never mounted
				Expect([]string{"/dev/device2", "/dev/device3"}).To(ContainElement(m.source))
			}
		})
		It("does not inspect or empty an EFI system partition that already holds files", func() {
			mnt.content["/dev/device2"] = []string{"EFI"}
			Expect(i.Install(d)).To(Succeed())
			for _, m := range mnt.mounts {
				Expect(m.source).NotTo(Equal("/dev/device2"))
			}
			noDestructiveCommand()
		})
		It("accepts a partition that only holds lost+found", func() {
			mnt.content["/dev/device3"] = []string{"lost+found"}
			Expect(i.Install(d)).To(Succeed())
		})
		It("checks a recovery partition like any other and never takes a partition that is in use", func() {
			deployment.WithRecoveryPartition(0)(d)
			Expect(d.Sanitize(s)).To(Succeed())
			rec := d.GetRecoveryPartition()
			Expect(rec).NotTo(BeNil())
			rec.UUID = "22222222-7b04-4fc4-8639-8c49eb7277d5"
			// the partition carrying that UUID is another system's mounted data partition
			refused("has active mountpoints: [/usr/local]")
		})
		It("fails if a partition has no UUID in the deployment", func() {
			d.Disks[0].Partitions[1].UUID = ""
			refused("system partition has no UUID in deployment")
			Expect(mnt.mounts).To(BeEmpty())
		})
		It("fails if two partitions of the deployment name the same partition", func() {
			d.Disks[0].Partitions[1].UUID = "C60D1845-7B04-4FC4-8639-8C49EB7277D5"
			refused("is used for both efi and system")
		})
		It("fails if a partition is not found on the target disk", func() {
			d.Disks[0].Partitions[0].UUID = "00000000-7b04-4fc4-8639-8c49eb7277d5"
			refused("efi partition '00000000-7b04-4fc4-8639-8c49eb7277d5' not found in '/dev/device'")
		})
		It("fails if a target partition is mounted", func() {
			sysMnt = `"/some/root"`
			refused("target partition (/dev/device3) has active mountpoints: [/some/root]")
		})
		It("fails if a target partition is not formatted, and does not format it", func() {
			sysFS = ""
			refused("target partition (/dev/device3) is not formatted, expected 'btrfs'")
		})
		It("fails if a target partition has an unexpected filesystem, and does not reformat it", func() {
			sysFS = "ext4"
			refused("target partition (/dev/device3) is formatted as 'ext4', expected 'btrfs'")
			efiFS, sysFS = "ext4", "btrfs"
			refused("target partition (/dev/device2) is formatted as 'ext4', expected 'vfat'")
		})
		It("fails if a target partition has an unexpected label, and does not relabel it", func() {
			efiLabel = "ESP"
			refused("target partition (/dev/device2) has filesystem label 'ESP', expected 'EFI'")
			efiLabel = deployment.EfiLabel
			d.Disks[0].Partitions[1].Label = "OTHER"
			refused("target partition (/dev/device3) has filesystem label 'SYSTEM', expected 'OTHER'")
		})
		It("accepts any filesystem label if the deployment sets none", func() {
			d.Disks[0].Partitions[1].Label = ""
			Expect(i.Install(d)).To(Succeed())
			noDestructiveCommand()
		})
		It("fails if a target partition is smaller than the deployment asks for, and does not resize it", func() {
			efiBytes -= 1024 * 1024
			refused(fmt.Sprintf("target partition (/dev/device2) has %d MiB, the deployment asks for %d MiB", deployment.EfiSize-1, deployment.EfiSize))
		})
		It("accepts a partition that is larger than the deployment asks for", func() {
			efiBytes *= 2
			Expect(i.Install(d)).To(Succeed())
		})
		It("fails if the system partition is not empty, and leaves its content alone", func() {
			mnt.content["/dev/device3"] = []string{"@", "lost+found", "leftover"}
			refused("target partition (/dev/device3) for system is not empty (@, leftover), format it before installing")
			Expect(mnt.mounts).To(HaveLen(1))
			Expect(mnt.unmounts).To(HaveLen(1))
		})
		It("fails if a target partition can not be inspected", func() {
			mounter.ErrorOnMount = true
			refused("mounting partition '/dev/device3' to inspect it")
		})
		It("fails if the inspected partition can not be unmounted, and removes nothing below its mount point", func() {
			mnt.content["/dev/device3"] = []string{"data"}
			mounter.ErrorOnUnmount = true
			refused("unmounting partition '/dev/device3'")
			Expect(mnt.mounts).To(HaveLen(1))
			ok, _ := vfs.Exists(fs, mnt.mounts[0].target+"/data")
			Expect(ok).To(BeTrue())
		})
		It("fails if lsblk can't get target device data", func() {
			sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
				return nil, fmt.Errorf("lsblk failed")
			}
			Expect(i.Install(d)).To(MatchError(ContainSubstring("lsblk failed")))
			noDestructiveCommand()
		})
		It("still wipes and partitions the disk without the option", func() {
			i = install.New(context.Background(), s, install.WithUpgrader(upgrader))
			// the regular installation refuses a disk with any mounted partition
			Expect(i.Install(d)).To(MatchError(ContainSubstring("has active mountpoints")))
		})
	})
	It("resets the given deployment", func() {
		deployment.WithRecoveryPartition(0)(d)
		Expect(i.Reset(d)).To(Succeed())
		Expect(runner.MatchMilestones([][]string{
			{"systemd-repart"},
			{"btrfs", "subvolume", "create"},
		}))
	})
})
