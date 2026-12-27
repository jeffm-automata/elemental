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
	"context"
	"encoding/base64"
	"fmt"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/internal/butane"
	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/image/release"
	"github.com/suse/elemental/v3/pkg/cache"
	"github.com/suse/elemental/v3/pkg/helm"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// embedPullerMock writes a fake chart archive per pull and records the pulls and the renders.
type embedPullerMock struct {
	fs       vfs.FS
	pulls    []helm.PullOptions
	rendered []string
}

func embedArchive(chart, version string) string {
	return fmt.Sprintf("archive of %s %s", chart, version)
}

func (p *embedPullerMock) Pull(_ context.Context, opts helm.PullOptions, destDir string) (string, error) {
	p.pulls = append(p.pulls, opts)
	path := filepath.Join(destDir, fmt.Sprintf("%s-%s.tgz", opts.Chart, opts.Version))
	return path, p.fs.WriteFile(path, []byte(embedArchive(opts.Chart, opts.Version)), 0o644)
}

func (p *embedPullerMock) Template(_ context.Context, name, _, namespace, _ string, _ []string, _ []byte) ([]byte, error) {
	p.rendered = append(p.rendered, name)
	return fmt.Appendf(nil, "apiVersion: v1\nkind: Pod\nmetadata:\n  name: %s\n  namespace: %s\nspec:\n  containers:\n  - name: c\n    image: example.com/%s:1\n", name, namespace, name), nil
}

var _ = Describe("Embedded Helm charts", Label("helm", "embed"), func() {
	var fs vfs.FS
	var puller *embedPullerMock
	var bconf *butane.Config

	rm := &resolver.ResolvedManifest{
		CorePlatform: &core.ReleaseManifest{
			Components: core.Components{
				Helm: &api.Helm{
					Charts: []*api.HelmChart{
						{
							Name: "Elemental Lifecycle Manager", Chart: "elemental-lifecycle-manager", Version: "0.3.1",
							Namespace: "elemental-system", Repository: "elemental",
							DependsOn: []api.HelmChartDependency{{Name: "cert-manager", Type: "helm"}},
						},
						{Name: "cert-manager", Chart: "cert-manager", Version: "v1.19.1", Namespace: "cert-manager", Repository: "jetstack"},
					},
					Repositories: []*api.HelmRepository{
						{Name: "elemental", URL: "oci://registry.example.com/charts"},
						{Name: "jetstack", URL: "https://charts.jetstack.io"},
					},
				},
			},
		},
	}

	conf := &image.Configuration{
		Release: release.Release{Components: release.Components{
			HelmCharts: []release.HelmChart{{Name: "elemental-lifecycle-manager"}},
		}},
	}

	newHelm := func() *Helm {
		return &Helm{
			ValuesResolver: &valuesResolverMock{},
			RelativePath:   "helm",
			Logger:         log.New(log.WithDiscardAll()),
			FS:             fs,
			Puller:         puller,
			Cache:          cache.Disabled(fs),
			ChartsDir:      "/out/charts",
		}
	}

	// writtenCharts reads the HelmChart resources the image gets, by name.
	writtenCharts := func(files []string) map[string]*helm.CRD {
		crds := map[string]*helm.CRD{}
		for _, path := range files {
			var data string
			for _, f := range bconf.Storage.Files {
				if f.Path == path {
					data = *f.Contents.Inline
				}
			}
			crd := &helm.CRD{}
			Expect(yaml.Unmarshal([]byte(data), crd)).To(Succeed())
			crds[crd.Metadata.Name] = crd
		}
		return crds
	}

	BeforeEach(func() {
		var cleanup func()
		var err error
		fs, cleanup, err = sysmock.TestFS(map[string]string{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cleanup)
		puller = &embedPullerMock{fs: fs}
		bconf = &butane.Config{}
	})

	It("embeds every chart without the chart repository and without collecting images", func() {
		h := newHelm()
		h.EmbedCharts = true

		files, err := h.Configure(context.Background(), conf, rm, bconf)
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(Equal([]string{"/helm/cert-manager.yaml", "/helm/elemental-lifecycle-manager.yaml"}))

		crds := writtenCharts(files)
		for chart, version := range map[string]string{"cert-manager": "v1.19.1", "elemental-lifecycle-manager": "0.3.1"} {
			Expect(crds).To(HaveKey(chart))
			spec := crds[chart].Spec
			Expect(spec.ChartContent).To(Equal(base64.StdEncoding.EncodeToString([]byte(embedArchive(chart, version)))), chart)
			Expect(spec.Chart).To(Equal(chart))
			Expect(spec.Repo).To(BeEmpty())
			Expect(spec.Version).To(Equal(version))
		}

		Expect(puller.pulls).To(ConsistOf(
			helm.PullOptions{Repository: "https://charts.jetstack.io", Chart: "cert-manager", Version: "v1.19.1"},
			helm.PullOptions{Repository: "oci://registry.example.com/charts", Chart: "elemental-lifecycle-manager", Version: "0.3.1"},
		))
		Expect(puller.rendered).To(BeEmpty(), "no images are collected for an embedded registry")
		Expect(h.ContainerImages()).To(BeEmpty())
	})

	It("still embeds charts and collects their images with --airgap", func() {
		h := newHelm()
		h.Airgap = true

		files, err := h.Configure(context.Background(), conf, rm, bconf)
		Expect(err).NotTo(HaveOccurred())
		Expect(writtenCharts(files)["cert-manager"].Spec.ChartContent).NotTo(BeEmpty())
		Expect(puller.rendered).To(ConsistOf("cert-manager", "elemental-lifecycle-manager"))
		Expect(h.ContainerImages()).To(ConsistOf("example.com/cert-manager:1", "example.com/elemental-lifecycle-manager:1"))
	})

	It("keeps the chart repositories and pulls nothing without either option", func() {
		h := newHelm()

		files, err := h.Configure(context.Background(), conf, rm, bconf)
		Expect(err).NotTo(HaveOccurred())

		crds := writtenCharts(files)
		Expect(crds["cert-manager"].Spec.ChartContent).To(BeEmpty())
		Expect(crds["cert-manager"].Spec.Repo).To(Equal("https://charts.jetstack.io"))
		Expect(crds["elemental-lifecycle-manager"].Spec.ChartContent).To(BeEmpty())
		Expect(crds["elemental-lifecycle-manager"].Spec.Chart).To(Equal("oci://registry.example.com/charts/elemental-lifecycle-manager"))
		Expect(puller.pulls).To(BeEmpty())
	})

	It("fails when a chart to embed cannot be pulled", func() {
		h := newHelm()
		h.EmbedCharts = true
		h.Puller = nil

		_, err := h.Configure(context.Background(), conf, rm, bconf)
		Expect(err).To(MatchError(ContainSubstring("embedding chart cert-manager: chart embedding not configured")))
	})
})
