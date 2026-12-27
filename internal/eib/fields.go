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

package eib

// Status says what became of an EIB field or directory.
type Status string

const (
	// Mapped: the same setting exists in the Elemental configuration and is carried over unchanged.
	Mapped Status = "mapped"
	// Changed: the setting is carried over, but in another form or with a different effect (see the note).
	Changed Status = "mapped with change"
	// Unsupported: the setting is not carried over; the note says why and what to use instead.
	Unsupported Status = "unsupported"
)

// Rule describes how one EIB field or directory is converted.
type Rule struct {
	// Field is the path of the field in the image definition (operatingSystem.users[].username) or, for a
	// directory of the image configuration directory, its path with a trailing slash (os-files/).
	Field  string `yaml:"field"`
	Status Status `yaml:"status"`
	// Target names where the setting goes in the Elemental configuration directory or command line.
	Target string `yaml:"target,omitempty"`
	Note   string `yaml:"note,omitempty"`
}

const (
	butaneTarget    = "butane.yaml"
	installTarget   = "install.yaml"
	clusterTarget   = "kubernetes/cluster.yaml"
	customizeTarget = "elemental3 customize"
	noTarget        = ""

	dirKubernetesManifests  = "kubernetes/manifests/"
	dirKubernetesHelmValues = "kubernetes/helm/values/"

	noteImmutableOS = "The operating system of Elemental 3 is an image from the release; packages are not installed on the node. " +
		"Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them."
	noteNotCopied = "Not copied into the Elemental configuration."
	noteEncrypted = "Disk encryption is not configured by this conversion."
)

