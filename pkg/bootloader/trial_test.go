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

package bootloader_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// failedCommand is the error the runner returns for a command that printed stderr on its standard error and exited
// with status 1: what a real grub2-editenv gives when it cannot write.
func failedCommand(stderr string) error {
	_, err := exec.Command("sh", "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", stderr).Output()
	ExpectWithOffset(1, err).To(HaveOccurred())
	return err
}

// editenv is a grub2-editenv that keeps the other variables of the block on 'set', as the real one does, and knows
// 'unset'. failSet, if it returns an error for a 'set', makes that call fail without writing.
func editenv(tfs vfs.FS, failSet func(path string, vars []string) error) func(string, ...string) ([]byte, error) {
	return func(command string, args ...string) ([]byte, error) {
		switch filepath.Base(command) {
		case "grub2-editenv":
			path := args[0]
			var lines []string
			if data, err := tfs.ReadFile(path); err == nil && len(data) > 0 {
				lines = strings.Split(string(data), "\n")
			}
			drop := func(key string) {
				lines = slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, key+"=") })
			}
			switch args[1] {
			case "list":
				if _, err := tfs.Stat(path); err != nil {
					return nil, err
				}
				return []byte(strings.Join(lines, "\n")), nil
			case "set":
				if failSet != nil {
					if err := failSet(path, args[2:]); err != nil {
						return nil, err
					}
				}
				for _, kv := range args[2:] {
					key, _, _ := strings.Cut(kv, "=")
					drop(key)
					lines = append(lines, kv)
				}
			case "unset":
				for _, key := range args[2:] {
					drop(key)
				}
			}
			return nil, tfs.WriteFile(path, []byte(strings.Join(lines, "\n")), vfs.FilePerm)
		case "rsync":
			return nil, nil
		}
		return nil, fmt.Errorf("command '%s', %w", command, errors.ErrUnsupported)
	}
}

var _ = Describe("Trial boot command line", Label("bootloader", "trial"), func() {
	DescribeTable("bounds the early boot once",
		func(cmdline string, want string) {
			Expect(bootloader.TrialCmdline(cmdline, 300)).To(Equal(want))
		},
		Entry("adds the three words", "root=LABEL=SYSTEM quiet",
			"root=LABEL=SYSTEM quiet rd.timeout=300 rd.emergency=reboot rd.shell=0"),
		Entry("keeps an operator's larger rd.timeout", "root=X rd.timeout=900 quiet",
			"root=X quiet rd.timeout=900 rd.emergency=reboot rd.shell=0"),
		Entry("keeps an operator's smaller rd.timeout", "root=X rd.timeout=120",
			"root=X rd.timeout=120 rd.emergency=reboot rd.shell=0"),
		Entry("replaces rd.timeout=0, which means no limit", "root=X rd.timeout=0",
			"root=X rd.timeout=300 rd.emergency=reboot rd.shell=0"),
		Entry("replaces a value that is no number", "root=X rd.timeout=abc",
			"root=X rd.timeout=300 rd.emergency=reboot rd.shell=0"),
		Entry("replaces other emergency and shell settings", "root=X rd.emergency=halt rd.shell rd.shell=1 quiet",
			"root=X quiet rd.timeout=300 rd.emergency=reboot rd.shell=0"),
		Entry("writes rd.timeout once", "rd.timeout=600 root=X rd.timeout=0",
			"root=X rd.timeout=600 rd.emergency=reboot rd.shell=0"),
		Entry("works on an empty line", "", "rd.timeout=300 rd.emergency=reboot rd.shell=0"),
		Entry("leaves look-alikes alone", "rd.timeouts=1 xrd.shell=1",
			"rd.timeouts=1 xrd.shell=1 rd.timeout=300 rd.emergency=reboot rd.shell=0"),
	)
	DescribeTable("finds the snapshot a command line boots",
		func(cmdline string, want int) {
			Expect(bootloader.SnapshotOfCmdline(cmdline)).To(Equal(want))
		},
		Entry("plain", "root=LABEL=SYSTEM rootfstype=btrfs rootflags=subvol=@/.snapshots/12/snapshot quiet", 12),
		Entry("at the end", "rootflags=subvol=@/.snapshots/3/snapshot", 3),
		Entry("with other mount options", "rootflags=ro,subvol=@/.snapshots/7/snapshot,compress=zstd", 7),
		Entry("none", "root=LABEL=SYSTEM quiet", 0),
		Entry("another subvolume", "rootflags=subvol=@/.snapshots/7/snapshotx", 0),
	)
})

