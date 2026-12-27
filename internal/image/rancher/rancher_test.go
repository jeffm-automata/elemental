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

package rancher_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/image/rancher"
)

func TestImageRancherSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Image Rancher configuration test suite")
}

var _ = Describe("Rancher configuration", Label("rancher"), func() {
	DescribeTable("Derives the first Release from the release manifest",
		func(uri, registry, version string) {
			r, v, err := rancher.ReleaseRef(uri)
			Expect(err).NotTo(HaveOccurred())
			Expect(r).To(Equal(registry))
			Expect(v).To(Equal(version))
		},
		Entry("plain", "oci://registry.example.com/edge/release-manifest:3.7.0", "registry.example.com/edge/release-manifest", "3.7.0"),
		Entry("registry with port", "oci://registry.example.com:5000/r/release-manifest:1.37.2-42.1-e3p.25", "registry.example.com:5000/r/release-manifest", "1.37.2-42.1-e3p.25"),
	)

	DescribeTable("Refuses what names no version",
		func(uri, message string) {
			_, _, err := rancher.ReleaseRef(uri)
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("file", "file:///tmp/release.yaml", "not an oci:// reference"),
		Entry("no tag", "oci://registry.example.com:5000/r/release-manifest", "no version tag"),
		Entry("digest", "oci://registry.example.com/r/release-manifest@sha256:0123", "pinned by digest"),
	)

	It("Names the first Release after the cluster unless told otherwise", func() {
		r := &rancher.Rancher{ClusterName: "edge-1", URL: "https://r.example.com"}
		Expect(r.ReleaseName()).To(Equal("edge-1-release"))
		Expect(r.FirstReleaseEnabled()).To(BeTrue())
		Expect(r.Validate()).To(Succeed())

		r.FirstRelease.Name = "Bad_Name"
		Expect(r.Validate()).To(MatchError(ContainSubstring("is not a valid object name")))

		disabled := false
		r.FirstRelease = rancher.FirstRelease{Enabled: &disabled}
		Expect(r.FirstReleaseEnabled()).To(BeFalse())
	})
})
