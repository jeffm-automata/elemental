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
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Merge registries action", Label("merge-registries"), func() {
	const (
		imageFile   = "/var/lib/elemental/kubernetes/registries.image.yaml"
		clusterFile = "/etc/rancher/rke2/registries.yaml"
		imageYAML   = "mirrors:\n  \"192.168.123.232:5000\":\n    endpoint:\n      - \"http://192.168.123.232:5000\"\n"
		clusterYAML = "mirrors:\n  \"*\":\n    endpoint:\n      - \"https://mirror.example.com\"\n"
	)

	var s *sys.System
	var tfs vfs.FS
	var cleanup func()
	var cliCmd *cli.Command

	run := func(files map[string]string, flags cmd.MergeRegistriesFlags) error {
		var err error
		tfs, cleanup, err = sysmock.TestFS(files)
		Expect(err).NotTo(HaveOccurred())
		s, err = sys.NewSystem(sys.WithFS(tfs), sys.WithLogger(log.New(log.WithBuffer(&bytes.Buffer{}))))
		Expect(err).NotTo(HaveOccurred())
		cliCmd = &cli.Command{Metadata: map[string]any{"system": s}}
		cmd.MergeRegistriesArgs = flags
		return action.MergeRegistries(context.Background(), cliCmd)
	}

	AfterEach(func() {
		if cleanup != nil {
			cleanup()
		}
	})

	It("replaces the cluster's file with the merge of both, readable by root only", func() {
		Expect(run(map[string]string{imageFile: imageYAML, clusterFile: clusterYAML},
			cmd.MergeRegistriesFlags{Image: imageFile, Cluster: clusterFile})).To(Succeed())

		data, err := tfs.ReadFile(clusterFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("192.168.123.232:5000"))
		Expect(string(data)).To(ContainSubstring("https://mirror.example.com"))

		info, err := tfs.Stat(clusterFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(BeEquivalentTo(0o600))
		_, err = tfs.Stat(clusterFile + ".merging")
		Expect(err).To(HaveOccurred())

		// The image's file is read, never written
		data, err = tfs.ReadFile(imageFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(imageYAML))
	})

	It("writes to another file when asked, and counts a missing file as one that names nothing", func() {
		const out = "/etc/rancher/rke2/merged.yaml"
		Expect(run(map[string]string{imageFile: imageYAML},
			cmd.MergeRegistriesFlags{Image: imageFile, Cluster: "/nowhere/registries.yaml", Output: out})).To(Succeed())

		data, err := tfs.ReadFile(out)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("192.168.123.232:5000"))
		Expect(string(data)).NotTo(ContainSubstring("mirror.example.com"))
	})

	It("writes nothing when a file cannot be merged: the cluster's file stays as it was", func() {
		err := run(map[string]string{imageFile: "- not a mapping\n", clusterFile: clusterYAML},
			cmd.MergeRegistriesFlags{Image: imageFile, Cluster: clusterFile})
		Expect(err).To(MatchError(ContainSubstring("registries file of the image")))

		data, rErr := tfs.ReadFile(clusterFile)
		Expect(rErr).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(clusterYAML))
	})

	It("fails without a system", func() {
		cmd.MergeRegistriesArgs = cmd.MergeRegistriesFlags{Image: imageFile, Cluster: clusterFile}
		Expect(action.MergeRegistries(context.Background(), &cli.Command{})).To(MatchError(ContainSubstring("error setting up initial configuration")))
	})
})
