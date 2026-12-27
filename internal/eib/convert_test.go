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

package eib_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	iofs "io/fs"
	"net/url"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/twpayne/go-vfs/v4/vfst"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/internal/butane"
	"github.com/suse/elemental/v3/internal/config"
	"github.com/suse/elemental/v3/internal/eib"
	"github.com/suse/elemental/v3/pkg/crypto"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const release = "oci://registry.example.com/suse/release-manifest:3.5.0"

// A quickstart-style definition: a self-installing ISO with a root password, one RKE2 node and a static network
// (the shape of the EIB examples/iso/basic.yaml plus a single-node Kubernetes).
const quickstartDefinition = `apiVersion: 1.3
image:
  imageType: iso
  arch: x86_64
  baseImage: SL-Micro.x86_64-6.1-Base-SelfInstall-GM.install.iso
  outputImageName: eib-image.iso
operatingSystem:
  isoConfiguration:
    installDevice: /dev/vda
  users:
    - username: root
      encryptedPassword: $6$salt$roothash
kubernetes:
  version: v1.35.0+rke2r1
`

const networkFile = `routes:
  config: []
dns-resolver:
  config:
    server:
      - 192.168.100.1
interfaces:
  - name: eth0
    type: ethernet
    state: up
`

// The definition of EIB's pkg/image/testdata/full-valid-example.yaml, every field set, with short keys and
// recognisable secrets.
const fullDefinition = `apiVersion: 1.3
image:
  imageType: raw
  arch: aarch64
  baseImage: sl-micro6.0.raw
  outputImageName: eibimage.raw
operatingSystem:
  isoConfiguration:
    installDevice: /dev/sda
  rawConfiguration:
    diskSize: 32G
    luksKey: SECRET-LUKS-1234
    expandEncryptedPartition: true
  time:
    timezone: Europe/London
    ntp:
      forceWait: true
      pools:
        - 2.suse.pool.ntp.org
      servers:
        - 10.0.0.1
        - 10.0.0.2
  proxy:
    httpProxy: http://10.0.0.1:3128
    httpsProxy: http://10.0.0.1:3128
    noProxy:
      - localhost
      - 127.0.0.1
      - edge.suse.com
  kernelArgs:
    - alpha=foo
    - beta=bar
    - baz
  enableFIPS: true
  systemd:
    enable:
      - enable0
      - enable1.timer
    disable:
      - disable0
  keymap: us
  groups:
    - name: group1
      gid: 1000
    - name: group2
  users:
    - username: alpha
      uid: 2000
      encryptedPassword: $6$salt$alphahash
      sshKeys:
        - ssh-ed25519 AAAAalpha alpha@example
      createHomeDir: true
      primaryGroup: admin
      secondaryGroups:
        - wheel
    - username: beta
      encryptedPassword: $6$salt$betahash
      createHomeDir: false
    - username: gamma
      sshKeys:
        - ssh-ed25519 AAAAgamma gamma@example
  suma:
    host: suma.edge.suse.com
    activationKey: SECRET-SUMA-KEY
  packages:
    noGPGCheck: true
    enableExtras: true
    packageList:
      - wget2
    additionalRepos:
      - url: https://download.nvidia.com/suse/sle15sp5/
        priority: 25
      - url: https://developer.download.nvidia.com/compute/cuda/repos/sles15/x86_64/
        unsigned: true
    sccRegistrationCode: SECRET-SCC-CODE
embeddedArtifactRegistry:
  images:
    - name: hello-world:latest
  registries:
    - uri: docker.io
      authentication:
        username: user
        password: SECRET-REGISTRY-PASS
kubernetes:
  version: v1.30.3+rke2r1
  network:
    apiVIP: 192.168.122.100
    apiVIP6: fd12:3456:789a::21
    apiHost: api.cluster01.hosted.on.edge.suse.com
  nodes:
    - hostname: node1.suse.com
      type: server
    - hostname: node2.suse.com
      type: server
      initializer: true
    - hostname: node3.suse.com
      type: agent
  manifests:
    urls:
      - https://k8s.io/examples/application/nginx-app.yaml
  helm:
    charts:
      - name: apache
        releaseName: apache-server
        repositoryName: bitnami
        version: 10.7.0
        targetNamespace: web
        createNamespace: true
        installationNamespace: apache-system
        valuesFile: apache-values.yaml
        apiVersions:
          - batch/v1
      - name: metallb
        repositoryName: suse-edge
        version: 0.14.3
    repositories:
      - name: suse-edge
        url: https://suse-edge.github.io/charts
        caFile: suse-edge.crt
      - name: bitnami
        url: oci://registry-1.docker.io/bitnamicharts
        plainHTTP: true
        skipTLSVerify: true
        authentication:
          username: user
          password: SECRET-HELM-PASS
`