// Rules lists every field of the EIB image definition schema 1.3 and every directory of the image configuration
// directory, with what the conversion does with it. The order is the order of the EIB documentation.
var Rules = []Rule{
	{Field: "apiVersion", Status: Changed, Target: noTarget, Note: "Checked (1.0 to 1.3); the Elemental configuration has its own schema (install.yaml schema: v0)."},

	{Field: "image.imageType", Status: Changed, Target: customizeTarget + " --type", Note: "iso and raw become the --type of the build command; tar is unsupported."},
	{Field: "image.arch", Status: Changed, Target: customizeTarget + " --platform", Note: "x86_64 becomes linux/amd64, aarch64 becomes linux/arm64."},
	{Field: "image.baseImage", Status: Changed, Target: "release.yaml manifestURI", Note: "The base image is replaced by the operating system image of the release given with --release; base-images/ is not read."},
	{Field: "image.outputImageName", Status: Changed, Target: customizeTarget + " --output", Note: "Becomes the --output of the build command."},

	{Field: "operatingSystem.kernelArgs", Status: Mapped, Target: installTarget + " kernelCmdLine"},
	{Field: "operatingSystem.groups[].name", Status: Mapped, Target: butaneTarget + " passwd.groups[].name"},
	{Field: "operatingSystem.groups[].gid", Status: Mapped, Target: butaneTarget + " passwd.groups[].gid"},
	{Field: "operatingSystem.users[].username", Status: Mapped, Target: butaneTarget + " passwd.users[].name"},
	{Field: "operatingSystem.users[].uid", Status: Mapped, Target: butaneTarget + " passwd.users[].uid"},
	{Field: "operatingSystem.users[].encryptedPassword", Status: Mapped, Target: butaneTarget + " passwd.users[].password_hash"},
	{Field: "operatingSystem.users[].sshKeys", Status: Mapped, Target: butaneTarget + " passwd.users[].ssh_authorized_keys",
		Note: "sshd.service is enabled too (the release's operating system image ships it disabled; SL Micro enables it), unless the definition disables it."},
	{Field: "operatingSystem.users[].primaryGroup", Status: Mapped, Target: butaneTarget + " passwd.users[].primary_group"},
	{Field: "operatingSystem.users[].secondaryGroups", Status: Mapped, Target: butaneTarget + " passwd.users[].groups",
		Note: "Each group must exist in the operating system image or be listed under groups; otherwise Ignition stops the first boot (the SLES 16.1 image has no wheel group)."},
	{Field: "operatingSystem.users[].createHomeDir", Status: Changed, Target: butaneTarget + " passwd.users[].no_create_home",
		Note: "Ignition creates a home directory unless told not to: createHomeDir false (or unset) becomes no_create_home true, except for root and for users with SSH keys."},
	{Field: "operatingSystem.systemd.enable", Status: Mapped, Target: butaneTarget + " systemd.units[].enabled: true"},
	{Field: "operatingSystem.systemd.disable", Status: Mapped, Target: butaneTarget + " systemd.units[].enabled: false"},
	{Field: "operatingSystem.suma.host", Status: Unsupported, Note: "SUSE Manager registration is not part of Elemental 3. " + noteNotCopied},
	{Field: "operatingSystem.suma.activationKey", Status: Unsupported, Note: "SUSE Manager registration is not part of Elemental 3. " + noteNotCopied},
	{Field: "operatingSystem.packages.noGPGCheck", Status: Unsupported, Note: noteImmutableOS},
	{Field: "operatingSystem.packages.enableExtras", Status: Unsupported, Note: noteImmutableOS},
	{Field: "operatingSystem.packages.packageList", Status: Unsupported, Note: noteImmutableOS},
	{Field: "operatingSystem.packages.additionalRepos[].url", Status: Unsupported, Note: noteImmutableOS},
	{Field: "operatingSystem.packages.additionalRepos[].unsigned", Status: Unsupported, Note: noteImmutableOS},
	{Field: "operatingSystem.packages.additionalRepos[].priority", Status: Unsupported, Note: noteImmutableOS},
	{Field: "operatingSystem.packages.sccRegistrationCode", Status: Unsupported, Note: "No package is resolved at build time, so no registration code is needed. " + noteNotCopied},
	{Field: "operatingSystem.isoConfiguration.installDevice", Status: Mapped, Target: installTarget + " iso.device",
		Note: "Elemental needs an install device for an ISO; without it the converter writes /dev/sda and says so."},
	{Field: "operatingSystem.rawConfiguration.diskSize", Status: Mapped, Target: installTarget + " raw.diskSize"},
	{Field: "operatingSystem.rawConfiguration.luksKey", Status: Unsupported, Note: noteEncrypted + " " + noteNotCopied},
	{Field: "operatingSystem.rawConfiguration.expandEncryptedPartition", Status: Unsupported, Note: noteEncrypted},
	{Field: "operatingSystem.time.timezone", Status: Changed, Target: butaneTarget + " storage.links /etc/localtime", Note: "A link to /usr/share/zoneinfo/<timezone>, written by Ignition at first boot."},
	{Field: "operatingSystem.time.ntp.forceWait", Status: Changed, Target: butaneTarget + " systemd.units chrony-wait.service", Note: "Enables chrony-wait.service; assumes chrony in the operating system image."},
	{Field: "operatingSystem.time.ntp.pools", Status: Changed, Target: butaneTarget + " storage.files /etc/chrony.d/eib-ntp.conf", Note: "One 'pool <name> iburst' line each; assumes chrony in the operating system image."},
	{Field: "operatingSystem.time.ntp.servers", Status: Changed, Target: butaneTarget + " storage.files /etc/chrony.d/eib-ntp.conf", Note: "One 'server <name> iburst' line each; assumes chrony in the operating system image."},
	{Field: "operatingSystem.proxy.httpProxy", Status: Changed, Target: butaneTarget + " storage.files /etc/sysconfig/proxy, /etc/default/rke2-server, /etc/default/rke2-agent", Note: "System-wide and for RKE2."},
	{Field: "operatingSystem.proxy.httpsProxy", Status: Changed, Target: butaneTarget + " storage.files /etc/sysconfig/proxy, /etc/default/rke2-server, /etc/default/rke2-agent", Note: "System-wide and for RKE2."},
	{Field: "operatingSystem.proxy.noProxy", Status: Changed, Target: butaneTarget + " storage.files /etc/sysconfig/proxy, /etc/default/rke2-server, /etc/default/rke2-agent", Note: "Without noProxy the EIB default (localhost, 127.0.0.1) is written."},
	{Field: "operatingSystem.keymap", Status: Changed, Target: butaneTarget + " storage.files /etc/vconsole.conf", Note: "KEYMAP=<keymap>."},
	{Field: "operatingSystem.enableFIPS", Status: Mapped, Target: installTarget + " cryptoPolicy: fips"},

	{Field: "embeddedArtifactRegistry.images[].name", Status: Changed, Target: clusterTarget + " embeddedRegistry.containerImages[].name", Note: "The image must be built with --airgap; the build command includes it."},
	{Field: "embeddedArtifactRegistry.registries[].uri", Status: Mapped, Target: clusterTarget + " embeddedRegistry.registries[].uri"},
	{Field: "embeddedArtifactRegistry.registries[].authentication.username", Status: Mapped, Target: clusterTarget + " embeddedRegistry.registries[].credentials.username"},
	{Field: "embeddedArtifactRegistry.registries[].authentication.password", Status: Mapped, Target: clusterTarget + " embeddedRegistry.registries[].credentials.password"},

	{Field: "kubernetes.version", Status: Changed, Target: "release.yaml components.kubernetes",
		Note: "Kubernetes comes from the release given with --release, with its version; check that the release carries the version EIB named. " +
			"The Elemental Lifecycle Manager chart is added, as Elemental requires it with Kubernetes. A K3s version is unsupported: the image gets RKE2."},
	{Field: "kubernetes.network.apiHost", Status: Mapped, Target: clusterTarget + " network.apiHost"},
	{Field: "kubernetes.network.apiVIP", Status: Mapped, Target: clusterTarget + " network.apiVIP"},
	{Field: "kubernetes.network.apiVIP6", Status: Mapped, Target: clusterTarget + " network.apiVIP6"},
	{Field: "kubernetes.nodes[].hostname", Status: Mapped, Target: clusterTarget + " nodes[].hostname"},
	{Field: "kubernetes.nodes[].type", Status: Mapped, Target: clusterTarget + " nodes[].type"},
	{Field: "kubernetes.nodes[].initializer", Status: Mapped, Target: clusterTarget + " nodes[].init"},
	{Field: "kubernetes.manifests.urls", Status: Mapped, Target: clusterTarget + " manifests"},
	{Field: "kubernetes.helm.charts[].name", Status: Mapped, Target: clusterTarget + " helm.charts[].name"},
	{Field: "kubernetes.helm.charts[].releaseName", Status: Mapped, Target: clusterTarget + " helm.charts[].releaseName"},
	{Field: "kubernetes.helm.charts[].repositoryName", Status: Mapped, Target: clusterTarget + " helm.charts[].repositoryName"},
	{Field: "kubernetes.helm.charts[].version", Status: Mapped, Target: clusterTarget + " helm.charts[].version"},
	{Field: "kubernetes.helm.charts[].targetNamespace", Status: Mapped, Target: clusterTarget + " helm.charts[].targetNamespace", Note: "Unset becomes 'default', the EIB default."},
	{Field: "kubernetes.helm.charts[].createNamespace", Status: Changed, Target: noTarget, Note: "Elemental always creates the target namespace."},
	{Field: "kubernetes.helm.charts[].installationNamespace", Status: Changed, Target: noTarget, Note: "Elemental keeps the HelmChart resource in kube-system; the chart is still installed into targetNamespace."},
	{Field: "kubernetes.helm.charts[].valuesFile", Status: Mapped, Target: clusterTarget + " helm.charts[].valuesFile", Note: "The file is copied from kubernetes/helm/values/."},
	{Field: "kubernetes.helm.charts[].apiVersions", Status: Mapped, Target: clusterTarget + " helm.charts[].apiVersions"},
	{Field: "kubernetes.helm.repositories[].name", Status: Mapped, Target: clusterTarget + " helm.repositories[].name"},
	{Field: "kubernetes.helm.repositories[].url", Status: Mapped, Target: clusterTarget + " helm.repositories[].url"},
	{Field: "kubernetes.helm.repositories[].authentication.username", Status: Mapped, Target: clusterTarget + " helm.repositories[].credentials.username"},
	{Field: "kubernetes.helm.repositories[].authentication.password", Status: Mapped, Target: clusterTarget + " helm.repositories[].credentials.password"},
	{Field: "kubernetes.helm.repositories[].plainHTTP", Status: Changed, Target: clusterTarget + " helm.repositories[].url",
		Note: "An http:// repository works as it is; plain HTTP to an oci:// registry is unsupported."},
	{Field: "kubernetes.helm.repositories[].skipTLSVerify", Status: Mapped, Target: clusterTarget + " helm.repositories[].insecureSkipTLSVerify"},
	{Field: "kubernetes.helm.repositories[].caFile", Status: Unsupported, Note: "A CA file per repository is not supported; trust the CA on the build host or set skipTLSVerify."},

	{Field: "base-images/", Status: Changed, Target: "release.yaml manifestURI", Note: "Not read: the operating system comes from the release."},
	{Field: "network/", Status: Mapped, Target: "network/", Note: "Same nm-configurator format and configure-network.sh script."},
	{Field: "kubernetes/config/", Status: Mapped, Target: "kubernetes/config/", Note: "server.yaml, agent.yaml and registries.yaml; other files are unsupported."},
	{Field: dirKubernetesManifests, Status: Mapped, Target: dirKubernetesManifests},
	{Field: dirKubernetesHelmValues, Status: Mapped, Target: dirKubernetesHelmValues},
	{Field: "kubernetes/helm/certs/", Status: Unsupported, Note: "See kubernetes.helm.repositories[].caFile."},
	{Field: "custom/scripts/", Status: Mapped, Target: "custom/scripts/", Note: "Run at first boot in name order, like EIB's combustion scripts."},
	{Field: "custom/files/", Status: Mapped, Target: "custom/files/", Note: "Available to the scripts in their working directory. Without scripts they are not copied (EIB does not use them either)."},
	{Field: "certificates/", Status: Changed, Target: butaneTarget + " storage.files /etc/pki/trust/anchors/",
		Note: "Each .pem and .crt file is written by Ignition into the trust anchors, with /etc/pki/trust/.updated so that ca-certificates.path runs update-ca-certificates at the first boot and the system bundle holds them."},
	{Field: "rpms/", Status: Unsupported, Note: noteImmutableOS},
	{Field: "os-files/", Status: Changed, Target: butaneTarget + " storage.files, storage.links",
		Note: "Each file is written by Ignition at first boot with its mode. Only paths under the writable parts of the system are supported " +
			"(/etc, /var, /root, /home, /opt, /srv, /usr/local); others are listed as unsupported."},
	{Field: "elemental/", Status: Unsupported, Note: "Elemental 2 registration (elemental_config.yaml) does not apply to Elemental 3. " + noteNotCopied},
}

// RuleFor returns the rule of a field path or directory, or false.
func RuleFor(field string) (Rule, bool) {
	for _, r := range Rules {
		if r.Field == field {
			return r, true
		}
	}
	return Rule{}, false
}
