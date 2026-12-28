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
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/butane"
	v0 "github.com/suse/elemental/v3/internal/config/v0"
	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/image/kubernetes"
	"github.com/suse/elemental/v3/internal/image/release"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/manifest/api/core"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	"github.com/suse/elemental/v3/pkg/sys"
)

// firstBootFiles unpacks the initrd extension and returns every file of every Ignition config in it, decoded, by path
// on the node. This is what lands in the first snapshot's initrd on the EFI partition.
func firstBootFiles(cpioFile string) map[string]string {
	dir := GinkgoT().TempDir()
	in, err := os.Open(cpioFile)
	Expect(err).NotTo(HaveOccurred())
	defer in.Close()
	cmd := exec.Command("cpio", "-id", "--quiet")
	cmd.Dir, cmd.Stdin = dir, in
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))

	files := map[string]string{}
	configs, err := filepath.Glob(filepath.Join(dir, image.IgnitionBaseConfigPath(), "*.ign"))
	Expect(err).NotTo(HaveOccurred())
	Expect(configs).NotTo(BeEmpty())
	for _, c := range configs {
		data, err := os.ReadFile(c)
		Expect(err).NotTo(HaveOccurred())
		var ign struct {
			Storage struct {
				Files []struct {
					Path     string `json:"path"`
					Contents struct {
						Source      *string `json:"source"`
						Compression *string `json:"compression"`
					} `json:"contents"`
				} `json:"files"`
			} `json:"storage"`
		}
		Expect(json.Unmarshal(data, &ign)).To(Succeed())
		for _, f := range ign.Storage.Files {
			content := ""
			if f.Contents.Source != nil {
				src := *f.Contents.Source
				meta, payload, ok := strings.Cut(strings.TrimPrefix(src, "data:"), ",")
				Expect(ok).To(BeTrue(), src)
				var raw []byte
				if strings.HasSuffix(meta, ";base64") {
					raw, err = base64.StdEncoding.DecodeString(payload)
				} else {
					var s string
					s, err = url.PathUnescape(payload)
					raw = []byte(s)
				}
				Expect(err).NotTo(HaveOccurred())
				if f.Contents.Compression != nil && *f.Contents.Compression == "gzip" {
					zr, err := gzip.NewReader(bytes.NewReader(raw))
					Expect(err).NotTo(HaveOccurred())
					raw, err = io.ReadAll(zr)
					Expect(err).NotTo(HaveOccurred())
				}
				content = string(raw)
			}
			files[f.Path] = content
		}
	}
	return files
}

