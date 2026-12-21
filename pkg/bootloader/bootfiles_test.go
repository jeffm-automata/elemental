/*
Copyright © 2026 SUSE LLC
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

package bootloader_test

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Boot files of snapshots", Label("bootloader", "grub"), func() {
	const (
		root    = "/target/dir"
		esp     = root + "/boot"
		osDir   = esp + "/opensuse-tumbleweed"
		modules = root + "/usr/lib/modules"
		kver    = "6.14.4-1-default"
	)
	var tfs vfs.FS
	var cleanup func()
	var runner *sysmock.Runner
	var grub *bootloader.Grub
	var i bootloader.InstallCtx
	var free uint64

	write := func(path, content string) {
		ExpectWithOffset(1, vfs.MkdirAll(tfs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
		ExpectWithOffset(1, tfs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
	}
	read := func(path string) string {
		data, err := tfs.ReadFile(path)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return string(data)
	}
	entry := func(id, key string) string {
		return entryValue(tfs, esp, id, key)
	}
	// install installs the boot loader for the snapshot with the given id.
	install := func(id string) {
		i.EntryID = id
		i.KernelCmdline = "snapshot" + id
		ExpectWithOffset(1, grub.Install(i)).To(Succeed())
	}
	// tree returns every file of the ESP with its content.
	tree := func() map[string]string {
		files := map[string]string{}
		ExpectWithOffset(1, vfs.WalkDirFs(tfs, esp, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				files[path] = read(path)
			}
			return nil
		})).To(Succeed())
		return files
	}
	// bootFiles returns the files below the OS directory of the ESP.
	bootFiles := func() []string {
		var files []string
		for path := range tree() {
			if strings.HasPrefix(path, osDir+"/") {
				files = append(files, strings.TrimPrefix(path, osDir+"/"))
			}
		}
		return files
	}
	// expectBootable checks that every file each entry file loads exists, with the HMAC next to the kernel.
	expectBootable := func() {
		names, err := tfs.ReadDir(esp + "/loader/entries")
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		for _, name := range names {
			linux, initrd := entry(name.Name(), "linux"), entry(name.Name(), "initrd")
			ExpectWithOffset(1, exists(tfs, esp+linux)).To(BeTrue(), "entry %s: %s", name.Name(), linux)
			ExpectWithOffset(1, exists(tfs, esp+filepath.Dir(linux)+"/."+filepath.Base(linux)+".hmac")).
				To(BeTrue(), "entry %s: HMAC of %s", name.Name(), linux)
			ExpectWithOffset(1, exists(tfs, esp+initrd)).To(BeTrue(), "entry %s: %s", name.Name(), initrd)
		}
	}
	setInitrd := func(content string) { write(modules+"/"+kver+"/initrd", content) }
	setKernel := func(content string) { write(modules+"/"+kver+"/vmlinuz", content) }
	newKernelVersion := func() {
		Expect(tfs.RemoveAll(modules + "/" + kver)).To(Succeed())
		write(modules+"/6.15.0-1-default/vmlinuz", "6.15.0-1-default vmlinuz")
		write(modules+"/6.15.0-1-default/.vmlinuz.hmac", "6.15.0-1-default hmac")
		write(modules+"/6.15.0-1-default/initrd", "6.15.0-1-default initrd")
	}

	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(map[string]any{})
		Expect(err).NotTo(HaveOccurred())
		runner = sysmock.NewRunner()
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			switch filepath.Base(command) {
			case "grub2-editenv":
				switch args[1] {
				case "set":
					return nil, tfs.WriteFile(args[0], []byte(strings.Join(args[2:], "\n")), vfs.FilePerm)
				case "list":
					return tfs.ReadFile(args[0])
				}
				return nil, nil
			case "rsync":
				return nil, nil
			}
			return nil, fmt.Errorf("command '%s', %w", command, errors.ErrUnsupported)
		}
		s, err := sys.NewSystem(
			sys.WithSyscall(&sysmock.Syscall{}), sys.WithRunner(runner), sys.WithFS(tfs),
			sys.WithLogger(log.New(log.WithDiscardAll())), sys.WithMounter(sysmock.NewMounter()),
		)
		Expect(err).NotTo(HaveOccurred())
		free = 1 << 30
		grub = bootloader.NewGrub(s, bootloader.WithFreeSpace(func(string) (uint64, uint64, error) {
			return free, 4096, nil
		}))

		write(root+"/usr/share/efi/x86_64/shim.efi", "shim")
		write(root+"/usr/share/efi/x86_64/MokManager.efi", "MokManager")
		write(root+"/usr/share/efi/x86_64/grub.efi", "grub")
		Expect(vfs.MkdirAll(tfs, root+"/usr/share/grub2", vfs.DirPerm)).To(Succeed())
		write(root+"/etc/os-release", "ID=opensuse-tumbleweed\nNAME=openSUSE Tumbleweed")
		setKernel(kver + " vmlinuz")
		write(modules+"/"+kver+"/.vmlinuz.hmac", kver+" hmac")
		setInitrd(kver + " initrd")
		write("/tmp/extensions/ext", "extension")

		i = bootloader.InstallCtx{RootDir: root, Target: esp, ESPLabel: "EFI", InitrdExtensions: []string{"/tmp/extensions/ext"}}
	})
	AfterEach(func() {
		cleanup()
	})

	DescribeTable("a second snapshot",
		func(change func(), sameKernel, sameInitrd bool, files int) {
			install("1")
			linux1, initrd1 := entry("1", "linux"), entry("1", "initrd")
			kernel1, initrdData1 := read(esp+linux1), read(esp+initrd1)

			change()
			install("2")

			// The entry of the first snapshot loads the files it loaded before, with the same content.
			Expect(entry("1", "linux")).To(Equal(linux1))
			Expect(entry("1", "initrd")).To(Equal(initrd1))
			Expect(read(esp + linux1)).To(Equal(kernel1))
			Expect(read(esp + initrd1)).To(Equal(initrdData1))

			if sameKernel {
				Expect(entry("2", "linux")).To(Equal(linux1))
			} else {
				Expect(entry("2", "linux")).NotTo(Equal(linux1))
			}
			if sameInitrd {
				Expect(entry("2", "initrd")).To(Equal(initrd1))
			} else {
				Expect(entry("2", "initrd")).NotTo(Equal(initrd1))
			}
			Expect(entry(bootloader.DefaultBootID, "linux")).To(Equal(entry("2", "linux")))
			Expect(entry(bootloader.DefaultBootID, "initrd")).To(Equal(entry("2", "initrd")))

			// Identical files are stored once: kernel, HMAC and initrd per distinct content.
			Expect(bootFiles()).To(HaveLen(files))
			expectBootable()
		},
		Entry("with identical files shares them", func() {}, true, true, 3),
		Entry("with a new initrd of the same kernel version keeps the old initrd",
			func() { setInitrd(kver + " initrd, rebuilt") }, true, false, 4),
		Entry("with other initrd extensions keeps the old initrd",
			func() { i.InitrdExtensions = nil }, true, false, 4),
		Entry("with a rebuilt kernel of the same version keeps the old kernel",
			func() { setKernel(kver + " vmlinuz, rebuilt") }, false, false, 6),
		Entry("with a new kernel version keeps the old kernel",
			newKernelVersion, false, false, 6),
	)

	It("rewrites a boot file whose content does not match its name", func() {
		install("1")
		initrd := esp + entry("1", "initrd")
		good := read(initrd)
		write(initrd, "damaged")
		install("2")
		Expect(entry("2", "initrd")).To(Equal(entry("1", "initrd")))
		Expect(read(initrd)).To(Equal(good))
	})

	Describe("free space on the ESP", func() {
		It("refuses before anything is written when the new files do not fit", func() {
			install("1")
			setInitrd(kver + " initrd, rebuilt")
			before := tree()
			runner.ClearCmds()
			// 16 MiB are kept spare; the new initrd needs one more block.
			free = 16 << 20

			i.EntryID = "2"
			err := grub.Install(i)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not enough free space on the ESP '/target/dir/boot'"))
			Expect(err.Error()).To(ContainSubstring("nothing was changed"))
			Expect(tree()).To(Equal(before))
			// not even the environment block or the EFI applications were touched
			for _, cmd := range runner.GetCmds() {
				Expect(cmd).NotTo(ContainElement("set"))
				Expect(cmd[0]).NotTo(Equal("rsync"))
			}
		})
		It("needs no space for files that are on the ESP already", func() {
			install("1")
			free = 16 << 20
			install("2")
			Expect(entry("2", "initrd")).To(Equal(entry("1", "initrd")))
		})
		It("counts and removes the boot files no entry names", func() {
			install("1")
			// left behind by an interrupted installation: a whole kernel directory and a half written initrd
			write(osDir+"/6.0.0-1-default-0123456789abcdef/vmlinuz", strings.Repeat("k", 8192))
			kernelDir := filepath.Dir(esp + entry("1", "linux"))
			write(kernelDir+"/.initrd-0123456789abcdef.new", "partial")
			setInitrd(kver + " initrd, rebuilt")
			free = 16 << 20

			install("2")
			Expect(vfs.Exists(tfs, osDir+"/6.0.0-1-default-0123456789abcdef")).To(BeFalse())
			Expect(vfs.Exists(tfs, kernelDir+"/.initrd-0123456789abcdef.new")).To(BeFalse())
			expectBootable()
		})
	})

	Describe("pruning", func() {
		DescribeTable("frees the files no entry needs and keeps those an entry needs",
			func(recovery bool) {
				if recovery {
					i.RecKernelCmdline = "recovery"
				}
				install("1")
				initrd1 := esp + entry("1", "initrd")
				setInitrd(kver + " initrd, rebuilt")
				install("2")
				install("3")

				Expect(grub.Prune(root, esp, []int{3})).To(Succeed())
				Expect(vfs.Exists(tfs, esp+"/loader/entries/1")).To(BeFalse())
				Expect(vfs.Exists(tfs, esp+"/loader/entries/2")).To(BeFalse())
				// the recovery entry is written once and keeps loading the files of the first snapshot
				Expect(vfs.Exists(tfs, initrd1)).To(Equal(recovery))
				Expect(bootFiles()).To(HaveLen(map[bool]int{false: 3, true: 4}[recovery]))
				expectBootable()
			},
			Entry("without a recovery entry", false),
			Entry("with a recovery entry", true),
		)
		It("keeps a file an entry file names that the list of entries does not show", func() {
			install("1")
			initrd1 := esp + entry("1", "initrd")
			Expect(vfs.CopyFile(tfs, esp+"/loader/entries/1", esp+"/loader/entries/7")).To(Succeed())
			setInitrd(kver + " initrd, rebuilt")
			install("2")
			Expect(grub.Prune(root, esp, []int{2})).To(Succeed())
			Expect(vfs.Exists(tfs, initrd1)).To(BeTrue())
			expectBootable()
		})
		It("frees the files of an OS that is no longer installed", func() {
			install("1")
			oldDir := esp + "/old-os/" + kver
			write(oldDir+"/vmlinuz", "old")
			write(oldDir+"/.vmlinuz.hmac", "old")
			write(oldDir+"/initrd", "old")
			write(esp+"/loader/entries/1", "linux=/old-os/"+kver+"/vmlinuz\ninitrd=/old-os/"+kver+"/initrd")
			install("2")
			Expect(grub.Prune(root, esp, []int{2})).To(Succeed())
			Expect(vfs.Exists(tfs, oldDir)).To(BeFalse())
			expectBootable()
		})
	})

	Describe("an ESP of the shared layout", func() {
		// Earlier versions of this tool stored one kernel and initrd per kernel version, shared by all entries
		// and rewritten in place.
		const legacy = "/opensuse-tumbleweed/" + kver
		BeforeEach(func() {
			write(esp+legacy+"/vmlinuz", "legacy kernel")
			write(esp+legacy+"/.vmlinuz.hmac", "legacy hmac")
			write(esp+legacy+"/initrd", "legacy initrd")
			for _, id := range []string{bootloader.DefaultBootID, "1"} {
				write(esp+"/loader/entries/"+id, "display_name=Old\nlinux="+legacy+"/vmlinuz\ninitrd="+legacy+
					"/initrd\ncmdline=snapshot1")
			}
			write(esp+"/grubenv", "entries=active 1")
		})
		It("keeps the files of its entries as they are and gives a new snapshot its own", func() {
			before := map[string]string{}
			for _, f := range []string{"vmlinuz", ".vmlinuz.hmac", "initrd"} {
				before[f] = read(esp + legacy + "/" + f)
			}
			entry1 := read(esp + "/loader/entries/1")

			install("2")
			Expect(read(esp + "/loader/entries/1")).To(Equal(entry1))
			for f, content := range before {
				Expect(read(esp + legacy + "/" + f)).To(Equal(content))
			}
			Expect(entry("2", "linux")).NotTo(HavePrefix(legacy + "/"))
			Expect(read(esp + entry("2", "initrd"))).To(HavePrefix("extension"))

			Expect(grub.Prune(root, esp, []int{1, 2})).To(Succeed())
			Expect(bootFiles()).To(HaveLen(6))
			expectBootable()

			install("3")
			Expect(grub.Prune(root, esp, []int{2, 3})).To(Succeed())
			Expect(vfs.Exists(tfs, esp+legacy)).To(BeFalse())
			Expect(bootFiles()).To(HaveLen(3))
			expectBootable()
		})
	})

	It("leaves every remaining entry bootable after an interrupted upgrade", func() {
		install("1")
		kernel1, initrd1 := read(esp+entry("1", "linux")), read(esp+entry("1", "initrd"))

		// snapshot 2 got its boot files and entries, then the power went before the commit and the prune
		setInitrd(kver + " initrd 2")
		install("2")
		initrd2 := esp + entry("2", "initrd")
		write(filepath.Dir(initrd2)+"/.initrd-fedcba9876543210.new", "half written")

		// the next transaction removes snapshot 2, installs snapshot 3 and prunes
		setInitrd(kver + " initrd 3")
		install("3")
		Expect(grub.Prune(root, esp, []int{1, 3})).To(Succeed())

		Expect(vfs.Exists(tfs, esp+"/loader/entries/2")).To(BeFalse())
		Expect(vfs.Exists(tfs, initrd2)).To(BeFalse())
		Expect(vfs.Exists(tfs, filepath.Dir(initrd2)+"/.initrd-fedcba9876543210.new")).To(BeFalse())
		Expect(read(esp + entry("1", "linux"))).To(Equal(kernel1))
		Expect(read(esp + entry("1", "initrd"))).To(Equal(initrd1))
		Expect(read(esp + entry("3", "initrd"))).To(HaveSuffix(kver + " initrd 3"))
		Expect(bootFiles()).To(HaveLen(4))
		expectBootable()
	})

	Describe("saved boot entries", func() {
		It("are put back with the files they load, and the files of the failed installation are removed", func() {
			install("1")
			before := tree()

			restore, err := grub.SaveBootEntries(esp)
			Expect(err).NotTo(HaveOccurred())
			setInitrd(kver + " initrd, rebuilt")
			install("2")
			Expect(bootFiles()).To(HaveLen(4))

			Expect(restore()).To(Succeed())
			after := tree()
			for path, content := range before {
				if strings.HasPrefix(path, osDir+"/") || strings.Contains(path, "/loader/entries/") {
					Expect(after).To(HaveKeyWithValue(path, content))
				}
			}
			Expect(bootFiles()).To(HaveLen(3))
			expectBootable()
		})
		It("leave no boot files behind on an ESP that had none", func() {
			restore, err := grub.SaveBootEntries(esp)
			Expect(err).NotTo(HaveOccurred())
			install("1")
			Expect(restore()).To(Succeed())
			Expect(bootFiles()).To(BeEmpty())
			Expect(vfs.Exists(tfs, esp+"/EFI/ELEMENTAL/grub.cfg")).To(BeTrue())
		})
	})
})

func exists(tfs vfs.FS, path string) bool {
	ok, err := vfs.Exists(tfs, path)
	ExpectWithOffset(2, err).NotTo(HaveOccurred())
	return ok
}
