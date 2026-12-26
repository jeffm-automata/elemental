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

package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"go.yaml.in/yaml/v3"
)

// Templater renders a chart archive the way "helm template" does (helm.Puller is one).
type Templater interface {
	Template(ctx context.Context, name, archive, namespace, kubeVersion string, apiVersions []string, values []byte) ([]byte, error)
}

// RenderOptions of RenderImages.
type RenderOptions struct {
	// Pull fetches a chart, of an OCI or an HTTP(S) repository, into a directory and returns its archive.
	Pull PullChart
	// Templater renders the archive.
	Templater Templater
	// KubeVersion is the Kubernetes version of the release, given to helm as --kube-version.
	KubeVersion string
}

// NormalizeImage returns the canonical form of an image reference: registry host (docker.io when implicit),
// repository path, and tag or digest ("latest" when there is none).
func NormalizeImage(ref string) (string, error) {
	r, err := name.ParseReference(strings.TrimPrefix(strings.TrimSpace(ref), "oci://"))
	if err != nil {
		return "", fmt.Errorf("parsing image reference %q: %w", ref, err)
	}
	registry := r.Context().RegistryStr()
	if registry == name.DefaultRegistry {
		registry = "docker.io"
	}
	repo := registry + "/" + r.Context().RepositoryStr()
	switch t := r.(type) {
	case name.Digest:
		return repo + "@" + t.DigestStr(), nil
	case name.Tag:
		return repo + ":" + t.TagStr(), nil
	default:
		return "", fmt.Errorf("image reference %q has neither tag nor digest", ref)
	}
}

// AddImages adds images to the plan under one label. Each is normalised (docker.io when the registry is implicit);
// one that the plan has already is not added again. An invalid reference is an error and nothing is added.
func (p *Plan) AddImages(what string, refs []string) error {
	seen := map[string]bool{}
	for _, img := range p.Images {
		if n, err := NormalizeImage(img.Source); err == nil {
			seen[n] = true
		}
	}
	var add []Image
	for _, ref := range refs {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		n, err := NormalizeImage(ref)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		dst, err := ImageDestination(p.To, n)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		add = append(add, Image{What: what, Source: n, Destination: dst})
	}
	p.Images = append(p.Images, add...)
	return nil
}

// RenderImages renders every chart of the plan with the values of the release and adds the images the rendered
// resources use (see ImagesFromRendered) under the label "chart <name> (rendered)". Each chart is pulled into a
// temporary directory, removed afterwards. A chart that cannot be pulled or rendered is an error that names it.
func (p *Plan) RenderImages(ctx context.Context, o RenderOptions) error {
	if o.Pull == nil || o.Templater == nil {
		return errors.New("rendering charts needs a way to pull and to template them")
	}
	for _, c := range p.Charts {
		imgs, err := renderChart(ctx, o, c)
		if err != nil {
			return fmt.Errorf("chart %s: %w", c.Name, err)
		}
		if err = p.AddImages("chart "+c.Name+" (rendered)", imgs); err != nil {
			return err
		}
	}
	return nil
}

func renderChart(ctx context.Context, o RenderOptions, c Chart) (imgs []string, err error) {
	dir, err := os.MkdirTemp("", "release-mirror-render-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	archive, err := o.Pull(ctx, c, dir)
	if err != nil {
		return nil, fmt.Errorf("pulling it to render it (use --no-render to skip): %w", err)
	}
	var values []byte
	if len(c.Values) > 0 {
		if values, err = yaml.Marshal(c.Values); err != nil {
			return nil, fmt.Errorf("encoding its values: %w", err)
		}
	}
	rendered, err := o.Templater.Template(ctx, c.Chart, archive, c.Namespace, o.KubeVersion, nil, values)
	if err != nil {
		return nil, fmt.Errorf("rendering it (use --no-render to skip): %w", err)
	}
	return ImagesFromRendered(rendered)
}

// ImagesFromRendered returns the images a rendered chart (a stream of YAML documents) uses: every string value
// of a key "image" at any depth that is an image reference (containers, initContainers, Jobs, CronJobs, custom
// resources), and the value of every container environment variable whose name ends in IMAGE and that is one
// and of every ConfigMap data key whose name ends in IMAGE (e.g. SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE). Values that are not references and keys "image" that are not strings
// are ignored. The result is normalised, in order of appearance, without duplicates.
func ImagesFromRendered(data []byte) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		n, err := NormalizeImage(v)
		if err != nil || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
	}

	var walk func(node any)
	walk = func(node any) {
		switch t := node.(type) {
		case map[string]any:
			if k, ok := t["name"].(string); ok && strings.HasSuffix(k, "IMAGE") {
				if v, ok := t["value"].(string); ok {
					add(v)
				}
			}
			for _, v := range configMapImages(t) {
				add(v)
			}
			for _, key := range sortedKeys(t) {
				if v, ok := t[key].(string); ok && key == "image" {
					add(v)
				}
				walk(t[key])
			}
		case []any:
			for _, v := range t {
				walk(v)
			}
		}
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("parsing rendered chart: %w", err)
		}
		walk(doc)
	}
	return out, nil
}

// configMapImages returns, for a ConfigMap, the values of its data keys whose name ends in IMAGE: a controller that
// reads its settings from a ConfigMap, e.g. the system upgrade controller's SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE in
// default-controller-env. Anything else gives none.
func configMapImages(obj map[string]any) []string {
	if kind, _ := obj["kind"].(string); kind != "ConfigMap" {
		return nil
	}
	data, _ := obj["data"].(map[string]any)
	var out []string
	for _, key := range sortedKeys(data) {
		if v, ok := data[key].(string); ok && strings.HasSuffix(key, "IMAGE") {
			out = append(out, v)
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
