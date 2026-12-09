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

package registries_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/registries"
)

func TestRegistries(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Registries test suite")
}

func merged(image, cluster string) map[string]any {
	GinkgoHelper()
	data, err := registries.Merge([]byte(image), []byte(cluster))
	Expect(err).NotTo(HaveOccurred())
	out := map[string]any{}
	Expect(yaml.Unmarshal(data, &out)).To(Succeed())
	return out
}

// A node image built for a lab or for an air gap carries a registries.yaml. A cluster made with a registry mirror
// brings another at first boot. Each used to replace the other: first the image's won (the mirror never reached
// the node), then the cluster's (and the image's own entry had to be named again by hand).
var _ = Describe("Merging the registries file of the image with the one of the cluster", func() {
	const labImage = `# the lab registry speaks plain HTTP
mirrors:
  "192.168.123.232:5000":
    endpoint:
      - "http://192.168.123.232:5000"
`
	const clusterMirror = `mirrors:
  "*":
    endpoint:
      - "https://mirror.example.com:5000"
configs:
  "mirror.example.com:5000":
    auth:
      username: "puller"
      password: "not-a-real-password"
`

	It("keeps the image's own registry and adds the cluster's mirror and its credentials", func() {
		out := merged(labImage, clusterMirror)
		Expect(out).To(Equal(map[string]any{
			"mirrors": map[string]any{
				"192.168.123.232:5000": map[string]any{"endpoint": []any{"http://192.168.123.232:5000"}},
				"*":                    map[string]any{"endpoint": []any{"https://mirror.example.com:5000"}},
			},
			"configs": map[string]any{
				"mirror.example.com:5000": map[string]any{"auth": map[string]any{"username": "puller", "password": "not-a-real-password"}},
			},
		}))
	})

	It("puts the image's endpoints first for a registry both name, each endpoint once", func() {
		// An image with embedded images serves them from a local registry that is the first mirror of every
		// registry they come from. A cluster's mirror for the same registry is asked after it.
		out := merged(`mirrors:
  docker.io:
    endpoint: ["http://127.0.0.1:6545", "https://registry-1.docker.io"]
`, `mirrors:
  docker.io:
    endpoint: ["https://mirror.example.com", "https://registry-1.docker.io"]
    rewrite:
      "^library/(.*)": "dockerhub/$1"
`)
		Expect(out["mirrors"]).To(Equal(map[string]any{"docker.io": map[string]any{
			"endpoint": []any{"http://127.0.0.1:6545", "https://registry-1.docker.io", "https://mirror.example.com"},
			"rewrite":  map[string]any{"^library/(.*)": "dockerhub/$1"},
		}}))
	})

	It("takes the cluster's credentials for a host both configure, and keeps the image's for other hosts", func() {
		out := merged(`configs:
  a.example:
    auth: {username: image, password: one}
    tls: {insecure_skip_verify: true}
  b.example:
    tls: {insecure_skip_verify: true}
`, `configs:
  a.example:
    auth: {username: cluster, password: two}
`)
		Expect(out["configs"]).To(Equal(map[string]any{
			"a.example": map[string]any{"auth": map[string]any{"username": "cluster", "password": "two"}},
			"b.example": map[string]any{"tls": map[string]any{"insecure_skip_verify": true}},
		}))
	})

	It("is the other file when one names nothing", func() {
		Expect(merged(labImage, "")).To(Equal(merged(labImage, "{}\n")))
		Expect(merged(labImage, "mirrors: {}\n")["mirrors"]).To(HaveKey("192.168.123.232:5000"))
		Expect(merged("", clusterMirror)["mirrors"]).To(HaveKey("*"))
		Expect(merged("", "")).To(BeEmpty())
	})

	It("gives the same result when it is run again on its own result", func() {
		once, err := registries.Merge([]byte(labImage), []byte(clusterMirror))
		Expect(err).NotTo(HaveOccurred())
		twice, err := registries.Merge([]byte(labImage), once)
		Expect(err).NotTo(HaveOccurred())
		Expect(twice).To(Equal(once))
	})

	It("refuses a file that is not a mapping, or endpoints that are not a list of strings", func() {
		_, err := registries.Merge([]byte(labImage), []byte("- not\n- a mapping\n"))
		Expect(err).To(MatchError(ContainSubstring("registries file of the cluster")))
		_, err = registries.Merge([]byte("mirrors: [unclosed"), []byte(clusterMirror))
		Expect(err).To(MatchError(ContainSubstring("registries file of the image")))
		_, err = registries.Merge([]byte("mirrors:\n  r:\n    endpoint: one\n"), []byte("mirrors:\n  r:\n    endpoint: [two]\n"))
		Expect(err).To(MatchError(ContainSubstring(`mirror "r": endpoint is not a list`)))
	})
})
