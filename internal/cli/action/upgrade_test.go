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

package action_test

import (
	"bytes"
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/urfave/cli/v3"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Upgrade action", Label("upgrade"), func() {
	var s *sys.System
	var tfs vfs.FS
	var cleanup func()
	var err error
	var cliCmd *cli.Command
	var buffer *bytes.Buffer

	BeforeEach(func() {
		cmd.UpgradeArgs = cmd.UpgradeFlags{}
		buffer = &bytes.Buffer{}
		tfs, cleanup, err = sysmock.TestFS(map[string]string{
			"/etc/elemental/deployment.yaml": badConfig,
		})
		Expect(err).NotTo(HaveOccurred())
		s, err = sys.NewSystem(
			sys.WithFS(tfs),
			sys.WithLogger(log.New(log.WithBuffer(buffer))),
		)
		Expect(err).NotTo(HaveOccurred())
		cliCmd = &cli.Command{
			Metadata: map[string]any{
				"system": s,
			},
		}
	})

	AfterEach(func() {
		cleanup()
	})
	It("fails if no sys.System instance is in metadata", func() {
		cliCmd.Metadata["system"] = nil
		Expect(action.Upgrade(context.Background(), cliCmd)).NotTo(Succeed())
	})
	It("fails to start the upgrade if the deployment file does not exist", func() {
		Expect(tfs.RemoveAll("/etc/elemental")).To(Succeed())
		cmd.UpgradeArgs.OperatingSystemImage = "my.registry.org/my/image:test"
		err = action.Upgrade(context.Background(), cliCmd)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("deployment not found"))
	})
	It("fails if the setup is inconsistent", func() {
		cmd.UpgradeArgs.OperatingSystemImage = "my.registry.org/my/image:test"
		err = action.Upgrade(context.Background(), cliCmd)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("inconsistent deployment"))
	})
	It("fails if the given OS uri is not valid", func() {
		cmd.UpgradeArgs.OperatingSystemImage = "https://example.com/my/image"
		err = action.Upgrade(context.Background(), cliCmd)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("image source type not supported"))
	})
	It("takes the trial settings from the flags", func() {
		args := cmd.UpgradeFlags{TrialTimeout: 900, TrialRootWait: 600, TrialStable: 30, TrialHealthCommand: "check"}
		Expect(action.TrialConfig(&args)).To(Equal(bootassessment.Config{Timeout: 900, RootWait: 600, Stable: 30, HealthCommand: "check"}))
	})
	It("records the release manifest it is told with the OCI image of the upgrade", func() {
		src, err := deployment.NewSrcFromURI("oci://registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.3")
		Expect(err).NotTo(HaveOccurred())
		marker, err := action.ReleaseMarker(" oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8 ", src)
		Expect(err).NotTo(HaveOccurred())
		Expect(marker).To(Equal(deployment.ReleaseMarker{
			ReleaseManifest: "oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8",
			OSImage:         "registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.3",
		}))

		By("taking an OS image without a scheme as OCI, as the upgrader of the OS image passes it")
		src, err = deployment.NewSrcFromURI("registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.3")
		Expect(err).NotTo(HaveOccurred())
		marker, err = action.ReleaseMarker("oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8", src)
		Expect(err).NotTo(HaveOccurred())
		Expect(marker.OSImage).To(Equal("registry.example.com/e3p/base-os-kernel-default:16.1-79.91-e3p.3"))
	})
	It("refuses to record a release for an OS image that is not an OCI image", func() {
		src, err := deployment.NewSrcFromURI("dir:///some/dir")
		Expect(err).NotTo(HaveOccurred())
		_, err = action.ReleaseMarker("oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8", src)
		Expect(err).To(MatchError(ContainSubstring("--release-manifest needs an OCI OS image")))
	})
	It("takes the release manifest from the environment when the flag is not given", func() {
		GinkgoT().Setenv(cmd.ReleaseManifestEnv, "oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8")
		up := cmd.NewUpgradeCommand("elemental3ctl", func(context.Context, *cli.Command) error { return nil })
		Expect(up.Run(context.Background(), []string{"upgrade", "--os-image", "registry.example.com/os:1"})).To(Succeed())
		Expect(cmd.UpgradeArgs.ReleaseManifest).To(Equal("oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.8"))

		By("letting the flag win over the environment")
		Expect(up.Run(context.Background(), []string{"upgrade", "--os-image", "registry.example.com/os:1",
			"--release-manifest", "oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.9"})).To(Succeed())
		Expect(cmd.UpgradeArgs.ReleaseManifest).To(Equal("oci://registry.example.com/e3p/rke2-manifest:1.37.2-42.1-e3p.9"))
	})
	It("fails if the given overlay uri is not valid", func() {
		cmd.UpgradeArgs.OperatingSystemImage = "my.registry.org/my/image:test"
		cmd.UpgradeArgs.Overlay = "https://example.com/overlay-data"
		err = action.Upgrade(context.Background(), cliCmd)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("image source type not supported"))
	})
})
