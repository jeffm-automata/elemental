# Converting an Edge Image Builder definition

`elemental3 convert-eib` turns an [Edge Image Builder](https://github.com/suse-edge/edge-image-builder) (EIB) image
definition, together with the image configuration directory it sits in, into an Elemental
[configuration directory](configuration-directory.md) for [`elemental3 customize`](image-customization.md).

```shell
elemental3 convert-eib --release oci://registry.suse.com/suse/release-manifest:<version> \
  --output ./elemental-config ./eib/definition.yaml
```

* The argument is the EIB definition file. The image configuration directory is the directory of that file, as in EIB
  (`network/`, `kubernetes/`, `custom/`, `certificates/`, `os-files/` and so on next to it).
* `--release` (required) is the release manifest the image is built from. In EIB the operating system comes from a base
  image in `base-images/` and Kubernetes from `kubernetes.version`; in Elemental both come from the release. Pick a
  release whose Kubernetes version is the one the EIB definition names: the conversion reports the version EIB asked for.
* `--output` (required) is the configuration directory to write; it must not exist or be empty.
* `--report` writes the conversion report as YAML (default: `<output>.report.yaml` next to the directory). It lists
  every EIB field and directory with its status, whether the definition used it, and what was done with single values
  and files. It contains field names only, never a password, key or registration code.
* `--strict` makes the command fail when the definition uses a field or directory that is not carried over.

The command prints a summary and the `elemental3 customize` command that builds the image EIB would have built (type,
platform, output name, and `--airgap` when EIB would have served images from the node).

The converted directory is checked with the same parser `customize` uses before the command reports success.

## Statuses

* **mapped**: the same setting exists in Elemental and is carried over unchanged.
* **mapped with change**: the setting is carried over in another form or with a different effect; the note says how.
* **unsupported**: the setting is not carried over; the note says why and what to use instead. The conversion still
  completes unless `--strict` is given.

Operating system settings that EIB applies with combustion scripts (users, groups, systemd units, time, NTP, proxy,
keymap, certificates, `os-files/`) become a `butane.yaml`, which Elemental translates to Ignition and applies at first
boot. The NTP settings assume chrony in the operating system image; certificates assume that the image updates the
trust store when `/etc/pki/trust/anchors` changes.

EIB has no setting for registering the cluster in Rancher. When a URL of `kubernetes.manifests.urls` is a Rancher
registration manifest (`…/v3/import/….yaml`), or a file of `kubernetes/manifests/` is one, it is carried over as it is and
a finding points at `kubernetes/rancher.yaml` ([Registering the cluster in Rancher at build time](rancher-registration.md)),
which keeps the registration token out of the configuration, removes the manifest from the node once applied and gives the
cluster its first `Release`. The finding never quotes the URL: it holds the registration token.

## Fields and directories

| EIB field or directory | Status | Elemental target | Note |
|---|---|---|---|
| `apiVersion` | mapped with change |  | Checked (1.0 to 1.3); the Elemental configuration has its own schema (install.yaml schema: v0). |
| `image.imageType` | mapped with change | `elemental3 customize --type` | iso and raw become the --type of the build command; tar is unsupported. |
| `image.arch` | mapped with change | `elemental3 customize --platform` | x86_64 becomes linux/amd64, aarch64 becomes linux/arm64. |
| `image.baseImage` | mapped with change | `release.yaml manifestURI` | The base image is replaced by the operating system image of the release given with --release; base-images/ is not read. |
| `image.outputImageName` | mapped with change | `elemental3 customize --output` | Becomes the --output of the build command. |
| `operatingSystem.kernelArgs` | mapped | `install.yaml kernelCmdLine` |  |
| `operatingSystem.groups[].name` | mapped | `butane.yaml passwd.groups[].name` |  |
| `operatingSystem.groups[].gid` | mapped | `butane.yaml passwd.groups[].gid` |  |
| `operatingSystem.users[].username` | mapped | `butane.yaml passwd.users[].name` |  |
| `operatingSystem.users[].uid` | mapped | `butane.yaml passwd.users[].uid` |  |
| `operatingSystem.users[].encryptedPassword` | mapped | `butane.yaml passwd.users[].password_hash` |  |
| `operatingSystem.users[].sshKeys` | mapped | `butane.yaml passwd.users[].ssh_authorized_keys` | `sshd.service` is enabled too (the release's operating system image ships it disabled; SL Micro enables it), unless the definition disables it. |
| `operatingSystem.users[].primaryGroup` | mapped | `butane.yaml passwd.users[].primary_group` |  |
| `operatingSystem.users[].secondaryGroups` | mapped | `butane.yaml passwd.users[].groups` | Each group must exist in the operating system image or be listed under `groups`; otherwise Ignition stops the first boot (the SLES 16.1 image has no `wheel` group). |
| `operatingSystem.users[].createHomeDir` | mapped with change | `butane.yaml passwd.users[].no_create_home` | Ignition creates a home directory unless told not to: createHomeDir false (or unset) becomes no_create_home true, except for root and for users with SSH keys. |
| `operatingSystem.systemd.enable` | mapped | `butane.yaml systemd.units[].enabled: true` |  |
| `operatingSystem.systemd.disable` | mapped | `butane.yaml systemd.units[].enabled: false` |  |
| `operatingSystem.suma.host` | unsupported |  | SUSE Manager registration is not part of Elemental 3. Not copied into the Elemental configuration. |
| `operatingSystem.suma.activationKey` | unsupported |  | SUSE Manager registration is not part of Elemental 3. Not copied into the Elemental configuration. |
| `operatingSystem.packages.noGPGCheck` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `operatingSystem.packages.enableExtras` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `operatingSystem.packages.packageList` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `operatingSystem.packages.additionalRepos[].url` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `operatingSystem.packages.additionalRepos[].unsigned` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `operatingSystem.packages.additionalRepos[].priority` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `operatingSystem.packages.sccRegistrationCode` | unsupported |  | No package is resolved at build time, so no registration code is needed. Not copied into the Elemental configuration. |
| `operatingSystem.isoConfiguration.installDevice` | mapped | `install.yaml iso.device` | Elemental needs an install device for an ISO; without it the converter writes /dev/sda and says so. |
| `operatingSystem.rawConfiguration.diskSize` | mapped | `install.yaml raw.diskSize` |  |
| `operatingSystem.rawConfiguration.luksKey` | unsupported |  | Disk encryption is not configured by this conversion. Not copied into the Elemental configuration. |
| `operatingSystem.rawConfiguration.expandEncryptedPartition` | unsupported |  | Disk encryption is not configured by this conversion. |
| `operatingSystem.time.timezone` | mapped with change | `butane.yaml storage.links /etc/localtime` | A link to /usr/share/zoneinfo/<timezone>, written by Ignition at first boot. |
| `operatingSystem.time.ntp.forceWait` | mapped with change | `butane.yaml systemd.units chrony-wait.service` | Enables chrony-wait.service; assumes chrony in the operating system image. |
| `operatingSystem.time.ntp.pools` | mapped with change | `butane.yaml storage.files /etc/chrony.d/eib-ntp.conf` | One 'pool <name> iburst' line each; assumes chrony in the operating system image. |
| `operatingSystem.time.ntp.servers` | mapped with change | `butane.yaml storage.files /etc/chrony.d/eib-ntp.conf` | One 'server <name> iburst' line each; assumes chrony in the operating system image. |
| `operatingSystem.proxy.httpProxy` | mapped with change | `butane.yaml storage.files /etc/sysconfig/proxy, /etc/default/rke2-server, /etc/default/rke2-agent` | System-wide and for RKE2. |
| `operatingSystem.proxy.httpsProxy` | mapped with change | `butane.yaml storage.files /etc/sysconfig/proxy, /etc/default/rke2-server, /etc/default/rke2-agent` | System-wide and for RKE2. |
| `operatingSystem.proxy.noProxy` | mapped with change | `butane.yaml storage.files /etc/sysconfig/proxy, /etc/default/rke2-server, /etc/default/rke2-agent` | Without noProxy the EIB default (localhost, 127.0.0.1) is written. |
| `operatingSystem.keymap` | mapped with change | `butane.yaml storage.files /etc/vconsole.conf` | KEYMAP=<keymap>. |
| `operatingSystem.enableFIPS` | mapped | `install.yaml cryptoPolicy: fips` |  |
| `embeddedArtifactRegistry.images[].name` | mapped with change | `kubernetes/cluster.yaml embeddedRegistry.containerImages[].name` | The image must be built with --airgap; the build command includes it. |
| `embeddedArtifactRegistry.registries[].uri` | mapped | `kubernetes/cluster.yaml embeddedRegistry.registries[].uri` |  |
| `embeddedArtifactRegistry.registries[].authentication.username` | mapped | `kubernetes/cluster.yaml embeddedRegistry.registries[].credentials.username` |  |
| `embeddedArtifactRegistry.registries[].authentication.password` | mapped | `kubernetes/cluster.yaml embeddedRegistry.registries[].credentials.password` |  |
| `kubernetes.version` | mapped with change | `release.yaml components.kubernetes` | Kubernetes comes from the release given with --release, with its version; check that the release carries the version EIB named. The Elemental Lifecycle Manager chart is added, as Elemental requires it with Kubernetes. A K3s version is unsupported: the image gets RKE2. |
| `kubernetes.network.apiHost` | mapped | `kubernetes/cluster.yaml network.apiHost` |  |
| `kubernetes.network.apiVIP` | mapped | `kubernetes/cluster.yaml network.apiVIP` |  |
| `kubernetes.network.apiVIP6` | mapped | `kubernetes/cluster.yaml network.apiVIP6` |  |
| `kubernetes.nodes[].hostname` | mapped | `kubernetes/cluster.yaml nodes[].hostname` |  |
| `kubernetes.nodes[].type` | mapped | `kubernetes/cluster.yaml nodes[].type` |  |
| `kubernetes.nodes[].initializer` | mapped | `kubernetes/cluster.yaml nodes[].init` |  |
| `kubernetes.manifests.urls` | mapped | `kubernetes/cluster.yaml manifests` |  |
| `kubernetes.helm.charts[].name` | mapped | `kubernetes/cluster.yaml helm.charts[].name` |  |
| `kubernetes.helm.charts[].releaseName` | mapped | `kubernetes/cluster.yaml helm.charts[].releaseName` |  |
| `kubernetes.helm.charts[].repositoryName` | mapped | `kubernetes/cluster.yaml helm.charts[].repositoryName` |  |
| `kubernetes.helm.charts[].version` | mapped | `kubernetes/cluster.yaml helm.charts[].version` |  |
| `kubernetes.helm.charts[].targetNamespace` | mapped | `kubernetes/cluster.yaml helm.charts[].targetNamespace` | Unset becomes 'default', the EIB default. |
| `kubernetes.helm.charts[].createNamespace` | mapped with change |  | Elemental always creates the target namespace. |
| `kubernetes.helm.charts[].installationNamespace` | mapped with change |  | Elemental keeps the HelmChart resource in kube-system; the chart is still installed into targetNamespace. |
| `kubernetes.helm.charts[].valuesFile` | mapped | `kubernetes/cluster.yaml helm.charts[].valuesFile` | The file is copied from kubernetes/helm/values/. |
| `kubernetes.helm.charts[].apiVersions` | mapped | `kubernetes/cluster.yaml helm.charts[].apiVersions` |  |
| `kubernetes.helm.repositories[].name` | mapped | `kubernetes/cluster.yaml helm.repositories[].name` |  |
| `kubernetes.helm.repositories[].url` | mapped | `kubernetes/cluster.yaml helm.repositories[].url` |  |
| `kubernetes.helm.repositories[].authentication.username` | mapped | `kubernetes/cluster.yaml helm.repositories[].credentials.username` |  |
| `kubernetes.helm.repositories[].authentication.password` | mapped | `kubernetes/cluster.yaml helm.repositories[].credentials.password` |  |
| `kubernetes.helm.repositories[].plainHTTP` | mapped with change | `kubernetes/cluster.yaml helm.repositories[].url` | An http:// repository works as it is; plain HTTP to an oci:// registry is unsupported. |
| `kubernetes.helm.repositories[].skipTLSVerify` | mapped | `kubernetes/cluster.yaml helm.repositories[].insecureSkipTLSVerify` |  |
| `kubernetes.helm.repositories[].caFile` | unsupported |  | A CA file per repository is not supported; trust the CA on the build host or set skipTLSVerify. |
| `base-images/` | mapped with change | `release.yaml manifestURI` | Not read: the operating system comes from the release. |
| `network/` | mapped | `network/` | Same nm-configurator format and configure-network.sh script. |
| `kubernetes/config/` | mapped | `kubernetes/config/` | server.yaml, agent.yaml and registries.yaml; other files are unsupported. |
| `kubernetes/manifests/` | mapped | `kubernetes/manifests/` |  |
| `kubernetes/helm/values/` | mapped | `kubernetes/helm/values/` |  |
| `kubernetes/helm/certs/` | unsupported |  | See kubernetes.helm.repositories[].caFile. |
| `custom/scripts/` | mapped | `custom/scripts/` | Run at first boot in name order, like EIB's combustion scripts. |
| `custom/files/` | mapped | `custom/files/` | Available to the scripts in their working directory. Without scripts they are not copied (EIB does not use them either). |
| `certificates/` | mapped with change | `butane.yaml storage.files /etc/pki/trust/anchors/` | Each .pem and .crt file is written by Ignition into the trust anchors, with /etc/pki/trust/.updated so that ca-certificates.path runs update-ca-certificates at the first boot and the system bundle holds them. |
| `rpms/` | unsupported |  | The operating system of Elemental 3 is an image from the release; packages are not installed on the node. Use an operating system image or a systemd extension of the release (release.yaml components.systemd) that carries them. |
| `os-files/` | mapped with change | `butane.yaml storage.files, storage.links` | Each file is written by Ignition at first boot with its mode. Only paths under the writable parts of the system are supported (/etc, /var, /root, /home, /opt, /srv, /usr/local); others are listed as unsupported. |
| `elemental/` | unsupported |  | Elemental 2 registration (elemental_config.yaml) does not apply to Elemental 3. Not copied into the Elemental configuration. |
