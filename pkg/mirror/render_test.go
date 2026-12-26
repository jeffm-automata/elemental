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
	"context"
	"errors"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/helm"
	"github.com/suse/elemental/v3/pkg/mirror"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
)

const renderedYAML = `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-a-workload
data:
  image: ""
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
spec:
  template:
    spec:
      initContainers:
        - name: init
          image: busybox:1.36
      containers:
        - name: controller
          image: quay.io/jetstack/cert-manager-controller:v1.20.3
          env:
            - name: SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE
              value: rancher/kubectl:v1.33.0
            - name: LOG_IMAGE_COUNT
              value: "3"
            - name: OTHER_IMAGE
              value: "not an image!"
---
apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers:
        - image: quay.io/jetstack/cert-manager-startupapicheck:v1.20.3
---
apiVersion: batch/v1
kind: CronJob
spec:
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - image: quay.io/jetstack/cert-manager-controller:v1.20.3
---
apiVersion: example.com/v1
kind: Thing
spec:
  image:
    repository: not-a-string
  other:
    image: 12
`

type fakeTemplater struct {
	calls []struct {
		name, archive, namespace, kubeVersion string
		values                                []byte
	}
	out string
	err error
}

func (f *fakeTemplater) Template(_ context.Context, name, archive, namespace, kubeVersion string, _ []string, values []byte) ([]byte, error) {
	f.calls = append(f.calls, struct {
		name, archive, namespace, kubeVersion string
		values                                []byte
	}{name, archive, namespace, kubeVersion, values})
	return []byte(f.out), f.err
}

