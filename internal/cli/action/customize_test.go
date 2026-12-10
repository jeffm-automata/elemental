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

package action_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/deployment"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Customize overlays", Label("customize"), func() {
	var fs vfs.FS
	var cleanup func()

	BeforeEach(func() {
		var err error
		fs, cleanup, err = sysmock.TestFS(map[string]any{
			"/config/existing.qcow2": []byte{},
		})
		Expect(err).ToNot(HaveOccurred())
	})
	AfterEach(func() {
		cleanup()
	})

	It("places overlays next to the output image", func() {
		paths, err := action.ResolveOverlayPaths(fs, "/config/base.qcow2", []string{"node1", "node2.qcow2", " node3 "})
		Expect(err).ToNot(HaveOccurred())
		Expect(paths).To(Equal([]string{"/config/node1.qcow2", "/config/node2.qcow2", "/config/node3.qcow2"}))
	})

	It("returns no paths when no overlays are requested", func() {
		paths, err := action.ResolveOverlayPaths(fs, "/config/base.qcow2", nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(paths).To(BeEmpty())
	})

	DescribeTable("rejects invalid overlay names",
		func(names []string, msg string) {
			_, err := action.ResolveOverlayPaths(fs, "/config/base.qcow2", names)
			Expect(err).To(MatchError(ContainSubstring(msg)))
		},
		Entry("empty name", []string{""}, "invalid overlay name"),
		Entry("path instead of name", []string{"sub/node1"}, "invalid overlay name"),
		Entry("parent directory", []string{".."}, "invalid overlay name"),
		Entry("same as output image", []string{"base"}, "same path as the output image"),
		Entry("duplicated name", []string{"node1", "node1.qcow2"}, "more than once"),
		Entry("existing file", []string{"existing"}, "already exists"),
	)

	DescribeTable("rejects overlays colliding with a non-normalized output image path",
		func(imagePath string) {
			_, err := action.ResolveOverlayPaths(fs, imagePath, []string{"base"})
			Expect(err).To(MatchError(ContainSubstring("same path as the output image")))
		},
		Entry("relative path with leading ./", "./base.qcow2"),
		Entry("absolute path with ./ component", "/config/./base.qcow2"),
		Entry("absolute path with ../ component", "/config/sub/../base.qcow2"),
	)

	It("places overlays next to a non-normalized output image path", func() {
		paths, err := action.ResolveOverlayPaths(fs, "/config/sub/../base.qcow2", []string{"node1"})
		Expect(err).ToNot(HaveOccurred())
		Expect(paths).To(Equal([]string{"/config/node1.qcow2"}))
	})
})

// The configuration directory is read and validated here, on the way from the command line to the customize runner.
// install.yaml may hold types of other packages (rwVolumes are deployment.RWVolumes), whose validation tags must be
// known to the validator of the configuration directory: an unknown tag is a panic, not an error.
var _ = Describe("Customize definition from a configuration directory", Label("customize"), func() {
	const installYAML = `schema: v0
bootloader: grub
kernelCmdLine: "console=ttyS0"
raw:
  diskSize: 20G
`
	var fs vfs.FS
	var cleanup func()
	args := &cmd.CustomizeFlags{ConfigDir: "/config", Platform: "linux/amd64", MediaType: "raw"}

	digest := func(install string) (def any, volumes deployment.RWVolumes, err error) {
		var tErr error
		fs, cleanup, tErr = sysmock.TestFS(map[string]any{
			"/config/install.yaml": install,
			"/config/release.yaml": "manifestURI: oci://registry.example.com/release-manifest:0.0.1\n",
		})
		Expect(tErr).ToNot(HaveOccurred())
		d, err := action.DigestCustomizeDefinition(fs, args, "/out/image.raw", nil)
		if err != nil {
			return nil, nil, err
		}
		return d, d.Configuration.Installation.RWVolumes, nil
	}
	AfterEach(func() {
		cleanup()
	})

	It("reads a directory without read-write volumes", func() {
		_, volumes, err := digest(installYAML)
		Expect(err).ToNot(HaveOccurred())
		Expect(volumes).To(BeEmpty())
	})

	It("reads the read-write volumes of install.yaml", func() {
		_, volumes, err := digest(installYAML + "rwVolumes:\n  - path: /oem\n  - path: /data\n    noCopyOnWrite: true\n")
		Expect(err).ToNot(HaveOccurred())
		Expect(volumes).To(Equal(deployment.RWVolumes{{Path: "/oem"}, {Path: "/data", NoCopyOnWrite: true}}))
	})

	DescribeTable("refuses an invalid read-write volume with an error",
		func(volume string) {
			_, _, err := digest(installYAML + "rwVolumes:\n" + volume)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("parsing configuration directory /config"))
		},
		Entry("a relative path", "  - path: oem\n"),
		Entry("no path", "  - noCopyOnWrite: true\n"),
	)
})
