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

package mirror_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	"github.com/suse/elemental/v3/pkg/mirror"
)

func TestMirror(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Release mirror test suite")
}

const manifestYAML = `schema: v1
metadata:
  name: suse-core
  elemental:
    version: '3.2'
    image: registry.suse.com/beta/uc/elemental:3.2.0
components:
  operatingSystem:
    image:
      base: registry.suse.com/beta/uc/base-os-kernel-default:16.1-79.91
      iso: registry.suse.com/beta/uc/base-os-kernel-default-iso:16.1-79.167
  kubernetes:
    version: v1.37.2+rke2r1
    image: registry.suse.com/beta/uc/rke2-tar:1.37.2_rke2r1-9.1
  helm:
    charts:
      - name: MetalLB
        chart: metallb
        version: 307.0.3+up0.16.1
        namespace: metallb-system
        repository: suse-edge-charts
        images:
          - name: controller
            image: registry.suse.com/edge/3.4/metallb-controller:v0.16.1
      - name: Elemental Lifecycle Manager
        chart: elemental-lifecycle-manager
        version: 0.3.1
        namespace: elemental-system
        repository: elemental-charts
        values:
          image:
            repository: registry.suse.com/elemental/elemental-lifecycle-manager
            tag: 0.3.1
      - name: Cert Manager
        chart: cert-manager
        version: v1.20.3
        namespace: cert-manager
        repository: jetstack
    repositories:
      - name: suse-edge-charts
        url: oci://registry.suse.com/edge/charts
      - name: elemental-charts
        url: https://charts.example/elemental
      - name: jetstack
        url: https://charts.jetstack.io
`

func resolved() *resolver.ResolvedManifest {
	GinkgoHelper()
	m, err := core.Parse([]byte(manifestYAML))
	Expect(err).NotTo(HaveOccurred())
	return &resolver.ResolvedManifest{CorePlatform: m}
}

