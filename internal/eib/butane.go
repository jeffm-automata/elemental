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
	"encoding/base64"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	butaneVersion = "1.6.0"
	butaneVariant = "fcos"

	// maxEmbeddedFileSize is the largest file of os-files/ or certificates/ written into the Butane configuration.
	maxEmbeddedFileSize = 16 * 1024 * 1024

	rootUser = "root"

	sshdUnit = "sshd.service"

	// caUpdateRequest makes ca-certificates.path run update-ca-certificates at boot.
	caUpdateRequest = "/etc/pki/trust/.updated"

	keyPath      = "path"
	keyOverwrite = "overwrite"
	keyMode      = "mode"
	keyName      = "name"
	keyTarget    = "target"
)

// writablePrefixes are the parts of an Elemental 3 system that can be written after installation
// (docs/filesystem.md). Files of os-files/ elsewhere cannot be placed.
var writablePrefixes = []string{"/etc/", "/var/", "/root/", "/home/", "/opt/", "/srv/", "/usr/local/"}

// butaneBuilder collects the Butane (Ignition) configuration that replaces the operating system settings EIB
// applies with combustion.
type butaneBuilder struct {
	groups      []map[string]any
	users       []map[string]any
	units       []map[string]any
	files       []map[string]any
	links       []map[string]any
	directories []map[string]any
}

func (b *butaneBuilder) empty() bool {
	return len(b.groups) == 0 && len(b.users) == 0 && len(b.units) == 0 && len(b.files) == 0 && len(b.links) == 0 &&
		len(b.directories) == 0
}

// config returns the Butane configuration as written to butane.yaml, or nil when there is nothing to configure.
func (b *butaneBuilder) config() map[string]any {
	if b.empty() {
		return nil
	}
	conf := map[string]any{"version": butaneVersion, "variant": butaneVariant}
	passwd := map[string]any{}
	if len(b.groups) > 0 {
		passwd["groups"] = b.groups
	}
	if len(b.users) > 0 {
		passwd["users"] = b.users
	}
	if len(passwd) > 0 {
		conf["passwd"] = passwd
	}
	storage := map[string]any{}
	if len(b.directories) > 0 {
		storage["directories"] = b.directories
	}
	if len(b.files) > 0 {
		storage["files"] = b.files
	}
	if len(b.links) > 0 {
		storage["links"] = b.links
	}
	if len(storage) > 0 {
		conf["storage"] = storage
	}
	if len(b.units) > 0 {
		conf["systemd"] = map[string]any{"units": b.units}
	}
	return conf
}

// addInlineFile adds a text file, mode 0644.
func (b *butaneBuilder) addInlineFile(filePath, contents string) {
	b.files = append(b.files, map[string]any{
		keyPath:      filePath,
		keyOverwrite: true,
		keyMode:      0o644,
		"contents":   map[string]any{"inline": contents},
	})
}

func (b *butaneBuilder) addDataFile(filePath string, data []byte, mode int) {
	b.files = append(b.files, map[string]any{
		keyPath:      filePath,
		keyOverwrite: true,
		keyMode:      mode,
		"contents":   map[string]any{"source": "data:;base64," + base64.StdEncoding.EncodeToString(data)},
	})
}

func (b *butaneBuilder) addUnit(name string, enabled bool) {
	b.units = append(b.units, map[string]any{keyName: name, "enabled": enabled})
}