var _ = Describe("Trial boot", Label("bootloader", "grub", "trial"), func() {
	const (
		root    = "/target/dir"
		esp     = root + "/boot"
		modules = root + "/usr/lib/modules"
		kver    = "6.14.4-1-default"
	)
	var tfs vfs.FS
	var cleanup func()
	var runner *sysmock.Runner
	var grub *bootloader.Grub
	var i bootloader.InstallCtx
	var failSet func(path string, vars []string) error

	write := func(path, content string) {
		ExpectWithOffset(1, vfs.MkdirAll(tfs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
		ExpectWithOffset(1, tfs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
	}
	read := func(path string) string {
		data, err := tfs.ReadFile(path)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return string(data)
	}
	entry := func(id, key string) string { return entryValue(tfs, esp, id, key) }
	cmdline := func(id string) string {
		return "root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/" + id + "/snapshot quiet"
	}
	grubenv := func() map[string]string {
		vars := map[string]string{}
		for line := range strings.SplitSeq(read(esp+"/grubenv"), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				vars[k] = v
			}
		}
		return vars
	}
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
	// filesOf returns the content of the kernel, its HMAC and the initrd the entry loads.
	filesOf := func(id string) map[string]string {
		linux, initrd := entry(id, "linux"), entry(id, "initrd")
		return map[string]string{
			linux:  read(esp + linux),
			initrd: read(esp + initrd),
			"hmac": read(esp + filepath.Dir(linux) + "/." + filepath.Base(linux) + ".hmac"),
		}
	}
	// expectBootable checks that every listed entry has its file and every file it loads exists.
	expectBootable := func() {
		for _, id := range strings.Fields(grubenv()["entries"]) {
			ExpectWithOffset(1, exists(tfs, esp+"/loader/entries/"+id)).To(BeTrue(), "entry %s", id)
			ExpectWithOffset(1, exists(tfs, esp+entry(id, "linux"))).To(BeTrue(), "kernel of %s", id)
			ExpectWithOffset(1, exists(tfs, esp+entry(id, "initrd"))).To(BeTrue(), "initrd of %s", id)
		}
	}
	install := func(id string) {
		i.EntryID = id
		i.KernelCmdline = cmdline(id)
		ExpectWithOffset(1, grub.Install(i)).To(Succeed())
	}
	// arm installs snapshot 2, with another initrd than snapshot 1's, on trial with snapshot 1 as the fallback.
	arm := func() error {
		write(modules+"/"+kver+"/initrd", "initrd of snapshot 2")
		i.EntryID = "2"
		i.KernelCmdline = cmdline("2")
		i.Trial = &bootloader.TrialCtx{FallbackID: "1", RootWait: 300}
		return grub.Install(i)
	}

	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(map[string]any{})
		Expect(err).NotTo(HaveOccurred())
		failSet = nil
		runner = sysmock.NewRunner()
		runner.SideEffect = editenv(tfs, func(path string, vars []string) error {
			if failSet != nil {
				return failSet(path, vars)
			}
			return nil
		})
		s, err := sys.NewSystem(
			sys.WithSyscall(&sysmock.Syscall{}), sys.WithRunner(runner), sys.WithFS(tfs),
			sys.WithLogger(log.New(log.WithDiscardAll())), sys.WithMounter(sysmock.NewMounter()),
		)
		Expect(err).NotTo(HaveOccurred())
		grub = bootloader.NewGrub(s, bootloader.WithFreeSpace(func(string) (uint64, uint64, error) { return 1 << 30, 4096, nil }))

		write(root+"/usr/share/efi/x86_64/shim.efi", "shim")
		write(root+"/usr/share/efi/x86_64/MokManager.efi", "MokManager")
		write(root+"/usr/share/efi/x86_64/grub.efi", "grub")
		Expect(vfs.MkdirAll(tfs, root+"/usr/share/grub2", vfs.DirPerm)).To(Succeed())
		write(root+"/etc/os-release", "ID=opensuse-tumbleweed\nNAME=openSUSE Tumbleweed")
		write(modules+"/"+kver+"/vmlinuz", "kernel")
		write(modules+"/"+kver+"/.vmlinuz.hmac", "hmac")
		write(modules+"/"+kver+"/initrd", "initrd of snapshot 1")

		i = bootloader.InstallCtx{RootDir: root, Target: esp, ESPLabel: "EFI", RecKernelCmdline: "recovery"}
		install("1")
	})
	AfterEach(func() {
		cleanup()
	})

	Describe("arming", func() {
		It("starts the new snapshot once and leaves the default entry on the running one", func() {
			before := tree()
			fallbackFiles := filesOf("1")

			Expect(arm()).To(Succeed())

			Expect(read(esp + "/loader/entries/active")).To(Equal(before[esp+"/loader/entries/active"]))
			Expect(read(esp + "/loader/entries/1")).To(Equal(before[esp+"/loader/entries/1"]))
			Expect(grubenv()["entries"]).To(Equal("active 2 1 recovery trial"))
			Expect(grubenv()["next_entry"]).To(Equal(bootloader.TrialBootID))
			Expect(entry("trial", "linux")).To(Equal(entry("2", "linux")))
			Expect(entry("trial", "initrd")).To(Equal(entry("2", "initrd")))
			Expect(entry("trial", "initrd")).NotTo(Equal(entry("1", "initrd")))
			Expect(entry("trial", "display_name")).To(Equal("openSUSE Tumbleweed (2, trial)"))
			// the fallback's kernel and initrd are untouched
			Expect(filesOf("1")).To(Equal(fallbackFiles))

			state, err := grub.BootState(esp)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ActiveSnapshot).To(Equal(1))
			Expect(state.TrialSnapshot).To(Equal(2))
			Expect(state.NextEntry).To(Equal("trial"))
			expectBootable()
		})
		It("bounds the early boot of the trial entry and of no other entry", func() {
			Expect(arm()).To(Succeed())
			Expect(entry("trial", "cmdline")).To(Equal(cmdline("2") + " rd.timeout=300 rd.emergency=reboot rd.shell=0"))
			for _, id := range []string{"active", "1", "2", "recovery"} {
				Expect(entry(id, "cmdline")).NotTo(ContainSubstring("rd."), "entry %s", id)
			}
		})
		It("keeps the operator's rd.timeout on the trial entry and adds none to the others", func() {
			write(modules+"/"+kver+"/initrd", "initrd of snapshot 2")
			i.EntryID = "2"
			i.KernelCmdline = cmdline("2") + " rd.timeout=900"
			i.Trial = &bootloader.TrialCtx{FallbackID: "1", RootWait: 300}
			Expect(grub.Install(i)).To(Succeed())
			Expect(entry("trial", "cmdline")).To(Equal(cmdline("2") + " rd.timeout=900 rd.emergency=reboot rd.shell=0"))
			Expect(entry("2", "cmdline")).To(Equal(cmdline("2") + " rd.timeout=900"))
		})
		It("replaces a one-shot boot somebody else asked for", func() {
			Expect(runner.SideEffect("grub2-editenv", esp+"/grubenv", "set", "next_entry=recovery")).Error().NotTo(HaveOccurred())
			Expect(arm()).To(Succeed())
			Expect(grubenv()["next_entry"]).To(Equal(bootloader.TrialBootID))
		})
		It("accepts a fallback that loads files of the shared layout of earlier versions, and leaves them alone", func() {
			const legacy = "/opensuse-tumbleweed/" + kver
			write(esp+legacy+"/vmlinuz", "kernel")
			write(esp+legacy+"/.vmlinuz.hmac", "hmac")
			write(esp+legacy+"/initrd", "initrd of snapshot 1")
			for _, id := range []string{"active", "1"} {
				Expect(runner.SideEffect("grub2-editenv", esp+"/loader/entries/"+id, "set",
					"linux="+legacy+"/vmlinuz", "initrd="+legacy+"/initrd")).Error().NotTo(HaveOccurred())
			}
			Expect(arm()).To(Succeed())
			Expect(read(esp + legacy + "/initrd")).To(Equal("initrd of snapshot 1"))
			Expect(entry("trial", "initrd")).NotTo(HavePrefix(legacy + "/"))
		})
		It("accepts a fallback that loads a copy kept elsewhere on the ESP under a name like a content name", func() {
			// A copy another program made of the fallback's files before this version ran, in a directory named
			// <kernel version>-<16 hex digits> of another hash: only its presence can be checked.
			const kept = "/e3m/prev/" + kver + "-0123456789abcdef"
			write(esp+kept+"/vmlinuz", "kernel")
			write(esp+kept+"/.vmlinuz.hmac", "hmac")
			write(esp+kept+"/initrd-fedcba9876543210", "initrd of snapshot 1")
			for _, id := range []string{"active", "1"} {
				Expect(runner.SideEffect("grub2-editenv", esp+"/loader/entries/"+id, "set",
					"linux="+kept+"/vmlinuz", "initrd="+kept+"/initrd-fedcba9876543210")).Error().NotTo(HaveOccurred())
			}
			Expect(arm()).To(Succeed())
			Expect(read(esp + kept + "/initrd-fedcba9876543210")).To(Equal("initrd of snapshot 1"))
			Expect(entry("1", "linux")).To(Equal(kept + "/vmlinuz"))
			Expect(entry("trial", "initrd")).NotTo(HavePrefix(kept + "/"))
		})
		It("still refuses a damaged fallback file of its own layout next to such a copy", func() {
			write(esp+"/e3m/prev/"+kver+"-0123456789abcdef/vmlinuz", "kernel")
			write(esp+entry("1", "initrd"), "damaged initrd")
			Expect(arm()).To(MatchError(ContainSubstring("does not have the content its name says")))
		})
		DescribeTable("is refused before anything is written",
			func(prepare func(), message string) {
				write(modules+"/"+kver+"/initrd", "initrd of snapshot 2")
				prepare()
				before := tree()
				i.EntryID = "2"
				i.KernelCmdline = cmdline("2")
				if i.Trial == nil {
					i.Trial = &bootloader.TrialCtx{FallbackID: "1", RootWait: 300}
				}
				err := grub.Install(i)
				Expect(err).To(MatchError(ContainSubstring(message)))
				Expect(err).To(MatchError(HavePrefix("preparing the trial boot: ")))
				Expect(tree()).To(Equal(before))
			},
			Entry("without a root device wait", func() {
				i.Trial = &bootloader.TrialCtx{FallbackID: "1", RootWait: 0}
			}, "must be a positive number of seconds"),
			Entry("without a fallback", func() {
				i.Trial = &bootloader.TrialCtx{RootWait: 300}
			}, "cannot be the fallback"),
			Entry("with the new entry as its own fallback", func() {
				i.Trial = &bootloader.TrialCtx{FallbackID: "2", RootWait: 300}
			}, "cannot be the fallback"),
			Entry("with a fallback the menu does not list", func() {
				i.Trial = &bootloader.TrialCtx{FallbackID: "7", RootWait: 300}
			}, "does not list"),
			Entry("when the default entry starts another snapshot than the fallback", func() {
				Expect(runner.SideEffect("grub2-editenv", esp+"/loader/entries/active", "set", "cmdline="+cmdline("9"))).
					Error().NotTo(HaveOccurred())
			}, "the default entry does not start what entry '1' starts"),
			Entry("when the fallback's initrd is missing", func() {
				Expect(tfs.Remove(esp + entry("1", "initrd"))).To(Succeed())
			}, "boot file"),
			Entry("when the fallback's initrd is empty", func() {
				write(esp+entry("1", "initrd"), "")
			}, "is not a file with content"),
			Entry("when the fallback's initrd is not what its name says", func() {
				write(esp+entry("1", "initrd"), "damaged initrd")
			}, "does not have the content its name says"),
			Entry("when the fallback's kernel is not what its directory name says", func() {
				write(esp+entry("1", "linux"), "damaged kernel")
			}, "does not have the content its directory name says"),
			Entry("when the fallback's kernel has lost its HMAC", func() {
				Expect(tfs.Remove(esp + filepath.Dir(entry("1", "linux")) + "/.vmlinuz.hmac")).To(Succeed())
			}, "kernel HMAC of entry '1'"),
			Entry("when a trial is set up already", func() {
				Expect(runner.SideEffect("grub2-editenv", esp+"/grubenv", "set", "entries=active 1 recovery trial")).
					Error().NotTo(HaveOccurred())
			}, "already set up"),
		)
	})

	Describe("confirming", func() {
		BeforeEach(func() {
			Expect(arm()).To(Succeed())
		})
		It("makes the tried snapshot the default entry, without the bound, and removes the trial entry", func() {
			Expect(grub.ConfirmTrial(esp, "2")).To(Succeed())
			Expect(entry("active", "linux")).To(Equal(entry("2", "linux")))
			Expect(entry("active", "initrd")).To(Equal(entry("2", "initrd")))
			Expect(entry("active", "cmdline")).To(Equal(cmdline("2")))
			Expect(entry("active", "display_name")).To(Equal("openSUSE Tumbleweed"))
			Expect(grubenv()["entries"]).To(Equal("active 2 1 recovery"))
			Expect(grubenv()).NotTo(HaveKey("next_entry"))
			Expect(exists(tfs, esp+"/loader/entries/trial")).To(BeFalse())
			Expect(exists(tfs, esp+"/loader/entries/.active.new")).To(BeFalse())
			state, err := grub.BootState(esp)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ActiveSnapshot).To(Equal(2))
			Expect(state.TrialSnapshot).To(BeZero())
			expectBootable()
		})
		It("keeps the default entry on the fallback if the new default entry cannot be written", func() {
			before := read(esp + "/loader/entries/active")
			failSet = func(path string, _ []string) error {
				if strings.HasSuffix(path, ".active.new") {
					return fmt.Errorf("ESP write failed")
				}
				return nil
			}
			Expect(grub.ConfirmTrial(esp, "2")).To(MatchError(ContainSubstring("ESP write failed")))
			Expect(read(esp + "/loader/entries/active")).To(Equal(before))
			expectBootable()
		})
		It("leaves a bootable default entry if it stops after the default entry and finishes when repeated", func() {
			failSet = func(path string, vars []string) error {
				if isGrubEnv(path) && strings.HasPrefix(vars[0], "entries=") {
					return fmt.Errorf("ESP write failed")
				}
				return nil
			}
			Expect(grub.ConfirmTrial(esp, "2")).To(MatchError(ContainSubstring("ESP write failed")))
			Expect(entry("active", "cmdline")).To(Equal(cmdline("2")))
			expectBootable()

			failSet = nil
			Expect(grub.ConfirmTrial(esp, "2")).To(Succeed())
			Expect(grubenv()["entries"]).To(Equal("active 2 1 recovery"))
			expectBootable()
		})
		It("fails for an entry that does not exist", func() {
			Expect(grub.ConfirmTrial(esp, "5")).To(HaveOccurred())
			Expect(grub.ConfirmTrial(esp, "trial")).To(HaveOccurred())
		})
	})

	Describe("ending", func() {
		BeforeEach(func() {
			Expect(arm()).To(Succeed())
		})
		It("keeps the fallback as the default entry, removes the trial entry and its pending one-shot boot", func() {
			fallbackFiles := filesOf("1")
			Expect(grub.EndTrial(esp, "1")).To(Succeed())
			Expect(entry("active", "cmdline")).To(Equal(cmdline("1")))
			Expect(entry("active", "initrd")).To(Equal(entry("1", "initrd")))
			Expect(grubenv()["entries"]).To(Equal("active 2 1 recovery"))
			Expect(grubenv()).NotTo(HaveKey("next_entry"))
			Expect(exists(tfs, esp+"/loader/entries/trial")).To(BeFalse())
			Expect(filesOf("1")).To(Equal(fallbackFiles))
			expectBootable()
		})
		It("makes the fallback the default entry again after a confirm", func() {
			Expect(grub.ConfirmTrial(esp, "2")).To(Succeed())
			Expect(grub.EndTrial(esp, "1")).To(Succeed())
			Expect(entry("active", "cmdline")).To(Equal(cmdline("1")))
			expectBootable()
		})
		It("can be repeated", func() {
			Expect(grub.EndTrial(esp, "1")).To(Succeed())
			Expect(grub.EndTrial(esp, "1")).To(Succeed())
			Expect(entry("active", "cmdline")).To(Equal(cmdline("1")))
		})
		It("fails if the fallback's entry is gone", func() {
			Expect(tfs.Remove(esp + "/loader/entries/1")).To(Succeed())
			Expect(grub.EndTrial(esp, "1")).To(MatchError(ContainSubstring("boot entry '1'")))
			Expect(entry("active", "cmdline")).To(Equal(cmdline("1")))
		})
	})

	Describe("arming an installed entry whose fallback is another boot loader", func() {
		It("starts the entry once with the bound and leaves the default entry as it is", func() {
			before := tree()
			Expect(grub.ArmTrial(esp, "1", 300)).To(Succeed())
			Expect(read(esp + "/loader/entries/active")).To(Equal(before[esp+"/loader/entries/active"]))
			Expect(read(esp + "/loader/entries/1")).To(Equal(before[esp+"/loader/entries/1"]))
			Expect(entry("trial", "linux")).To(Equal(entry("1", "linux")))
			Expect(entry("trial", "initrd")).To(Equal(entry("1", "initrd")))
			Expect(entry("trial", "cmdline")).To(Equal(cmdline("1") + " rd.timeout=300 rd.emergency=reboot rd.shell=0"))
			Expect(entry("trial", "display_name")).To(Equal("openSUSE Tumbleweed (1, trial)"))
			Expect(grubenv()["entries"]).To(Equal("active recovery 1 trial"))
			Expect(grubenv()["next_entry"]).To(Equal("trial"))
			state, err := grub.BootState(esp)
			Expect(err).NotTo(HaveOccurred())
			Expect(state.ActiveSnapshot).To(Equal(1))
			Expect(state.TrialSnapshot).To(Equal(1))
			expectBootable()
		})
		It("can be repeated", func() {
			Expect(grub.ArmTrial(esp, "1", 300)).To(Succeed())
			Expect(grub.ArmTrial(esp, "1", 120)).To(Succeed())
			Expect(grubenv()["entries"]).To(Equal("active recovery 1 trial"))
			Expect(entry("trial", "cmdline")).To(HaveSuffix(" rd.timeout=120 rd.emergency=reboot rd.shell=0"))
		})
		It("leaves the next boot as it was if it stops before the menu lists the trial, and finishes when repeated", func() {
			failSet = func(path string, vars []string) error {
				if isGrubEnv(path) && strings.HasPrefix(vars[0], "entries=") {
					return fmt.Errorf("ESP write failed")
				}
				return nil
			}
			Expect(grub.ArmTrial(esp, "1", 300)).To(MatchError(ContainSubstring("ESP write failed")))
			Expect(grubenv()["entries"]).To(Equal("active recovery 1"))
			Expect(grubenv()).NotTo(HaveKey("next_entry"))
			expectBootable()
			failSet = nil
			Expect(grub.ArmTrial(esp, "1", 300)).To(Succeed())
			Expect(grubenv()["next_entry"]).To(Equal("trial"))
		})
		It("says why grub2-editenv could not write: the error has what it printed on its standard error", func() {
			failSet = func(path string, vars []string) error {
				if isGrubEnv(path) && strings.HasPrefix(vars[0], "next_entry=") {
					return failedCommand("grub2-editenv: error: cannot open `" + path + "': Operation not permitted.")
				}
				return nil
			}
			err := grub.ArmTrial(esp, "1", 300)
			Expect(err).To(MatchError(ContainSubstring("grub2-editenv " + esp + "/.grubenv.new set next_entry=trial: exit status 1: " +
				"grub2-editenv: error: cannot open `" + esp + "/.grubenv.new': Operation not permitted.")))
			Expect(grubenv()).NotTo(HaveKey("next_entry"))

			failSet = func(path string, _ []string) error {
				if strings.HasSuffix(path, ".trial.new") {
					return failedCommand("Read-only file system")
				}
				return nil
			}
			Expect(grub.ArmTrial(esp, "1", 300)).To(MatchError(ContainSubstring("set display_name=openSUSE Tumbleweed (1, trial) linux=")))
			failSet = func(path string, _ []string) error {
				if strings.HasSuffix(path, ".trial.new") {
					return failedCommand("Read-only file system")
				}
				return nil
			}
			Expect(grub.ArmTrial(esp, "1", 300)).To(MatchError(HaveSuffix("exit status 1: Read-only file system")))
		})
		It("is confirmed or ended without the bound on the default entry", func() {
			Expect(grub.ArmTrial(esp, "1", 300)).To(Succeed())
			Expect(grub.ConfirmTrial(esp, "1")).To(Succeed())
			Expect(entry("active", "cmdline")).To(Equal(cmdline("1")))
			Expect(grubenv()["entries"]).To(Equal("active recovery 1"))
			Expect(exists(tfs, esp+"/loader/entries/trial")).To(BeFalse())
			Expect(grub.ArmTrial(esp, "1", 300)).To(Succeed())
			Expect(grub.EndTrial(esp, "1")).To(Succeed())
			Expect(entry("active", "cmdline")).To(Equal(cmdline("1")))
			Expect(grubenv()).NotTo(HaveKey("next_entry"))
			expectBootable()
		})
		DescribeTable("refuses, changing nothing",
			func(id string, rootWait int, setup func(), msg string) {
				setup()
				before := tree()
				Expect(grub.ArmTrial(esp, id, rootWait)).To(MatchError(ContainSubstring(msg)))
				Expect(tree()).To(Equal(before))
			},
			Entry("an entry the menu does not list", "7", 300, func() {}, "does not list entry '7'"),
			Entry("the default entry", "active", 300, func() {}, "cannot be booted on trial"),
			Entry("no root device wait", "1", 0, func() {}, "must be a positive number"),
			Entry("an entry whose initrd is missing", "1", 300, func() {
				Expect(tfs.Remove(esp + entry("1", "initrd"))).To(Succeed())
			}, "boot file"),
		)
	})

	Describe("pruning", func() {
		It("keeps the trial and its fallback, with their files, even if the snapshots are not listed", func() {
			Expect(arm()).To(Succeed())
			fallbackFiles := filesOf("1")
			trialFiles := filesOf("trial")

			Expect(grub.Prune(root, esp, []int{})).To(Succeed())

			Expect(grubenv()["entries"]).To(Equal("active 1 2 recovery trial"))
			Expect(exists(tfs, esp+"/loader/entries/1")).To(BeTrue())
			Expect(exists(tfs, esp+"/loader/entries/2")).To(BeTrue())
			Expect(filesOf("1")).To(Equal(fallbackFiles))
			Expect(filesOf("trial")).To(Equal(trialFiles))
			expectBootable()
		})
		It("removes the files only the tried snapshot loaded once the trial ended and its snapshot is pruned", func() {
			Expect(arm()).To(Succeed())
			trialInitrd := entry("trial", "initrd")
			Expect(grub.EndTrial(esp, "1")).To(Succeed())

			Expect(grub.Prune(root, esp, []int{1})).To(Succeed())

			Expect(grubenv()["entries"]).To(Equal("active 1 recovery"))
			Expect(exists(tfs, esp+trialInitrd)).To(BeFalse())
			expectBootable()
		})
		It("keeps the trial entry last when a later installation adds entries", func() {
			Expect(arm()).To(Succeed())
			i.Trial = nil
			write(modules+"/"+kver+"/initrd", "initrd of snapshot 3")
			install("3")
			// (the order of the numbered entries is the one this tool always gave them between installs and prunes)
			Expect(strings.Fields(grubenv()["entries"])).To(HaveExactElements("active", "3", "1", "2", "recovery", "trial"))
		})
	})
})

// isGrubEnv tells whether path is an ESP's grubenv or the copy of it that the tool edits and then puts in its place.
func isGrubEnv(path string) bool {
	return strings.HasSuffix(path, "/grubenv") || strings.HasSuffix(path, "/.grubenv.new")
}
