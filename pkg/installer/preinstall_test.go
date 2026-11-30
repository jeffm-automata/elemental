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

package installer_test

import (
	"context"
	"fmt"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/installer"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Preinstalled disk image", Label("installermedia"), func() {
	const (
		rawImg   = "/build/tmp/disk.raw"
		fwCode   = "/usr/share/qemu/ovmf-x86_64-code.bin"
		fwVars   = "/usr/share/qemu/ovmf-x86_64-vars.bin"
		varsCopy = "/build/tmp/preinstall-efivars.bin"
	)

	var runner *sysmock.Runner
	var fs vfs.FS
	var cleanup func()
	var s *sys.System
	var d *deployment.Deployment
	var media *installer.Media
	var partitions string

	BeforeEach(func() {
		var err error
		runner = sysmock.NewRunner()
		fs, cleanup, err = sysmock.TestFS(map[string]any{
			rawImg: "disk",
			fwCode: "code",
			fwVars: "vars",
		})
		Expect(err).NotTo(HaveOccurred())
		s, err = sys.NewSystem(
			sys.WithRunner(runner), sys.WithFS(fs),
			sys.WithLogger(log.New(log.WithDiscardAll())),
			sys.WithPlatform("linux/amd64"),
		)
		Expect(err).NotTo(HaveOccurred())
		d = deployment.DefaultDeployment()
		partitions = fmt.Sprintf("%s2 : start=2048, size=1024, name=\"%s\"\n", rawImg, d.GetSystemLabel())
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			switch cmd {
			case "qemu-system-x86_64":
				// the virtual machine writes to a copy of the variable store
				Expect(vfs.Exists(fs, varsCopy)).To(BeTrue())
			case "sfdisk":
				return []byte(partitions), nil
			}
			return runner.ReturnValue, runner.ReturnError
		}
		media = installer.NewMedia(
			context.Background(), s, installer.Disk,
			installer.WithOutputFile("/build/image.raw"),
			installer.WithPreinstall(true),
		)
	})

	AfterEach(func() {
		cleanup()
	})

	It("installs the image in a virtual machine without network that stops at the reboot", func() {
		Expect(media.PreinstallDisk("/build/tmp", rawImg, d)).To(Succeed())

		cmds := runner.GetCmds()
		Expect(cmds).To(HaveLen(2))
		qemu := cmds[0]
		Expect(qemu[0]).To(Equal("qemu-system-x86_64"))
		Expect(qemu).To(ContainElement("-no-reboot"))
		nic := slices.Index(qemu, "-nic")
		Expect(nic).To(BeNumerically(">", 0))
		Expect(qemu[nic+1]).To(Equal("none"))
		Expect(qemu).To(ContainElement("file:/build/preinstall-console.log"))
		Expect(qemu).To(ContainElement("if=pflash,format=raw,readonly=on,file=" + fwCode))
		Expect(qemu).To(ContainElement("if=pflash,format=raw,file=" + varsCopy))
		Expect(qemu).To(ContainElement("if=virtio,format=raw,cache=unsafe,discard=unmap,file=" + rawImg))
		Expect(cmds[1]).To(Equal([]string{"sfdisk", "--dump", rawImg}))

		// the distribution's variable store is untouched and the copy is gone
		Expect(vfs.Exists(fs, varsCopy)).To(BeFalse())
		data, err := fs.ReadFile(fwVars)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal("vars"))
	})

	It("fails when the virtual machine stopped without a system partition on the disk", func() {
		partitions = fmt.Sprintf("%s1 : start=2048, size=1024, name=\"other\"\n", rawImg)

		err := media.PreinstallDisk("/build/tmp", rawImg, d)
		Expect(err).To(MatchError(ContainSubstring("left no '" + d.GetSystemLabel() + "' partition")))
		Expect(err).To(MatchError(ContainSubstring("/build/preinstall-console.log")))
	})

	It("fails without UEFI firmware", func() {
		Expect(fs.Remove(fwVars)).To(Succeed())

		err := media.PreinstallDisk("/build/tmp", rawImg, d)
		Expect(err).To(MatchError(ContainSubstring("no UEFI firmware for qemu-system-x86_64 found")))
		Expect(runner.GetCmds()).To(BeEmpty())
	})

	It("fails when the virtual machine cannot be run", func() {
		runner.SideEffect = func(cmd string, _ ...string) ([]byte, error) {
			return []byte("no such machine"), fmt.Errorf("exit status 1")
		}

		err := media.PreinstallDisk("/build/tmp", rawImg, d)
		Expect(err).To(MatchError(ContainSubstring("running qemu-system-x86_64")))
		Expect(err).To(MatchError(ContainSubstring("no such machine")))
	})
})

