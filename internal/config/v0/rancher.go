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

package v0

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/image/rancher"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// secretKeys are keys a user might write into rancher.yaml for the API token. They are refused with a message
// that says where the token comes from, instead of the parser's "field not found".
var secretKeys = []string{"token", "apiToken", "apiKey", "accessKey", "secretKey", "password", "bearerToken"}

// parseRancher reads kubernetes/rancher.yaml. It returns nil when the file does not exist: the image is then
// built exactly as without this feature.
func parseRancher(f vfs.FS, configDir Dir) (*rancher.Rancher, error) {
	path := configDir.RancherFilepath()
	data, err := f.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	var keys map[string]any
	if err = yaml.Unmarshal(data, &keys); err != nil {
		return nil, fmt.Errorf("parsing config file %q: not a YAML mapping", path)
	}
	for _, k := range secretKeys {
		if _, ok := keys[k]; ok {
			return nil, fmt.Errorf("config file %q: field %q is not accepted: the Rancher API token is never read from the configuration "+
				"directory (it would end up in copies of it); set %s or %s in the environment of the build", path, k, rancher.TokenEnv, rancher.TokenFileEnv)
		}
	}

	r := &rancher.Rancher{}
	if err = ParseAny(data, r); err != nil {
		return nil, fmt.Errorf("parsing config file %q: %w", path, err)
	}

	resolve := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(configDir.kubernetesDir(), p)
	}
	r.CACertFile = resolve(r.CACertFile)
	r.RegistrationManifest = resolve(r.RegistrationManifest)

	if r.RegistrationManifest != "" {
		manifests := configDir.KubernetesManifestsDir() + string(filepath.Separator)
		if strings.HasPrefix(filepath.Clean(r.RegistrationManifest), manifests) {
			return nil, fmt.Errorf("config file %q: the registration manifest must not be in %s, where every file is applied as it is", path, configDir.KubernetesManifestsDir())
		}
		if exists, _ := vfs.Exists(f, r.RegistrationManifest); !exists {
			return nil, fmt.Errorf("config file %q: the registration manifest %s does not exist", path, r.RegistrationManifest)
		}
	}
	if r.CACertFile != "" {
		if exists, _ := vfs.Exists(f, r.CACertFile); !exists {
			return nil, fmt.Errorf("config file %q: the CA file %s does not exist", path, r.CACertFile)
		}
	}
	return r, nil
}

// validateRancher checks kubernetes/rancher.yaml against the rest of the configuration.
func validateRancher(conf *image.Configuration) error {
	r := conf.Rancher
	if r == nil {
		return nil
	}
	if err := r.Validate(); err != nil {
		return err
	}
	if !conf.IsKubernetesEnabled() {
		return errors.New("validation failed: kubernetes/rancher.yaml registers a cluster, but the configuration enables no Kubernetes")
	}
	if conf.Kubernetes.ExternalBootstrap {
		return errors.New("validation failed: kubernetes/rancher.yaml describes one cluster, but externalBootstrap in cluster.yaml builds an image shared by many clusters")
	}
	if r.FirstReleaseEnabled() && r.FirstRelease.Version == "" {
		if _, _, err := rancher.ReleaseRef(conf.Release.ManifestURI); err != nil {
			return fmt.Errorf("validation failed: first Release: %w", err)
		}
	}
	return nil
}
