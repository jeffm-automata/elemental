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

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/suse/elemental/v3/internal/config"
	v0 "github.com/suse/elemental/v3/internal/config/v0"
	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/image/auth"
	"github.com/suse/elemental/v3/internal/image/install"
	"github.com/suse/elemental/v3/internal/image/kubernetes"
	"github.com/suse/elemental/v3/internal/image/release"
	rancherapi "github.com/suse/elemental/v3/internal/rancher"
	"github.com/suse/elemental/v3/pkg/crypto"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// rancherImportURL matches the address of a Rancher registration manifest, whose path holds the registration token.
var rancherImportURL = regexp.MustCompile(`/v3/import/[^/]+\.yaml$`)

const (
	noteRancherURL = "A URL is the registration manifest of a Rancher cluster. It is kept and applied at first boot, as with EIB, " +
		"but its registration token then sits in cluster.yaml, in the build cache and in a file name on the node. " +
		"To register the cluster with no token in the configuration, remove the URL and add kubernetes/rancher.yaml " +
		"(docs/rancher-registration.md), which also gives the cluster its first Release."
	noteRancherFile = "%s is the registration manifest of a Rancher cluster. It is copied and applied at first boot, as with EIB, " +
		"but stays on the node. Moving it out of kubernetes/manifests/ and naming it in kubernetes/rancher.yaml (registrationManifest) " +
		"removes it from the node once applied and gives the cluster its first Release (docs/rancher-registration.md)."
)

const (
	lifecycleManagerChart = "elemental-lifecycle-manager"
	defaultISODevice      = "/dev/sda"
	defaultNamespace      = "default"
	ociScheme             = "oci://"
)

// Options of a conversion.
type Options struct {
	// Release is the URI of the release manifest the image is built from (oci:// or file://). It replaces EIB's
	// base image and Kubernetes version.
	Release string
	// OutputDir is the Elemental configuration directory to write. It must not exist or be empty.
	OutputDir string
}

// Convert reads the EIB image definition at definitionPath, with the image configuration directory it sits in,
// and writes an Elemental configuration directory. It returns the report of every field, also when it fails
// after the definition was read.
func Convert(fsys vfs.FS, definitionPath string, opts Options) (*Report, error) {
	if opts.Release == "" {
		return nil, errors.New("a release manifest is needed: EIB's base image and Kubernetes version come from a release in Elemental")
	}
	if opts.OutputDir == "" {
		return nil, errors.New("an output directory is needed")
	}
	data, err := fsys.ReadFile(definitionPath)
	if err != nil {
		return nil, fmt.Errorf("reading the EIB image definition: %w", err)
	}
	def, err := ParseDefinition(data)
	if err != nil {
		return nil, err
	}
	present, err := PresentFields(data)
	if err != nil {
		return nil, err
	}
	if err = checkOutputDir(fsys, opts.OutputDir); err != nil {
		return nil, err
	}

	r := &Report{Definition: definitionPath, APIVersion: def.APIVersion, Release: opts.Release, ConfigDir: opts.OutputDir}
	for _, rule := range Rules {
		r.Fields = append(r.Fields, FieldResult{Rule: rule})
	}
	for _, f := range present {
		r.markPresent(f)
	}

	c := &converter{fs: fsys, def: def, srcDir: filepath.Dir(definitionPath), out: v0.Dir(opts.OutputDir), report: r}
	if err = c.run(opts.Release); err != nil {
		return r, err
	}
	return r, nil
}

func checkOutputDir(fsys vfs.FS, dir string) error {
	entries, err := fsys.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("reading the output directory: %w", err)
	case len(entries) > 0:
		return fmt.Errorf("the output directory %s is not empty", dir)
	}
	return nil
}

type converter struct {
	fs     vfs.FS
	def    *Definition
	srcDir string
	out    v0.Dir
	report *Report
	butane butaneBuilder
}

