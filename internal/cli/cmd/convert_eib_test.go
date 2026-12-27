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

package cmd_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/urfave/cli/v3"

	"github.com/suse/elemental/v3/internal/cli/app"
	"github.com/suse/elemental/v3/internal/cli/cmd"
)

var _ = Describe("convert-eib command", Label("convert-eib"), func() {
	run := func(args ...string) error {
		root := app.New("", cmd.GlobalFlags(), cmd.Setup, cmd.Teardown,
			cmd.NewConvertEIBCommand("elemental3", func(context.Context, *cli.Command) error { return nil }))
		root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
		return root.Run(context.Background(), append([]string{"elemental3"}, args...))
	}

	BeforeEach(func() {
		cmd.ConvertEIBArgs = cmd.ConvertEIBFlags{}
	})

	It("needs the release and the output directory", func() {
		Expect(run("convert-eib", "--output", "/out", "definition.yaml")).To(MatchError(ContainSubstring("release")))
		Expect(run("convert-eib", "--release", "oci://registry.example.com/release-manifest:1.0", "definition.yaml")).
			To(MatchError(ContainSubstring("output")))
	})

	It("takes the release, the output, the report and strict mode", func() {
		Expect(run("convert-eib", "--release", "oci://registry.example.com/release-manifest:1.0", "-o", "/out",
			"--report", "/tmp/report.yaml", "--strict", "definition.yaml")).To(Succeed())
		Expect(cmd.ConvertEIBArgs.Release).To(Equal("oci://registry.example.com/release-manifest:1.0"))
		Expect(cmd.ConvertEIBArgs.Output).To(Equal("/out"))
		Expect(cmd.ConvertEIBArgs.Report).To(Equal("/tmp/report.yaml"))
		Expect(cmd.ConvertEIBArgs.Strict).To(BeTrue())
	})

	It("is not strict and has no report path by default", func() {
		Expect(run("convert-eib", "--release", "file:///manifest.yaml", "--output", "/out", "definition.yaml")).To(Succeed())
		Expect(cmd.ConvertEIBArgs.Strict).To(BeFalse())
		Expect(cmd.ConvertEIBArgs.Report).To(BeEmpty())
	})
})
