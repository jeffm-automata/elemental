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

// Package mirror copies everything a release names into one private registry, in the layout that the registry
// setting of a cluster (RKE2 registries.yaml, a mirror for "*" or for each registry) and the Lifecycle Manager read:
//
//   - an image keeps its repository path, without the registry host: registry.suse.com/beta/uc/x:1 is <to>/beta/uc/x:1
//     and docker.io/rancher/rke2-upgrade:v1 is <to>/rancher/rke2-upgrade:v1 (containerd asks a mirror for the same
//     path);
//   - a chart of an OCI repository keeps its path the same way: oci://registry.suse.com/edge/charts + metallb is
//     <to>/edge/charts/metallb;
//   - a chart of an HTTP(S) repository is pushed as an OCI chart to <to>/charts/<repository name>/<chart>;
//   - a chart's tag is its version with '+' written as '_', as Helm writes it.
package mirror

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
)

// HTTPChartsPrefix is the repository prefix of the charts of HTTP(S) repositories in the mirror. The Lifecycle
// Manager looks for them there (internal/registries of elemental-lifecycle-manager).
const HTTPChartsPrefix = "charts"

// KubernetesUpgradeImage is the image the Lifecycle Manager's Kubernetes plans run for a version.
const KubernetesUpgradeImage = "docker.io/rancher/rke2-upgrade"

// Image is one image to copy.
type Image struct {
	// What names it in the release: "operating system", "chart MetalLB", ...
	What        string
	Source      string
	Destination string
}

// Chart is one chart to copy.
type Chart struct {
	Name           string
	Repository     string
	RepositoryName string
	Chart          string
	Version        string
	// OCI says that the repository is an OCI registry: the chart is copied as it is.
	OCI bool
	// Namespace and Values are the chart's target namespace and values in the release; rendering uses them.
	Namespace   string
	Values      map[string]any
	Source      string
	Destination string
}

// Plan is what a mirror of a release copies.
type Plan struct {
	To     string
	Images []Image
	Charts []Chart
}

// CheckDestination checks the registry given to mirror into: a host with an optional port and no path, as a mirror
// endpoint of registries.yaml is used.
func CheckDestination(to string) (string, error) {
	to = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(to, "https://"), "http://"), "/")
	if to == "" || strings.Contains(to, "/") {
		return "", fmt.Errorf("the registry to mirror into must be a host with an optional port and no path, got %q", to)
	}
	if _, err := name.NewRegistry(to); err != nil {
		return "", fmt.Errorf("the registry to mirror into: %w", err)
	}
	return to, nil
}

// ImageDestination returns where an image goes in the mirror: its repository path (without the registry host) and
// its tag or digest.
func ImageDestination(to, ref string) (string, error) {
	r, err := name.ParseReference(strings.TrimPrefix(ref, "oci://"))
	if err != nil {
		return "", fmt.Errorf("parsing image reference %q: %w", ref, err)
	}
	repo := to + "/" + r.Context().RepositoryStr()
	switch t := r.(type) {
	case name.Digest:
		return repo + "@" + t.DigestStr(), nil
	case name.Tag:
		return repo + ":" + t.TagStr(), nil
	default:
		return "", fmt.Errorf("image reference %q has neither tag nor digest", ref)
	}
}

// ChartTag is the tag of a chart version in an OCI registry.
func ChartTag(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

// ChartDestination returns where a chart goes in the mirror.
func ChartDestination(to string, repository *url.URL, repositoryName, chart, version string) (string, error) {
	switch repository.Scheme {
	case "oci":
		return to + strings.TrimSuffix(repository.Path, "/") + "/" + chart + ":" + ChartTag(version), nil
	case "http", "https":
		if repositoryName == "" {
			return "", fmt.Errorf("chart %s: an HTTP repository needs a name", chart)
		}
		return to + "/" + HTTPChartsPrefix + "/" + repositoryName + "/" + chart + ":" + ChartTag(version), nil
	default:
		return "", fmt.Errorf("chart %s: repository %q is neither oci:// nor http(s)://", chart, repository.String())
	}
}

// NewPlan lists what a release names: its manifest image (and the core platform's, for a solution), the image of the
// Elemental tool, the operating system image and its installer ISO image, the Kubernetes image, the Kubernetes upgrade
// image the Lifecycle Manager runs, the systemd extension images, the images every chart lists, the image a chart's
// values name (image.repository and image.tag) and the charts. extraImages are added as they are (the image lists
// of the Kubernetes image, read by the caller). Every source is listed once.
func NewPlan(rm *resolver.ResolvedManifest, manifestRef, to string, extraImages []string) (*Plan, error) {
	if rm == nil || rm.CorePlatform == nil {
		return nil, fmt.Errorf("no core platform manifest")
	}
	p := &Plan{To: to}
	seen := map[string]bool{}
	for _, n := range namedImages(rm, manifestRef, extraImages) {
		ref := strings.TrimPrefix(strings.TrimSpace(n.ref), "oci://")
		if ref == "" || seen[ref] {
			continue
		}
		dst, err := ImageDestination(to, ref)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n.what, err)
		}
		seen[ref] = true
		p.Images = append(p.Images, Image{What: n.what, Source: ref, Destination: dst})
	}

	done := map[string]bool{}
	for _, h := range releaseHelm(rm) {
		repos := map[string]string{}
		for _, r := range h.Repositories {
			repos[r.Name] = r.URL
		}
		for _, c := range h.Charts {
			chart, err := planChart(to, c, repos)
			if err != nil {
				return nil, err
			}
			if !done[chart.Destination] {
				done[chart.Destination] = true
				p.Charts = append(p.Charts, chart)
			}
		}
	}
	return p, nil
}