func chartArchive(chart, version string) []byte {
	GinkgoHelper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for file, content := range map[string]string{
		chart + "/Chart.yaml":  "apiVersion: v2\nname: " + chart + "\nversion: " + version + "\n",
		chart + "/values.yaml": "{}\n",
	} {
		Expect(tw.WriteHeader(&tar.Header{Name: file, Mode: 0o644, Size: int64(len(content))})).To(Succeed())
		_, err := tw.Write([]byte(content))
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(tw.Close()).To(Succeed())
	Expect(zw.Close()).To(Succeed())
	return buf.Bytes()
}

var _ = Describe("Release mirror", func() {
	It("lists everything a release names, in the layout a registries.yaml mirror and the Lifecycle Manager read", func() {
		p, err := mirror.NewPlan(resolved(), "oci://registry.suse.com/beta/uc/rke2/rke2-manifest:1.37.2-42.1", "mirror.example:5000",
			[]string{"docker.io/rancher/hardened-coredns:v1.12", "registry.suse.com/edge/3.4/metallb-controller:v0.16.1"})
		Expect(err).NotTo(HaveOccurred())

		got := map[string]string{}
		for _, img := range p.Images {
			got[img.Source] = img.Destination
		}
		Expect(got).To(Equal(map[string]string{
			"registry.suse.com/beta/uc/rke2/rke2-manifest:1.37.2-42.1":             "mirror.example:5000/beta/uc/rke2/rke2-manifest:1.37.2-42.1",
			"registry.suse.com/beta/uc/elemental:3.2.0":                            "mirror.example:5000/beta/uc/elemental:3.2.0",
			"registry.suse.com/beta/uc/base-os-kernel-default:16.1-79.91":          "mirror.example:5000/beta/uc/base-os-kernel-default:16.1-79.91",
			"registry.suse.com/beta/uc/base-os-kernel-default-iso:16.1-79.167":     "mirror.example:5000/beta/uc/base-os-kernel-default-iso:16.1-79.167",
			"registry.suse.com/beta/uc/rke2-tar:1.37.2_rke2r1-9.1":                 "mirror.example:5000/beta/uc/rke2-tar:1.37.2_rke2r1-9.1",
			"docker.io/rancher/rke2-upgrade:v1.37.2-rke2r1":                        "mirror.example:5000/rancher/rke2-upgrade:v1.37.2-rke2r1",
			"registry.suse.com/edge/3.4/metallb-controller:v0.16.1":                "mirror.example:5000/edge/3.4/metallb-controller:v0.16.1",
			"registry.suse.com/elemental/elemental-lifecycle-manager:0.3.1":        "mirror.example:5000/elemental/elemental-lifecycle-manager:0.3.1",
			"docker.io/rancher/hardened-coredns:v1.12":                             "mirror.example:5000/rancher/hardened-coredns:v1.12",
		}))
		Expect(p.Images).To(HaveLen(9), "an image named twice is copied once")

		charts := map[string]mirror.Chart{}
		for _, c := range p.Charts {
			charts[c.Chart] = c
		}
		Expect(charts["metallb"].OCI).To(BeTrue())
		Expect(charts["metallb"].Source).To(Equal("registry.suse.com/edge/charts/metallb:307.0.3_up0.16.1"))
		Expect(charts["metallb"].Destination).To(Equal("mirror.example:5000/edge/charts/metallb:307.0.3_up0.16.1"))
		Expect(charts["cert-manager"].OCI).To(BeFalse())
		Expect(charts["cert-manager"].Destination).To(Equal("mirror.example:5000/charts/jetstack/cert-manager:v1.20.3"))
		Expect(charts["elemental-lifecycle-manager"].Destination).To(Equal("mirror.example:5000/charts/elemental-charts/elemental-lifecycle-manager:0.3.1"))
	})

	It("takes a registry host with an optional port, no path", func() {
		to, err := mirror.CheckDestination("http://mirror.example:5000/")
		Expect(err).NotTo(HaveOccurred())
		Expect(to).To(Equal("mirror.example:5000"))
		_, err = mirror.CheckDestination("mirror.example/prefix")
		Expect(err).To(HaveOccurred())
	})

	It("copies images and charts into the registry; an HTTP chart becomes an OCI chart", func() {
		src := httptest.NewServer(registry.New())
		defer src.Close()
		dst := httptest.NewServer(registry.New())
		defer dst.Close()
		srcHost, dstHost := strings.TrimPrefix(src.URL, "http://"), strings.TrimPrefix(dst.URL, "http://")

		img, err := random.Image(128, 2)
		Expect(err).NotTo(HaveOccurred())
		srcRef, _ := name.ParseReference(srcHost + "/beta/uc/base-os:1", name.Insecure)
		Expect(remote.Write(srcRef, img)).To(Succeed())
		idx, err := random.Index(64, 1, 2)
		Expect(err).NotTo(HaveOccurred())
		idxRef, _ := name.ParseReference(srcHost+"/edge/charts/metallb:1_up2", name.Insecure)
		Expect(remote.WriteIndex(idxRef, idx)).To(Succeed())

		p := &mirror.Plan{
			To:     dstHost,
			Images: []mirror.Image{{What: "operating system", Source: srcHost + "/beta/uc/base-os:1", Destination: dstHost + "/beta/uc/base-os:1"}},
			Charts: []mirror.Chart{
				{Name: "MetalLB", Chart: "metallb", Version: "1+up2", OCI: true, Source: srcHost + "/edge/charts/metallb:1_up2", Destination: dstHost + "/edge/charts/metallb:1_up2"},
				{Name: "Cert Manager", Chart: "cert-manager", Version: "v1.20.3", RepositoryName: "jetstack", Destination: dstHost + "/charts/jetstack/cert-manager:v1.20.3"},
			},
		}
		var pulled []string
		Expect(p.Copy(context.Background(), mirror.Options{
			PlainHTTP: true,
			Pull: func(_ context.Context, c mirror.Chart, dir string) (string, error) {
				pulled = append(pulled, c.Chart)
				archive := filepath.Join(dir, c.Chart+"-"+c.Version+".tgz")
				return archive, os.WriteFile(archive, chartArchive(c.Chart, c.Version), 0o600)
			},
		})).To(Succeed())
		Expect(pulled).To(Equal([]string{"cert-manager"}), "only the chart of the HTTP repository is pulled")

		get := func(ref string) *remote.Descriptor {
			GinkgoHelper()
			r, err := name.ParseReference(ref, name.Insecure)
			Expect(err).NotTo(HaveOccurred())
			d, err := remote.Get(r)
			Expect(err).NotTo(HaveOccurred())
			return d
		}
		wantDigest, _ := img.Digest()
		Expect(get(dstHost + "/beta/uc/base-os:1").Digest).To(Equal(wantDigest), "the image is copied as it is")
		wantIdx, _ := idx.Digest()
		Expect(get(dstHost + "/edge/charts/metallb:1_up2").Digest).To(Equal(wantIdx), "an index is copied whole")

		chart, err := get(dstHost + "/charts/jetstack/cert-manager:v1.20.3").Image()
		Expect(err).NotTo(HaveOccurred())
		m, err := chart.Manifest()
		Expect(err).NotTo(HaveOccurred())
		Expect(m.Config.MediaType).To(Equal(mirror.ChartConfigMediaType))
		Expect(m.Layers).To(HaveLen(1))
		Expect(m.Layers[0].MediaType).To(Equal(mirror.ChartLayerMediaType))
		config, err := chart.RawConfigFile()
		Expect(err).NotTo(HaveOccurred())
		Expect(string(config)).To(ContainSubstring(`"name":"cert-manager"`))
	})

	It("refuses a chart archive without Chart.yaml", func() {
		dir := GinkgoT().TempDir()
		archive := filepath.Join(dir, "x.tgz")
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		Expect(tar.NewWriter(zw).Close()).To(Succeed())
		Expect(zw.Close()).To(Succeed())
		Expect(os.WriteFile(archive, buf.Bytes(), 0o600)).To(Succeed())
		Expect(mirror.PushChart(archive, "localhost:1/x:1", true, nil)).To(MatchError(ContainSubstring("no Chart.yaml")))
	})
})

