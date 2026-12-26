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
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/cli/action"
)

var _ = Describe("release-mirror", Label("release-mirror"), func() {
	It("reads an RKE2 image list: one image per line, comments and blank lines left out", func() {
		Expect(action.ParseImageList("# core\ndocker.io/rancher/hardened-coredns:v1.12\n\n  docker.io/rancher/mirrored-pause:3.6  \n")).
			To(Equal([]string{"docker.io/rancher/hardened-coredns:v1.12", "docker.io/rancher/mirrored-pause:3.6"}))
	})

	It("reads images files: comments and blank lines left out, labelled with the file name, several files", func() {
		dir := GinkgoT().TempDir()
		a, b := filepath.Join(dir, "agents.txt"), filepath.Join(dir, "more.txt")
		Expect(os.WriteFile(a, []byte("# Rancher agents\n\nrancher/rancher-agent:v2.14.0\n  rancher/shell:v0.6.0 \n"), 0o600)).To(Succeed())
		Expect(os.WriteFile(b, []byte("quay.io/x/y:1\n"), 0o600)).To(Succeed())
		got, err := action.ReadImagesFiles([]string{a, b})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]action.ExtraImage{
			{What: "extra (file agents.txt)", Ref: "rancher/rancher-agent:v2.14.0"},
			{What: "extra (file agents.txt)", Ref: "rancher/shell:v0.6.0"},
			{What: "extra (file more.txt)", Ref: "quay.io/x/y:1"},
		}))
		_, err = action.ReadImagesFiles([]string{filepath.Join(dir, "missing.txt")})
		Expect(err).To(HaveOccurred())
	})
})
