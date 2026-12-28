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

package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/internal/butane"
	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/image/kubernetes"
	imgrancher "github.com/suse/elemental/v3/internal/image/rancher"
	"github.com/suse/elemental/v3/internal/image/release"
	"github.com/suse/elemental/v3/internal/rancher/fake"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	"github.com/suse/elemental/v3/pkg/sys"
)

var _ = Describe("Rancher registration in the image", Label("rancher"), func() {
	const (
		manifestURI  = "oci://registry.example.com/edge/release-manifest:3.7.0"
		registration = "/var/lib/elemental/kubernetes/rancher/registration.yaml"
		releasePath  = "/var/lib/elemental/kubernetes/rancher/first-release.yaml"
		deployScript = "/var/lib/elemental/kubernetes/k8s_res_deploy.sh"
	)

	var (
		srv        *fake.Server
		logs       *bytes.Buffer
		system     *sys.System
		bConf      *butane.Config
		output     Output
		rm         *resolver.ResolvedManifest
		helmCharts []string
		tmp        string
	)

	newManager := func(opts ...Opts) *Manager {
		helm := &helmConfiguratorMock{configureFunc: func(*image.Configuration, *resolver.ResolvedManifest, *butane.Config) ([]string, error) {
			return helmCharts, nil
		}}
		return NewManager(system, helm, append([]Opts{
			WithDownloader(&downloaderMock{}),
			WithUnpackFunc(func(context.Context, string, string) error { return nil }),
		}, opts...)...)
	}

	newConf := func(r *imgrancher.Rancher) *image.Configuration {
		return &image.Configuration{
			Release: release.Release{
				ManifestURI: manifestURI,
				Components: release.Components{
					Kubernetes: &struct{}{},
					HelmCharts: []release.HelmChart{{Name: elementalLifecycleManager}},
				},
			},
			Rancher: r,
		}
	}

	online := func() *imgrancher.Rancher {
		ca := filepath.Join(tmp, "rancher-ca.pem")
		Expect(os.WriteFile(ca, srv.CAPEM(), 0o600)).To(Succeed())
		return &imgrancher.Rancher{URL: srv.URL(), ClusterName: "edge-0042", CACertFile: ca}
	}

	// everything is the whole Ignition input of the image, all files and units, as text.
	everything := func() string {
		data, err := yaml.Marshal(bConf)
		Expect(err).NotTo(HaveOccurred())
		return string(data)
	}

	// tokenForms are the registration token as text and as a Secret's data holds it.
	tokenForms := func() []string {
		return []string{fake.RegistrationToken, base64.StdEncoding.EncodeToString([]byte(fake.RegistrationToken))}
	}

	// runHook runs the installation hook as the installer would, under root instead of /, and returns its output.
	runHook := func(root string) string {
		out, err := exec.Command("sh", output.InstallHookScript(), root).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return string(out)
	}

	// configure does what configureSystem does with the Kubernetes part: the files that only root may read leave
	// the first-boot configuration for the installation hook.
	configure := func(m *Manager, conf *image.Configuration) {
		Expect(m.configureKubernetes(context.Background(), conf, rm, output, bConf)).To(Succeed())
		Expect(m.placeRootOnlyFiles(bConf, output)).To(Succeed())
	}

	setToken := func(value string) {
		Expect(os.Setenv(imgrancher.TokenEnv, value)).To(Succeed())
		DeferCleanup(func() { _ = os.Unsetenv(imgrancher.TokenEnv) })
	}

	BeforeEach(func() {
		srv = fake.New()
		DeferCleanup(srv.Close)
		tmp = GinkgoT().TempDir()
		logs = &bytes.Buffer{}
		var err error
		logger := log.New(log.WithBuffer(logs))
		logger.SetLevel(log.DebugLevel())
		system, err = sys.NewSystem(sys.WithLogger(logger))
		Expect(err).NotTo(HaveOccurred())
		bConf = &butane.Config{}
		output = Output{RootPath: tmp}
		helmCharts = []string{"/var/lib/elemental/kubernetes/helm/elemental-lifecycle-manager.yaml"}
		rm = &resolver.ResolvedManifest{
			CorePlatform: &core.ReleaseManifest{
				Components: core.Components{
					Kubernetes: &core.Kubernetes{Version: "v1.35.0+rke2r1", Image: "registry.example.com/rke2:1.35_1.0"},
					Helm: &api.Helm{Charts: []*api.HelmChart{
						{Chart: elementalLifecycleManager, Version: "0.3.1", Namespace: "elemental-system"},
					}},
				},
			},
		}
	})

	It("Builds exactly as before without kubernetes/rancher.yaml, and never asks for a Rancher client", func() {
		m := newManager(WithRancherClient(func(*imgrancher.Rancher) (rancherAPI, error) {
			Fail("a Rancher client was made without kubernetes/rancher.yaml")
			return nil, nil
		}), WithManifestResolver(&resolverMock{resolveFunc: func(string) (*resolver.ResolvedManifest, error) {
			return &resolver.ResolvedManifest{}, nil
		}}))
		conf := newConf(nil)
		Expect(m.configureKubernetes(context.Background(), conf, rm, output, bConf)).To(Succeed())

		Expect(everything()).NotTo(ContainSubstring("/kubernetes/rancher/"))
		Expect(output.InstallHookScript()).NotTo(BeAnExistingFile())
		script := findFileContentsInConfig(bConf, deployScript)
		Expect(script).NotTo(BeNil())
		Expect(*script).NotTo(ContainSubstring("deployFirstRelease"))
		Expect(*script).NotTo(ContainSubstring("deployRancherRegistration"))
		Expect(*script).NotTo(ContainSubstring("rancher_failed"))
		Expect(strings.TrimRight(*script, "\n")).To(HaveSuffix("deployHelmCharts"))

		_, err := m.ConfigureComponents(context.Background(), &image.Configuration{
			Network: image.Network{CustomScript: "/missing/configure-network.sh"},
		}, Output{RootPath: tmp})
		Expect(err).To(MatchError(ContainSubstring("configure-network.sh")))
	})

	It("Registers the cluster and writes the first Release, with no builder credential in the image or the logs", func() {
		setToken(fake.APIToken)
		m := newManager()
		conf := newConf(online())

		Expect(m.prepareRancher(context.Background(), conf, rm)).To(Succeed())
		configure(m, conf)

		// The registration manifest holds the registration token: it is not in the first-boot configuration (which
		// stays on the EFI partition), the installation hook writes it into the installed system, root's only.
		Expect(findFileContentsInConfig(bConf, registration)).To(BeNil())
		for _, form := range tokenForms() {
			Expect(everything()).NotTo(ContainSubstring(form))
		}
		info, err := os.Stat(output.InstallHookScript())
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o700)))
		hook, err := os.ReadFile(output.InstallHookScript())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(hook)).NotTo(ContainSubstring(fake.RegistrationToken))
		root := filepath.Join(tmp, "node")
		Expect(runHook(root)).To(BeEmpty())
		reg, err := os.ReadFile(filepath.Join(root, registration))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(reg)).To(Equal(string(m.rancher.registration)))
		Expect(string(reg)).To(ContainSubstring("cattle-cluster-agent"))
		Expect(string(reg)).To(ContainSubstring(tokenForms()[1]))
		info, err = os.Stat(filepath.Join(root, registration))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		entries, err := os.ReadDir(filepath.Dir(filepath.Join(root, registration)))
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2), "the registration and the first Release, no temporary file is left")
		// A second run (a reset from the recovery system) writes the same file again.
		Expect(os.Remove(filepath.Join(root, registration))).To(Succeed())
		Expect(runHook(root)).To(BeEmpty())
		Expect(filepath.Join(root, registration)).To(BeAnExistingFile())

		// The first Release is root's only as well, so the installation hook writes it too.
		Expect(findFileContentsInConfig(bConf, releasePath)).To(BeNil())
		rel, err := os.ReadFile(filepath.Join(root, releasePath))
		Expect(err).NotTo(HaveOccurred())
		info, err = os.Stat(filepath.Join(root, releasePath))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		var release map[string]any
		Expect(yaml.Unmarshal(rel, &release)).To(Succeed())
		Expect(release).To(Equal(map[string]any{
			"apiVersion": "lifecycle.suse.com/v1alpha1",
			"kind":       "Release",
			"metadata":   map[string]any{"name": "edge-0042-release", "namespace": "elemental-system"},
			"spec":       map[string]any{"version": "3.7.0", "registry": "registry.example.com/edge/release-manifest"},
		}))

		script := findFileContentsInConfig(bConf, deployScript)
		Expect(script).NotTo(BeNil())
		Expect(*script).To(ContainSubstring(`local release="` + releasePath + `"`))
		Expect(*script).To(ContainSubstring(`local manifest="` + registration + `"`))
		Expect(*script).To(ContainSubstring(`shred -u "$manifest" 2>/dev/null || rm -f "$manifest"`))
		Expect(strings.TrimRight(*script, "\n")).To(HaveSuffix("deployHelmCharts\nrancher_failed=false\ndeployFirstRelease || rancher_failed=true\n" +
			"deployRancherRegistration || rancher_failed=true\nif [ \"$rancher_failed\" = true ]; then\n  exit 1\nfi"))

		// The builder's API token is nowhere in the image nor in the logs, at any log level.
		image := everything()
		Expect(image).NotTo(ContainSubstring(fake.APIToken))
		Expect(image).NotTo(ContainSubstring(strings.SplitN(fake.APIToken, ":", 2)[1]))
		Expect(logs.String()).NotTo(ContainSubstring(fake.APIToken))
		Expect(logs.String()).NotTo(ContainSubstring(strings.SplitN(fake.APIToken, ":", 2)[1]))
		// The registration token is in the image, inside the manifest only (base64 in its Secret), never in the logs.
		Expect(logs.String()).NotTo(ContainSubstring(fake.RegistrationToken))
		Expect(logs.String()).NotTo(ContainSubstring("/v3/import/"))
		Expect(logs.String()).To(ContainSubstring("Creating the imported cluster edge-0042 in Rancher at " + srv.URL()))
	})

	It("Takes the registration manifest from a file without calling Rancher (offline)", func() {
		file := filepath.Join(tmp, "registration.yaml")
		Expect(os.WriteFile(file, []byte(srv.Manifest()), 0o600)).To(Succeed())
		m := newManager(WithRancherClient(func(*imgrancher.Rancher) (rancherAPI, error) {
			Fail("Rancher was called in the offline variant")
			return nil, nil
		}))
		disabled := false
		conf := newConf(&imgrancher.Rancher{ClusterName: "edge-0042", RegistrationManifest: file,
			FirstRelease: imgrancher.FirstRelease{Enabled: &disabled}})

		Expect(m.prepareRancher(context.Background(), conf, rm)).To(Succeed())
		configure(m, conf)
		Expect(findFileContentsInConfig(bConf, registration)).To(BeNil())
		Expect(findFileContentsInConfig(bConf, releasePath)).To(BeNil())
		for _, form := range tokenForms() {
			Expect(everything()).NotTo(ContainSubstring(form))
		}
		root := filepath.Join(tmp, "node")
		Expect(runHook(root)).To(BeEmpty())
		reg, err := os.ReadFile(filepath.Join(root, registration))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(reg)).To(Equal(srv.Manifest()))
		Expect(filepath.Join(root, releasePath)).NotTo(BeAnExistingFile())
		script := findFileContentsInConfig(bConf, deployScript)
		Expect(*script).To(ContainSubstring("deployRancherRegistration || rancher_failed=true"))
		Expect(*script).NotTo(ContainSubstring("deployFirstRelease"))
		Expect(srv.Count("")).To(Equal(0))

		Expect(os.WriteFile(file, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n"), 0o600)).To(Succeed())
		err = newManager().prepareRancher(context.Background(), conf, rm)
		Expect(err).To(MatchError(ContainSubstring("not a Rancher registration manifest")))
	})

	It("Takes the version of the first Release from rancher.yaml when given", func() {
		r := &imgrancher.Rancher{ClusterName: "c1", FirstRelease: imgrancher.FirstRelease{
			Name: "first", Version: "1.37.2-42.1-e3p.25", Registry: "mirror.example.com/release-manifest"}}
		out, err := firstRelease(r, "file:///release.yaml", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("name: first\n"))
		Expect(out).To(ContainSubstring("namespace: kube-system\n"))
		Expect(out).To(ContainSubstring("version: 1.37.2-42.1-e3p.25\n"))
		Expect(out).To(ContainSubstring("registry: mirror.example.com/release-manifest\n"))
	})

	It("Fails the build early, without a secret, when no API token is given", func() {
		Expect(os.Unsetenv(imgrancher.TokenEnv)).To(Succeed())
		Expect(os.Unsetenv(imgrancher.TokenFileEnv)).To(Succeed())
		err := newManager().prepareRancher(context.Background(), newConf(online()), rm)
		Expect(err).To(MatchError(ContainSubstring("no Rancher API token is given")))
		Expect(srv.Count("")).To(Equal(0))
	})

	It("Fails the build when the cluster name exists in Rancher", func() {
		setToken(fake.APIToken)
		srv.AddCluster("edge-0042", &fake.Cluster{ID: "c-m-abcde", Tokens: true})
		err := newManager().prepareRancher(context.Background(), newConf(online()), rm)
		Expect(err).To(MatchError(ContainSubstring("a cluster named edge-0042 exists in Rancher")))
	})

	It("Deletes the cluster it created again when a later step of the build fails", func() {
		setToken(fake.APIToken)
		m := newManager(WithManifestResolver(&resolverMock{resolveFunc: func(string) (*resolver.ResolvedManifest, error) {
			return &resolver.ResolvedManifest{}, nil
		}}))
		conf := newConf(online())
		conf.Network = image.Network{CustomScript: "/missing/configure-network.sh"}
		conf.Kubernetes = kubernetes.Kubernetes{}

		_, err := m.ConfigureComponents(context.Background(), conf, Output{RootPath: tmp})
		Expect(err).To(MatchError(ContainSubstring("configure-network.sh")))
		Expect(err.Error()).To(ContainSubstring("cluster edge-0042 was deleted again from Rancher"))
		Expect(srv.Deleted).To(ConsistOf("edge-0042"))
		Expect(err.Error()).NotTo(ContainSubstring(fake.APIToken))
		Expect(logs.String()).NotTo(ContainSubstring(fake.APIToken))
	})
})