var _ = Describe("Chart images by rendering", func() {
	It("finds the images of every document: containers, init containers, Jobs, CronJobs and IMAGE variables", func() {
		imgs, err := mirror.ImagesFromRendered([]byte(renderedYAML))
		Expect(err).NotTo(HaveOccurred())
		Expect(imgs).To(Equal([]string{
			"docker.io/rancher/kubectl:v1.33.0",
			"quay.io/jetstack/cert-manager-controller:v1.20.3",
			"docker.io/library/busybox:1.36",
			"quay.io/jetstack/cert-manager-startupapicheck:v1.20.3",
		}), "a key image that is not a string, an empty one and a variable that is no image are ignored; each image once, docker.io implicit, keys visited in sorted order")
	})

	It("takes the images a ConfigMap names under a key ending in IMAGE (the system upgrade controller's kubectl image)", func() {
		imgs, err := mirror.ImagesFromRendered([]byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: default-controller-env
data:
  SYSTEM_UPGRADE_JOB_IMAGE_PULL_POLICY: "IfNotPresent"
  SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE: "rancher/kuberlr-kubectl:v8.1.1"
  SYSTEM_UPGRADE_JOB_ACTIVE_DEADLINE_SECONDS: "900"
---
apiVersion: v1
kind: Secret
metadata:
  name: not-a-configmap
stringData:
  OTHER_IMAGE: "example.com/ignored:1"
`))
		Expect(err).NotTo(HaveOccurred())
		Expect(imgs).To(Equal([]string{"docker.io/rancher/kuberlr-kubectl:v8.1.1"}), "only ConfigMap data keys ending in IMAGE")
	})

	It("fails on YAML it cannot parse", func() {
		_, err := mirror.ImagesFromRendered([]byte("a: [1\n"))
		Expect(err).To(HaveOccurred())
	})

	It("adds images once, normalised, and refuses an invalid reference without adding any", func() {
		p, err := mirror.NewPlan(resolved(), "oci://registry.suse.com/beta/uc/rke2/rke2-manifest:1", "mirror.example:5000", nil)
		Expect(err).NotTo(HaveOccurred())
		n := len(p.Images)
		Expect(p.AddImages("extra (flag)", []string{"rancher/rancher-agent:v2.14.0", "docker.io/rancher/rancher-agent:v2.14.0",
			"registry.suse.com/edge/3.4/metallb-controller:v0.16.1", "docker.io/rancher/rke2-upgrade:v1.37.2-rke2r1"})).To(Succeed())
		Expect(p.Images).To(HaveLen(n+1), "an image the release names, or given twice, is copied once")
		last := p.Images[n]
		Expect(last.What).To(Equal("extra (flag)"))
		Expect(last.Source).To(Equal("docker.io/rancher/rancher-agent:v2.14.0"))
		Expect(last.Destination).To(Equal("mirror.example:5000/rancher/rancher-agent:v2.14.0"))

		Expect(p.AddImages("extra (file x.txt)", []string{"ok.example/a:1", "NOT A REF"})).To(MatchError(ContainSubstring("extra (file x.txt)")))
		Expect(p.Images).To(HaveLen(n + 1))
	})

	It("renders every chart with its values, namespace and the Kubernetes version of the release", func() {
		p, err := mirror.NewPlan(resolved(), "oci://registry.suse.com/beta/uc/rke2/rke2-manifest:1", "mirror.example:5000", nil)
		Expect(err).NotTo(HaveOccurred())
		for i := range p.Charts {
			if p.Charts[i].Chart == "elemental-lifecycle-manager" {
				Expect(p.Charts[i].Values).NotTo(BeEmpty())
			}
		}
		n := len(p.Images)
		tpl := &fakeTemplater{out: renderedYAML}
		var pulled []string
		Expect(p.RenderImages(context.Background(), mirror.RenderOptions{
			Templater:   tpl,
			KubeVersion: "v1.37.2+rke2r1",
			Pull: func(_ context.Context, c mirror.Chart, dir string) (string, error) {
				pulled = append(pulled, c.Chart)
				return filepath.Join(dir, c.Chart+".tgz"), nil
			},
		})).To(Succeed())
		Expect(pulled).To(ConsistOf("metallb", "elemental-lifecycle-manager", "cert-manager"), "OCI charts too")
		Expect(tpl.calls).To(HaveLen(3))
		for _, c := range tpl.calls {
			Expect(c.kubeVersion).To(Equal("v1.37.2+rke2r1"))
			switch c.name {
			case "elemental-lifecycle-manager":
				Expect(c.namespace).To(Equal("elemental-system"))
				Expect(string(c.values)).To(ContainSubstring("repository: registry.suse.com/elemental/elemental-lifecycle-manager"))
				Expect(string(c.values)).To(ContainSubstring("tag: 0.3.1"))
			case "cert-manager":
				Expect(c.namespace).To(Equal("cert-manager"))
				Expect(c.values).To(BeEmpty())
			}
		}
		var rendered []string
		for _, img := range p.Images[n:] {
			Expect(img.What).To(HavePrefix("chart "))
			Expect(img.What).To(HaveSuffix(" (rendered)"))
			rendered = append(rendered, img.Source)
		}
		Expect(rendered).To(Equal([]string{
			"docker.io/rancher/kubectl:v1.33.0",
			"quay.io/jetstack/cert-manager-controller:v1.20.3",
			"docker.io/library/busybox:1.36",
			"quay.io/jetstack/cert-manager-startupapicheck:v1.20.3",
		}), "images the three charts render are listed once")
	})

	It("names the chart that cannot be rendered", func() {
		p, err := mirror.NewPlan(resolved(), "oci://registry.suse.com/beta/uc/rke2/rke2-manifest:1", "mirror.example:5000", nil)
		Expect(err).NotTo(HaveOccurred())
		err = p.RenderImages(context.Background(), mirror.RenderOptions{
			Templater: &fakeTemplater{err: errors.New("boom")},
			Pull:      func(_ context.Context, c mirror.Chart, dir string) (string, error) { return dir + "/x.tgz", nil },
		})
		Expect(err).To(MatchError(And(ContainSubstring("chart MetalLB"), ContainSubstring("boom"), ContainSubstring("--no-render"))))
	})

	It("runs helm template with the values file, namespace and Kubernetes version", func() {
		runner := sysmock.NewRunner()
		fs, cleanup, err := sysmock.TestFS(map[string]string{"/tmp/.keep": "", "/chart.tgz": "x"})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cleanup)
		s, err := sys.NewSystem(sys.WithRunner(runner), sys.WithFS(fs))
		Expect(err).NotTo(HaveOccurred())

		_, err = helm.NewPuller(s).Template(context.Background(), "system-upgrade-controller", "/chart.tgz", "cattle-system",
			"v1.37.2+rke2r1", nil, []byte("image:\n  tag: v0.20.1\n"))
		Expect(err).NotTo(HaveOccurred())
		cmds := runner.GetCmds()
		Expect(cmds).To(HaveLen(1))
		joined := strings.Join(cmds[0], " ")
		Expect(cmds[0][:2]).To(Equal([]string{"helm", "template"}))
		Expect(joined).To(ContainSubstring("--namespace cattle-system"))
		Expect(joined).To(ContainSubstring("--kube-version v1.37.2+rke2r1"))
		Expect(joined).To(ContainSubstring("--values "))
	})
})
