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

// Package registries merges two RKE2 registries.yaml files: the one a node image carries and the one that the
// creator of a cluster hands to the node at first boot.
package registries

import (
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"
)

const (
	mirrorsKey  = "mirrors"
	configsKey  = "configs"
	endpointKey = "endpoint"
)

// Merge returns the registries.yaml a node should run with when its image carries one and its cluster brought
// another. Neither side loses what only it names:
//
//   - mirrors: a registry named by one file only is taken as it is. For a registry named by both, the endpoints of
//     the image come first and those of the cluster after them, each once. The image's endpoints are what the image
//     was built to work with (the registry that serves the images embedded in it, a registry that only speaks plain
//     HTTP), so they must stay and stay first; the cluster's mirror is asked after them. Other settings of such a
//     registry (rewrite rules) are the cluster's where it has them, else the image's.
//   - configs: per registry host. The cluster's entry is taken whole where it has one (credentials and TLS settings
//     belong together); the image's entries for other hosts stay.
//   - any other top-level key: the cluster's, else the image's.
//
// An empty or missing file counts as a file that names nothing. A file that is not a YAML mapping is an error: the
// caller then keeps what it had.
func Merge(image, cluster []byte) ([]byte, error) {
	img, err := parse(image)
	if err != nil {
		return nil, fmt.Errorf("registries file of the image: %w", err)
	}
	cl, err := parse(cluster)
	if err != nil {
		return nil, fmt.Errorf("registries file of the cluster: %w", err)
	}

	out := map[string]any{}
	for key, value := range img {
		out[key] = value
	}
	for key, value := range cl {
		out[key] = value
	}

	mirrors, err := mergeMirrors(section(img, mirrorsKey), section(cl, mirrorsKey))
	if err != nil {
		return nil, err
	}
	setOrDrop(out, mirrorsKey, mirrors)

	configs := map[string]any{}
	for host, value := range section(img, configsKey) {
		configs[host] = value
	}
	for host, value := range section(cl, configsKey) {
		configs[host] = value
	}
	setOrDrop(out, configsKey, configs)

	data, err := yaml.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("serializing merged registries: %w", err)
	}
	return data, nil
}

func parse(data []byte) (map[string]any, error) {
	out := map[string]any{}
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("not a YAML mapping: %w", err)
	}
	return out, nil
}

// section returns a top-level mapping of a registries file; a missing or malformed one is empty.
func section(file map[string]any, key string) map[string]any {
	if m, ok := file[key].(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func setOrDrop(file map[string]any, key string, value map[string]any) {
	if len(value) == 0 {
		delete(file, key)
		return
	}
	file[key] = value
}

func mergeMirrors(image, cluster map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for registry, value := range image {
		out[registry] = value
	}

	for registry, value := range cluster {
		imageMirror, both := image[registry].(map[string]any)
		clusterMirror, isMap := value.(map[string]any)
		if !both || !isMap {
			out[registry] = value
			continue
		}

		merged := map[string]any{}
		for key, v := range imageMirror {
			merged[key] = v
		}
		for key, v := range clusterMirror {
			merged[key] = v
		}

		endpoints, err := endpointsOf(imageMirror, registry)
		if err != nil {
			return nil, err
		}
		more, err := endpointsOf(clusterMirror, registry)
		if err != nil {
			return nil, err
		}
		for _, endpoint := range more {
			if !slices.Contains(endpoints, endpoint) {
				endpoints = append(endpoints, endpoint)
			}
		}
		if len(endpoints) > 0 {
			merged[endpointKey] = endpoints
		}
		out[registry] = merged
	}

	return out, nil
}

func endpointsOf(mirror map[string]any, registry string) ([]string, error) {
	raw, ok := mirror[endpointKey]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("mirror %q: endpoint is not a list", registry)
	}

	out := make([]string, 0, len(list))
	for _, item := range list {
		endpoint, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("mirror %q: an endpoint is not a string", registry)
		}
		out = append(out, endpoint)
	}
	return out, nil
}