func (c *converter) run(releaseURI string) error {
	conf := &image.Configuration{
		Installation: c.installation(),
		Release:      release.Release{ManifestURI: releaseURI},
	}
	c.kubernetes(conf)
	c.butane.addOperatingSystem(&c.def.OperatingSystem)
	c.sshService()
	if err := c.directories(); err != nil {
		return err
	}
	conf.ButaneConfig = c.butane.config()

	if err := config.Write(c.fs, string(c.out), conf); err != nil {
		return fmt.Errorf("writing the Elemental configuration: %w", err)
	}
	if err := c.copyDirectories(); err != nil {
		return err
	}
	// The configuration must be one that customize accepts; a failure here is a fault of the converter.
	if _, err := config.Parse(c.fs, string(c.out)); err != nil {
		return fmt.Errorf("the converted configuration is not valid: %w", err)
	}
	c.report.BuildCommand = c.buildCommand()
	return nil
}

// sshService enables sshd when a user has SSH keys. EIB's base, SL Micro, starts sshd by default; the operating
// system image of an Elemental release ships it disabled, so without this the keys could not be used (found in the
// lab, L65: the installed node refused SSH). A definition that disables sshd, or enables it itself, is left alone.
func (c *converter) sshService() {
	os := &c.def.OperatingSystem
	keys := false
	for _, u := range os.Users {
		keys = keys || len(u.SSHKeys) > 0
	}
	if !keys {
		return
	}
	for _, unit := range append(append([]string{}, os.Systemd.Enable...), os.Systemd.Disable...) {
		if unitName(unit) == sshdUnit {
			return
		}
	}
	c.butane.addUnit(sshdUnit, true)
	c.report.addFinding("operatingSystem.users[].sshKeys", Changed,
		sshdUnit+" is enabled so that the SSH keys can be used: the operating system image of the release ships it disabled, "+
			"SL Micro (EIB's base) enables it. Add sshd to operatingSystem.systemd.disable to keep it off")
}

func (c *converter) installation() install.Installation {
	os := &c.def.OperatingSystem
	inst := install.Installation{
		SchemaVersion: string(config.SchemaV0),
		Bootloader:    "grub",
		KernelCmdLine: strings.Join(os.KernelArgs, " "),
	}
	if os.EnableFIPS {
		inst.CryptoPolicy = crypto.FIPSPolicy
	}
	inst.RAW.DiskSize = install.DiskSize(os.RawConfiguration.DiskSize)
	inst.ISO.Device = os.IsoConfiguration.InstallDevice
	if inst.ISO.Device == "" && c.imageType() == "iso" {
		inst.ISO.Device = defaultISODevice
		c.report.addFinding("operatingSystem.isoConfiguration.installDevice", Changed,
			"not set: EIB would ask at the console; Elemental installs unattended and needs a device, "+defaultISODevice+" was written to install.yaml")
	}
	return inst
}

func (c *converter) imageType() string {
	return strings.ToLower(c.def.Image.ImageType)
}

// kubernetesEnabled follows EIB: a Kubernetes version enables the cluster.
func (c *converter) kubernetesEnabled() bool {
	return c.def.Kubernetes.Version != ""
}

func (c *converter) kubernetes(conf *image.Configuration) {
	k := &c.def.Kubernetes
	if !c.kubernetesEnabled() {
		if len(k.Nodes) > 0 || len(k.Helm.Charts) > 0 || len(k.Manifests.URLs) > 0 {
			c.report.addFinding("kubernetes.version", Unsupported, "not set, so EIB installs no Kubernetes; the rest of the kubernetes section is not converted")
		}
		return
	}
	if strings.Contains(k.Version, "k3s") {
		c.report.addFinding("kubernetes.version", Unsupported, fmt.Sprintf("%s is a K3s version: Elemental 3 installs RKE2 from the release", k.Version))
	} else {
		c.report.addFinding("kubernetes.version", Changed, fmt.Sprintf("EIB asked for %s; the image gets the Kubernetes version of the release %s", k.Version, conf.Release.ManifestURI))
	}
	conf.Release.Components.Kubernetes = &struct{}{}
	conf.Release.Components.HelmCharts = append(conf.Release.Components.HelmCharts, release.HelmChart{Name: lifecycleManagerChart})

	conf.Kubernetes.RemoteManifests = k.Manifests.URLs
	for _, u := range k.Manifests.URLs {
		if rancherImportURL.MatchString(u) {
			// The URL holds the cluster's registration token: the finding never quotes it.
			c.report.addFinding("kubernetes.manifests.urls", Mapped, noteRancherURL)
			break
		}
	}
	conf.Kubernetes.Network = kubernetes.Network{APIHost: k.Network.APIHost, APIVIP4: k.Network.APIVIP4, APIVIP6: k.Network.APIVIP6}
	for _, n := range k.Nodes {
		conf.Kubernetes.Nodes = append(conf.Kubernetes.Nodes, kubernetes.Node{Hostname: n.Hostname, Type: n.Type, Init: n.Initializer})
	}
	conf.Kubernetes.Helm = c.helm()
	conf.Kubernetes.EmbeddedRegistry = c.embeddedRegistry()
}

