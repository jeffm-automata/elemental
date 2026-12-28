# Registering the cluster in Rancher at build time

An image built by `elemental3 customize` can carry the registration of its cluster in Rancher and the cluster's first
`Release` for the Elemental Lifecycle Manager. A machine installed from it boots into a single-node (or multi-node)
cluster that appears in Rancher and shows its release, with no step after the first boot.

This is optional. It is turned on by the file `kubernetes/rancher.yaml` in the configuration directory. Without that file
nothing changes: the image is built exactly as before, the tool does not contact Rancher, and the cluster works without
Rancher.

An image built this way belongs to **one** cluster, like an image whose `server.yaml` holds a cluster token. Build one
image per cluster. It can not be combined with `externalBootstrap: true` (an image shared by many clusters).

## What happens

At build time, before the slow steps of `customize`:

1. The tool looks up `clusterName` in Rancher. If no cluster of that name exists, it creates one with Rancher's
   "Import Existing" (a provisioning cluster with no machine configuration in `fleet-default`, with the labels and the
   description given).
2. It waits for Rancher's id of the cluster (`c-xxxxx`), finds or creates the cluster's registration token, and fetches the
   registration manifest (the YAML that Rancher's "Registration" tab tells you to `kubectl apply`).
3. It checks that the manifest is one (the `cattle-cluster-agent` Deployment and its Secret in `cattle-system`).
4. It renders the first `Release`: the release the image is built from (`manifestURI` of `release.yaml`), in the
   namespace of the Lifecycle Manager.

Both files end up on the installed node under `/var/lib/elemental/kubernetes/rancher/`, readable by root only (mode 0600).
They do **not** go into the image's first-boot (Ignition) configuration, because the registration manifest holds a secret
(see below) and, like every file of the image that only root may read, they would stay readable there: the installer
writes them into the installed system itself, with the installation's configuration hook (`/Install/setup.sh` of the
installer media), right after it has written the system. At first boot, on the node that initialises the cluster,
`k8s-resource-installer.service` applies them after the release's Helm charts (the Lifecycle Manager among them) and after `kubernetes/manifests`:

* the first `Release` is created unless the cluster has a `Release` already (the Lifecycle Manager allows one). It is
  retried for up to 5 minutes, as the Lifecycle Manager's webhook may not answer yet;
* the registration manifest is applied with `kubectl apply`, retried for up to 5 minutes, and its file is removed from the
  node (`shred -u`) once applied.

The cluster then shows up in Rancher as an imported cluster, and the Elemental extension shows its release and offers
upgrades, as for any imported Elemental 3 cluster.

If a build that created the cluster in Rancher fails while configuring the image, the tool deletes that cluster from
Rancher again and says so. A failure in the last step (writing the ISO or disk image) leaves the cluster in Rancher; build
again with `reuseExisting: true`, or delete the cluster in Rancher.

## kubernetes/rancher.yaml

```yaml
# The tool registers the cluster in Rancher
url: https://rancher.example.com     # https only
clusterName: edge-store-0042         # the name in Rancher: lowercase letters, digits and '-', at most 63
description: Store 42, back office   # optional
labels:                              # optional, labels of the cluster in Rancher
  site: store-42
caCertFile: rancher-ca.pem           # optional: CA of the Rancher server, relative to kubernetes/; build host only
insecureSkipTLSVerify: false         # optional; excludes caCertFile
reuseExisting: false                 # optional, see "Failures"
firstRelease:                        # optional
  enabled: true                      # default true
  name: edge-store-0042-release      # default <clusterName>-release
  # version and registry default to the manifestURI of release.yaml
  # (oci://<registry>:<version>); set both when manifestURI is a file:// or a digest
  # version: 1.37.2-42.1
  # registry: registry.example.com/edge/release-manifest
```

Offline variant: the registration manifest was fetched beforehand (for example copied from Rancher's "Registration" tab
with `curl`), and the tool does not call Rancher:

```yaml
clusterName: edge-store-0042
registrationManifest: rancher/registration.yaml   # relative to kubernetes/; not inside kubernetes/manifests/
```

`url` and `registrationManifest` exclude each other. The settings that only concern the call to Rancher (`caCertFile`,
`insecureSkipTLSVerify`, `reuseExisting`, `description`, `labels`) are refused with `registrationManifest`.

## The builder's Rancher credential

The tool authenticates with a Rancher API key (`token-xxxxx:yyyy…`) taken from the environment of the build, never from
the configuration directory:

* `ELEMENTAL_RANCHER_TOKEN`: the key itself, or
* `ELEMENTAL_RANCHER_TOKEN_FILE`: the path of a file that holds it (for example a mounted secret).

Exactly one of the two must be set. A `token` (or `apiToken`, `password` …) field in `rancher.yaml` is refused, because a
configuration directory is copied, versioned and shared. With the tool in a container, pass the variable through, e.g.
`podman run -e ELEMENTAL_RANCHER_TOKEN …` (the value is read from the caller's environment, not written on the command
line), or mount the file and set `ELEMENTAL_RANCHER_TOKEN_FILE`.

