/*
Copyright © 2025-2026 SUSE LLC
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

package upgrade_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/firmware"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/transaction"
	transmock "github.com/suse/elemental/v3/pkg/transaction/mock"
	"github.com/suse/elemental/v3/pkg/upgrade"
)

func TestUpgradeSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Upgrade test suite")
}

var _ = Describe("Upgrade", Label("upgrade"), func() {
	var runner *sysmock.Runner
	var mounter *sysmock.Mounter
	var syscall *sysmock.Syscall
	var fs vfs.FS
	var cleanup func()
	var s *sys.System
	var d *deployment.Deployment
	var u *upgrade.Upgrader
	var t *transmock.Transactioner
	var trans *transaction.Transaction

	BeforeEach(func() {
		var err error
		syscall = &sysmock.Syscall{}
		t = &transmock.Transactioner{}
		runner = sysmock.NewRunner()
		mounter = sysmock.NewMounter()
		fs, cleanup, err = sysmock.TestFS(map[string]any{
			"/dev/pts/empty":         []byte{},
			"/proc/empty":            []byte{},
			"/sys/empty":             []byte{},
			"/snapshot/path/empty":   []byte{},
			"/opt/overlaytree/empty": []byte{},
			"/opt/config.sh":         []byte{},
		})
		Expect(err).ToNot(HaveOccurred())
		s, err = sys.NewSystem(
			sys.WithMounter(mounter), sys.WithRunner(runner),
			sys.WithFS(fs), sys.WithLogger(log.New(log.WithDiscardAll())),
			sys.WithSyscall(syscall),
		)
		Expect(err).NotTo(HaveOccurred())

		d = deployment.DefaultDeployment()
		d.SourceOS = deployment.NewDirSrc("/some/dir")
		d.OverlayTree = deployment.NewDirSrc("/opt/overlaytree")
		d.CfgScript = "/opt/config.sh"
		Expect(d.Sanitize(s, deployment.CheckDiskDevice)).To(Succeed())
		u = upgrade.New(context.Background(), s, upgrade.WithTransaction(t), upgrade.WithBootManager(firmware.NewEfiBootManager(s)))

		trans = &transaction.Transaction{
			ID:   2,
			Path: "/snapshot/path",
		}
		t.Trans = trans
		t.SrcDigest = "imagedigest"
	})
	AfterEach(func() {
		cleanup()
	})
	It("upgrades to the given deployment", func() {
		Expect(u.Upgrade(d)).To(Succeed())
		Expect(d.SourceOS.GetDigest()).To(Equal("imagedigest"))
		Expect(runner.MatchMilestones([][]string{
			{"rsync"},
			{"/etc/elemental/config.sh"},
		}))
	})
	It("drops the release marker inherited from the previous snapshot", func() {
		// Snapshotted volumes such as /etc are merged into the new snapshot, marker included.
		marker := deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/release-manifest:1.2.3",
			OSImage:         "registry.example.com/base-os:1.2.3",
		}
		Expect(marker.Write(s, trans.Path)).To(Succeed())

		Expect(u.Upgrade(d)).To(Succeed())

		inherited, err := deployment.ParseReleaseMarker(s, trans.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(inherited).To(BeNil())

		By("still recording the source of the upgrade in the deployment file")
		written, err := deployment.Parse(s, trans.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(written.SourceOS.String()).To(Equal("dir:///some/dir"))
	})
	It("keeps the release marker that the overlay tree of an installation brings", func() {
		// The overlay tree is applied after the inherited marker is dropped.
		marker := deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/release-manifest:1.2.3",
			OSImage:         "registry.example.com/base-os:1.2.3",
		}
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "rsync" {
				for _, arg := range args {
					if strings.Contains(arg, "/opt/overlaytree/") {
						return []byte{}, marker.Write(s, trans.Path)
					}
				}
			}
			return []byte{}, nil
		}

		Expect(u.Upgrade(d)).To(Succeed())

		installed, err := deployment.ParseReleaseMarker(s, trans.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).NotTo(BeNil())
		Expect(*installed).To(Equal(marker))
	})
	It("records the release it is told in the new snapshot, in place of the inherited marker", func() {
		inherited := deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/release-manifest:1.2.3",
			OSImage:         "registry.example.com/base-os:1.2.3",
		}
		Expect(inherited.Write(s, trans.Path)).To(Succeed())
		target := deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/release-manifest:1.2.4",
			OSImage:         "registry.example.com/base-os:1.2.4",
		}
		u = upgrade.New(context.Background(), s, upgrade.WithTransaction(t), upgrade.WithBootManager(firmware.NewEfiBootManager(s)),
			upgrade.WithReleaseMarker(target))

		Expect(u.Upgrade(d)).To(Succeed())

		written, err := deployment.ParseReleaseMarker(s, trans.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(written).NotTo(BeNil())
		Expect(*written).To(Equal(target))
		data, err := fs.ReadFile(trans.Path + deployment.ReleaseMarkerFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(HavePrefix("# self-generated content, do not edit"))
	})
	It("writes the release it is told over a marker that the overlay tree brings", func() {
		fromOverlay := deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/release-manifest:1.2.3",
			OSImage:         "registry.example.com/base-os:1.2.3",
		}
		target := deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/release-manifest:1.2.4",
			OSImage:         "registry.example.com/base-os:1.2.4",
		}
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "rsync" {
				for _, arg := range args {
					if strings.Contains(arg, "/opt/overlaytree/") {
						return []byte{}, fromOverlay.Write(s, trans.Path)
					}
				}
			}
			return []byte{}, nil
		}
		u = upgrade.New(context.Background(), s, upgrade.WithTransaction(t), upgrade.WithBootManager(firmware.NewEfiBootManager(s)),
			upgrade.WithReleaseMarker(target))

		Expect(u.Upgrade(d)).To(Succeed())

		written, err := deployment.ParseReleaseMarker(s, trans.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(*written).To(Equal(target))
	})
	It("fails on transaction initialization", func() {
		t.InitErr = fmt.Errorf("init failed")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("initializing transaction: init failed"))
		Expect(t.RollbackCalled()).To(BeFalse())
	})
	It("fails on transaction start", func() {
		t.StartErr = fmt.Errorf("start failed")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("starting transaction: start failed"))
		Expect(t.RollbackCalled()).To(BeFalse())
	})
	It("fails on image sync", func() {
		t.UpgradeHelper.SyncError = fmt.Errorf("failed sync")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("syncing OS image content: failed sync"))
		Expect(t.RollbackCalled()).To(BeTrue())
	})
	It("fails on image merge", func() {
		t.UpgradeHelper.MergeError = fmt.Errorf("failed merge")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("merging RW volumes: failed merge"))
		Expect(t.RollbackCalled()).To(BeTrue())
	})
	It("fails on fstab update", func() {
		t.UpgradeHelper.FstabError = fmt.Errorf("failed fstab update")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("updating fstab: failed fstab update"))
		Expect(t.RollbackCalled()).To(BeTrue())
	})
	It("fails on locking snapshot", func() {
		t.UpgradeHelper.LockError = fmt.Errorf("failed lock")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("locking transaction '2': failed lock"))
		Expect(t.RollbackCalled()).To(BeTrue())
	})
	It("fails on unpacking overlay", func() {
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "rsync" {
				for _, arg := range args {
					if strings.Contains(arg, "/opt/overlaytree/") {
						return []byte{}, fmt.Errorf("failed to sync overlay tree")
					}
				}
			}
			return []byte{}, nil
		}
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("unpacking overlay tree: failed to sync overlay tree"))
		Expect(t.RollbackCalled()).To(BeTrue())
	})
	It("fails on config script execution", func() {
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "/etc/elemental/config.sh" {
				return []byte{}, fmt.Errorf("failed hook")
			}
			return []byte{}, nil
		}
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("executing configuration hook: failed hook"))
	})
	It("fails on transaction commit", func() {
		t.CommitErr = fmt.Errorf("commit failed")
		err := u.Upgrade(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("committing transaction: commit failed"))
		Expect(t.RollbackCalled()).To(BeTrue())
	})
	Describe("labels of the snapshots subvolumes snapper relabelled by a prefixed path", func() {
		const contextFile = "/etc/selinux/targeted/contexts/files/file_contexts"
		// The chroot of the test does not change the root: both trees are labelled as "/".
		relabels := func() [][]string {
			var found [][]string
			for _, cmd := range runner.GetCmds() {
				if slices.Equal(cmd, []string{"setfiles", "-i", contextFile, "/etc/.snapshots"}) {
					found = append(found, cmd)
				}
			}
			return found
		}
		BeforeEach(func() {
			Expect(vfs.MkdirAll(fs, filepath.Dir(contextFile), vfs.DirPerm)).To(Succeed())
			Expect(fs.WriteFile(contextFile, []byte("contexts"), vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(fs, "/etc/.snapshots/1", vfs.DirPerm)).To(Succeed())
			trans.BasePath = "/old/snapshot"
		})
		It("are put back on the new snapshot and on the running system, after everything else", func() {
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(relabels()).To(HaveLen(2))
			Expect(syscall.WasChrootCalledWith("/old/snapshot")).To(BeTrue())
			// each chroot ends with a sync: nothing but the two relabels closes the upgrade
			cmds := runner.GetCmds()
			relabel := relabels()[0]
			Expect(cmds[len(cmds)-4:]).To(Equal([][]string{relabel, {"sync"}, relabel, {"sync"}}))
		})
		It("are put back on the new snapshot only, if the transaction has no previous system", func() {
			trans.BasePath = ""
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(relabels()).To(HaveLen(1))
			Expect(syscall.WasChrootCalledWith("/old/snapshot")).To(BeFalse())
		})
		It("are put back on the running system only, if the upgrade fails", func() {
			t.CommitErr = fmt.Errorf("commit failed")
			Expect(u.Upgrade(d)).To(MatchError("committing transaction: commit failed"))
			Expect(t.RollbackCalled()).To(BeTrue())
			Expect(relabels()).To(HaveLen(1))
			Expect(syscall.WasChrootCalledWith("/old/snapshot")).To(BeTrue())
		})
		It("are put back on the running system if the transaction fails to start after it took its snapshots", func() {
			t.StartErr = fmt.Errorf("start failed")
			Expect(u.Upgrade(d)).To(MatchError("starting transaction: start failed"))
			Expect(relabels()).To(HaveLen(1))
			Expect(syscall.WasChrootCalledWith("/old/snapshot")).To(BeTrue())
		})
		It("do not fail the upgrade if they cannot be put back", func() {
			runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
				if cmd == "setfiles" && slices.Equal(args, []string{"-i", contextFile, "/etc/.snapshots"}) {
					return []byte{}, fmt.Errorf("setfiles failed")
				}
				return []byte{}, nil
			}
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(relabels()).To(HaveLen(2))
		})
		It("are left alone if no transaction was started", func() {
			t.Trans = nil
			t.StartErr = fmt.Errorf("start failed")
			Expect(u.Upgrade(d)).To(MatchError("starting transaction: start failed"))
			Expect(relabels()).To(BeEmpty())
		})
	})
	Describe("relabel of shared paths at the next boot", func() {
		const contexts = "/etc/selinux/targeted/contexts/files"
		const autorelabel = "/etc/selinux/.autorelabel"
		write := func(tree, name, content string) {
			path := filepath.Join(tree, name)
			Expect(vfs.MkdirAll(fs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
			Expect(fs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
		}
		BeforeEach(func() {
			// The chroot of the test does not change the root: the labelled tree is "/".
			for _, tree := range []string{"/", "/old/snapshot", trans.Path} {
				write(tree, contexts+"/file_contexts", "contexts")
				write(tree, "/etc/selinux/config", "SELINUXTYPE=targeted")
			}
			write("/old/snapshot", "/etc/selinux/.relabelled", "")
			trans.BasePath = "/old/snapshot"
			// an upgrade as the Lifecycle Manager runs it: the OS image only
			d.OverlayTree = nil
			d.CfgScript = ""
		})
		It("is not requested if the file contexts did not change", func() {
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(vfs.Exists(fs, autorelabel)).To(BeFalse())
		})
		It("is requested if the file contexts changed", func() {
			write(trans.Path, contexts+"/file_contexts", "other contexts")
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(vfs.Exists(fs, autorelabel)).To(BeTrue())
		})
		It("is requested if the transaction has no previous system", func() {
			trans.BasePath = ""
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(vfs.Exists(fs, autorelabel)).To(BeTrue())
		})
		It("is requested if an overlay tree is applied, which is not labelled by the upgrade", func() {
			d.OverlayTree = deployment.NewDirSrc("/opt/overlaytree")
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(vfs.Exists(fs, autorelabel)).To(BeTrue())
		})
		It("is requested if a configuration hook runs, which is not labelled by the upgrade", func() {
			d.CfgScript = "/opt/config.sh"
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(vfs.Exists(fs, autorelabel)).To(BeTrue())
		})
		It("is requested while the running system waits for a relabel itself", func() {
			write("/old/snapshot", autorelabel, "")
			Expect(u.Upgrade(d)).To(Succeed())
			Expect(vfs.Exists(fs, autorelabel)).To(BeTrue())
		})
	})
	Describe("boot entries of a transaction that fails", func() {
		// The ESP is mounted in the transaction: the boot loader of the new snapshot is installed there.
		const root = "/snapshot/path"
		const esp = root + "/boot"
		var editenvErr error
		write := func(path, content string) {
			Expect(vfs.MkdirAll(fs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
			Expect(fs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
		}
		// espState reads every file the boot loader keeps its entries in.
		espState := func() map[string]string {
			state := map[string]string{}
			if data, err := fs.ReadFile(esp + "/grubenv"); err == nil {
				state["grubenv"] = string(data)
			}
			if files, err := fs.ReadDir(esp + "/loader/entries"); err == nil {
				for _, f := range files {
					data, err := fs.ReadFile(filepath.Join(esp, "loader/entries", f.Name()))
					Expect(err).NotTo(HaveOccurred())
					state["entries/"+f.Name()] = string(data)
				}
			}
			return state
		}
		BeforeEach(func() {
			editenvErr = nil
			runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
				if cmd == "grub2-editenv" {
					switch args[1] {
					case "set":
						if editenvErr != nil && strings.HasPrefix(args[2], "next_entry=") {
							return nil, editenvErr
						}
						return nil, fs.WriteFile(args[0], []byte(strings.Join(args[2:], "\n")), vfs.FilePerm)
					case "list":
						return fs.ReadFile(args[0])
					}
				}
				if cmd == "efibootmgr" && slices.Contains(args, "--create") {
					return nil, fmt.Errorf("efibootmgr failed")
				}
				return []byte{}, nil
			}
			// what the boot loader installs from the new snapshot
			write(root+"/usr/share/efi/x86_64/shim.efi", "shim")
			write(root+"/usr/share/efi/x86_64/MokManager.efi", "MokManager")
			write(root+"/usr/share/efi/x86_64/grub.efi", "grub")
			Expect(vfs.MkdirAll(fs, root+"/usr/share/grub2", vfs.DirPerm)).To(Succeed())
			write(root+"/etc/os-release", "ID=sles\nPRETTY_NAME=New OS")
			write(root+"/usr/lib/modules/6.12.0-1-default/vmlinuz", "new kernel")
			write(root+"/usr/lib/modules/6.12.0-1-default/.vmlinuz.hmac", "new hmac")
			write(root+"/usr/lib/modules/6.12.0-1-default/initrd", "new initrd")
			u = upgrade.New(
				context.Background(), s, upgrade.WithTransaction(t), upgrade.WithBootManager(firmware.NewEfiBootManager(s)),
				upgrade.WithBootloader(bootloader.NewGrub(s)),
			)
		})
		Context("on an installed system", func() {
			var before map[string]string
			BeforeEach(func() {
				// snapshot 1 is the running system
				write(esp+"/grubenv", "entries=active 1 recovery")
				for _, entry := range []string{"active", "1"} {
					write(esp+"/loader/entries/"+entry, "display_name=Old OS\nlinux=/sles/6.11.0-1-default/vmlinuz\n"+
						"initrd=/sles/6.11.0-1-default/initrd\ncmdline=rootflags=subvol=@/.snapshots/1/snapshot")
				}
				write(esp+"/loader/entries/recovery", "display_name=Recovery\ncmdline=recovery")
				before = espState()
			})
			It("starts the new snapshot after a successful upgrade", func() {
				Expect(u.Upgrade(d)).To(Succeed())
				after := espState()
				Expect(after).To(HaveKey("entries/2"))
				Expect(after["entries/active"]).To(ContainSubstring("6.12.0-1-default"))
			})
			It("are put back if the commit fails", func() {
				t.CommitErr = fmt.Errorf("commit failed")
				Expect(u.Upgrade(d)).To(MatchError("committing transaction: commit failed"))
				Expect(t.RollbackCalled()).To(BeTrue())
				Expect(espState()).To(Equal(before))
			})
			It("are put back if the EFI boot entries cannot be created", func() {
				d.Firmware = &deployment.FirmwareConfig{
					BootEntries: []*firmware.EfiBootEntry{{Label: "test", Loader: "loader", Disk: "/dev/sdz"}},
				}
				err := u.Upgrade(d)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(HavePrefix("creating EFI boot entries"))
				Expect(t.RollbackCalled()).To(BeTrue())
				Expect(espState()).To(Equal(before))
			})
			It("are put back if installing the boot loader fails after it wrote the entries", func() {
				editenvErr = fmt.Errorf("editenv failed")
				err := u.Upgrade(d)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(HavePrefix("installing bootloader"))
				Expect(espState()).To(Equal(before))
			})
			It("keep loading the previous kernel and initrd of the same kernel version, also if the commit fails", func() {
				// the running snapshot loads files of the kernel version the new snapshot has, with another initrd
				const legacy = "/sles/6.12.0-1-default"
				write(esp+legacy+"/vmlinuz", "new kernel")
				write(esp+legacy+"/.vmlinuz.hmac", "new hmac")
				write(esp+legacy+"/initrd", "old initrd")
				for _, entry := range []string{"active", "1"} {
					write(esp+"/loader/entries/"+entry, "display_name=Old OS\nlinux="+legacy+"/vmlinuz\n"+
						"initrd="+legacy+"/initrd\ncmdline=rootflags=subvol=@/.snapshots/1/snapshot")
				}
				before = espState()

				Expect(u.Upgrade(d)).To(Succeed())
				Expect(fs.ReadFile(esp + legacy + "/initrd")).To(Equal([]byte("old initrd")))
				Expect(espState()["entries/1"]).To(Equal(before["entries/1"]))
				Expect(espState()["entries/2"]).NotTo(ContainSubstring(legacy + "/"))

				t.CommitErr = fmt.Errorf("commit failed")
				Expect(u.Upgrade(d)).To(MatchError("committing transaction: commit failed"))
				Expect(fs.ReadFile(esp + legacy + "/initrd")).To(Equal([]byte("old initrd")))
			})
			It("leave no kernel or initrd of the new snapshot behind if the commit fails", func() {
				t.CommitErr = fmt.Errorf("commit failed")
				Expect(u.Upgrade(d)).To(MatchError("committing transaction: commit failed"))
				Expect(vfs.Exists(fs, esp+"/sles")).To(BeTrue())
				dirs, err := fs.ReadDir(esp + "/sles")
				Expect(err).NotTo(HaveOccurred())
				Expect(dirs).To(BeEmpty())
			})
			It("stay if the transaction fails after its commit point", func() {
				t.CommitErr = fmt.Errorf("cleanup after commit failed")
				t.CommitPassesCommitPoint = true
				Expect(u.Upgrade(d)).To(MatchError(ContainSubstring("cleanup after commit failed")))
				after := espState()
				Expect(after).To(HaveKey("entries/2"))
				Expect(after["entries/active"]).To(ContainSubstring("6.12.0-1-default"))
			})
		})
		It("leave no entries behind on a first installation that fails", func() {
			t.CommitErr = fmt.Errorf("commit failed")
			Expect(u.Upgrade(d)).To(MatchError("committing transaction: commit failed"))
			Expect(espState()).To(BeEmpty())
		})
	})
	Describe("with a trial boot", func() {
		const root = "/snapshot/path"
		const esp = root + "/boot"
		var m *bootassessment.Manager
		var defaults []int
		write := func(path, content string) {
			ExpectWithOffset(1, vfs.MkdirAll(fs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
			ExpectWithOffset(1, fs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
		}
		read := func(path string) string {
			data, err := fs.ReadFile(path)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())
			return string(data)
		}
		exists := func(path string) bool {
			ok, _ := vfs.Exists(fs, path)
			return ok
		}
		value := func(path, key string) string {
			for line := range strings.SplitSeq(read(path), "\n") {
				if k, v, ok := strings.Cut(line, "="); ok && k == key {
					return v
				}
			}
			return ""
		}
		espState := func() map[string]string {
			state := map[string]string{"grubenv": read(esp + "/grubenv")}
			files, err := fs.ReadDir(esp + "/loader/entries")
			Expect(err).NotTo(HaveOccurred())
			for _, f := range files {
				state[f.Name()] = read(filepath.Join(esp, "loader/entries", f.Name()))
			}
			return state
		}
		cmdline := func(id string) string { return "root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/" + id + "/snapshot" }
		BeforeEach(func() {
			defaults = nil
			runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
				if cmd != "grub2-editenv" {
					return []byte{}, nil
				}
				// keeps the other variables of the block, as the real one does
				vars := []string{}
				if data, err := fs.ReadFile(args[0]); err == nil && len(data) > 0 {
					vars = strings.Split(string(data), "\n")
				}
				switch args[1] {
				case "list":
					return []byte(strings.Join(vars, "\n")), nil
				case "set":
					for _, kv := range args[2:] {
						key, _, _ := strings.Cut(kv, "=")
						vars = slices.DeleteFunc(vars, func(l string) bool { return strings.HasPrefix(l, key+"=") })
						vars = append(vars, kv)
					}
				case "unset":
					vars = slices.DeleteFunc(vars, func(l string) bool { return strings.HasPrefix(l, args[2]+"=") })
				}
				return nil, fs.WriteFile(args[0], []byte(strings.Join(vars, "\n")), vfs.FilePerm)
			}
			write(root+"/usr/share/efi/x86_64/shim.efi", "shim")
			write(root+"/usr/share/efi/x86_64/MokManager.efi", "MokManager")
			write(root+"/usr/share/efi/x86_64/grub.efi", "grub")
			Expect(vfs.MkdirAll(fs, root+"/usr/share/grub2", vfs.DirPerm)).To(Succeed())
			write(root+"/etc/os-release", "ID=sles\nPRETTY_NAME=New OS")
			write(root+"/usr/lib/modules/6.12.0-1-default/vmlinuz", "new kernel")
			write(root+"/usr/lib/modules/6.12.0-1-default/.vmlinuz.hmac", "new hmac")
			write(root+"/usr/lib/modules/6.12.0-1-default/initrd", "new initrd")
			// snapshot 1 runs and is the default entry; it loads files of the shared layout of earlier versions
			const legacy = "/sles/6.11.0-1-default"
			write(esp+legacy+"/vmlinuz", "old kernel")
			write(esp+legacy+"/.vmlinuz.hmac", "old hmac")
			write(esp+legacy+"/initrd", "old initrd")
			write(esp+"/grubenv", "entries=active 1 recovery")
			for _, entry := range []string{"active", "1"} {
				write(esp+"/loader/entries/"+entry, "display_name=Old OS\nlinux="+legacy+"/vmlinuz\n"+
					"initrd="+legacy+"/initrd\ncmdline="+cmdline("1"))
			}
			write(esp+"/loader/entries/recovery", "display_name=Recovery\nlinux="+legacy+"/vmlinuz\ninitrd="+legacy+"/initrd\ncmdline=recovery")
			write("/proc/cmdline", cmdline("1"))
			write("/proc/sys/kernel/random/boot_id", "boot-a")
			write("/usr/bin/elemental3ctl", "tool")
			// what the snapper transaction adds to the command line of snapshot 2 (the mock adds nothing)
			d.BootConfig.KernelCmdline = "rootflags=subvol=@/.snapshots/2/snapshot"

			grub := bootloader.NewGrub(s, bootloader.WithFreeSpace(func(string) (uint64, uint64, error) { return 1 << 30, 4096, nil }))
			m = bootassessment.New(s, grub, bootassessment.WithESP(esp),
				bootassessment.WithExecutable(func() (string, error) { return "/usr/bin/elemental3ctl", nil }),
				bootassessment.WithSetDefault(func(id int) error { defaults = append(defaults, id); return nil }))
			u = upgrade.New(
				context.Background(), s, upgrade.WithTransaction(t), upgrade.WithBootManager(firmware.NewEfiBootManager(s)),
				upgrade.WithBootloader(grub), upgrade.WithTrial(m, bootassessment.DefaultConfig()),
			)
		})
		It("starts the new snapshot once on trial and keeps the running one the default", func() {
			before := espState()
			t.CommitPassesCommitPoint = true
			Expect(u.Upgrade(d)).To(Succeed())

			after := espState()
			Expect(after["active"]).To(Equal(before["active"]))
			Expect(after["1"]).To(Equal(before["1"]))
			Expect(value(esp+"/grubenv", "entries")).To(Equal("active 1 2 recovery trial")) // (as Prune orders them)
			Expect(value(esp+"/grubenv", "next_entry")).To(Equal("trial"))
			Expect(value(esp+"/loader/entries/trial", "cmdline")).To(HaveSuffix(" rd.timeout=300 rd.emergency=reboot rd.shell=0"))
			Expect(value(esp+"/loader/entries/2", "cmdline")).NotTo(ContainSubstring("rd.timeout"))
			Expect(read(esp + "/sles/6.11.0-1-default/initrd")).To(Equal("old initrd"))

			status, err := m.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(bootassessment.StateArmed))
			Expect(status.Pending).To(BeEmpty())
			Expect(status.TrialSnapshot).To(Equal(2))
			Expect(status.FallbackSnapshot).To(Equal(1))
			// the unit is in the running system, for the fallback, and in the new snapshot
			Expect(exists("/etc/systemd/system/" + bootassessment.UnitName)).To(BeTrue())
			Expect(exists(root + "/etc/systemd/system/" + bootassessment.UnitName)).To(BeTrue())
			Expect(read(bootassessment.DefaultDir + "/bin/elemental3ctl")).To(Equal("tool"))
		})
		It("stays armed if the transaction fails after its commit point", func() {
			t.CommitErr = fmt.Errorf("cleanup after commit failed")
			t.CommitPassesCommitPoint = true
			Expect(u.Upgrade(d)).To(MatchError(ContainSubstring("cleanup after commit failed")))
			status, err := m.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(bootassessment.StateArmed))
			Expect(status.Pending).To(BeEmpty())
			Expect(value(esp+"/grubenv", "next_entry")).To(Equal("trial"))
		})
		It("leaves no trial behind if the commit fails", func() {
			before := espState()
			t.CommitErr = fmt.Errorf("commit failed")
			Expect(u.Upgrade(d)).To(MatchError("committing transaction: commit failed"))
			Expect(espState()).To(Equal(before))
			status, err := m.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(bootassessment.StateNone))
			Expect(exists(bootassessment.DefaultDir + "/bin/elemental3ctl")).To(BeFalse())
		})
		It("is refused before the transaction starts while another trial is pending", func() {
			t.CommitPassesCommitPoint = true
			Expect(u.Upgrade(d)).To(Succeed())
			before := espState()
			t.Trans = &transaction.Transaction{ID: 3, Path: root}
			Expect(u.Upgrade(d)).To(MatchError(ContainSubstring("the trial of snapshot 2 is still pending")))
			Expect(espState()).To(Equal(before))
			Expect(t.RollbackCalled()).To(BeFalse())
		})
		It("is refused if the running snapshot is not the default entry's", func() {
			before := espState()
			write("/proc/cmdline", cmdline("4"))
			Expect(u.Upgrade(d)).To(MatchError(ContainSubstring("snapshot 4 runs, but the default boot entry starts snapshot 1")))
			Expect(espState()).To(Equal(before))
			Expect(t.RollbackCalled()).To(BeFalse())
		})
		It("labels the tool copy before it arms and again after the relabel of the shared RW paths", func() {
			write("/sys/fs/selinux/enforce", "1")
			t.CommitPassesCommitPoint = true
			Expect(u.Upgrade(d)).To(Succeed())
			copyPath := bootassessment.DefaultDir + "/bin/elemental3ctl"
			var order []string
			for _, c := range runner.GetCmds() {
				switch {
				case slices.Equal(c, []string{"chcon", "-t", "bin_t", copyPath}):
					order = append(order, "label")
				case len(c) > 0 && c[0] == "systemd-run" && slices.Contains(c, copyPath):
					order = append(order, "probe")
				}
			}
			Expect(order).To(Equal([]string{"label", "probe", "label"}))
		})
		It("is refused before the transaction starts if systemd cannot start the tool copy", func() {
			before := espState()
			grubenv := runner.SideEffect
			runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
				if cmd == "systemd-run" {
					return []byte("Job for elemental-boot-assessment-check.service failed because of unavailable resources or another system error.\n"),
						fmt.Errorf("exit status 1")
				}
				return grubenv(cmd, args...)
			}
			Expect(u.Upgrade(d)).To(MatchError(ContainSubstring("preparing the trial boot: no trial is armed: the boot assessment would give no verdict")))
			Expect(espState()).To(Equal(before))
			Expect(t.RollbackCalled()).To(BeFalse())
			Expect(exists(bootassessment.DefaultDir + "/bin/elemental3ctl")).To(BeFalse())
			Expect(exists("/etc/systemd/system/" + bootassessment.UnitName)).To(BeFalse())
			status, err := m.Status()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.State).To(Equal(bootassessment.StateNone))
		})
		It("is refused if the boot loader cannot boot a snapshot on trial", func() {
			u = upgrade.New(context.Background(), s, upgrade.WithTransaction(t), upgrade.WithTrial(m, bootassessment.DefaultConfig()))
			Expect(u.Upgrade(d)).To(MatchError(ContainSubstring("the boot loader cannot boot a snapshot on trial")))
		})
	})
	It("creates an efi boot entry", func() {
		efiBootMgrCalled := false
		disk := "/dev/sdz"
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			if cmd == "efibootmgr" {
				Expect(args).To(ContainElement(disk))
				Expect(args).To(ContainElement("loader"))
				efiBootMgrCalled = true
				return []byte{}, nil
			}
			return []byte{}, nil
		}

		d.Firmware = &deployment.FirmwareConfig{
			BootEntries: []*firmware.EfiBootEntry{
				{
					Label:  "test",
					Loader: "loader",
					Disk:   disk,
				},
			},
		}

		err := u.Upgrade(d)
		Expect(err).ToNot(HaveOccurred())
		Expect(efiBootMgrCalled).To(BeTrue())
	})
})