var _ = Describe("Result of the image preload on the console of the build-time installation", func() {
	const console = "/build/preinstall-console.log"

	var fs vfs.FS
	var cleanup func()

	write := func(content string) {
		Expect(fs.WriteFile(console, []byte(content), vfs.FilePerm)).To(Succeed())
	}

	BeforeEach(func() {
		var err error
		fs, cleanup, err = sysmock.TestFS(map[string]any{"/build": map[string]any{}})
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		cleanup()
	})

	It("returns what the preload reports when it is done", func() {
		write("[   61.2][ T900] systemd[1]: Starting Elemental Autoinstall...\r\n" +
			"[  183.4][ T1411] elemental-preload: done, 33 images, 131 layers, 6012 MiB in the image store of the installed system\r\n" +
			"[  184.0][    T1] reboot: Restarting system\r\n")

		result, err := installer.PreloadResult(fs, console)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal("33 images, 131 layers, 6012 MiB in the image store of the installed system"))
	})

	It("fails with the lines of a preload that failed", func() {
		write("[  100.1][ T1411] elemental-preload: cannot import the images\n" +
			"[  100.2][ T1412] elemental-preload: ctr: content digest sha256:aa: not found\n" +
			"[  101.0][    T1] reboot: Restarting system\n")

		_, err := installer.PreloadResult(fs, console)
		Expect(err).To(MatchError(ContainSubstring("preloading the container images failed")))
		Expect(err).To(MatchError(ContainSubstring("cannot import the images; ctr: content digest sha256:aa: not found")))
	})

	It("fails when the installation never ran the preload", func() {
		write("[  101.0][    T1] reboot: Restarting system\n")

		_, err := installer.PreloadResult(fs, console)
		Expect(err).To(MatchError(ContainSubstring("the installation did not run the preload")))
	})

	It("fails without a console log", func() {
		_, err := installer.PreloadResult(fs, console)
		Expect(err).To(MatchError(ContainSubstring("reading console output")))
	})
})

var _ = Describe("Disks of the build-time installation", func() {
	It("has the image as its only disk without an image preload, as before", func() {
		Expect(installer.PreinstallDisks("/build/disk.raw", nil)).To(Equal([]string{
			"-drive", "if=virtio,format=raw,cache=unsafe,discard=unmap,file=/build/disk.raw",
		}))
	})

	It("keeps the image the first disk when the archives of an image preload are attached", func() {
		// The installation records its disk as /dev/vda and an upgrade of the installed system
		// uses that name: the image must not become /dev/vdc because two disks were added.
		args := installer.PreinstallDisks("/build/disk.raw", &installer.ImagePreload{
			RuntimeArchive: "/store/runtime.tar",
			ImagesArchive:  "/store/images.tar",
		})

		Expect(args).To(Equal([]string{
			"-drive", "if=none,id=system,format=raw,cache=unsafe,discard=unmap,file=/build/disk.raw",
			"-device", "virtio-blk-pci,drive=system,bootindex=0",
			"-drive", "if=none,id=elemental-runtime,format=raw,readonly=on,file=/store/runtime.tar",
			"-device", "virtio-blk-pci,drive=elemental-runtime,serial=elemental-runtime",
			"-drive", "if=none,id=elemental-images,format=raw,readonly=on,file=/store/images.tar",
			"-device", "virtio-blk-pci,drive=elemental-images,serial=elemental-images",
		}))
		Expect(args).NotTo(ContainElement(ContainSubstring("if=virtio")))
	})
})