func (c *converter) helm() *kubernetes.Helm {
	h := &c.def.Kubernetes.Helm
	if len(h.Charts) == 0 && len(h.Repositories) == 0 {
		return nil
	}
	out := &kubernetes.Helm{}
	for _, ch := range h.Charts {
		ns := ch.TargetNamespace
		if ns == "" {
			ns = defaultNamespace
		}
		out.Charts = append(out.Charts, &kubernetes.HelmChart{
			Name:            ch.Name,
			ReleaseName:     ch.ReleaseName,
			RepositoryName:  ch.RepositoryName,
			Version:         ch.Version,
			TargetNamespace: ns,
			ValuesFile:      ch.ValuesFile,
			APIVersions:     ch.APIVersions,
		})
	}
	for _, repo := range h.Repositories {
		if repo.PlainHTTP && strings.HasPrefix(repo.URL, ociScheme) {
			c.report.addFinding("kubernetes.helm.repositories[].plainHTTP", Unsupported,
				fmt.Sprintf("repository %s: plain HTTP to an OCI registry is not supported; the chart is pulled over HTTPS", repo.Name))
		}
		if repo.CAFile != "" {
			c.report.addFinding("kubernetes.helm.repositories[].caFile", Unsupported,
				fmt.Sprintf("repository %s: CA file %s is not used", repo.Name, repo.CAFile))
		}
		out.Repositories = append(out.Repositories, &kubernetes.HelmRepository{
			Name:                  repo.Name,
			URL:                   repo.URL,
			Credentials:           credentials(repo.Authentication),
			InsecureSkipTLSVerify: repo.SkipTLSVerify,
		})
	}
	return out
}

func (c *converter) embeddedRegistry() *kubernetes.EmbeddedRegistry {
	e := &c.def.EmbeddedArtifactRegistry
	if len(e.ContainerImages) == 0 && len(e.Registries) == 0 {
		return nil
	}
	out := &kubernetes.EmbeddedRegistry{}
	for _, img := range e.ContainerImages {
		out.ContainerImages = append(out.ContainerImages, kubernetes.ContainerImage{Name: img.Name})
	}
	for _, reg := range e.Registries {
		out.Registries = append(out.Registries, kubernetes.Registry{URI: reg.URI, Credentials: credentials(reg.Authentication)})
	}
	return out
}

func credentials(a Authentication) *auth.Credentials {
	if a.Username == "" && a.Password == "" {
		return nil
	}
	return &auth.Credentials{Username: a.Username, Password: a.Password}
}

// directories records which directories of the image configuration directory exist and converts those that
// end in the Butane configuration.
func (c *converter) directories() error {
	for _, rule := range Rules {
		if !strings.HasSuffix(rule.Field, "/") {
			continue
		}
		ok, err := c.nonEmptyDir(rule.Field)
		if err != nil {
			return err
		}
		if ok {
			c.report.markPresent(rule.Field)
		}
	}
	if ok, _ := c.nonEmptyDir("certificates/"); ok {
		if err := c.butane.addCertificates(c.fs, c.src("certificates/"), c.report); err != nil {
			return err
		}
	}
	if ok, _ := c.nonEmptyDir("os-files/"); ok {
		if err := c.butane.addOSFiles(c.fs, c.src("os-files/"), c.report); err != nil {
			return err
		}
	}
	return c.unknownEntries()
}