var _ = Describe("Files that only root may read", Label("installhook"), func() {
	const (
		token    = "K10-made-up-cluster-token-for-this-test"
		regPass  = "made-up-registry-password"
		manPass  = "bWFkZS11cC1tYW5pZmVzdC1zZWNyZXQ=" // base64 of a made-up Secret value
		userHash = "$6$made-up-salt$made-up-hash"
	)

	var (
		tmp    string
		system *sys.System
		output Output
		rm     *resolver.ResolvedManifest
		k8sDir = filepath.Join("/", image.KubernetesPath())
	)

	write := func(name, content string) string {
		path := filepath.Join(tmp, "conf", name)
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		return path
	}

	newManager := func() *Manager {
		helm := &helmConfiguratorMock{}
		return NewManager(system, helm,
			WithDownloader(&downloaderMock{}),
			WithUnpackFunc(func(_ context.Context, _, dest string) error {
				return os.WriteFile(filepath.Join(dest, "install.sh"), []byte("#!/bin/sh\n"), 0o755)
			}),
		)
	}

	// runHook runs the installation hook as the installer would, under root instead of /.
	runHook := func(root string) {
		out, err := exec.Command("sh", output.InstallHookScript(), root).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		Expect(string(out)).To(BeEmpty())
	}

	readNode := func(root, path string) (string, os.FileMode) {
		data, err := os.ReadFile(filepath.Join(root, path))
		Expect(err).NotTo(HaveOccurred(), path)
		info, err := os.Stat(filepath.Join(root, path))
		Expect(err).NotTo(HaveOccurred())
		return string(data), info.Mode().Perm()
	}

	BeforeEach(func() {
		tmp = GinkgoT().TempDir()
		var err error
		system, err = sys.NewSystem(sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).NotTo(HaveOccurred())
		output = Output{RootPath: filepath.Join(tmp, "out")}
		Expect(os.MkdirAll(output.RootPath, 0o755)).To(Succeed())
		rm = &resolver.ResolvedManifest{CorePlatform: &core.ReleaseManifest{
			Metadata:   &core.Metadata{Elemental: &core.Elemental{Version: "3.2.0"}},
			Components: core.Components{Kubernetes: &core.Kubernetes{Version: "v1.35.0+rke2r1", Image: "rke2"}},
		}}
	})

	It("keeps the cluster token, registry credentials and manifests out of the first-boot configuration of a multi-node image", func() {
		var butaneConf map[string]any
		Expect(v0.ParseAny([]byte(`version: 1.6.0
variant: fcos
passwd:
  users:
  - name: root
    password_hash: "`+userHash+`"
storage:
  files:
  - path: /etc/users-own-file
    mode: 0600
    contents:
      inline: kept where the user put it
`), &butaneConf)).To(Succeed())
		conf := &image.Configuration{
			ButaneConfig: butaneConf,
			Release:      release.Release{Components: release.Components{Kubernetes: &struct{}{}}},
			Kubernetes: kubernetes.Kubernetes{
				Config: kubernetes.Config{
					ServerFilePath:     write("server.yaml", "token: "+token+"\nselinux: true\n"),
					AgentFilePath:      write("agent.yaml", "node-label: [a=b]\n"),
					RegistriesFilePath: write("registries.yaml", "configs:\n  registry.example.com:\n    auth:\n      username: u\n      password: "+regPass+"\n"),
				},
				LocalManifests: []string{write("secret.yaml", "apiVersion: v1\nkind: Secret\nmetadata: {name: s}\ndata: {k: "+manPass+"}\n")},
				Nodes: kubernetes.Nodes{
					{Hostname: "node1", Type: kubernetes.NodeTypeServer, Init: true},
					{Hostname: "node2", Type: kubernetes.NodeTypeServer},
					{Hostname: "node3", Type: kubernetes.NodeTypeAgent},
				},
				Network: kubernetes.Network{APIVIP4: "192.0.2.10"},
			},
		}

		Expect(newManager().configureSystem(context.Background(), conf, output, rm, nil)).To(Succeed())

		// The first-boot configuration: none of the image's root-only files, the token in no form.
		ign := firstBootFiles(output.InitrdExtensionFile())
		rootOnly := []string{"server.yaml", "init.yaml", "agent.yaml", "registries.image.yaml", "manifests/secret.yaml"}
		for _, name := range append(rootOnly, "registries.yaml") {
			Expect(ign).NotTo(HaveKey(filepath.Join(k8sDir, name)))
		}
		all, err := json.Marshal(ign)
		Expect(err).NotTo(HaveOccurred())
		for _, secret := range []string{token, base64.StdEncoding.EncodeToString([]byte(token)), regPass, manPass} {
			Expect(string(all)).NotTo(ContainSubstring(secret))
		}
		// What the image needs at first boot and holds no secret stays there.
		Expect(ign).To(HaveKey(filepath.Join(k8sDir, k8sConfDeployScriptName)))
		Expect(ign).To(HaveKey(filepath.Join(k8sDir, k8sResDeployScriptName)))
		Expect(ign).To(HaveKey(filepath.Join("/", image.KubernetesManifestsPath(), "k8s-vip.yaml")))
		// The user's own Butane configuration is theirs and stays as it is, user password hash included.
		Expect(ign).To(HaveKeyWithValue("/etc/users-own-file", "kept where the user put it"))
		users, err := os.ReadFile(output.InitrdExtensionFile())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(users)).To(ContainSubstring(userHash))

		// The installation hook writes them into the installed system, root's only.
		hook, err := os.ReadFile(output.InstallHookScript())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(hook)).NotTo(ContainSubstring(token))
		root := filepath.Join(tmp, "node")
		runHook(root)
		for _, name := range rootOnly {
			_, mode := readNode(root, filepath.Join(k8sDir, name))
			Expect(mode).To(Equal(os.FileMode(0o600)), name)
		}
		for _, name := range []string{"server.yaml", "init.yaml", "agent.yaml"} {
			content, _ := readNode(root, filepath.Join(k8sDir, name))
			Expect(content).To(ContainSubstring("token: " + token))
		}
		server, _ := readNode(root, filepath.Join(k8sDir, "server.yaml"))
		Expect(server).To(ContainSubstring("server: https://192.0.2.10:9345"))
		initCfg, _ := readNode(root, filepath.Join(k8sDir, "init.yaml"))
		Expect(initCfg).NotTo(ContainSubstring("server:"))
		regs, _ := readNode(root, filepath.Join(k8sDir, "registries.image.yaml"))
		Expect(regs).To(ContainSubstring(regPass))
		// registries.yaml is left to whoever creates the cluster (a first-boot configuration may write it, which
		// fails if the file is there already); the deploy script falls back to the image's file.
		Expect(filepath.Join(root, k8sDir, "registries.yaml")).NotTo(BeAnExistingFile())
		Expect(filepath.Join(root, k8sDir, "k8s-vip.yaml")).NotTo(BeAnExistingFile())
	})

	It("keeps the token it generates for a single-node image out of the first-boot configuration", func() {
		conf := &image.Configuration{
			Release:    release.Release{Components: release.Components{Kubernetes: &struct{}{}}},
			Kubernetes: kubernetes.Kubernetes{Config: kubernetes.Config{ServerFilePath: write("server.yaml", "selinux: true\n")}},
		}

		Expect(newManager().configureSystem(context.Background(), conf, output, rm, nil)).To(Succeed())

		root := filepath.Join(tmp, "node")
		runHook(root)
		initCfg, _ := readNode(root, filepath.Join(k8sDir, "init.yaml"))
		generated := ""
		for line := range strings.Lines(initCfg) {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "token: "); ok {
				generated = v
			}
		}
		Expect(generated).NotTo(BeEmpty())

		ign := firstBootFiles(output.InitrdExtensionFile())
		Expect(ign).NotTo(HaveKey(filepath.Join(k8sDir, "init.yaml")))
		Expect(ign).NotTo(HaveKey(filepath.Join(k8sDir, "server.yaml")))
		all, err := json.Marshal(ign)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(all)).NotTo(ContainSubstring(generated))
		// The default node role holds no secret and stays a first-boot file that the user's data can override.
		Expect(ign).To(HaveKey(filepath.Join("/", image.RuntimeEnvPath())))
	})

	It("writes the Kubernetes configuration of an external-bootstrap image with the hook too", func() {
		conf := &image.Configuration{
			Release:    release.Release{Components: release.Components{Kubernetes: &struct{}{}}},
			Kubernetes: kubernetes.Kubernetes{ExternalBootstrap: true},
		}

		Expect(newManager().configureSystem(context.Background(), conf, output, rm, nil)).To(Succeed())

		ign := firstBootFiles(output.InitrdExtensionFile())
		Expect(ign).NotTo(HaveKey(filepath.Join(k8sDir, "server.yaml")))
		Expect(ign).NotTo(HaveKey(filepath.Join("/", image.RuntimeEnvPath())))
		Expect(ign).To(HaveKey("/opt/install.sh"))
		root := filepath.Join(tmp, "node")
		runHook(root)
		for _, name := range []string{"server.yaml", "init.yaml", "agent.yaml"} {
			content, mode := readNode(root, filepath.Join(k8sDir, name))
			Expect(mode).To(Equal(os.FileMode(0o600)))
			Expect(content).NotTo(ContainSubstring("token"))
		}
	})

	It("moves exactly the image's inline files that only root may read, Helm charts among them", func() {
		var cfg butane.Config
		chart, values, script, owned := "kind: HelmChart\nspec: {chartContent: made-up}\n", "kind: Secret\n", "#!/bin/sh\n", "x"
		cfg.AddFileInline("/var/lib/elemental/kubernetes/helm/chart.yaml", &chart, 0o600)
		cfg.AddFileInline("/var/lib/elemental/kubernetes/manifests/repo-auth-priority.yaml", &values, 0o600)
		cfg.AddFileInline("/var/lib/elemental/kubernetes/k8s_conf_deploy.sh", &script, 0o744)
		cfg.AddFileInline("/etc/elemental/extensions.yaml", &owned, 0o644)
		cfg.AddFileInline("/home/someone/file", &owned, 0o600)
		cfg.Storage.Files[4].User.Name = &owned

		Expect(newManager().placeRootOnlyFiles(&cfg, output)).To(Succeed())

		var kept []string
		for _, f := range cfg.Storage.Files {
			kept = append(kept, f.Path)
		}
		Expect(kept).To(Equal([]string{"/var/lib/elemental/kubernetes/k8s_conf_deploy.sh", "/etc/elemental/extensions.yaml", "/home/someone/file"}))
		root := filepath.Join(tmp, "node")
		runHook(root)
		content, mode := readNode(root, "/var/lib/elemental/kubernetes/helm/chart.yaml")
		Expect(content).To(Equal(chart))
		Expect(mode).To(Equal(os.FileMode(0o600)))
		content, _ = readNode(root, "/var/lib/elemental/kubernetes/manifests/repo-auth-priority.yaml")
		Expect(content).To(Equal(values))
		Expect(filepath.Join(root, "/home/someone/file")).NotTo(BeAnExistingFile())
	})

	It("writes no installation hook for an image without Kubernetes", func() {
		var butaneConf map[string]any
		Expect(v0.ParseAny([]byte("version: 1.6.0\nvariant: fcos\nstorage:\n  files:\n  - path: /etc/x\n    mode: 0600\n    contents:\n      inline: x\n"), &butaneConf)).To(Succeed())
		conf := &image.Configuration{ButaneConfig: butaneConf}

		Expect(newManager().configureSystem(context.Background(), conf, output, rm, nil)).To(Succeed())

		Expect(output.InstallHookScript()).NotTo(BeAnExistingFile())
		Expect(firstBootFiles(output.InitrdExtensionFile())).To(HaveKey("/etc/x"))
	})
})