The key is sent only to `url`, in the `Authorization` header, over TLS; redirects are not followed. It is not written into
the image, the logs or any error message. The registration manifest is fetched from `url` as well, whatever host Rancher's
own `server-url` setting names.

Rights the key needs, in Rancher terms:

* create clusters (global permission "Create new clusters", which standard users have by default). No right to
  read the clusters of `fleet-default` is needed: Rancher answers a standard user "forbidden" for a cluster it does not
  own, so the tool then looks the name up in the list of the user's own clusters, and a name another user holds makes
  the create fail with "exists";
* on the clusters it creates, Rancher makes the creator the owner, which covers reading the cluster, reading and creating
  its registration token, and deleting it again after a failed build;
* with `reuseExisting: true`, on an existing cluster: read the cluster and its registration tokens (cluster owner or
  member with the "Manage cluster" rights on registration tokens).

Use a key of a user meant for builds, scoped to no cluster, with an expiry. An administrator key is not needed.

## What ends up in the image, and how it is protected

The image holds the cluster's **registration manifest**, and the manifest holds a **secret**: the cluster's registration
token, in the Secret `cattle-credentials-…` (namespace `cattle-system`). Whoever has it can connect an agent to Rancher as
that cluster: they can take the cluster's place in Rancher until the real cluster connects, or alongside it. It does not
give access to Rancher itself or to other clusters, and it is the same secret Rancher's own registration command carries.
The builder's API key is **not** in the image.

How it is protected:

* on the node, the file is root's only (0600) and is removed (`shred -u`) once applied. It is written by the installer, not
  by the first-boot configuration, so it is **not** in the initrd extension that the installer stacks into the initrd of
  the first snapshot on the EFI partition. The EFI partition is a FAT file system whose files every local user can read,
  and that initrd stays there for as long as the first snapshot is kept;
* a copy stays in the installation's configuration hook on the **recovery partition** (`/Install/setup.sh`). That partition
  is not mounted on the running system; only root (and the `disk` group) can read it, from the block device. The copy is
  what lets a reset from the recovery system register the cluster again;
* on nodes that do not initialise the cluster (multi-node images) the file is written as well but not applied, so it stays
  there, root's only;
* the ISO or disk image itself holds it in clear (the configuration hook under `/Install`).

Images built with an earlier version of the tool put the registration manifest into the first-boot configuration: on
machines installed from them a copy stays in the first snapshot's initrd on the EFI partition, readable by every local
user, until that snapshot is removed. Rebuild such images.

The other files of the image that only root may read, among them the cluster token of `server.yaml`, take the same way
(see the warning under [butane.yaml](configuration-directory.md#butaneyaml)). What you put into `butane.yaml` yourself
stays in the first-boot configuration and is readable by every local user.

The installer media must not have a configuration script of its own (`configScript` in its `/Install/install.yaml`):
`customize` stops with an error rather than replace it.

So treat the image like a kubeconfig: keep it where only the people who install machines can read it, do not publish it,
and delete it when the machine is installed. If an image leaks before or after installation, remove the cluster from Rancher and
build a new image.

The first `Release` holds no secret: it names a release version and the registry of its manifest.

## Failures

* **No API key**: the build stops before contacting Rancher, naming the two variables.
* **Rancher does not answer** (wrong address, network, TLS): each request is tried 3 times; then the build stops with
  `Rancher at <host> does not answer: …`. Nothing is created. An unknown certificate authority is reported as such: give
  `caCertFile`.
* **Key refused (401)** or **a right missing (403)**: the build stops and says which.
* **The cluster name exists in Rancher**: the build stops and asks for another `clusterName` or for `reuseExisting: true`.
  With `reuseExisting: true` the tool uses the existing cluster only when Rancher does not provision its machines (an
  imported cluster) and it is not connected: an image for a connected cluster would register a second cluster under that
  name.
* **A later step fails** after the cluster was created: the tool deletes it again (and says so, or says that the delete
  failed and the cluster must be deleted in Rancher).
* **At first boot**, if the `Release` or the registration can not be applied within 5 minutes, the unit fails and systemd
  runs it again (up to 5 times in an hour, as for the other first-boot resources); the journal of
  `k8s-resource-installer.service` says which step failed.

## Edge Image Builder definitions

Edge Image Builder has no Rancher registration setting. Definitions that register a cluster put the URL of the
registration manifest into `kubernetes.manifests.urls`, or the fetched manifest into `kubernetes/manifests/`.
`elemental3 convert-eib` keeps both (they work as with EIB) and adds a finding that points here: the URL holds the
registration token, so in Elemental it would sit in `cluster.yaml`, in the build cache and in a file name on the node, and
a manifest in `kubernetes/manifests/` stays on the node. Replace either with `kubernetes/rancher.yaml` (the offline variant
for a fetched manifest).
