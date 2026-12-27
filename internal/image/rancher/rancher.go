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

// Package rancher holds the optional Rancher registration of an image (kubernetes/rancher.yaml). An image built
// with it belongs to one cluster: its first boot registers that cluster in Rancher and writes the cluster's first
// Release for the Elemental Lifecycle Manager.
package rancher

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	// TokenEnv names the environment variable with the Rancher API token of the builder. The token is never read
	// from the configuration directory and never written into the image.
	TokenEnv = "ELEMENTAL_RANCHER_TOKEN"
	// TokenFileEnv names the environment variable with the path of a file holding that token, as an alternative
	// to TokenEnv (e.g. a mounted secret).
	TokenFileEnv = "ELEMENTAL_RANCHER_TOKEN_FILE"

	clusterNameMaxLen = 63
	releaseNameMaxLen = 253
)

var (
	dnsLabel     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	dnsSubdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// Rancher is kubernetes/rancher.yaml. Either URL (the tool asks Rancher at build time) or RegistrationManifest
// (a manifest fetched beforehand, no call to Rancher) is set.
type Rancher struct {
	// URL of the Rancher server, https only.
	URL string `yaml:"url,omitempty"`
	// ClusterName is the name of the cluster in Rancher (a provisioning cluster in fleet-default).
	ClusterName string `yaml:"clusterName"`
	// Description of the cluster in Rancher.
	Description string `yaml:"description,omitempty"`
	// Labels of the cluster in Rancher.
	Labels map[string]string `yaml:"labels,omitempty"`
	// CACertFile is a PEM file with the certificate authority of the Rancher server, for a server whose
	// certificate the build host does not trust. Relative to the kubernetes directory. Used at build time only.
	CACertFile string `yaml:"caCertFile,omitempty"`
	// InsecureSkipTLSVerify skips the verification of the Rancher server's certificate at build time.
	InsecureSkipTLSVerify bool `yaml:"insecureSkipTLSVerify,omitempty"`
	// ReuseExisting uses a cluster of that name that exists in Rancher already, when it was imported and is not
	// connected. Without it an existing cluster stops the build.
	ReuseExisting bool `yaml:"reuseExisting,omitempty"`
	// RegistrationManifest is the registration manifest of the cluster, fetched beforehand (offline variant).
	// Relative to the kubernetes directory. It must not be in kubernetes/manifests.
	RegistrationManifest string `yaml:"registrationManifest,omitempty"`
	// FirstRelease is the Release object the image creates at first boot.
	FirstRelease FirstRelease `yaml:"firstRelease,omitempty"`
}

// FirstRelease describes the first Release object of the cluster. By default it names the release the image is
// built from (release.yaml manifestURI), in the namespace of the Lifecycle Manager.
type FirstRelease struct {
	// Enabled defaults to true.
	Enabled *bool `yaml:"enabled,omitempty"`
	// Name defaults to <clusterName>-release.
	Name string `yaml:"name,omitempty"`
	// Version and Registry replace what is read from the manifestURI of release.yaml; both or neither.
	Version  string `yaml:"version,omitempty"`
	Registry string `yaml:"registry,omitempty"`
}

// Offline says the registration manifest is given and Rancher is not called.
func (r *Rancher) Offline() bool {
	return r.RegistrationManifest != ""
}

// FirstReleaseEnabled says the image creates a first Release.
func (r *Rancher) FirstReleaseEnabled() bool {
	return r.FirstRelease.Enabled == nil || *r.FirstRelease.Enabled
}

// ReleaseName is the name of the first Release.
func (r *Rancher) ReleaseName() string {
	if r.FirstRelease.Name != "" {
		return r.FirstRelease.Name
	}
	return r.ClusterName + "-release"
}

// Validate checks the settings that do not depend on the rest of the configuration.
func (r *Rancher) Validate() error {
	var messages []string
	add := func(format string, a ...any) { messages = append(messages, fmt.Sprintf(format, a...)) }

	switch {
	case r.ClusterName == "":
		add("field \"clusterName\" is required")
	case len(r.ClusterName) > clusterNameMaxLen || !dnsLabel.MatchString(r.ClusterName):
		add("field \"clusterName\" must be at most %d lowercase letters, digits or '-', starting and ending with a letter or digit, but got %q", clusterNameMaxLen, r.ClusterName)
	}

	switch {
	case r.URL == "" && r.RegistrationManifest == "":
		add("one of the fields \"url\" (the tool registers the cluster in Rancher) or \"registrationManifest\" (a registration manifest fetched beforehand) is required")
	case r.URL != "" && r.RegistrationManifest != "":
		add("the fields \"url\" and \"registrationManifest\" exclude each other")
	case r.URL != "":
		if err := checkURL(r.URL); err != nil {
			add("field \"url\" %s", err)
		}
		if r.CACertFile != "" && r.InsecureSkipTLSVerify {
			add("the fields \"caCertFile\" and \"insecureSkipTLSVerify\" exclude each other")
		}
	default:
		for name, set := range map[string]bool{
			"caCertFile":            r.CACertFile != "",
			"insecureSkipTLSVerify": r.InsecureSkipTLSVerify,
			"reuseExisting":         r.ReuseExisting,
			"description":           r.Description != "",
			"labels":                len(r.Labels) > 0,
		} {
			if set {
				add("field %q has no effect with \"registrationManifest\": Rancher is not called", name)
			}
		}
	}

	fr := r.FirstRelease
	if (fr.Version == "") != (fr.Registry == "") {
		add("the fields \"firstRelease.version\" and \"firstRelease.registry\" are set together or not at all")
	}
	if name := r.ReleaseName(); r.ClusterName != "" && (len(name) > releaseNameMaxLen || !dnsSubdomain.MatchString(name)) {
		add("the first Release name %q is not a valid object name", name)
	}

	if len(messages) > 0 {
		// Map iteration above is random; keep the message stable.
		slices.Sort(messages)
		return fmt.Errorf("validation failed: kubernetes/rancher.yaml: %s", strings.Join(messages, "; "))
	}
	return nil
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("is not a valid URL")
	}
	if u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("must be an https URL of the Rancher server, but got %q", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must not hold a user, a query or a fragment")
	}
	return nil
}

// ReleaseRef splits the manifest URI of release.yaml (oci://<registry>/<repository>:<version>) into the registry
// and version fields of a Release object.
func ReleaseRef(manifestURI string) (registry, version string, err error) {
	const scheme = "oci://"
	if !strings.HasPrefix(manifestURI, scheme) {
		return "", "", fmt.Errorf("the release manifest %q is not an oci:// reference: set firstRelease.version and firstRelease.registry in kubernetes/rancher.yaml", manifestURI)
	}
	ref := strings.TrimPrefix(manifestURI, scheme)
	if strings.Contains(ref, "@") {
		return "", "", fmt.Errorf("the release manifest %q is pinned by digest, a Release needs a version tag: set firstRelease.version and firstRelease.registry in kubernetes/rancher.yaml", manifestURI)
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon <= slash || colon == len(ref)-1 {
		return "", "", fmt.Errorf("the release manifest %q has no version tag: set firstRelease.version and firstRelease.registry in kubernetes/rancher.yaml", manifestURI)
	}
	return ref[:colon], ref[colon+1:], nil
}
