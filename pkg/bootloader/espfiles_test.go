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

// diskModel follows what of the ESP is on stable storage, as far as the tool made it so: a file or a name is durable
// once a sync covered it; everything written since may be lost or torn by a power loss.
type diskModel struct {
	tfs     vfs.FS
	esp     string
	durable map[string]string
	log     []string
}

// tree reads every file below the ESP, by path relative to it.
func (d *diskModel) tree() map[string]string {
	files := map[string]string{}
	err := vfs.WalkDirFs(d.tfs, d.esp, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := d.tfs.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(d.esp, path)
		files[rel] = string(data)
		return nil
	})
	ExpectWithOffset(2, err).NotTo(HaveOccurred())
	return files
}

func (d *diskModel) rel(path string) string {
	rel, err := filepath.Rel(d.esp, path)
	ExpectWithOffset(2, err).NotTo(HaveOccurred())
	return rel
}

// SyncFS: everything on the ESP is durable.
func (d *diskModel) SyncFS(path string) error {
	d.log = append(d.log, "syncfs "+d.rel(path))
	d.durable = d.tree()
	return nil
}

// SyncFile: the file's content and the names of its directory are durable.
func (d *diskModel) SyncFile(path string) error {
	rel := d.rel(path)
	d.log = append(d.log, "sync "+rel)
	now := d.tree()
	dir := filepath.Dir(rel)
	for p := range d.durable {
		if filepath.Dir(p) == dir {
			if _, ok := now[p]; !ok {
				delete(d.durable, p)
			}
		}
	}
	for p, c := range now {
		if filepath.Dir(p) == dir {
			if _, ok := d.durable[p]; !ok || p == rel {
				d.durable[p] = c
			}
		}
	}
	return nil
}

// pending are the paths whose content on disk is not known after a power loss: changed, made or removed since the
// last sync that covered them.
func (d *diskModel) pending() []string {
	now := d.tree()
	var paths []string
	for p, c := range now {
		if old, ok := d.durable[p]; !ok || old != c {
			paths = append(paths, p)
		}
	}
	for p := range d.durable {
		if _, ok := now[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths
}

func envVars(text string) map[string]string {
	vars := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			vars[k] = v
		}
	}
	return vars
}

