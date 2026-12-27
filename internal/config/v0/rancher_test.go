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

package v0

import (
	"fmt"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Rancher registration (kubernetes/rancher.yaml)", Label("configuration", "rancher"), func() {
	var configDir Dir = "/tmp/config-dir"
	var fs vfs.FS
	var cleanup func()
	var err error

	BeforeEach(func() {
		fs, cleanup, err = sysmock.TestFS(map[string]any{
			fmt.Sprintf("%s/install.yaml", configDir):                         installYAML,
			fmt.Sprintf("%s/release.yaml", configDir):                         releaseYAML,
			fmt.Sprintf("%s/foo.yaml", configDir.HelmValuesDir()):             "",
			fmt.Sprintf("%s/kubernetes/rancher-ca.pem", configDir):            "pem",
			fmt.Sprintf("%s/kubernetes/rancher/registration.yaml", configDir): "kind: Secret\n",
		})
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		cleanup()
	})

	writeRancher := func(content string) {
		Expect(fs.WriteFile(configDir.RancherFilepath(), []byte(content), 0o644)).To(Succeed())
	}

	It("Leaves the configuration without Rancher when the file does not exist", func() {
		conf, err := Parse(fs, configDir)
		Expect(err).ToNot(HaveOccurred())
		Expect(conf.Rancher).To(BeNil())
	})

	It("Parses the online variant and resolves the CA file against the kubernetes directory", func() {
		writeRancher(`
url: https://rancher.example.com
clusterName: edge-0042
description: store 42
labels:
  site: store-42
caCertFile: rancher-ca.pem
reuseExisting: true
`)
		conf, err := Parse(fs, configDir)
		Expect(err).ToNot(HaveOccurred())
		Expect(conf.Rancher).NotTo(BeNil())
		Expect(conf.Rancher.URL).To(Equal("https://rancher.example.com"))
		Expect(conf.Rancher.ClusterName).To(Equal("edge-0042"))
		Expect(conf.Rancher.Labels).To(HaveKeyWithValue("site", "store-42"))
		Expect(conf.Rancher.CACertFile).To(Equal(filepath.Join(string(configDir), "kubernetes", "rancher-ca.pem")))
		Expect(conf.Rancher.ReuseExisting).To(BeTrue())
		Expect(conf.Rancher.Offline()).To(BeFalse())
		Expect(conf.Rancher.FirstReleaseEnabled()).To(BeTrue())
		Expect(conf.Rancher.ReleaseName()).To(Equal("edge-0042-release"))
	})

	It("Parses the offline variant", func() {
		writeRancher("clusterName: edge-0042\nregistrationManifest: rancher/registration.yaml\nfirstRelease:\n  enabled: false\n")
		conf, err := Parse(fs, configDir)
		Expect(err).ToNot(HaveOccurred())
		Expect(conf.Rancher.Offline()).To(BeTrue())
		Expect(conf.Rancher.RegistrationManifest).To(Equal(filepath.Join(string(configDir), "kubernetes", "rancher", "registration.yaml")))
		Expect(conf.Rancher.FirstReleaseEnabled()).To(BeFalse())
	})

	It("Refuses an API token in the file without repeating its value", func() {
		for _, key := range []string{"token", "apiToken", "password"} {
			writeRancher("url: https://rancher.example.com\nclusterName: c1\n" + key + ": token-abcde:verysecretvalue\n")
			_, err := Parse(fs, configDir)
			Expect(err).To(HaveOccurred(), key)
			Expect(err.Error()).To(ContainSubstring("ELEMENTAL_RANCHER_TOKEN"), key)
			Expect(err.Error()).NotTo(ContainSubstring("verysecretvalue"), key)
		}
	})

	It("Refuses a registration manifest inside kubernetes/manifests", func() {
		Expect(vfs.MkdirAll(fs, configDir.KubernetesManifestsDir(), vfs.DirPerm)).To(Succeed())
		Expect(fs.WriteFile(filepath.Join(configDir.KubernetesManifestsDir(), "reg.yaml"), []byte("kind: Secret\nmetadata: {name: x}\napiVersion: v1\n"), 0o644)).To(Succeed())
		writeRancher("clusterName: c1\nregistrationManifest: manifests/reg.yaml\n")
		_, err := Parse(fs, configDir)
		Expect(err).To(MatchError(ContainSubstring("must not be in")))
	})

	It("Refuses missing files", func() {
		writeRancher("clusterName: c1\nregistrationManifest: rancher/missing.yaml\n")
		_, err := Parse(fs, configDir)
		Expect(err).To(MatchError(ContainSubstring("does not exist")))

		writeRancher("url: https://rancher.example.com\nclusterName: c1\ncaCertFile: missing.pem\n")
		_, err = Parse(fs, configDir)
		Expect(err).To(MatchError(ContainSubstring("does not exist")))
	})

	DescribeTable("Validates the settings",
		func(content, message string) {
			writeRancher(content)
			_, err := Parse(fs, configDir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("no cluster name", "url: https://r.example.com\n", `field "clusterName" is required`),
		Entry("bad cluster name", "url: https://r.example.com\nclusterName: Edge_1\n", `field "clusterName" must be`),
		Entry("neither url nor manifest", "clusterName: c1\n", `one of the fields "url"`),
		Entry("both url and manifest", "url: https://r.example.com\nclusterName: c1\nregistrationManifest: rancher/registration.yaml\n", `exclude each other`),
		Entry("plain http", "url: http://r.example.com\nclusterName: c1\n", `must be an https URL`),
		Entry("credentials in the URL", "url: https://user:pw@r.example.com\nclusterName: c1\n", `must not hold a user`),
		Entry("CA and insecure", "url: https://r.example.com\nclusterName: c1\ncaCertFile: rancher-ca.pem\ninsecureSkipTLSVerify: true\n", `"caCertFile" and "insecureSkipTLSVerify" exclude each other`),
		Entry("online setting offline", "clusterName: c1\nregistrationManifest: rancher/registration.yaml\nreuseExisting: true\n", `field "reuseExisting" has no effect`),
		Entry("half a release", "url: https://r.example.com\nclusterName: c1\nfirstRelease:\n  version: 1.0.0\n", `are set together`),
		Entry("unknown field", "url: https://r.example.com\nclusterName: c1\nfoo: bar\n", `field foo not found`),
	)

	It("Requires Kubernetes", func() {
		Expect(fs.WriteFile(configDir.ReleaseFilepath(), []byte("manifestURI: oci://registry.foo.bar/release-manifest:0.0.1\n"), 0o644)).To(Succeed())
		writeRancher("url: https://r.example.com\nclusterName: c1\n")
		_, err := Parse(fs, configDir)
		Expect(err).To(MatchError(ContainSubstring("enables no Kubernetes")))
	})

	It("Refuses an image shared by many clusters", func() {
		Expect(fs.WriteFile(configDir.ClusterFilepath(), []byte("externalBootstrap: true\n"), 0o644)).To(Succeed())
		writeRancher("url: https://r.example.com\nclusterName: c1\n")
		_, err := Parse(fs, configDir)
		Expect(err).To(MatchError(ContainSubstring("externalBootstrap")))
	})

	It("Needs the version of the first Release when the release manifest is no oci:// tag", func() {
		release := strings.Replace(releaseYAML, "oci://registry.foo.bar/release-manifest:0.0.1", "file://release.yaml", 1)
		Expect(fs.WriteFile(configDir.ReleaseFilepath(), []byte(release), 0o644)).To(Succeed())
		writeRancher("url: https://r.example.com\nclusterName: c1\n")
		_, err := Parse(fs, configDir)
		Expect(err).To(MatchError(ContainSubstring("set firstRelease.version and firstRelease.registry")))

		writeRancher("url: https://r.example.com\nclusterName: c1\nfirstRelease:\n  version: 1.0.0\n  registry: registry.example.com/release-manifest\n")
		_, err = Parse(fs, configDir)
		Expect(err).NotTo(HaveOccurred())

		writeRancher("url: https://r.example.com\nclusterName: c1\nfirstRelease:\n  enabled: false\n")
		_, err = Parse(fs, configDir)
		Expect(err).NotTo(HaveOccurred())
	})
})