var _ = Describe("EIB conversion", Label("eib"), func() {
	var fs vfs.FS
	var cleanup func()

	newFS := func(root map[string]any) {
		var err error
		fs, cleanup, err = sysmock.TestFS(root)
		Expect(err).NotTo(HaveOccurred())
	}

	AfterEach(func() {
		if cleanup != nil {
			cleanup()
		}
	})

	readYAML := func(path string) map[string]any {
		data, err := fs.ReadFile(path)
		Expect(err).NotTo(HaveOccurred(), path)
		out := map[string]any{}
		Expect(yaml.Unmarshal(data, &out)).To(Succeed())
		return out
	}

	field := func(r *eib.Report, name string) eib.FieldResult {
		for _, f := range r.Fields {
			if f.Field == name {
				return f
			}
		}
		Fail("no field " + name)
		return eib.FieldResult{}
	}

	findings := func(r *eib.Report, name string) []string {
		var out []string
		for _, f := range r.Findings {
			if f.Field == name {
				out = append(out, string(f.Status)+": "+f.Message)
			}
		}
		return out
	}

	Describe("the quickstart definition", func() {
		BeforeEach(func() {
			newFS(map[string]any{
				"/eib/definition.yaml":                      quickstartDefinition,
				"/eib/base-images/SL-Micro.install.iso":     "iso",
				"/eib/network/node1.example.yaml":           networkFile,
				"/eib/kubernetes/config/server.yaml":        "cni: canal\n",
				"/eib/kubernetes/manifests/namespace.yaml":  "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: demo\n",
				"/eib/kubernetes/helm/values/unused.yaml":   "a: b\n",
				"/eib/custom/scripts/60-hello.sh":           "#!/bin/sh\necho hello\n",
				"/eib/custom/files/hello.txt":               "hello\n",
				"/eib/_build/cache/somefile":                "cache",
				"/eib/definition-raw.yaml":                  "apiVersion: 1.3\n",
				"/eib/kubernetes/manifests/second-one.yaml": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: other\n",
			})
		})

		It("converts with one command into a configuration customize accepts", func() {
			r, err := eib.Convert(fs, "/eib/definition.yaml", eib.Options{Release: release, OutputDir: "/out"})
			Expect(err).NotTo(HaveOccurred())

			conf, err := config.Parse(fs, "/out")
			Expect(err).NotTo(HaveOccurred())
			Expect(conf.Installation.ISO.Device).To(Equal("/dev/vda"))
			Expect(conf.Installation.Bootloader).To(Equal("grub"))
			Expect(conf.Release.ManifestURI).To(Equal(release))
			Expect(conf.Release.Components.Kubernetes).NotTo(BeNil())
			Expect(conf.Release.Components.HelmCharts).To(HaveLen(1))
			Expect(conf.Release.Components.HelmCharts[0].Name).To(Equal("elemental-lifecycle-manager"))
			Expect(conf.Network.ConfigDir).To(Equal("/out/network"))
			Expect(conf.Kubernetes.Config.ServerFilePath).To(Equal("/out/kubernetes/config/server.yaml"))
			Expect(conf.Kubernetes.LocalManifests).To(ConsistOf("/out/kubernetes/manifests/namespace.yaml", "/out/kubernetes/manifests/second-one.yaml"))
			Expect(conf.Custom.ScriptsDir).To(Equal("/out/custom/scripts"))
			Expect(conf.Custom.FilesDir).To(Equal("/out/custom/files"))

			data, err := fs.ReadFile("/out/network/node1.example.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(Equal(networkFile))

			b := readYAML("/out/butane.yaml")
			Expect(b["variant"]).To(Equal("fcos"))
			users := b["passwd"].(map[string]any)["users"].([]any)
			Expect(users).To(HaveLen(1))
			Expect(users[0]).To(Equal(map[string]any{"name": "root", "password_hash": "$6$salt$roothash"}))

			Expect(r.BuildCommand).To(Equal([]string{"elemental3", "customize", "--type", "iso", "--platform", "linux/amd64",
				"--config-dir", "/out", "--output", "eib-image.iso", "--airgap"}))
			Expect(field(r, "image.baseImage").Present).To(BeTrue())
			Expect(field(r, "base-images/").Present).To(BeTrue())
			Expect(field(r, "network/").Present).To(BeTrue())
			Expect(field(r, "operatingSystem.packages.packageList").Present).To(BeFalse())
			Expect(r.UnsupportedUsed()).To(BeEmpty())
			Expect(findings(r, "kubernetes.version")).To(ConsistOf(ContainSubstring("v1.35.0+rke2r1")))
		})

		It("refuses a missing release, a missing output, and an output directory that is not empty", func() {
			_, err := eib.Convert(fs, "/eib/definition.yaml", eib.Options{OutputDir: "/out"})
			Expect(err).To(MatchError(ContainSubstring("release manifest")))
			_, err = eib.Convert(fs, "/eib/definition.yaml", eib.Options{Release: release})
			Expect(err).To(MatchError(ContainSubstring("output directory")))
			_, err = eib.Convert(fs, "/eib/definition.yaml", eib.Options{Release: release, OutputDir: "/eib"})
			Expect(err).To(MatchError(ContainSubstring("not empty")))
			_, err = eib.Convert(fs, "/eib/missing.yaml", eib.Options{Release: release, OutputDir: "/out"})
			Expect(err).To(HaveOccurred())
		})

		It("writes a summary with the build command", func() {
			r, err := eib.Convert(fs, "/eib/definition.yaml", eib.Options{Release: release, OutputDir: "/out"})
			Expect(err).NotTo(HaveOccurred())
			var sb strings.Builder
			Expect(r.WriteSummary(&sb)).To(Succeed())
			Expect(sb.String()).To(ContainSubstring("mapped ("))
			Expect(sb.String()).To(ContainSubstring("unsupported (0)"))
			Expect(sb.String()).To(ContainSubstring("elemental3 customize --type iso"))
		})
	})

	Describe("a definition with every field", func() {
		var r *eib.Report

		BeforeEach(func() {
			newFS(map[string]any{
				"/eib/full.yaml": fullDefinition,
				"/eib/kubernetes/helm/values/apache-values.yaml":  "replicaCount: 2\n",
				"/eib/kubernetes/helm/certs/suse-edge.crt":        "cert",
				"/eib/kubernetes/config/server.yaml":              "cni: cilium\n",
				"/eib/kubernetes/config/extra.yaml":               "x: y\n",
				"/eib/kubernetes/other/thing.yaml":                "x: y\n",
				"/eib/rpms/my-policy.rpm":                         "rpm",
				"/eib/elemental/elemental_config.yaml":            "elemental:\n  registration:\n    url: https://rancher/\n",
				"/eib/certificates/my-ca.pem":                     "-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n",
				"/eib/certificates/readme.txt":                    "not a certificate",
				"/eib/custom/files/only-a-file":                   "x",
				"/eib/surprise/file":                              "x",
				"/eib/os-files/etc/ssh/sshd_config.d/10-eib.conf": &vfst.File{Contents: []byte("PermitRootLogin no\n"), Perm: 0o600},
				"/eib/os-files/usr/local/bin/tool":                &vfst.File{Contents: []byte("#!/bin/sh\n"), Perm: 0o755},
				"/eib/os-files/usr/bin/forbidden":                 "x",
				"/eib/os-files/etc/motd.d/link":                   &vfst.Symlink{Target: "../motd"},
			})
			var err error
			r, err = eib.Convert(fs, "/eib/full.yaml", eib.Options{Release: release, OutputDir: "/out"})
			Expect(err).NotTo(HaveOccurred())
		})

		It("marks every field of the definition present and lists the unsupported ones", func() {
			for _, rule := range eib.Rules {
				if strings.HasSuffix(rule.Field, "/") {
					continue
				}
				Expect(field(r, rule.Field).Present).To(BeTrue(), rule.Field)
			}
			Expect(r.Fields).To(HaveLen(len(eib.Rules)), "no field outside the schema")
			unsupported := r.UnsupportedUsed()
			for _, f := range []string{"operatingSystem.suma.host", "operatingSystem.packages.packageList",
				"operatingSystem.packages.sccRegistrationCode", "operatingSystem.rawConfiguration.luksKey",
				"kubernetes.helm.repositories[].caFile", "rpms/", "elemental/", "kubernetes/helm/certs/"} {
				Expect(unsupported).To(ContainElement(f))
			}
			Expect(findings(r, "kubernetes.helm.repositories[].plainHTTP")).To(ConsistOf(ContainSubstring("bitnami")))
			Expect(findings(r, "kubernetes.helm.repositories[].caFile")).To(ConsistOf(ContainSubstring("suse-edge.crt")))
			Expect(findings(r, "kubernetes/config/")).To(ConsistOf(ContainSubstring("extra.yaml")))
			Expect(findings(r, "kubernetes/other")).To(HaveLen(1))
			Expect(findings(r, "surprise/")).To(HaveLen(1))
			Expect(findings(r, "certificates/")).To(ConsistOf(ContainSubstring("readme.txt")))
			Expect(findings(r, "custom/files/")).To(ConsistOf(ContainSubstring("no custom scripts")))
			Expect(findings(r, "os-files/")).To(ConsistOf(ContainSubstring("/usr/bin/forbidden")))
		})

		It("writes install.yaml, release.yaml and cluster.yaml", func() {
			conf, err := config.Parse(fs, "/out")
			Expect(err).NotTo(HaveOccurred())
			Expect(conf.Installation.KernelCmdLine).To(Equal("alpha=foo beta=bar baz"))
			Expect(conf.Installation.CryptoPolicy).To(Equal(crypto.FIPSPolicy))
			Expect(string(conf.Installation.RAW.DiskSize)).To(Equal("32G"))
			Expect(conf.Installation.ISO.Device).To(Equal("/dev/sda"))

			k := conf.Kubernetes
			Expect(k.Network.APIVIP4).To(Equal("192.168.122.100"))
			Expect(k.Network.APIVIP6).To(Equal("fd12:3456:789a::21"))
			Expect(k.Network.APIHost).To(Equal("api.cluster01.hosted.on.edge.suse.com"))
			Expect(k.Nodes).To(HaveLen(3))
			Expect(k.Nodes[1].Init).To(BeTrue())
			Expect(k.Nodes[2].Type).To(Equal("agent"))
			Expect(k.RemoteManifests).To(Equal([]string{"https://k8s.io/examples/application/nginx-app.yaml"}))
			Expect(k.Helm.Charts).To(HaveLen(2))
			Expect(k.Helm.Charts[0].ReleaseName).To(Equal("apache-server"))
			Expect(k.Helm.Charts[0].TargetNamespace).To(Equal("web"))
			Expect(k.Helm.Charts[0].ValuesFile).To(Equal("apache-values.yaml"))
			Expect(k.Helm.Charts[0].APIVersions).To(Equal([]string{"batch/v1"}))
			Expect(k.Helm.Charts[1].TargetNamespace).To(Equal("default"))
			Expect(k.Helm.Repositories[1].InsecureSkipTLSVerify).To(BeTrue())
			Expect(k.Helm.Repositories[1].Credentials.Username).To(Equal("user"))
			Expect(k.Helm.Repositories[0].Credentials).To(BeNil())
			Expect(k.EmbeddedRegistry.ContainerImages[0].Name).To(Equal("hello-world:latest"))
			Expect(k.EmbeddedRegistry.Registries[0].Credentials.Username).To(Equal("user"))
			Expect(k.Config.ServerFilePath).NotTo(BeEmpty())
			Expect(conf.Custom.ScriptsDir).To(BeEmpty(), "custom/files without scripts is not copied")

			cluster, err := fs.ReadFile("/out/kubernetes/cluster.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(string(cluster)).NotTo(ContainSubstring("localmanifests"), "the directory's files are not written into cluster.yaml")
			Expect(string(cluster)).NotTo(ContainSubstring("localimages"))
			Expect(string(cluster)).NotTo(ContainSubstring(`valuesFile: ""`))

			values, err := fs.ReadFile("/out/kubernetes/helm/values/apache-values.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(string(values)).To(Equal("replicaCount: 2\n"))
			Expect(vfs.Exists(fs, "/out/network")).To(BeFalse(), "no empty network directory")
			Expect(vfs.Exists(fs, "/out/kubernetes/config/extra.yaml")).To(BeFalse())

			Expect(r.BuildCommand).To(Equal([]string{"elemental3", "customize", "--type", "raw", "--platform", "linux/arm64",
				"--config-dir", "/out", "--output", "eibimage.raw", "--airgap"}))
		})

		It("writes a Butane configuration that translates to Ignition", func() {
			b := readYAML("/out/butane.yaml")
			s, err := sys.NewSystem(sys.WithFS(fs), sys.WithLogger(log.New(log.WithDiscardAll())))
			Expect(err).NotTo(HaveOccurred())
			ign, err := butane.TranslateBytes(s, b)
			Expect(err).NotTo(HaveOccurred())

			var ignition struct {
				Passwd struct {
					Users []struct {
						Name              string   `json:"name"`
						UID               *int     `json:"uid"`
						PasswordHash      *string  `json:"passwordHash"`
						SSHAuthorizedKeys []string `json:"sshAuthorizedKeys"`
						PrimaryGroup      *string  `json:"primaryGroup"`
						Groups            []string `json:"groups"`
						NoCreateHome      *bool    `json:"noCreateHome"`
					} `json:"users"`
					Groups []struct {
						Name string `json:"name"`
						Gid  *int   `json:"gid"`
					} `json:"groups"`
				} `json:"passwd"`
				Storage struct {
					Files []struct {
						Path     string `json:"path"`
						Mode     *int   `json:"mode"`
						Contents struct {
							Source      string `json:"source"`
							Compression string `json:"compression"`
						} `json:"contents"`
					} `json:"files"`
					Links []struct {
						Path   string `json:"path"`
						Target string `json:"target"`
					} `json:"links"`
					Directories []struct {
						Path string `json:"path"`
					} `json:"directories"`
				} `json:"storage"`
				Systemd struct {
					Units []struct {
						Name    string `json:"name"`
						Enabled *bool  `json:"enabled"`
					} `json:"units"`
				} `json:"systemd"`
			}
			Expect(json.Unmarshal(ign, &ignition)).To(Succeed())

			users := ignition.Passwd.Users
			Expect(users).To(HaveLen(3))
			Expect(users[0].Name).To(Equal("alpha"))
			Expect(*users[0].UID).To(Equal(2000))
			Expect(*users[0].PasswordHash).To(Equal("$6$salt$alphahash"))
			Expect(users[0].SSHAuthorizedKeys).To(Equal([]string{"ssh-ed25519 AAAAalpha alpha@example"}))
			Expect(*users[0].PrimaryGroup).To(Equal("admin"))
			Expect(users[0].Groups).To(Equal([]string{"wheel"}))
			Expect(users[0].NoCreateHome).To(BeNil())
			Expect(*users[1].NoCreateHome).To(BeTrue(), "beta asked for no home directory")
			Expect(users[2].NoCreateHome).To(BeNil(), "gamma has SSH keys and needs a home directory")
			Expect(ignition.Passwd.Groups).To(HaveLen(2))
			Expect(*ignition.Passwd.Groups[0].Gid).To(Equal(1000))
			Expect(ignition.Passwd.Groups[1].Gid).To(BeNil())

			units := map[string]bool{}
			for _, u := range ignition.Systemd.Units {
				units[u.Name] = *u.Enabled
			}
			Expect(units).To(Equal(map[string]bool{"enable0.service": true, "enable1.timer": true, "disable0.service": false,
				"chrony-wait.service": true, "sshd.service": true}), "users have SSH keys: sshd is enabled")

			files := map[string]string{}
			modes := map[string]int{}
			for _, f := range ignition.Storage.Files {
				files[f.Path] = decodeDataURL(f.Contents.Source, f.Contents.Compression)
				modes[f.Path] = *f.Mode
			}
			Expect(files["/etc/chrony.d/eib-ntp.conf"]).To(ContainSubstring("pool 2.suse.pool.ntp.org iburst\nserver 10.0.0.1 iburst\nserver 10.0.0.2 iburst\n"))
			Expect(files["/etc/sysconfig/proxy"]).To(ContainSubstring(`NO_PROXY="localhost,127.0.0.1,edge.suse.com"`))
			Expect(files["/etc/default/rke2-server"]).To(Equal("HTTP_PROXY=http://10.0.0.1:3128\nHTTPS_PROXY=http://10.0.0.1:3128\nNO_PROXY=localhost,127.0.0.1,edge.suse.com\n"))
			Expect(files["/etc/default/rke2-agent"]).To(Equal(files["/etc/default/rke2-server"]))
			Expect(files["/etc/vconsole.conf"]).To(Equal("KEYMAP=us\n"))
			Expect(files["/etc/pki/trust/anchors/my-ca.pem"]).To(ContainSubstring("BEGIN CERTIFICATE"))
			Expect(files).To(HaveKeyWithValue("/etc/pki/trust/.updated", ""), "asks for update-ca-certificates at boot")
			Expect(files["/etc/ssh/sshd_config.d/10-eib.conf"]).To(Equal("PermitRootLogin no\n"))
			Expect(modes["/etc/ssh/sshd_config.d/10-eib.conf"]).To(Equal(0o600))
			Expect(files["/usr/local/bin/tool"]).To(Equal("#!/bin/sh\n"))
			Expect(modes["/usr/local/bin/tool"]).To(Equal(0o755))
			Expect(files).NotTo(HaveKey("/usr/bin/forbidden"))

			links := map[string]string{}
			for _, l := range ignition.Storage.Links {
				links[l.Path] = l.Target
			}
			Expect(links).To(Equal(map[string]string{"/etc/localtime": "../usr/share/zoneinfo/Europe/London", "/etc/motd.d/link": "../motd"}))
			var dirs []string
			for _, d := range ignition.Storage.Directories {
				dirs = append(dirs, d.Path)
			}
			Expect(dirs).To(ConsistOf("/etc/ssh", "/etc/ssh/sshd_config.d", "/etc/motd.d", "/usr/local/bin"))
		})

		It("puts no password, key or registration code in the report", func() {
			data, err := yaml.Marshal(r)
			Expect(err).NotTo(HaveOccurred())
			var sb strings.Builder
			Expect(r.WriteSummary(&sb)).To(Succeed())
			for _, out := range []string{string(data), sb.String()} {
				Expect(out).NotTo(ContainSubstring("SECRET"))
				Expect(out).NotTo(ContainSubstring("$6$salt"))
			}
		})

		It("copies no registration code, LUKS key or SUSE Manager key into the configuration", func() {
			err := vfs.WalkDirFs(fs, "/out", func(p string, d iofs.DirEntry, err error) error {
				Expect(err).NotTo(HaveOccurred())
				if d.IsDir() {
					return nil
				}
				data, err := fs.ReadFile(p)
				Expect(err).NotTo(HaveOccurred())
				for _, s := range []string{"SECRET-SCC-CODE", "SECRET-LUKS-1234", "SECRET-SUMA-KEY"} {
					Expect(string(data)).NotTo(ContainSubstring(s), filepath.Base(p))
				}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("single values", func() {
		convert := func(def string, extra map[string]any) (*eib.Report, error) {
			root := map[string]any{"/eib/definition.yaml": def}
			for k, v := range extra {
				root[k] = v
			}
			newFS(root)
			return eib.Convert(fs, "/eib/definition.yaml", eib.Options{Release: release, OutputDir: "/out"})
		}

		It("writes a default install device for an ISO without one, and says so", func() {
			r, err := convert("apiVersion: 1.2\nimage:\n  imageType: ISO\n  arch: x86_64\n", nil)
			Expect(err).NotTo(HaveOccurred())
			conf, err := config.Parse(fs, "/out")
			Expect(err).NotTo(HaveOccurred())
			Expect(conf.Installation.ISO.Device).To(Equal("/dev/sda"))
			Expect(findings(r, "operatingSystem.isoConfiguration.installDevice")).To(ConsistOf(ContainSubstring("/dev/sda")))
			Expect(r.BuildCommand).To(ContainElements("iso"))
			Expect(r.BuildCommand).NotTo(ContainElement("--airgap"))
			Expect(vfs.Exists(fs, "/out/butane.yaml")).To(BeFalse())
			Expect(vfs.Exists(fs, "/out/kubernetes/cluster.yaml")).To(BeFalse())
		})

		Describe("sshd for users with SSH keys", func() {
			const head = "apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\noperatingSystem:\n  isoConfiguration:\n    installDevice: /dev/vda\n"
			const withKey = "  users:\n    - username: root\n      sshKeys:\n        - ssh-ed25519 AAAAkey key@example\n"
			sshd := func() (bool, bool) {
				b := readYAML("/out/butane.yaml")
				units, _ := b["systemd"].(map[string]any)["units"].([]any)
				for _, u := range units {
					m := u.(map[string]any)
					if m["name"] == "sshd.service" {
						return true, m["enabled"] == true
					}
				}
				return false, false
			}

			It("enables sshd when a user has SSH keys, as SL Micro does, and says so", func() {
				r, err := convert(head+withKey, nil)
				Expect(err).NotTo(HaveOccurred())
				found, enabled := sshd()
				Expect(found).To(BeTrue())
				Expect(enabled).To(BeTrue())
				Expect(findings(r, "operatingSystem.users[].sshKeys")).To(ConsistOf(ContainSubstring("sshd.service is enabled")))
				Expect(findings(r, "operatingSystem.users[].sshKeys")[0]).NotTo(ContainSubstring("AAAAkey"))
				Expect(r.UnsupportedUsed()).To(BeEmpty())
			})

			It("leaves sshd alone when the definition disables or enables it itself", func() {
				_, err := convert(head+withKey+"  systemd:\n    disable:\n      - sshd\n", nil)
				Expect(err).NotTo(HaveOccurred())
				found, enabled := sshd()
				Expect(found).To(BeTrue())
				Expect(enabled).To(BeFalse(), "disabled by the definition")

				r, err := convert(head+withKey+"  systemd:\n    enable:\n      - sshd.service\n", nil)
				Expect(err).NotTo(HaveOccurred())
				b := readYAML("/out/butane.yaml")
				Expect(b["systemd"].(map[string]any)["units"]).To(HaveLen(1), "enabled once, by the definition")
				Expect(findings(r, "operatingSystem.users[].sshKeys")).To(BeEmpty())
			})

			It("does not touch sshd without SSH keys", func() {
				r, err := convert(head+"  users:\n    - username: root\n      encryptedPassword: $6$salt$hash\n", nil)
				Expect(err).NotTo(HaveOccurred())
				b := readYAML("/out/butane.yaml")
				Expect(b).NotTo(HaveKey("systemd"))
				Expect(findings(r, "operatingSystem.users[].sshKeys")).To(BeEmpty())
			})
		})

		It("asks for no trust store update when certificates/ holds no certificate", func() {
			_, err := convert("apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\noperatingSystem:\n  isoConfiguration:\n    installDevice: /dev/vda\n",
				map[string]any{"/eib/certificates/readme.txt": "not a certificate"})
			Expect(err).NotTo(HaveOccurred())
			Expect(vfs.Exists(fs, "/out/butane.yaml")).To(BeFalse(), "nothing to configure: no .updated request either")
		})

		It("reports a K3s version, a tar image and an unknown architecture", func() {
			r, err := convert("apiVersion: 1.3\nimage:\n  imageType: tar\n  arch: riscv64\nkubernetes:\n  version: v1.30.3+k3s1\n", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(findings(r, "kubernetes.version")).To(ConsistOf(ContainSubstring("K3s")))
			Expect(findings(r, "image.imageType")).To(ConsistOf(ContainSubstring("tar")))
			Expect(findings(r, "image.arch")).To(ConsistOf(ContainSubstring("riscv64")))
			Expect(r.UnsupportedUsed()).To(HaveLen(3))
		})

		It("reports a field EIB does not know", func() {
			r, err := convert("apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\noperatingSystem:\n  selinux: true\n", nil)
			Expect(err).NotTo(HaveOccurred())
			f := field(r, "operatingSystem.selinux")
			Expect(f.Present).To(BeTrue())
			Expect(f.Status).To(Equal(eib.Unsupported))
			Expect(r.UnsupportedUsed()).To(ContainElement("operatingSystem.selinux"))
		})

		It("does not convert a kubernetes section or directory without a Kubernetes version, as EIB installs none", func() {
			r, err := convert("apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\nkubernetes:\n  nodes:\n    - hostname: a.example\n      type: server\n",
				map[string]any{
					"/eib/kubernetes/manifests/a.yaml":   "kind: Namespace\n",
					"/eib/kubernetes/config/server.yaml": "cni: canal\n",
				})
			Expect(err).NotTo(HaveOccurred())
			Expect(findings(r, "kubernetes.version")).To(HaveLen(1))
			Expect(findings(r, "kubernetes/manifests/")).To(HaveLen(1))
			Expect(findings(r, "kubernetes/config/")).To(HaveLen(1))
			conf, err := config.Parse(fs, "/out")
			Expect(err).NotTo(HaveOccurred())
			Expect(conf.IsKubernetesEnabled()).To(BeFalse())
		})

		It("points at kubernetes/rancher.yaml for a Rancher registration manifest, without quoting its token", func() {
			const regToken = "regtok4p9x2m7q5w8e3r6t1y0uzxcvbnm"
			agent := "apiVersion: v1\nkind: Secret\nmetadata: {name: cattle-credentials-1, namespace: cattle-system}\ndata: {token: " + regToken + "}\n" +
				"---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: cattle-cluster-agent, namespace: cattle-system}\n"
			r, err := convert("apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\nkubernetes:\n  version: v1.35.0+rke2r1\n"+
				"  manifests:\n    urls:\n      - https://rancher.example.com/v3/import/"+regToken+"_c-m-abcde.yaml\n",
				map[string]any{
					"/eib/kubernetes/manifests/rancher.yaml": agent,
					"/eib/kubernetes/manifests/app.yaml":     "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: demo\n",
				})
			Expect(err).NotTo(HaveOccurred())
			Expect(findings(r, "kubernetes.manifests.urls")).To(ConsistOf(ContainSubstring("kubernetes/rancher.yaml")))
			Expect(findings(r, "kubernetes/manifests/")).To(ConsistOf(ContainSubstring("rancher.yaml is the registration manifest")))

			data, err := yaml.Marshal(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).NotTo(ContainSubstring(regToken))
			var sb strings.Builder
			Expect(r.WriteSummary(&sb)).To(Succeed())
			Expect(sb.String()).NotTo(ContainSubstring(regToken))
		})

		It("keeps a network script", func() {
			_, err := convert("apiVersion: 1.3\nimage:\n  imageType: iso\n  arch: x86_64\n",
				map[string]any{"/eib/network/configure-network.sh": "#!/bin/bash\nset_hostname edge1\n"})
			Expect(err).NotTo(HaveOccurred())
			conf, err := config.Parse(fs, "/out")
			Expect(err).NotTo(HaveOccurred())
			Expect(conf.Network.CustomScript).To(Equal("/out/network/configure-network.sh"))
		})

		It("fails, with the report so far, when the result is not a valid configuration", func() {
			r, err := convert("apiVersion: 1.3\nimage:\n  imageType: raw\n  arch: x86_64\noperatingSystem:\n  rawConfiguration:\n    diskSize: 1.5G\n", nil)
			Expect(err).To(MatchError(ContainSubstring("not valid")))
			Expect(r).NotTo(BeNil())
		})
	})
})

func decodeDataURL(s, compression string) string {
	var data []byte
	var err error
	switch {
	case strings.HasPrefix(s, "data:;base64,"):
		data, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "data:;base64,"))
	case strings.HasPrefix(s, "data:,"):
		// Butane writes small contents as a percent-encoded data URL.
		var out string
		out, err = url.PathUnescape(strings.TrimPrefix(s, "data:,"))
		data = []byte(out)
	default:
		return s
	}
	Expect(err).NotTo(HaveOccurred())
	if compression == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		Expect(err).NotTo(HaveOccurred())
		data, err = io.ReadAll(zr)
		Expect(err).NotTo(HaveOccurred())
	}
	return string(data)
}