var _ = Describe("Power-cut safe writes to the ESP", Label("bootloader", "grub"), func() {
	const (
		root    = "/target/dir"
		esp     = root + "/boot"
		efiSrc  = root + "/usr/share/efi/x86_64"
		modules = root + "/usr/lib/modules"
		kver    = "6.14.4-1-default"
	)
	efiNames := []string{"grub.efi", "MokManager.efi", "grub.cfg", "bootx64.efi"}
	var tfs vfs.FS
	var cleanup func()
	var runner *sysmock.Runner
	var s *sys.System
	var disk *diskModel
	var steps []string
	var hook func(string) error
	var i bootloader.InstallCtx

	write := func(path, content string) {
		ExpectWithOffset(1, vfs.MkdirAll(tfs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
		ExpectWithOffset(1, tfs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
	}
	newGrub := func() *bootloader.Grub {
		return bootloader.NewGrub(s,
			bootloader.WithFreeSpace(func(string) (uint64, uint64, error) { return 1 << 30, 4096, nil }),
			bootloader.WithSyncer(disk),
			bootloader.WithStepHook(func(name string) error {
				steps = append(steps, name)
				disk.log = append(disk.log, name)
				if hook != nil {
					return hook(name)
				}
				return nil
			}),
		)
	}
	release := func(name string) {
		write(efiSrc+"/shim.efi", name+" shim")
		write(efiSrc+"/MokManager.efi", name+" MokManager")
		write(efiSrc+"/grub.efi", name+" grub")
	}
	// efiSet is what an EFI directory holds after an installation from the release name.
	efiSet := func(name string) map[string]string {
		cfg := disk.tree()["EFI/BOOT/grub.cfg"]
		return map[string]string{"grub.efi": name + " grub", "MokManager.efi": name + " MokManager",
			"bootx64.efi": name + " shim", "grub.cfg": cfg}
	}
	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(map[string]any{})
		Expect(err).NotTo(HaveOccurred())
		runner = sysmock.NewRunner()
		// grub2-editenv keeps the other variables of the block, as the real one does
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			switch filepath.Base(command) {
			case "grub2-editenv":
				data, _ := tfs.ReadFile(args[0])
				var lines []string
				if len(data) > 0 {
					lines = strings.Split(string(data), "\n")
				}
				drop := func(key string) {
					lines = slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, key+"=") })
				}
				switch args[1] {
				case "list":
					return data, nil
				case "set":
					for _, kv := range args[2:] {
						k, _, _ := strings.Cut(kv, "=")
						drop(k)
						lines = append(lines, kv)
					}
				case "unset":
					for _, k := range args[2:] {
						drop(k)
					}
				}
				return nil, tfs.WriteFile(args[0], []byte(strings.Join(lines, "\n")), vfs.FilePerm)
			case "rsync":
				return nil, nil
			}
			return nil, fmt.Errorf("command '%s', %w", command, errors.ErrUnsupported)
		}
		s, err = sys.NewSystem(
			sys.WithSyscall(&sysmock.Syscall{}), sys.WithRunner(runner), sys.WithFS(tfs),
			sys.WithLogger(log.New(log.WithDiscardAll())), sys.WithMounter(sysmock.NewMounter()),
		)
		Expect(err).NotTo(HaveOccurred())
		disk = &diskModel{tfs: tfs, esp: esp, durable: map[string]string{}}
		steps, hook = nil, nil

		release("old")
		Expect(vfs.MkdirAll(tfs, root+"/usr/share/grub2", vfs.DirPerm)).To(Succeed())
		write(root+"/etc/os-release", "ID=opensuse-tumbleweed\nNAME=openSUSE Tumbleweed")
		write(modules+"/"+kver+"/vmlinuz", kver+" vmlinuz")
		write(modules+"/"+kver+"/.vmlinuz.hmac", kver+" hmac")
		write(modules+"/"+kver+"/initrd", kver+" initrd")
		Expect(vfs.MkdirAll(tfs, esp, vfs.DirPerm)).To(Succeed())

		i = bootloader.InstallCtx{RootDir: root, Target: esp, ESPLabel: "EFI", EntryID: "1", KernelCmdline: "snapshot1"}
		Expect(newGrub().Install(i)).To(Succeed())
		Expect(disk.pending()).To(BeEmpty())
		steps, disk.log = nil, nil
	})
	AfterEach(func() { cleanup() })

	// bootPaths returns the EFI directories that are complete on disk whatever a power loss now does to what is
	// pending: no file of theirs is pending, and their files are all of one release.
	bootPaths := func(releases ...string) []string {
		pending := disk.pending()
		var whole []string
		for _, dir := range []string{"EFI/BOOT", "EFI/ELEMENTAL"} {
			clean := !slices.ContainsFunc(pending, func(p string) bool { return filepath.Dir(p) == dir && !strings.HasSuffix(p, ".new") })
			for _, r := range releases {
				set := efiSet(r)
				ok := clean
				for _, n := range efiNames {
					ok = ok && disk.durable[dir+"/"+n] == set[n]
				}
				if ok {
					whole = append(whole, dir)
					break
				}
			}
		}
		return whole
	}
	// expectBootable fails unless, whatever a power loss now does to what is pending, one EFI directory is a
	// complete boot path of one release and the default entry the durable grubenv lists loads whole files; the only
	// shared file allowed to be pending is the one being replaced (current), whose old and new versions are both
	// whole.
	expectBootable := func(current string, releases ...string) {
		ExpectWithOffset(1, bootPaths(releases...)).NotTo(BeEmpty(), "at %q, pending %v", current, disk.pending())
		for _, p := range disk.pending() {
			if strings.HasPrefix(p, "EFI/") || strings.HasSuffix(p, ".new") {
				continue
			}
			named := slices.Contains([]string{"grubenv", "loader/entries/active"}, p)
			ExpectWithOffset(1, !named || p == current).To(BeTrue(), "at %q, %s is pending", current, p)
		}
		env := envVars(disk.durable["grubenv"])
		entries := strings.Fields(env["entries"])
		ExpectWithOffset(1, entries).NotTo(BeEmpty(), "at %q", current)
		active := envVars(disk.durable["loader/entries/"+entries[0]])
		for _, key := range []string{"linux", "initrd"} {
			f := strings.TrimPrefix(active[key], "/")
			ExpectWithOffset(1, disk.durable[f]).NotTo(BeEmpty(), "at %q, %s of %s", current, key, entries[0])
			ExpectWithOffset(1, slices.Contains(disk.pending(), f)).To(BeFalse(), "at %q, %s pending", current, f)
		}
	}
	// stepPath is the path a step is about, relative to the ESP.
	stepPath := func(step string) string {
		_, path, _ := strings.Cut(step, " ")
		return disk.rel(path)
	}

	It("writes no EFI file whose content is there already", func() {
		before := disk.tree()
		i.EntryID = "2"
		i.KernelCmdline = "snapshot2"
		Expect(newGrub().Install(i)).To(Succeed())
		for _, step := range steps {
			if strings.HasPrefix(step, bootloader.StepWrite+" ") {
				Expect(step).NotTo(ContainSubstring("/EFI/"))
			}
		}
		after := disk.tree()
		for _, dir := range []string{"EFI/BOOT", "EFI/ELEMENTAL"} {
			for _, n := range efiNames {
				Expect(after[dir+"/"+n]).To(Equal(before[dir+"/"+n]))
			}
		}
	})

	It("updates EFI/BOOT completely before EFI/ELEMENTAL, shim last, each file synced before the next", func() {
		release("new")
		i.EntryID = "2"
		Expect(newGrub().Install(i)).To(Succeed())
		var efiLog []string
		for _, l := range disk.log {
			if strings.Contains(l, "EFI/") && !strings.Contains(l, ".new") {
				efiLog = append(efiLog, strings.Replace(l, esp+"/", "", 1))
			}
		}
		var expected []string
		for _, dir := range []string{"EFI/BOOT", "EFI/ELEMENTAL"} {
			for _, n := range []string{"grub.efi", "MokManager.efi", "bootx64.efi"} {
				f := dir + "/" + n
				expected = append(expected, "write "+f, "sync-new "+f, "rename "+f, "sync-renamed "+f, "sync "+f,
					"close-old "+f, "sync-freed "+f, "sync "+f)
			}
			expected = append(expected, "dir-done "+dir)
		}
		Expect(efiLog).To(Equal(expected))
		Expect(bootPaths("new")).To(Equal([]string{"EFI/BOOT", "EFI/ELEMENTAL"}))
	})

	It("keeps a complete boot path on disk at every step of an upgrade, and one cut at any step finishes when run again", func() {
		start := disk.tree()
		release("new")
		i.EntryID = "2"
		i.KernelCmdline = "snapshot2"
		hook = func(step string) error {
			expectBootable(stepPath(step), "old", "new")
			return nil
		}
		Expect(newGrub().Install(i)).To(Succeed())
		all := slices.Clone(steps)
		Expect(len(all)).To(BeNumerically(">", 40))
		Expect(bootPaths("new")).To(HaveLen(2))
		final := disk.tree()

		for n, cut := range all {
			// back to the ESP of the old release, all of it durable
			Expect(tfs.RemoveAll(esp)).To(Succeed())
			for p, c := range start {
				write(esp+"/"+p, c)
			}
			disk.durable = disk.tree()
			steps = nil
			hook = func(step string) error {
				expectBootable(stepPath(step), "old", "new")
				if len(steps) == n+1 {
					return errors.New("power cut")
				}
				return nil
			}
			Expect(newGrub().Install(i)).To(MatchError(ContainSubstring("power cut")), cut)
			Expect(steps[n]).To(Equal(cut))
			expectBootable(stepPath(cut), "old", "new")

			// the next attempt finishes the upgrade and leaves no temporary file
			hook = nil
			Expect(newGrub().Install(i)).To(Succeed(), cut)
			Expect(disk.tree()).To(Equal(final), cut)
		}
	})

	It("confirms and ends a trial with the default entry whole at every step", func() {
		i.EntryID = "2"
		i.KernelCmdline = "snapshot2"
		i.Trial = &bootloader.TrialCtx{FallbackID: "1", RootWait: 30}
		Expect(newGrub().Install(i)).To(Succeed())
		armed := disk.tree()
		for _, end := range []func(g *bootloader.Grub) error{
			func(g *bootloader.Grub) error { return g.ConfirmTrial(esp, "2") },
			func(g *bootloader.Grub) error { return g.EndTrial(esp, "1") },
		} {
			Expect(tfs.RemoveAll(esp)).To(Succeed())
			for p, c := range armed {
				write(esp+"/"+p, c)
			}
			disk.durable = disk.tree()
			steps = nil
			hook = func(step string) error {
				expectBootable(stepPath(step), "old")
				// the default entry on disk starts snapshot 1 or 2, never something torn
				Expect(envVars(disk.durable["loader/entries/active"])["cmdline"]).To(BeElementOf("snapshot1", "snapshot2"))
				return nil
			}
			Expect(end(newGrub())).To(Succeed())
			Expect(steps).To(ContainElement(HavePrefix(vfs.ReplaceStepCloseOld + " " + esp + "/loader/entries/active")))
			Expect(steps).To(ContainElement(HavePrefix(vfs.ReplaceStepCloseOld + " " + esp + "/grubenv")))
			Expect(disk.pending()).To(BeEmpty())
		}
	})

	It("prunes the list of entries before it removes their files", func() {
		i.EntryID = "2"
		Expect(newGrub().Install(i)).To(Succeed())
		i.EntryID = "3"
		Expect(newGrub().Install(i)).To(Succeed())
		steps = nil
		hook = func(step string) error {
			if strings.HasPrefix(step, vfs.ReplaceStepRename+" "+esp+"/grubenv") {
				Expect(vfs.Exists(tfs, esp+"/loader/entries/1")).To(BeTrue())
			}
			return nil
		}
		Expect(newGrub().Prune(root, esp, []int{2, 3})).To(Succeed())
		Expect(steps).To(ContainElement(vfs.ReplaceStepCloseOld + " " + esp + "/grubenv"))
		Expect(vfs.Exists(tfs, esp+"/loader/entries/1")).To(BeFalse())
		Expect(strings.Fields(envVars(disk.tree()["grubenv"])["entries"])).To(ConsistOf("active", "3", "2"))
	})

	It("puts saved entries back as whole files", func() {
		restore, err := newGrub().SaveBootEntries(esp)
		Expect(err).NotTo(HaveOccurred())
		saved := disk.tree()
		i.EntryID = "2"
		i.KernelCmdline = "snapshot2"
		Expect(newGrub().Install(i)).To(Succeed())
		steps = nil
		Expect(restore()).To(Succeed())
		Expect(steps).To(ContainElement(vfs.ReplaceStepCloseOld + " " + esp + "/loader/entries/active"))
		Expect(steps).To(ContainElement(vfs.ReplaceStepCloseOld + " " + esp + "/grubenv"))
		now := disk.tree()
		Expect(now["grubenv"]).To(Equal(saved["grubenv"]))
		Expect(now["loader/entries/active"]).To(Equal(saved["loader/entries/active"]))
	})
})