// unknownEntries reports files and directories of the image configuration directory that EIB does not read.
func (c *converter) unknownEntries() error {
	known := map[string]bool{"kubernetes": true, "custom": true}
	for _, rule := range Rules {
		if strings.HasSuffix(rule.Field, "/") {
			known[strings.SplitN(rule.Field, "/", 2)[0]] = true
		}
	}
	entries, err := c.fs.ReadDir(c.srcDir)
	if err != nil {
		return fmt.Errorf("reading the image configuration directory: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() || known[e.Name()] || strings.HasPrefix(e.Name(), "_") || strings.HasPrefix(e.Name(), ".") {
			continue // definition files, EIB's _build directory, hidden directories
		}
		c.report.addFinding(e.Name()+"/", Unsupported, "not a directory EIB reads; not copied")
	}
	for _, sub := range []string{"kubernetes", "kubernetes/helm", "custom"} {
		if err := c.unknownSubdirs(sub); err != nil {
			return err
		}
	}
	return nil
}

func (c *converter) unknownSubdirs(sub string) error {
	entries, err := c.fs.ReadDir(c.src(sub))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reading %s: %w", sub, err)
	}
	for _, e := range entries {
		p := sub + "/" + e.Name()
		if _, ok := RuleFor(p + "/"); ok || (e.IsDir() && (p == "kubernetes/helm")) {
			continue
		}
		c.report.addFinding(p, Unsupported, "not a file or directory EIB reads here; not copied")
	}
	return nil
}

func (c *converter) src(rel string) string {
	return filepath.Join(c.srcDir, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
}

func (c *converter) nonEmptyDir(rel string) (bool, error) {
	entries, err := c.fs.ReadDir(c.src(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) && strings.Contains(err.Error(), "not a directory") {
			return false, nil
		}
		return false, fmt.Errorf("reading %s: %w", rel, err)
	}
	return len(entries) > 0, nil
}

// copyDirectories copies the directories whose format Elemental shares with EIB.
func (c *converter) copyDirectories() error {
	out := string(c.out)
	if ok, _ := c.nonEmptyDir("network/"); ok {
		if err := c.copyTree(c.src("network/"), c.out.NetworkDir(), true); err != nil {
			return fmt.Errorf("copying network/: %w", err)
		}
	} else if err := c.fs.Remove(c.out.NetworkDir()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// config.Write creates network/; an empty one is refused by customize.
		return fmt.Errorf("removing the empty network directory: %w", err)
	}

	if err := c.copyKubernetesConfig(); err != nil {
		return err
	}
	for _, d := range []string{dirKubernetesManifests, dirKubernetesHelmValues} {
		if ok, _ := c.nonEmptyDir(d); !ok {
			continue
		}
		if !c.kubernetesEnabled() {
			c.report.addFinding(d, Unsupported, "no Kubernetes version in the definition, so EIB installs no Kubernetes; not copied")
			continue
		}
		if err := c.copyTree(c.src(d), filepath.Join(out, filepath.FromSlash(d)), true); err != nil {
			return fmt.Errorf("copying %s: %w", d, err)
		}
		if d == dirKubernetesManifests {
			c.findRancherManifests()
		}
	}
	return c.copyCustom()
}

// findRancherManifests reports a Rancher registration manifest among the files of kubernetes/manifests/: it is
// applied as it is, kubernetes/rancher.yaml would also remove it from the node and add the first Release.
func (c *converter) findRancherManifests() {
	entries, err := c.fs.ReadDir(c.src(dirKubernetesManifests))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := c.fs.ReadFile(filepath.Join(c.src(dirKubernetesManifests), e.Name()))
		if err == nil && rancherapi.CheckManifest(data) == nil {
			c.report.addFinding(dirKubernetesManifests, Mapped, fmt.Sprintf(noteRancherFile, e.Name()))
		}
	}
}

