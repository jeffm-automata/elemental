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
	_ "embed"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/suse/elemental/v3/internal/butane"
	"github.com/suse/elemental/v3/internal/template"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const installHookScriptName = "install-hook.sh"

//go:embed templates/install-hook.sh.tpl
var installHookScriptTpl string

// secretFile is a file of the installed system that holds a secret. It is not put into the first-boot (Ignition)
// configuration: that configuration is an initrd extension, and the installer stacks it into the initrd of the first
// snapshot on the EFI partition, a FAT file system whose files every local user can read, where it stays for as long
// as that snapshot is kept. The installer writes these files into the new system instead (its configuration hook).
type secretFile struct {
	// Path is the absolute path on the node.
	Path string
	// Mode is the file mode on the node.
	Mode os.FileMode
	// Content is the file's content.
	Content []byte
}

// placeRootOnlyFiles takes the files that only root may read out of the first-boot configuration and writes the
// installation hook that places them into the installed system instead. These are the files the image itself gives
// mode 0600: the Kubernetes configuration with the cluster token, the registries configuration that can hold
// credentials, Helm charts with their values and the repositories' credentials, the Kubernetes manifests and the
// Rancher registration. The files of the user's own Butane configuration are not in butaneCfg and stay where they are.
func (m *Manager) placeRootOnlyFiles(butaneCfg *butane.Config, output Output) error {
	var files []secretFile
	kept := butaneCfg.Storage.Files[:0:0]
	for _, f := range butaneCfg.Storage.Files {
		if f.Mode == nil || *f.Mode&^0o700 != 0 || f.Contents.Inline == nil || f.Contents.Source != nil ||
			f.Contents.Compression != nil || len(f.Append) > 0 || f.User.ID != nil || f.User.Name != nil ||
			f.Group.ID != nil || f.Group.Name != nil {
			kept = append(kept, f)
			continue
		}
		mode := os.FileMode(*f.Mode) //nolint:gosec // checked above: no bit outside 0o700
		files = append(files, secretFile{Path: f.Path, Mode: mode, Content: []byte(*f.Contents.Inline)})
	}

	if err := writeInstallHook(m.system.FS(), output, files); err != nil {
		return fmt.Errorf("placing the files that only root may read: %w", err)
	}
	butaneCfg.Storage.Files = kept
	return nil
}

// writeInstallHook writes the configuration hook of the installation that places the given files into the installed
// system. With no files it writes nothing.
func writeInstallHook(fs vfs.FS, output Output, files []secretFile) error {
	if len(files) == 0 {
		return nil
	}

	type hookFile struct {
		Path    string
		Mode    string
		Content string
	}
	values := struct{ Files []hookFile }{}
	for _, f := range files {
		if !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path || strings.ContainsAny(f.Path, "'\n") {
			return fmt.Errorf("invalid path for a file of the installed system: %q", f.Path)
		}
		values.Files = append(values.Files, hookFile{
			Path:    f.Path,
			Mode:    fmt.Sprintf("%04o", f.Mode.Perm()),
			Content: wrapLines(base64.StdEncoding.EncodeToString(f.Content), 76),
		})
	}

	data, err := template.Parse(installHookScriptName, installHookScriptTpl, &values)
	if err != nil {
		return fmt.Errorf("parsing the installation hook template: %w", err)
	}

	// Root's only: the script holds the secrets. The installer copies it to the installer media's and the recovery
	// partition's Install directory.
	if err = fs.WriteFile(output.InstallHookScript(), []byte(data), 0o700); err != nil {
		return fmt.Errorf("writing the installation hook: %w", err)
	}
	return nil
}

func wrapLines(s string, width int) string {
	var b strings.Builder
	for len(s) > width {
		b.WriteString(s[:width])
		b.WriteByte('\n')
		s = s[width:]
	}
	b.WriteString(s)
	return b.String()
}