// addOperatingSystem converts the operating system section of the definition.
func (b *butaneBuilder) addOperatingSystem(os *OperatingSystem) {
	for _, g := range os.Groups {
		group := map[string]any{keyName: g.Name}
		if g.GID != 0 {
			group["gid"] = g.GID
		}
		b.groups = append(b.groups, group)
	}
	for _, u := range os.Users {
		b.users = append(b.users, butaneUser(u))
	}
	for _, unit := range os.Systemd.Enable {
		b.addUnit(unitName(unit), true)
	}
	for _, unit := range os.Systemd.Disable {
		b.addUnit(unitName(unit), false)
	}
	if os.Time.Timezone != "" {
		b.links = append(b.links, map[string]any{
			keyPath:      "/etc/localtime",
			keyTarget:    "../usr/share/zoneinfo/" + os.Time.Timezone,
			keyOverwrite: true,
		})
	}
	if len(os.Time.NTP.Pools) > 0 || len(os.Time.NTP.Servers) > 0 {
		var lines []string
		for _, p := range os.Time.NTP.Pools {
			lines = append(lines, fmt.Sprintf("pool %s iburst", p))
		}
		for _, s := range os.Time.NTP.Servers {
			lines = append(lines, fmt.Sprintf("server %s iburst", s))
		}
		b.addInlineFile("/etc/chrony.d/eib-ntp.conf", "# Converted from the EIB image definition\n"+strings.Join(lines, "\n")+"\n")
	}
	if os.Time.NTP.ForceWait {
		b.addUnit("chrony-wait.service", true)
	}
	if os.Proxy.HTTPProxy != "" || os.Proxy.HTTPSProxy != "" {
		b.addProxy(&os.Proxy)
	}
	if os.Keymap != "" {
		b.addInlineFile("/etc/vconsole.conf", fmt.Sprintf("KEYMAP=%s\n", os.Keymap))
	}
}

func butaneUser(u User) map[string]any {
	user := map[string]any{keyName: u.Username}
	if u.UID != 0 {
		user["uid"] = u.UID
	}
	if u.EncryptedPassword != "" {
		user["password_hash"] = u.EncryptedPassword
	}
	if len(u.SSHKeys) > 0 {
		user["ssh_authorized_keys"] = u.SSHKeys
	}
	if u.PrimaryGroup != "" {
		user["primary_group"] = u.PrimaryGroup
	}
	if len(u.SecondaryGroups) > 0 {
		user["groups"] = u.SecondaryGroups
	}
	// EIB creates no home directory unless asked; Ignition creates one unless told not to. A user with SSH keys
	// needs one (EIB documents createHomeDir as required then), and root has one already.
	if !u.CreateHomeDir && len(u.SSHKeys) == 0 && u.Username != rootUser {
		user["no_create_home"] = true
	}
	return user
}

func unitName(unit string) string {
	if strings.Contains(unit, ".") {
		return unit
	}
	return unit + ".service"
}

func (b *butaneBuilder) addProxy(p *Proxy) {
	noProxy := strings.Join(p.NoProxy, ",")
	if len(p.NoProxy) == 0 {
		noProxy = "localhost,127.0.0.1"
	}
	sysconfig := fmt.Sprintf("# Converted from the EIB image definition\nPROXY_ENABLED=\"yes\"\nHTTP_PROXY=%q\nHTTPS_PROXY=%q\nNO_PROXY=%q\n",
		p.HTTPProxy, p.HTTPSProxy, noProxy)
	b.addInlineFile("/etc/sysconfig/proxy", sysconfig)

	var env []string
	if p.HTTPProxy != "" {
		env = append(env, "HTTP_PROXY="+p.HTTPProxy)
	}
	if p.HTTPSProxy != "" {
		env = append(env, "HTTPS_PROXY="+p.HTTPSProxy)
	}
	env = append(env, "NO_PROXY="+noProxy)
	rke2 := strings.Join(env, "\n") + "\n"
	b.addInlineFile("/etc/default/rke2-server", rke2)
	b.addInlineFile("/etc/default/rke2-agent", rke2)
}