func (c *converter) copyKubernetesConfig() error {
	ok, _ := c.nonEmptyDir("kubernetes/config/")
	if !ok {
		return nil
	}
	if !c.kubernetesEnabled() {
		c.report.addFinding("kubernetes/config/", Unsupported, "no Kubernetes version in the definition, so EIB installs no Kubernetes; not copied")
		return nil
	}
	entries, err := c.fs.ReadDir(c.src("kubernetes/config/"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch e.Name() {
		case "server.yaml", "agent.yaml", "registries.yaml":
			dst := filepath.Join(c.out.KubernetesConfigDir(), e.Name())
			if err := vfs.MkdirAll(c.fs, c.out.KubernetesConfigDir(), vfs.DirPerm); err != nil {
				return err
			}
			if err := vfs.CopyFile(c.fs, filepath.Join(c.src("kubernetes/config/"), e.Name()), dst); err != nil {
				return fmt.Errorf("copying kubernetes/config/%s: %w", e.Name(), err)
			}
		default:
			c.report.addFinding("kubernetes/config/", Unsupported, fmt.Sprintf("%s is not server.yaml, agent.yaml or registries.yaml; not copied", e.Name()))
		}
	}
	return nil
}

func (c *converter) copyCustom() error {
	scripts, _ := c.nonEmptyDir("custom/scripts/")
	files, _ := c.nonEmptyDir("custom/files/")
	if !scripts {
		if files {
			c.report.addFinding("custom/files/", Unsupported, "there are no custom scripts to use the files; not copied")
		}
		return nil
	}
	if err := c.copyTree(c.src("custom/scripts/"), filepath.Join(c.out.CustomDir(), "scripts"), false); err != nil {
		return fmt.Errorf("copying custom/scripts/: %w", err)
	}
	if files {
		if err := c.copyTree(c.src("custom/files/"), filepath.Join(c.out.CustomDir(), "files"), true); err != nil {
			return fmt.Errorf("copying custom/files/: %w", err)
		}
	}
	return nil
}

// copyTree copies a directory of the image configuration directory into the output, creating the target.
func (c *converter) copyTree(src, dst string, recursive bool) error {
	if err := vfs.MkdirAll(c.fs, dst, vfs.DirPerm); err != nil {
		return err
	}
	return vfs.CopyDir(c.fs, src, dst, recursive, nil)
}

// buildCommand returns the elemental3 customize command for the image EIB would have built.
func (c *converter) buildCommand() []string {
	cmd := []string{"elemental3", "customize"}
	switch c.imageType() {
	case "iso", "raw":
		cmd = append(cmd, "--type", c.imageType())
	default:
		c.report.addFinding("image.imageType", Unsupported,
			fmt.Sprintf("image type %q is not built by elemental3 customize (iso, raw or qcow2); the command uses iso", c.def.Image.ImageType))
		cmd = append(cmd, "--type", "iso")
	}
	switch c.def.Image.Arch {
	case "x86_64":
		cmd = append(cmd, "--platform", "linux/amd64")
	case "aarch64":
		cmd = append(cmd, "--platform", "linux/arm64")
	default:
		c.report.addFinding("image.arch", Unsupported, fmt.Sprintf("architecture %q is unknown; the build host's is used", c.def.Image.Arch))
	}
	cmd = append(cmd, "--config-dir", string(c.out))
	if c.def.Image.OutputImageName != "" {
		cmd = append(cmd, "--output", c.def.Image.OutputImageName)
	}
	if c.needsAirgap() {
		cmd = append(cmd, "--airgap")
	}
	return cmd
}

// needsAirgap follows EIB, which serves the images of the charts and manifests from the node, and of
// embeddedArtifactRegistry: in Elemental that is an air-gapped build.
func (c *converter) needsAirgap() bool {
	e := &c.def.EmbeddedArtifactRegistry
	if len(e.ContainerImages) > 0 || len(e.Registries) > 0 {
		return true
	}
	if !c.kubernetesEnabled() {
		return false
	}
	k := &c.def.Kubernetes
	if len(k.Helm.Charts) > 0 || len(k.Manifests.URLs) > 0 {
		return true
	}
	ok, _ := c.nonEmptyDir(dirKubernetesManifests)
	return ok
}
