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
	"fmt"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/internal/butane"
	"github.com/suse/elemental/v3/internal/image"
	imgrancher "github.com/suse/elemental/v3/internal/image/rancher"
	rancherapi "github.com/suse/elemental/v3/internal/rancher"
	"github.com/suse/elemental/v3/pkg/manifest/api"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
)

const (
	rancherRegistrationName = "registration.yaml"
	firstReleaseName        = "first-release.yaml"
	releaseAPIVersion       = "lifecycle.suse.com/v1alpha1"
)

// rancherAPI is what the image build asks of Rancher.
type rancherAPI interface {
	Register(ctx context.Context, req rancherapi.Request, logf func(format string, a ...any)) (*rancherapi.Registration, error)
	Undo(ctx context.Context, reg *rancherapi.Registration, name string, cause error) error
}

// RancherClientFunc returns the Rancher client for kubernetes/rancher.yaml.
type RancherClientFunc func(conf *imgrancher.Rancher) (rancherAPI, error)

// WithRancherClient replaces how the client of Rancher is made (tests).
func WithRancherClient(f RancherClientFunc) Opts {
	return func(m *Manager) {
		m.rancherClient = f
	}
}

// rancherImage is what kubernetes/rancher.yaml adds to the image.
type rancherImage struct {
	// registration is the registration manifest. It holds the cluster's registration token.
	registration []byte
	// release is the first Release object, empty when disabled.
	release string

	client rancherAPI
	reg    *rancherapi.Registration
}

// defaultRancherClient takes the API token from the environment (never from the configuration directory) and
// the CA from the configuration.
func (m *Manager) defaultRancherClient(conf *imgrancher.Rancher) (rancherAPI, error) {
	token, err := rancherapi.Token(os.Getenv, m.system.FS().ReadFile)
	if err != nil {
		return nil, err
	}

	var opts []rancherapi.Option
	if conf.CACertFile != "" {
		pemData, err := m.system.FS().ReadFile(conf.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("reading the Rancher CA file: %w", err)
		}
		opts = append(opts, rancherapi.WithCACert(pemData))
	}
	if conf.InsecureSkipTLSVerify {
		m.system.Logger().Warn("The certificate of the Rancher server is not verified (insecureSkipTLSVerify)")
		opts = append(opts, rancherapi.WithInsecureSkipTLSVerify())
	}
	return rancherapi.New(conf.URL, token, opts...)
}

// prepareRancher obtains the registration manifest (from Rancher, or the file given) and renders the first Release.
// It runs before the slow steps of the build, so that a Rancher problem stops the build early.
func (m *Manager) prepareRancher(ctx context.Context, conf *image.Configuration, rm *resolver.ResolvedManifest) error {
	r := conf.Rancher
	state := &rancherImage{}

	if r.FirstReleaseEnabled() {
		release, err := firstRelease(r, conf.Release.ManifestURI, rm)
		if err != nil {
			return err
		}
		state.release = release
	}

	if r.Offline() {
		data, err := m.system.FS().ReadFile(r.RegistrationManifest)
		if err != nil {
			return fmt.Errorf("reading the registration manifest: %w", err)
		}
		if err = rancherapi.CheckManifest(data); err != nil {
			return fmt.Errorf("%s: %w", r.RegistrationManifest, err)
		}
		m.system.Logger().Info("Using the registration manifest %s for cluster %s; the node will connect to %s",
			r.RegistrationManifest, r.ClusterName, rancherapi.ManifestServer(data))
		state.registration = data
		m.rancher = state
		return nil
	}

	newClient := m.rancherClient
	if newClient == nil {
		newClient = m.defaultRancherClient
	}
	client, err := newClient(r)
	if err != nil {
		return err
	}
	reg, err := client.Register(ctx, rancherapi.Request{
		ClusterName:   r.ClusterName,
		Description:   r.Description,
		Labels:        r.Labels,
		ReuseExisting: r.ReuseExisting,
	}, m.system.Logger().Info)
	if err != nil {
		return err
	}
	if reg.Created {
		m.system.Logger().Info("Cluster %s was created in Rancher for this image; if the build fails it is deleted again", r.ClusterName)
	}
	state.client, state.reg, state.registration = client, reg, reg.Manifest
	m.rancher = state
	return nil
}

// undoRancher deletes the cluster this build created in Rancher, when the build fails.
func (m *Manager) undoRancher(ctx context.Context, conf *image.Configuration, cause error) error {
	if m.rancher == nil || m.rancher.client == nil {
		return cause
	}
	return m.rancher.client.Undo(ctx, m.rancher.reg, conf.Rancher.ClusterName, cause)
}

// firstRelease renders the Release object that names the release the image is built from.
func firstRelease(r *imgrancher.Rancher, manifestURI string, rm *resolver.ResolvedManifest) (string, error) {
	registry, version := r.FirstRelease.Registry, r.FirstRelease.Version
	if version == "" {
		var err error
		if registry, version, err = imgrancher.ReleaseRef(manifestURI); err != nil {
			return "", err
		}
	}

	release := map[string]any{
		"apiVersion": releaseAPIVersion,
		"kind":       "Release",
		"metadata": map[string]any{
			"name":      r.ReleaseName(),
			"namespace": lifecycleManagerNamespace(rm),
		},
		"spec": map[string]any{
			"version":  version,
			"registry": registry,
		},
	}
	data, err := yaml.Marshal(release)
	if err != nil {
		return "", fmt.Errorf("rendering the first Release: %w", err)
	}
	return string(data), nil
}

// lifecycleManagerNamespace is where the release installs the Lifecycle Manager; the Release goes there too.
func lifecycleManagerNamespace(rm *resolver.ResolvedManifest) string {
	const helmChartNamespace = "kube-system"
	if rm == nil {
		return helmChartNamespace
	}
	for _, h := range []*api.Helm{coreHelm(rm), solutionHelm(rm)} {
		if h == nil {
			continue
		}
		if c := api.GetChart(elementalLifecycleManager, h.Charts); c != nil && c.Namespace != "" {
			return c.Namespace
		}
	}
	return helmChartNamespace
}

func coreHelm(rm *resolver.ResolvedManifest) *api.Helm {
	if rm.CorePlatform == nil {
		return nil
	}
	return rm.CorePlatform.Components.Helm
}

// appendRancher places the registration manifest and the first Release in the image and returns their paths on
// the node. Both files are root's only (0600); the first boot removes the registration manifest after applying it.
//
// The registration manifest holds the cluster's registration token, so it is not put into the first-boot (Ignition)
// configuration, which stays readable on the EFI partition: the installer writes it into the installed system
// (writeInstallHook). The first Release holds no secret and stays in the first-boot configuration.
func (m *Manager) appendRancher(butaneCfg *butane.Config, output Output) (registration, release string, err error) {
	if m.rancher == nil {
		return "", "", nil
	}
	dir := filepath.Join("/", image.KubernetesRancherPath())

	registration = filepath.Join(dir, rancherRegistrationName)
	err = writeInstallHook(m.system.FS(), output, []secretFile{{Path: registration, Mode: 0o600, Content: m.rancher.registration}})
	if err != nil {
		return "", "", fmt.Errorf("placing the Rancher registration: %w", err)
	}

	if m.rancher.release != "" {
		release = filepath.Join(dir, firstReleaseName)
		butaneCfg.AddFileInline(release, &m.rancher.release, 0o600)
	}
	return registration, release, nil
}