// addCertificates writes every .pem and .crt file of dir into the trust anchors.
func (b *butaneBuilder) addCertificates(fsys vfs.FS, dir string, r *Report) error {
	entries, err := fsys.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading %s: %w", dir, err)
	}
	written := 0
	defer func() {
		// Files written by Ignition before boot do not change the anchors while ca-certificates.path watches
		// them, so the system bundle would not hold them (seen in the lab, L65). /etc/pki/trust/.updated asks
		// ca-certificates.path for update-ca-certificates at boot; the update removes the file again.
		if written > 0 {
			b.addInlineFile(caUpdateRequest, "")
		}
	}()
	for _, e := range entries {
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if e.IsDir() || (ext != ".pem" && ext != ".crt") {
			r.addFinding("certificates/", Unsupported, fmt.Sprintf("%s is not a .pem or .crt file and is not installed (EIB ignores it too)", name))
			continue
		}
		data, err := fsys.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("reading certificate %s: %w", name, err)
		}
		if len(data) > maxEmbeddedFileSize {
			r.addFinding("certificates/", Unsupported, fmt.Sprintf("%s is larger than %d bytes", name, maxEmbeddedFileSize))
			continue
		}
		// The anchors directory reads .pem and .crt; keep the name.
		b.addInlineFile(path.Join("/etc/pki/trust/anchors", name), string(data))
		written++
	}
	return nil
}

// addOSFiles writes the tree of dir to the same paths of the installed system.
func (b *butaneBuilder) addOSFiles(fsys vfs.FS, dir string, r *Report) error {
	var paths []string
	modes := map[string]fs.FileMode{}
	err := vfs.WalkDirFs(fsys, dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		info, err := fsys.Lstat(p)
		if err != nil {
			return err
		}
		paths = append(paths, p)
		modes[p] = info.Mode()
		return nil
	})
	if err != nil {
		return fmt.Errorf("reading %s: %w", dir, err)
	}
	sort.Strings(paths)
	for _, p := range paths {
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		target := "/" + filepath.ToSlash(rel)
		mode := modes[p]
		if !isWritable(target, mode.IsDir()) {
			if mode.IsDir() {
				continue // its files are reported one by one
			}
			r.addFinding("os-files/", Unsupported, fmt.Sprintf("%s is not under a writable part of the system and is not installed", target))
			continue
		}
		switch {
		case mode.IsDir():
			if isPrefixDir(target) {
				continue
			}
			b.directories = append(b.directories, map[string]any{keyPath: target, keyMode: int(mode.Perm())})
		case mode&fs.ModeSymlink != 0:
			link, err := fsys.Readlink(p)
			if err != nil {
				return fmt.Errorf("reading link %s: %w", p, err)
			}
			b.links = append(b.links, map[string]any{keyPath: target, keyTarget: link, keyOverwrite: true})
		case mode.IsRegular():
			data, err := fsys.ReadFile(p)
			if err != nil {
				return fmt.Errorf("reading %s: %w", p, err)
			}
			if len(data) > maxEmbeddedFileSize {
				r.addFinding("os-files/", Unsupported, fmt.Sprintf("%s is larger than %d bytes and is not installed", target, maxEmbeddedFileSize))
				continue
			}
			b.addDataFile(target, data, int(mode.Perm()))
		default:
			r.addFinding("os-files/", Unsupported, fmt.Sprintf("%s is not a file, directory or link and is not installed", target))
		}
	}
	return nil
}

// isWritable says whether a path of os-files/ can be placed. The directories leading to a writable part
// (/usr for /usr/local) are accepted as directories only.
func isWritable(target string, isDir bool) bool {
	for _, prefix := range writablePrefixes {
		if strings.HasPrefix(target+"/", prefix) {
			return true
		}
		if isDir && strings.HasPrefix(prefix, target+"/") {
			return true
		}
	}
	return false
}

// isPrefixDir says whether a directory is one of the writable parts themselves or leads to one; those exist on
// every system and are not written.
func isPrefixDir(target string) bool {
	for _, prefix := range writablePrefixes {
		if strings.HasPrefix(prefix, target+"/") {
			return true
		}
	}
	return false
}
