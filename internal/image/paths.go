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

//revive:disable:var-naming
package image

import (
	"path/filepath"
)

func ExtensionsPath() string {
	return filepath.Join("var", "lib", "extensions")
}

func IgnitionFilePath() string {
	return filepath.Join("ignition", "config.ign")
}

func IgnitionBaseConfigPath() string {
	return filepath.Join("usr", "lib", "ignition", "base.d")
}

func ElementalPath() string {
	return filepath.Join("var", "lib", "elemental")
}

func RuntimeEnvPath() string {
	return filepath.Join(ElementalPath(), "runtime.env")
}

func KubernetesPath() string {
	return filepath.Join(ElementalPath(), "kubernetes")
}

func RegistryPath() string {
	return filepath.Join(ElementalPath(), "registry")
}

func CloudInitBinaryPath() string {
	return filepath.Join("usr", "local", "libexec", "elemental", "elemental3ctl")
}

// KubernetesRancherPath holds the Rancher registration manifest and the first Release of an image built with
// kubernetes/rancher.yaml.
func KubernetesRancherPath() string {
	return filepath.Join(KubernetesPath(), "rancher")
}

func KubernetesManifestsPath() string {
	return filepath.Join(KubernetesPath(), "manifests")
}

func RKE2ServerManifestsPath() string {
	return filepath.Join("var", "lib", "rancher", "rke2", "server", "manifests")
}

// RKE2AgentImagesPath is where RKE2 looks for image archives to import when it starts.
func RKE2AgentImagesPath() string {
	return filepath.Join("var", "lib", "rancher", "rke2", "agent", "images")
}

func HelmPath() string {
	return filepath.Join(KubernetesPath(), "helm")
}

func KubernetesInstallPath() string {
	return filepath.Join("opt", "k8s", "install")
}

// KubernetesBootstrapHookPath is where bootstrap providers expect the RKE2 installer in air-gapped mode.
func KubernetesBootstrapHookPath() string {
	return filepath.Join("opt", "install.sh")
}

// RKE2BinaryPath is where the embedded RKE2 artifacts install the rke2 binary.
func RKE2BinaryPath() string {
	return filepath.Join(RKE2InstallPrefix(), "bin", "rke2")
}

// RKE2InstallPrefix is the directory the embedded RKE2 artifacts are installed to.
func RKE2InstallPrefix() string {
	return filepath.Join("opt", "rke2")
}
