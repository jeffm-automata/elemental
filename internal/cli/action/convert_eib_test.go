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
	"bytes"
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/internal/eib"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("convert-eib action", Label("convert-eib"), func() {
	var tfs vfs.FS
	var cleanup func()
	var buffer *bytes.Buffer
	var cliCmd *cli.Command
	ctx := context.Background()

	BeforeEach(func() {
		var err error
		cmd.ConvertEIBArgs = cmd.ConvertEIBFlags{Release: "oci://registry.example.com/release-manifest:1.0", Output: "/out"}
		buffer = &bytes.Buffer{}
		tfs, cleanup, err = sysmock.TestFS(map[string]string{
			"/eib/definition.yaml": "apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\n  outputImageName: edge.iso\n" +
				"operatingSystem:\n  isoConfiguration:\n    installDevice: /dev/vda\n  packages:\n    packageList: [vim]\n",
			"/eib/bad.yaml": "apiVersion: 1.3\nimage:\n  imageType: raw\n  arch: x86_64\noperatingSystem:\n  rawConfiguration:\n    diskSize: 1.5G\n",
		})
		Expect(err).NotTo(HaveOccurred())
		s, err := sys.NewSystem(sys.WithFS(tfs), sys.WithLogger(log.New(log.WithBuffer(buffer))))
		Expect(err).NotTo(HaveOccurred())
		cliCmd = &cli.Command{Metadata: map[string]any{"system": s}, Writer: buffer, Action: action.ConvertEIB}
	})

	AfterEach(func() {
		cleanup()
	})

	readReport := func(path string) eib.Report {
		data, err := tfs.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		var r eib.Report
		Expect(yaml.Unmarshal(data, &r)).To(Succeed())
		return r
	}

	It("fails without a system or a definition", func() {
		Expect(cliCmd.Run(ctx, []string{""})).To(MatchError(ContainSubstring("no EIB image definition")))
		cliCmd.Metadata["system"] = nil
		Expect(action.ConvertEIB(ctx, cliCmd)).NotTo(Succeed())
	})

	It("converts, prints the summary and the build command, and writes the report next to the output", func() {
		Expect(cliCmd.Run(ctx, []string{"", "/eib/definition.yaml"})).To(Succeed())
		Expect(buffer.String()).To(ContainSubstring("elemental3 customize --type iso --platform linux/amd64 --config-dir /out --output edge.iso"))
		Expect(buffer.String()).To(ContainSubstring("operatingSystem.packages.packageList"))
		Expect(vfs.Exists(tfs, "/out/install.yaml")).To(BeTrue())

		r := readReport("/out.report.yaml")
		Expect(r.APIVersion).To(Equal("1.3"))
		Expect(r.Fields).To(HaveLen(len(eib.Rules)))
		Expect(r.UnsupportedUsed()).To(Equal([]string{"operatingSystem.packages.packageList"}))
	})

	It("writes the report where asked, and fails in strict mode when a setting is not carried over", func() {
		cmd.ConvertEIBArgs.Report = "/reports/eib.yaml"
		cmd.ConvertEIBArgs.Strict = true
		Expect(cliCmd.Run(ctx, []string{"", "/eib/definition.yaml"})).To(MatchError(ContainSubstring("packageList")))
		Expect(vfs.Exists(tfs, "/reports/eib.yaml")).To(BeTrue())
	})

	It("writes the report also when the conversion fails after reading the definition", func() {
		Expect(cliCmd.Run(ctx, []string{"", "/eib/bad.yaml"})).To(MatchError(ContainSubstring("/out.report.yaml")))
		Expect(readReport("/out.report.yaml").Definition).To(Equal("/eib/bad.yaml"))
	})

	It("fails with no report when the definition cannot be read", func() {
		Expect(cliCmd.Run(ctx, []string{"", "/eib/missing.yaml"})).To(HaveOccurred())
		Expect(vfs.Exists(tfs, "/out.report.yaml")).To(BeFalse())
	})
})