type namedImage struct{ what, ref string }

// namedImages lists the images a release names, in the order they are copied; duplicates and empty ones included.
func namedImages(rm *resolver.ResolvedManifest, manifestRef string, extraImages []string) []namedImage {
	var out []namedImage
	if strings.HasPrefix(manifestRef, "oci://") {
		out = append(out, namedImage{"release manifest", manifestRef})
	}
	if sol := rm.SolutionExtension; sol != nil {
		if sol.CorePlatform != nil {
			out = append(out, namedImage{"core platform release manifest", sol.CorePlatform.Image})
		}
		for _, ext := range sol.Components.Systemd.Extensions {
			out = append(out, namedImage{"systemd extension " + ext.Name, ext.Image})
		}
	}
	core := rm.CorePlatform
	if core.Metadata != nil && core.Metadata.Elemental != nil {
		out = append(out, namedImage{"Elemental tool", core.Metadata.Elemental.Image})
	}
	if os := core.Components.OperatingSystem; os != nil {
		out = append(out, namedImage{"operating system", os.Image.Base}, namedImage{"installer ISO", os.Image.ISO})
	}
	if k8s := core.Components.Kubernetes; k8s != nil {
		out = append(out, namedImage{"Kubernetes", k8s.Image})
		if k8s.Version != "" {
			out = append(out, namedImage{"Kubernetes upgrade", KubernetesUpgradeImage + ":" + strings.ReplaceAll(k8s.Version, "+", "-")})
		}
	}
	for _, ext := range core.Components.Systemd.Extensions {
		out = append(out, namedImage{"systemd extension " + ext.Name, ext.Image})
	}
	for _, h := range releaseHelm(rm) {
		for _, c := range h.Charts {
			label := chartLabel(c)
			for _, img := range c.Images {
				out = append(out, namedImage{"chart " + label, img.Image})
			}
			if img := valuesImage(c.Values); img != "" {
				out = append(out, namedImage{"chart " + label + " (values)", img})
			}
		}
	}
	extras := append([]string(nil), extraImages...)
	sort.Strings(extras)
	for _, img := range extras {
		out = append(out, namedImage{"Kubernetes image list", img})
	}
	return out
}

// releaseHelm returns the helm sections of the release: the solution's first, then the core platform's.
func releaseHelm(rm *resolver.ResolvedManifest) []*api.Helm {
	var out []*api.Helm
	if rm.SolutionExtension != nil && rm.SolutionExtension.Components.Helm != nil {
		out = append(out, rm.SolutionExtension.Components.Helm)
	}
	if rm.CorePlatform.Components.Helm != nil {
		out = append(out, rm.CorePlatform.Components.Helm)
	}
	return out
}

func chartLabel(c *api.HelmChart) string {
	if c.Name != "" {
		return c.Name
	}
	return c.Chart
}

// planChart says where a chart of the release comes from and where it goes.
func planChart(to string, c *api.HelmChart, repos map[string]string) (Chart, error) {
	label := chartLabel(c)
	repoURL := c.Repository
	if u, ok := repos[c.Repository]; ok {
		repoURL = u
	}
	u, err := url.Parse(repoURL)
	if err != nil {
		return Chart{}, fmt.Errorf("chart %s: repository %q: %w", label, repoURL, err)
	}
	dst, err := ChartDestination(to, u, c.Repository, c.Chart, c.Version)
	if err != nil {
		return Chart{}, err
	}
	chart := Chart{Name: label, Repository: repoURL, RepositoryName: c.Repository, Chart: c.Chart, Version: c.Version,
		OCI: u.Scheme == "oci", Namespace: c.Namespace, Values: c.Values, Destination: dst}
	if chart.OCI {
		chart.Source = strings.TrimSuffix(u.Host+u.Path, "/") + "/" + c.Chart + ":" + ChartTag(c.Version)
	} else {
		chart.Source = repoURL + " " + c.Chart + " " + c.Version
	}
	return chart, nil
}

// valuesImage returns image.repository:image.tag of chart values, when both are strings.
func valuesImage(values map[string]any) string {
	image, ok := values["image"].(map[string]any)
	if !ok {
		return ""
	}
	repo, _ := image["repository"].(string)
	tag, _ := image["tag"].(string)
	if repo == "" || tag == "" {
		return ""
	}
	return repo + ":" + tag
}
