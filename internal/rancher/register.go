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

package rancher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"

	"go.yaml.in/yaml/v3"
)

const (
	agentNamespace  = "cattle-system"
	agentDeployment = "cattle-cluster-agent"
)

// Request is what the image asks of Rancher.
type Request struct {
	ClusterName   string
	Description   string
	Labels        map[string]string
	ReuseExisting bool
}

// Registration is the result of Register.
type Registration struct {
	// Manifest registers the cluster's agent with Rancher. It holds the cluster's registration token.
	Manifest []byte
	// ClusterID is Rancher's id of the cluster (c-xxxxx).
	ClusterID string
	// Created says this call created the cluster in Rancher.
	Created bool
}

// Register creates the imported cluster in Rancher (or uses the existing one when allowed) and returns its
// registration manifest. A cluster it created is deleted again when a later step fails. Every error is redacted.
func (c *Client) Register(ctx context.Context, req Request, logf func(format string, a ...any)) (reg *Registration, err error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	defer func() {
		if err != nil {
			err = errors.New(c.Redact(err.Error()))
		}
	}()

	created := false
	existing, found, err := c.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return nil, fmt.Errorf("looking up cluster %s in Rancher at %s: %w", req.ClusterName, c.URL(), err)
	}
	switch {
	case found && !req.ReuseExisting:
		return nil, fmt.Errorf("%w: a cluster named %s exists in Rancher at %s; choose another clusterName, or set reuseExisting: true to build an image for that cluster", ErrClusterExists, req.ClusterName, c.URL())
	case found && !existing.Imported():
		return nil, fmt.Errorf("%w: cluster %s in Rancher at %s is provisioned by Rancher, not imported; it can not be used for an image", ErrClusterExists, req.ClusterName, c.URL())
	case found && existing.Status.Ready:
		return nil, fmt.Errorf("%w: cluster %s in Rancher at %s is connected already; an image for it would register a second cluster under that name", ErrClusterExists, req.ClusterName, c.URL())
	case found:
		logf("Using the existing imported cluster %s in Rancher at %s", req.ClusterName, c.URL())
	default:
		logf("Creating the imported cluster %s in Rancher at %s", req.ClusterName, c.URL())
		if err = c.CreateImportedCluster(ctx, req.ClusterName, req.Description, req.Labels); err != nil {
			return nil, fmt.Errorf("creating cluster %s in Rancher at %s: %w", req.ClusterName, c.URL(), err)
		}
		created = true
	}

	defer func() {
		if err != nil && created {
			err = c.undo(ctx, req.ClusterName, err)
		}
	}()

	id, err := c.WaitClusterID(ctx, req.ClusterName)
	if err != nil {
		return nil, err
	}
	manifest, err := c.RegistrationManifest(ctx, id)
	if err != nil {
		return nil, err
	}
	if err = CheckManifest(manifest); err != nil {
		return nil, fmt.Errorf("the registration manifest Rancher gave for cluster %s: %w", id, err)
	}
	logf("Fetched the registration manifest of cluster %s (%s); the node will connect to %s", req.ClusterName, id, ManifestServer(manifest))
	return &Registration{Manifest: manifest, ClusterID: id, Created: created}, nil
}

// Undo deletes a cluster that Register created, when a later step of the build fails.
func (c *Client) Undo(ctx context.Context, reg *Registration, name string, cause error) error {
	if reg == nil || !reg.Created {
		return cause
	}
	return errors.New(c.Redact(c.undo(ctx, name, cause).Error()))
}

func (c *Client) undo(ctx context.Context, name string, cause error) error {
	// The build's context may be cancelled already; the delete still gets a short time of its own.
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.http.Timeout+c.retryBackoff)
	defer cancel()
	if derr := c.DeleteCluster(delCtx, name); derr != nil {
		return fmt.Errorf("%w; deleting cluster %s again from Rancher failed too, delete it in Rancher: %w", cause, name, derr)
	}
	return fmt.Errorf("%w; cluster %s was deleted again from Rancher", cause, name)
}

// CheckManifest checks that data is a Rancher registration manifest: a YAML stream with the cluster agent's
// Deployment and a Secret in cattle-system. Errors never quote the content.
func CheckManifest(data []byte) error {
	resources, err := decode(data)
	if err != nil {
		return err
	}
	var agent, secret bool
	for _, r := range resources {
		kind, _ := r["kind"].(string)
		meta, _ := r["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		namespace, _ := meta["namespace"].(string)
		switch {
		case kind == "Deployment" && name == agentDeployment && namespace == agentNamespace:
			agent = true
		case kind == "Secret" && namespace == agentNamespace:
			secret = true
		}
	}
	if !agent || !secret {
		return fmt.Errorf("not a Rancher registration manifest: it needs the %s Deployment and its Secret in namespace %s", agentDeployment, agentNamespace)
	}
	return nil
}

// ManifestServer returns the host of the Rancher server the manifest's agent connects to (CATTLE_SERVER), or
// "an unknown address".
func ManifestServer(data []byte) string {
	resources, _ := decode(data)
	for _, r := range resources {
		if r["kind"] != "Deployment" {
			continue
		}
		spec, _ := r["spec"].(map[string]any)
		tpl, _ := spec["template"].(map[string]any)
		podSpec, _ := tpl["spec"].(map[string]any)
		containers, _ := podSpec["containers"].([]any)
		for _, ct := range containers {
			cm, _ := ct.(map[string]any)
			env, _ := cm["env"].([]any)
			for _, e := range env {
				em, _ := e.(map[string]any)
				if em["name"] != "CATTLE_SERVER" {
					continue
				}
				if v, _ := em["value"].(string); v != "" {
					if u, err := url.Parse(v); err == nil && u.Host != "" {
						return u.Host
					}
				}
			}
		}
	}
	return "an unknown address"
}

func decode(data []byte) ([]map[string]any, error) {
	var resources []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, errors.New("not a Rancher registration manifest: it is not a YAML stream of Kubernetes objects")
		}
		if r != nil {
			resources = append(resources, r)
		}
	}
	if len(resources) == 0 {
		return nil, errors.New("not a Rancher registration manifest: it holds no Kubernetes object")
	}
	return resources, nil
}
