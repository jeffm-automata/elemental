/*
Copyright © 2022-2026 SUSE LLC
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

package migrate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// Files prepare writes into the state directory, and the directory of the overlay that holds what the
// configuration script of the installation reads.
const (
	descriptionFile  = "deployment.yaml"
	cmdlineFile      = "cmdline"
	configScriptFile = "config.sh"
	overlayDir       = "overlay"
	// OverlayEtcDir is where the overlay keeps what the configuration script reads; it stays on the migrated
	// system as a record.
	OverlayEtcDir = "/etc/elemental-migrate"
	// PostInstallDir holds executables the prepare hook adds; the configuration script runs them in name order
	// inside the installed system.
	PostInstallDir = OverlayEtcDir + "/post-install.d"

	hostnamePath  = "/proc/sys/kernel/hostname"
	oldSystemdDir = "/etc/systemd/system"
)

// Environment of the prepare hook.
const (
	HookEnvOverlay     = "ELEMENTAL_MIGRATE_OVERLAY"
	HookEnvOldRoot     = "ELEMENTAL_MIGRATE_OLD_ROOT"
	HookEnvStateDir    = "ELEMENTAL_MIGRATE_STATE_DIR"
	HookEnvDescription = "ELEMENTAL_MIGRATE_DESCRIPTION"
	HookEnvCmdline     = "ELEMENTAL_MIGRATE_CMDLINE_FILE"
	HookEnvPostInstall = "ELEMENTAL_MIGRATE_POST_INSTALL_DIR"
	HookEnvDisk        = "ELEMENTAL_MIGRATE_DISK"
)

// prepareFrom are the phases from which prepare may run: the partitions are made, nothing is installed yet.
var prepareFrom = []string{PhaseRepartitioned, PhasePrepared}

// PrepareResult tells what prepare wrote.
type PrepareResult struct {
	Description  string   `json:"description"`
	Cmdline      string   `json:"cmdline"`
	ConfigScript string   `json:"configScript"`
	Overlay      string   `json:"overlay"`
	MountUnits   []string `json:"mountUnits"`
	Binds        []string `json:"binds,omitempty"`
	EnableUnits  []string `json:"enableUnits"`
	IfShipped    []string `json:"enableIfShipped,omitempty"`
	Hook         string   `json:"hook,omitempty"`
}

func (m *Manager) overlayDir() string      { return filepath.Join(m.cfg.StateDir, overlayDir) }
func (m *Manager) descriptionPath() string { return filepath.Join(m.cfg.StateDir, descriptionFile) }
func (m *Manager) cmdlinePath() string     { return filepath.Join(m.cfg.StateDir, cmdlineFile) }
func (m *Manager) configScript() string    { return filepath.Join(m.cfg.StateDir, configScriptFile) }

// newPartitions returns the EFI and SYSTEM partitions repartition made; both must exist, on one disk.
func newPartitions(f *Facts) (*Partition, *Partition, error) {
	switch {
	case f.EFI == nil || f.System == nil || f.EFI.Label != LabelEFI || f.System.Label != LabelSystem:
		return nil, nil, fmt.Errorf("the %s and %s filesystems were not found; run repartition first", LabelEFI, LabelSystem)
	case f.EFI.Disk != f.System.Disk:
		return nil, nil, fmt.Errorf("%s and %s are on different disks", f.EFI.Path, f.System.Path)
	}
	return f.EFI, f.System, nil
}

// newPartitionsOf returns the EFI and SYSTEM partitions repartition made; both must exist and be unmounted.
// step names the sub-step that asks, for the message.
func newPartitionsOf(f *Facts, step string) (*Partition, *Partition, error) {
	efi, system, err := newPartitions(f)
	if err != nil {
		return nil, nil, err
	}
	var mounted []mountedAt
	for _, p := range []*Partition{efi, system} {
		for _, t := range p.MountPoint {
			mounted = append(mounted, mountedAt{dev: p.Path, target: t})
		}
	}
	if len(mounted) > 0 {
		return nil, nil, mountedError(mounted, step)
	}
	return efi, system, nil
}

// Prepare writes what the installation of the new system needs into the state directory: the deployment
// description (the EFI and SYSTEM partitions to install into, the read-write volumes), the kernel command line,
// an overlay with the host's identity and the old system's units and mounts, and the configured hook adds the
// integrator's specifics. Then it writes the configuration script that finishes them inside the installed system
// (and first checks the copies of the overlay's files there), and records every file it produced with its size and
// sha256. It writes nothing outside the state directory, so the old system stays as it was; a second run writes
// everything again from scratch. The phase is recorded only once all of it is on stable storage.
func (m *Manager) Prepare() (*PrepareResult, error) {
	st, err := m.loadState(prepareFrom, StepPrepare)
	if err != nil {
		return nil, err
	}
	if st.Pending != "" && st.Pending != StepPrepare {
		return nil, fmt.Errorf("the sub-step %s did not finish; run it first", st.Pending)
	}
	if !slices.Contains(prepareFrom, st.Phase) {
		return nil, fmt.Errorf("the migration is in phase %s: prepare runs after repartition and before install", st.Phase)
	}
	if kind := m.hostKind(); kind != HostElemental1 {
		return nil, fmt.Errorf("prepare runs on the old system; this host is %s", kind)
	}
	f, err := m.Facts()
	if err != nil {
		return nil, err
	}
	efi, system, err := newPartitionsOf(f, StepPrepare)
	if err != nil {
		return nil, err
	}
	if f.OEM == nil || f.Persistent == nil {
		return nil, fmt.Errorf("%s or %s not found", LabelOEM, LabelPersistent)
	}
	parts, err := m.partitions()
	if err != nil {
		return nil, err
	}

	if err = m.begin(st, StepPrepare); err != nil {
		return nil, err
	}
	res, err := m.prepare(f, parts, efi, system)
	if err != nil {
		return nil, m.failed(st, err)
	}
	// everything prepare and its hook wrote is on stable storage before the phase says it is there
	if err = m.syncState(); err != nil {
		return nil, m.failed(st, err)
	}
	if err = m.finish(st, PhasePrepared); err != nil {
		return nil, err
	}
	m.s.Logger().Info("prepared %s: description, kernel command line, overlay and configuration script", m.cfg.StateDir)
	return res, nil
}

func (m *Manager) prepare(f *Facts, parts []*Partition, efi, system *Partition) (*PrepareResult, error) {
	fsys := m.s.FS()
	overlay := m.overlayDir()
	if err := fsys.RemoveAll(overlay); err != nil {
		return nil, fmt.Errorf("removing the previous overlay: %w", err)
	}
	for _, d := range []string{overlay, m.manifestDir(), filepath.Join(overlay, OverlayEtcDir), filepath.Join(overlay, PostInstallDir),
		filepath.Join(overlay, oldSystemdDir)} {
		if err := vfs.MkdirAll(fsys, d, vfs.DirPerm); err != nil {
			return nil, fmt.Errorf("creating '%s': %w", d, err)
		}
	}
	res := &PrepareResult{Description: m.descriptionPath(), Cmdline: m.cmdlinePath(), ConfigScript: m.configScript(), Overlay: overlay}

	mounts, err := m.adoptedMounts(f, parts)
	if err != nil {
		return nil, err
	}
	binds, err := m.persistentBinds()
	if err != nil {
		return nil, err
	}
	if err = m.writeDescription(efi, system, mounts, binds); err != nil {
		return nil, err
	}
	if err = fsys.WriteFile(m.cmdlinePath(), []byte(strings.TrimSpace(m.cfg.Cmdline)+"\n"), vfs.FilePerm); err != nil {
		return nil, fmt.Errorf("writing the kernel command line: %w", err)
	}
	if err = m.carryIdentity(overlay); err != nil {
		return nil, err
	}
	enable, err := m.carryUnits(overlay)
	if err != nil {
		return nil, err
	}
	res.EnableUnits = append(slices.Clone(m.cfg.EnableUnits), enable...)
	if res.IfShipped, err = m.ifShipped(); err != nil {
		return nil, err
	}
	for _, mnt := range mounts {
		if err = m.writeMountUnit(overlay, mnt); err != nil {
			return nil, err
		}
		res.MountUnits = append(res.MountUnits, mnt.unit)
	}
	// the boot assessment of the trial boot: its unit and the tool copy it runs come with the installation
	ba := bootassessment.New(m.s, nil, bootassessment.WithExecutable(m.executable))
	if err = ba.InstallUnit(overlay); err != nil {
		return nil, err
	}
	if err = ba.InstallCopyTo(overlay); err != nil {
		return nil, err
	}
	var fstab strings.Builder
	for _, b := range binds {
		fstab.WriteString(bindLine(b))
		res.Binds = append(res.Binds, b)
	}
	if err = fsys.WriteFile(filepath.Join(overlay, OverlayEtcDir, "fstab.add"), []byte(fstab.String()), vfs.FilePerm); err != nil {
		return nil, fmt.Errorf("writing the bind mounts: %w", err)
	}
	if m.cfg.PrepareHook != "" {
		res.Hook = m.cfg.PrepareHook
		if err = m.runHook(overlay, efi.Disk); err != nil {
			return nil, err
		}
	}
	return res, m.writeScriptAndRecord(mounts, binds, res)
}

// writeScriptAndRecord runs after the hook, which adds to the overlay: it writes the list of the overlay's files the
// configuration script checks in the installed system, the script, and the manifest of everything prepare produced.
func (m *Manager) writeScriptAndRecord(mounts []adoptedMount, binds []string, res *PrepareResult) error {
	sums, err := m.writeOverlaySums()
	if err != nil {
		return err
	}
	script := configScriptText(mounts, binds, res.EnableUnits, res.IfShipped, m.cfg.BootMenuTimeout, sums)
	if err = m.s.FS().WriteFile(m.configScript(), []byte(script), 0o755); err != nil {
		return fmt.Errorf("writing the configuration script: %w", err)
	}
	if err = m.writePreparedManifest(); err != nil {
		return fmt.Errorf("recording the files prepare wrote: %w", err)
	}
	return nil
}

// adoptedMount is a partition of the old system the new one mounts.
type adoptedMount struct {
	where, what, fsType, unit string
	// required makes local-fs.target require the mount, else it only wants it.
	required bool
}

// adoptedMounts lists COS_OEM, COS_PERSISTENT and the configured partitions the new system mounts.
func (m *Manager) adoptedMounts(f *Facts, parts []*Partition) ([]adoptedMount, error) {
	mount := func(p *Partition, where string, required bool) (adoptedMount, error) {
		if p.PartUUID == "" {
			return adoptedMount{}, fmt.Errorf("%s (%s) has no partition UUID", p.Path, p.Label)
		}
		return adoptedMount{where: where, what: "/dev/disk/by-partuuid/" + p.PartUUID, fsType: p.FSType,
			unit: systemdEscapePath(where) + ".mount", required: required}, nil
	}
	var out []adoptedMount
	// COS_OEM is only wanted: the new system boots without it, as the old one did
	for _, a := range []struct {
		p        *Partition
		where    string
		required bool
	}{{f.OEM, m.cfg.OEMMountPoint, false}, {f.Persistent, persistentMountPoint, true}} {
		mnt, err := mount(a.p, a.where, a.required)
		if err != nil {
			return nil, err
		}
		out = append(out, mnt)
	}
	for _, a := range m.cfg.AdoptPartitions {
		p := byLabel(parts, a.Label, false)
		if p == nil {
			if a.Required {
				return nil, fmt.Errorf("the partition labelled %s, which the new system must mount at %s, was not found", a.Label, a.MountPoint)
			}
			m.s.Logger().Info("no partition labelled %s: %s is not mounted on the new system", a.Label, a.MountPoint)
			continue
		}
		mnt, err := mount(p, a.MountPoint, true)
		if err != nil {
			return nil, err
		}
		out = append(out, mnt)
	}
	return out, nil
}

// bindName is elemental-toolkit's name of the persistent directory of a path: /var/lib/x -> var-lib-x.bind.
func bindName(path string) string {
	return strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", "-") + ".bind"
}

func bindLine(path string) string {
	return fmt.Sprintf("%s/%s %s none bind,x-systemd.requires-mounts-for=%s 0 0\n", persistentStateDir, bindName(path), path,
		persistentMountPoint)
}

// persistentBinds returns the configured paths whose persistent directory exists on COS_PERSISTENT.
func (m *Manager) persistentBinds() ([]string, error) {
	var out []string
	for _, p := range m.cfg.PersistentBinds {
		dir := filepath.Join(persistentStateDir, bindName(p))
		ok, err := vfs.IsDir(m.s.FS(), dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("reading '%s': %w", dir, err)
		}
		if ok {
			out = append(out, p)
		} else {
			m.s.Logger().Info("%s does not exist: %s is not bound on the new system", dir, p)
		}
	}
	return out, nil
}

// under tells whether path is dir or below it.
func under(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// rwVolumes returns the read-write volumes of the new SYSTEM partition: those of the default deployment, but
// none at or below a path the old system's state is mounted at, and the configured ones.
func (m *Manager) rwVolumes(mounts []adoptedMount, binds []string) deployment.RWVolumes {
	taken := slices.Clone(binds)
	for _, mnt := range mounts {
		taken = append(taken, mnt.where)
	}
	var vols deployment.RWVolumes
	for _, v := range deployment.DefaultDeployment().GetSystemPartition().RWVolumes {
		if slices.ContainsFunc(taken, func(t string) bool { return under(v.Path, t) }) {
			continue
		}
		if slices.ContainsFunc(m.cfg.RWVolumes, func(c deployment.RWVolume) bool { return c.Path == v.Path }) {
			continue
		}
		vols = append(vols, v)
	}
	return append(vols, m.cfg.RWVolumes...)
}

// writeDescription writes the deployment description: the default deployment's partitions, adopted by their
// partition UUIDs.
func (m *Manager) writeDescription(efi, system *Partition, mounts []adoptedMount, binds []string) error {
	if efi.PartUUID == "" || system.PartUUID == "" {
		return fmt.Errorf("%s or %s has no partition UUID", efi.Path, system.Path)
	}
	d := deployment.DefaultDeployment()
	disk := d.GetSystemDisk()
	disk.Device = system.Disk
	for _, p := range disk.Partitions {
		switch p.Role {
		case deployment.EFI:
			p.UUID, p.Size = efi.PartUUID, deployment.MiB(m.cfg.ESPSizeMiB)
		case deployment.System:
			p.UUID = system.PartUUID
			p.RWVolumes = m.rwVolumes(mounts, binds)
		}
	}
	data, err := yaml.Marshal(struct {
		Disks []*deployment.Disk `yaml:"disks"`
	}{d.Disks})
	if err != nil {
		return err
	}
	if err = m.s.FS().WriteFile(m.descriptionPath(), data, vfs.FilePerm); err != nil {
		return fmt.Errorf("writing the deployment description: %w", err)
	}
	return nil
}

// copyTree copies a file or a directory tree with the modes of its files and directories and its symbolic links.
// Owners are not kept: the copies belong to the user that runs the migration (root).
func copyTree(fsys vfs.FS, src, dst string) error {
	info, err := fsys.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := fsys.Readlink(src)
		if err != nil {
			return err
		}
		_ = fsys.Remove(dst)
		return fsys.Symlink(target, dst)
	case info.IsDir():
		if err = vfs.MkdirAll(fsys, dst, info.Mode().Perm()); err != nil {
			return err
		}
		if err = fsys.Chmod(dst, info.Mode().Perm()); err != nil {
			return err
		}
		entries, err := fsys.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err = copyTree(fsys, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
		return nil
	case info.Mode().IsRegular():
		if err = vfs.MkdirAll(fsys, filepath.Dir(dst), vfs.DirPerm); err != nil {
			return err
		}
		return vfs.CopyFile(fsys, src, dst)
	}
	return fmt.Errorf("'%s' is neither a file, a directory nor a link", src)
}

// copyIfExists copies src to dst below the overlay if it exists.
func (m *Manager) copyIfExists(overlay, src, dst string) error {
	if ok, _ := vfs.Exists(m.s.FS(), src); !ok {
		return nil
	}
	if err := copyTree(m.s.FS(), src, filepath.Join(overlay, dst)); err != nil {
		return fmt.Errorf("copying '%s': %w", src, err)
	}
	return nil
}

// carryIdentity puts the host's identity into the overlay: hostname, machine-id, ssh host keys, network
// connections, kernel settings and module options, hosts file, and the configured identity files.
func (m *Manager) carryIdentity(overlay string) error {
	fsys := m.s.FS()
	hostname := m.readString(hostnamePath)
	if hostname == "" {
		return fmt.Errorf("cannot read the host name from %s", hostnamePath)
	}
	machineID := m.readString("/etc/machine-id")
	if machineID == "" {
		return fmt.Errorf("cannot read /etc/machine-id")
	}
	etc := filepath.Join(overlay, "etc")
	if err := fsys.WriteFile(filepath.Join(etc, "hostname"), []byte(hostname+"\n"), vfs.FilePerm); err != nil {
		return err
	}
	// world-readable: dbus-broker reads it as its own user
	if err := fsys.WriteFile(filepath.Join(etc, "machine-id"), []byte(machineID+"\n"), 0o444); err != nil {
		return err
	}
	if err := fsys.Chmod(filepath.Join(etc, "machine-id"), 0o444); err != nil {
		return err
	}
	keys, err := fsys.ReadDir("/etc/ssh")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading /etc/ssh: %w", err)
	}
	for _, k := range keys {
		if strings.HasPrefix(k.Name(), "ssh_host_") && strings.Contains(k.Name(), "key") {
			if err = m.copyIfExists(overlay, filepath.Join("/etc/ssh", k.Name()), filepath.Join("/etc/ssh", k.Name())); err != nil {
				return err
			}
		}
	}
	for _, p := range []string{
		"/etc/NetworkManager/system-connections", "/etc/NetworkManager/conf.d", "/etc/NetworkManager/dispatcher.d",
		"/etc/sysctl.d", "/etc/modules-load.d", "/etc/modprobe.d", "/etc/hosts",
	} {
		if err = m.copyIfExists(overlay, p, p); err != nil {
			return err
		}
	}
	// the old resolver configuration is kept for reference only: the new system's NetworkManager writes its own
	if err = m.copyIfExists(m.manifestDir(), "/etc/resolv.conf", "resolv.conf.old"); err != nil {
		return err
	}
	for _, c := range m.cfg.IdentityFiles {
		if err = m.carryFile(overlay, c); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) carryFile(overlay string, c CarryFile) error {
	to := c.To
	if to == "" {
		to = c.From
	}
	if ok, _ := vfs.Exists(m.s.FS(), c.From); !ok {
		if c.Required {
			return fmt.Errorf("the identity file '%s' does not exist", c.From)
		}
		m.s.Logger().Info("%s does not exist; not carried", c.From)
		return nil
	}
	dst := filepath.Join(overlay, to)
	if err := copyTree(m.s.FS(), c.From, dst); err != nil {
		return fmt.Errorf("copying '%s': %w", c.From, err)
	}
	if c.Mode != "" {
		mode, _ := strconv.ParseUint(c.Mode, 8, 32)
		if err := m.s.FS().Chmod(dst, fs.FileMode(mode)); err != nil {
			return err
		}
	}
	return nil
}

// enabled tells whether systemctl reports a unit enabled on the old system.
func (m *Manager) enabled(unit string) bool {
	out, _ := m.s.Runner().Run("systemctl", "is-enabled", unit)
	return strings.HasPrefix(strings.TrimSpace(string(out)), "enabled")
}

// carryUnits copies the configured units of the old /etc/systemd/system, with their drop-in directories and
// environment files, and returns those the old system had enabled. Their enablement is recorded in the manifest.
//
// The drop-in directory and the environment file are carried even when the unit file itself is not in
// /etc/systemd/system: they configure the unit wherever it comes from (a vendor unit, or one that is installed
// later, as an agent installs its own unit). Such a unit is not enabled: there is no unit file to enable. The
// unit's .wants and .requires directories are not carried: they hold the enablement of other units, which the
// new system gets only for the units the configuration names.
func (m *Manager) carryUnits(overlay string) ([]string, error) {
	var enable []string
	var record strings.Builder
	for _, u := range m.cfg.CarryUnits {
		src := filepath.Join(oldSystemdDir, u)
		base := strings.TrimSuffix(u, filepath.Ext(u))
		var carried []string
		for _, p := range []string{src, src + ".d", filepath.Join(oldSystemdDir, base+".env")} {
			if ok, _ := vfs.Exists(m.s.FS(), p); !ok {
				continue
			}
			if err := m.copyIfExists(overlay, p, p); err != nil {
				return nil, err
			}
			carried = append(carried, filepath.Base(p))
		}
		if ok, _ := vfs.Exists(m.s.FS(), src); !ok {
			if len(carried) > 0 {
				record.WriteString(u + " absent; carried: " + strings.Join(carried, " ") + "\n")
			} else {
				record.WriteString(u + " absent\n")
			}
			continue
		}
		if m.enabled(u) {
			enable = append(enable, u)
			record.WriteString(u + " enabled\n")
		} else {
			record.WriteString(u + " not-enabled\n")
		}
	}
	err := m.s.FS().WriteFile(filepath.Join(m.manifestDir(), "old-unit-state.txt"), []byte(record.String()), vfs.FilePerm)
	return enable, err
}

// ifShipped records every unit the old system had enabled and returns the configured ones among them.
func (m *Manager) ifShipped() ([]string, error) {
	out, err := m.run("systemctl", "list-unit-files", "--state=enabled", "--no-legend", "--no-pager")
	if err != nil {
		return nil, err
	}
	var all []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			all = append(all, f[0])
		}
	}
	slices.Sort(all)
	if err = m.s.FS().WriteFile(filepath.Join(m.manifestDir(), "old-enabled-units.txt"), []byte(strings.Join(all, "\n")+"\n"),
		vfs.FilePerm); err != nil {
		return nil, err
	}
	var res []string
	for _, u := range m.cfg.CarryIfShipped {
		if slices.Contains(all, u) {
			res = append(res, u)
		}
	}
	return res, nil
}

// writeMountUnit writes a mount unit for an adopted partition and its enablement into the overlay. A mount unit
// and not fstab: the partitions are found by partition UUID before local-fs.target, whatever fstab the image has.
func (m *Manager) writeMountUnit(overlay string, mnt adoptedMount) error {
	dir := filepath.Join(overlay, oldSystemdDir)
	text := fmt.Sprintf(`# Written by elemental3ctl migrate prepare: a partition of the old system, adopted as it is.
[Unit]
Description=Adopted partition at %[1]s
Before=local-fs.target

[Mount]
What=%[2]s
Where=%[1]s
%[3]sOptions=defaults
`, mnt.where, mnt.what, typeLine(mnt.fsType))
	if err := m.s.FS().WriteFile(filepath.Join(dir, mnt.unit), []byte(text), vfs.FilePerm); err != nil {
		return err
	}
	dep := "local-fs.target.wants"
	if mnt.required {
		dep = "local-fs.target.requires"
	}
	if err := vfs.MkdirAll(m.s.FS(), filepath.Join(dir, dep), vfs.DirPerm); err != nil {
		return err
	}
	link := filepath.Join(dir, dep, mnt.unit)
	_ = m.s.FS().Remove(link)
	return m.s.FS().Symlink(filepath.Join("..", mnt.unit), link)
}

func typeLine(fsType string) string {
	if fsType == "" {
		return ""
	}
	return "Type=" + fsType + "\n"
}

// systemdEscapePath is 'systemd-escape --path': the unit name of a path.
func systemdEscapePath(path string) string {
	p := strings.Trim(path, "/")
	if p == "" {
		return "-"
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '/':
			b.WriteByte('-')
		case c == '.' && (i == 0 || p[i-1] == '/'):
			fmt.Fprintf(&b, `\x%02x`, c)
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '_', c == '.':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

// configScriptText is the configuration script of the installation, run inside the installed system. Every name
// in it passed the configuration's checks (no white space or quotes).
func configScriptText(mounts []adoptedMount, binds, enable, ifShipped []string, timeout uint, overlaySums string) string {
	var b strings.Builder
	b.WriteString(`#!/bin/sh
# Written by elemental3ctl migrate prepare. Runs inside the installed system after the installation.
set -ex
`)
	// the copies of the overlay's files, checked before anything here uses them: a copy that does not match fails
	// the installation (sha256sum names it), which install then does again
	fmt.Fprintf(&b, `cd /
echo '%[1]s  %[2]s' | sha256sum -c --quiet -
sha256sum -c --quiet --strict %[2]s
`, overlaySums, strings.TrimPrefix(overlaySumsFile, "/"))
	var dirs []string
	for _, mnt := range mounts {
		dirs = append(dirs, mnt.where)
	}
	dirs = append(dirs, binds...)
	fmt.Fprintf(&b, "mkdir -p %s\n", strings.Join(dirs, " "))
	fmt.Fprintf(&b, "cat %s/fstab.add >> /etc/fstab\n", OverlayEtcDir)
	b.WriteString(`chmod 444 /etc/machine-id
chmod 644 /etc/hostname
if [ -f /etc/hosts ]; then chmod 644 /etc/hosts; fi
for d in /root/.ssh /etc/ssh /etc/NetworkManager; do
    if [ -e "$d" ]; then chown -R root:root "$d"; fi
done
if [ -d /root/.ssh ]; then chmod 700 /root/.ssh; fi
chmod 600 /etc/ssh/ssh_host_*_key /etc/NetworkManager/system-connections/* 2>/dev/null || true
`)
	if len(enable) > 0 {
		fmt.Fprintf(&b, "systemctl enable %s\n", strings.Join(enable, " "))
	}
	for _, u := range ifShipped {
		fmt.Fprintf(&b, "if [ -f /usr/lib/systemd/system/%[1]s ] || [ -f /etc/systemd/system/%[1]s ]; then systemctl enable %[1]s; fi\n", u)
	}
	fmt.Fprintf(&b, `for f in %s/*; do
    if [ -f "$f" ] && [ -x "$f" ]; then "$f"; fi
done
`, PostInstallDir)
	if timeout > 0 {
		fmt.Fprintf(&b, "grub2-editenv /boot/grubenv set timeout=%d\n", timeout)
	}
	return b.String()
}

// runHook runs the prepare hook with the overlay and the old root as arguments; its environment says where
// everything else is. A failure stops prepare.
func (m *Manager) runHook(overlay, disk string) error {
	hook := m.cfg.PrepareHook
	info, err := m.s.FS().Stat(hook)
	switch {
	case err != nil:
		return fmt.Errorf("the prepare hook '%s' cannot be run: %w", hook, err)
	case !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0:
		return fmt.Errorf("the prepare hook '%s' is not an executable file", hook)
	}
	env := append([]string{
		HookEnvOverlay + "=" + overlay,
		HookEnvOldRoot + "=/",
		HookEnvStateDir + "=" + m.cfg.StateDir,
		HookEnvDescription + "=" + m.descriptionPath(),
		HookEnvCmdline + "=" + m.cmdlinePath(),
		HookEnvPostInstall + "=" + filepath.Join(overlay, PostInstallDir),
		HookEnvDisk + "=" + disk,
	}, os.Environ()...)
	m.s.Logger().Info("running the prepare hook %s", hook)
	out, err := m.s.Runner().RunEnv(hook, env, overlay, "/")
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			m.s.Logger().Info("prepare hook: %s", line)
		}
	}
	if err != nil {
		detail := lastLine(string(out))
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			detail = lastLine(string(exitErr.Stderr))
		}
		if detail != "" {
			return fmt.Errorf("the prepare hook '%s' failed: %w: %s", hook, err, detail)
		}
		return fmt.Errorf("the prepare hook '%s' failed: %w", hook, err)
	}
	return nil
}

func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
