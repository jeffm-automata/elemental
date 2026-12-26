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

var _ = Describe("release-mirror command", Label("release-mirror"), func() {
	run := func(args ...string) error {
		root := app.New("", cmd.GlobalFlags(), cmd.Setup, cmd.Teardown,
			cmd.NewReleaseMirrorCommand("elemental3", func(context.Context, *cli.Command) error { return nil }))
		root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
		return root.Run(context.Background(), append([]string{"elemental3"}, args...))
	}

	BeforeEach(func() {
		cmd.ReleaseMirrorArgs = cmd.ReleaseMirrorFlags{}
	})

	It("needs the registry to mirror into", func() {
		Expect(run("release-mirror", "oci://registry.example.com/release-manifest:1.0")).To(MatchError(ContainSubstring("to")))
	})

	It("takes the registry, its settings and the Kubernetes image sets", func() {
		Expect(run("release-mirror", "--to", "mirror.example:5000", "--plain-http", "--username", "puller", "--dry-run",
			"oci://registry.example.com/release-manifest:1.0")).To(Succeed())
		Expect(cmd.ReleaseMirrorArgs.To).To(Equal("mirror.example:5000"))
		Expect(cmd.ReleaseMirrorArgs.PlainHTTP).To(BeTrue())
		Expect(cmd.ReleaseMirrorArgs.Username).To(Equal("puller"))
		Expect(cmd.ReleaseMirrorArgs.DryRun).To(BeTrue())
		Expect(cmd.ReleaseMirrorArgs.KubernetesImageSets).To(Equal("core,canal"), "RKE2's core images and its default CNI")
	})
})
