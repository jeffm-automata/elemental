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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/fips"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// InstallFunc installs the deployment into the partitions it names, which exist already. The caller provides it:
// it is the tool's installation into existing partitions.
type InstallFunc func(d *deployment.Deployment) error

// InstallResult tells what install did.
type InstallResult struct {
	OSImage string `json:"osImage"`
	EFI     string `json:"efi"`
	System  string `json:"system"`
	// Resumed is true when an earlier attempt did not finish and the filesystems were made again first.
	Resumed bool `json:"resumed"`
}

// Deployment returns the deployment prepare described, installing the given OS image with the overlay, the
// configuration script and the kernel command line prepare wrote. Nothing is changed.
func (m *Manager) Deployment(osImage string) (*deployment.Deployment, error) {
	if osImage == "" {
		return nil, fmt.Errorf("the OS image to install is not given")
	}
	src, err := deployment.NewSrcFromURI(osImage)
	if err != nil {
		return nil, fmt.Errorf("parsing the OS image URI '%s': %w", osImage, err)
	}
	overlay, err := deployment.NewSrcFromURI("dir://" + m.overlayDir())
	if err != nil {
		return nil, err
	}
	data, err := m.s.FS().ReadFile(m.descriptionPath())
	if err != nil {
		return nil, fmt.Errorf("reading the description prepare wrote: %w", err)
	}
	d := deployment.DefaultDeployment()
	if err = yaml.Unmarshal(data, d); err != nil {
		return nil, fmt.Errorf("parsing '%s': %w", m.descriptionPath(), err)
	}
	cmdline, err := m.s.FS().ReadFile(m.cmdlinePath())
	if err != nil {
		return nil, fmt.Errorf("reading the kernel command line prepare wrote: %w", err)
	}
	d.SourceOS = src
	d.OverlayTree = overlay
	d.CfgScript = m.configScript()
	// the old system's boot loader chainloads the new one: no firmware boot entry is made
	d.Firmware.BootEntries = nil
	d.BootConfig.Bootloader = bootloader.BootGrub
	d.BootConfig.KernelCmdline = strings.TrimSpace(string(cmdline))
	if d.IsFipsEnabled() {
		d.BootConfig.KernelCmdline = fips.AppendCommandLine(d.BootConfig.KernelCmdline)
	}
	if err = d.Sanitize(m.s); err != nil {
		return nil, fmt.Errorf("the deployment prepare described is not valid: %w", err)
	}
	return d, nil
}

// Install installs the new system into the EFI and SYSTEM partitions, beside the old system, which stays the
// default and is not touched. An installation that failed or was interrupted is done again from scratch: the EFI
// and SYSTEM filesystems are made again first. The files prepare wrote are verified first; if one is damaged, or
// an earlier version of the tool prepared the host without recording them, the migration goes back to prepare.
func (m *Manager) Install(osImage string, install InstallFunc) (*InstallResult, error) {
	st, resume, err := m.installState()
	if err != nil {
		return nil, err
	}
	d, err := m.Deployment(osImage)
	if err != nil {
		return nil, err
	}
	f, err := m.Facts()
	if err != nil {
		return nil, err
	}
	if _, _, err = newPartitions(f); err != nil {
		return nil, err
	}
	// an earlier attempt that died on this boot left its mounts: they are released if they are the tool's own
	if err = m.releaseInstallMounts(st, f); err != nil {
		return nil, err
	}
	if f, err = m.Facts(); err != nil {
		return nil, err
	}
	efi, system, err := newPartitionsOf(f, StepInstall)
	if err != nil {
		return nil, err
	}
	// an installation made from files that did not verify is done again like an interrupted one
	redo := resume || st.Reinstall
	res := &InstallResult{OSImage: osImage, EFI: efi.Path, System: system.Path, Resumed: redo}

	// the directory below which the installation mounts, recorded before anything is mounted
	root, err := vfs.TempDir(m.s.FS(), "", installMountPrefix)
	if err != nil {
		return nil, fmt.Errorf("creating the directory of the installation's mounts: %w", err)
	}
	st.OSImage = osImage
	st.InstallMounts, st.InstallPID, st.InstallBootID = root, os.Getpid(), m.bootID()
	if err = m.begin(st, StepInstall); err != nil {
		return nil, err
	}
	if redo {
		m.logRedo(resume, efi.Path, system.Path)
		if err = m.makeFilesystems(efi.Path, system.Path); err != nil {
			return nil, m.failed(st, err)
		}
	}
	m.s.Logger().Info("installing %s into %s (EFI) and %s (SYSTEM); the old system stays the default", osImage, efi.Path, system.Path)
	if err = withTempDir(root, func() error { return install(d) }); err != nil {
		return nil, m.failed(st, fmt.Errorf("installing the new system: %w", err))
	}
	// the installation removed what it mounted and made below it; an empty directory goes
	if err = m.s.FS().Remove(root); err != nil {
		m.s.Logger().Warn("Could not remove %s: %v", root, err)
	}
	if err = m.flushDevices(efi.Path, system.Path); err != nil {
		return nil, m.failed(st, err)
	}
	st.InstallMounts, st.InstallPID, st.InstallBootID, st.Reinstall = "", 0, "", false
	if out, err := m.s.Runner().Run("lsblk", "-o", "NAME,SIZE,FSTYPE,LABEL,PARTLABEL,PARTUUID,MOUNTPOINTS", efi.Disk); err == nil {
		_ = m.s.FS().WriteFile(filepath.Join(m.manifestDir(), "lsblk-after-install.txt"), out, vfs.FilePerm)
	}
	if err = m.finish(st, PhaseInstalled); err != nil {
		return nil, err
	}
	m.s.Logger().Info("the new system is installed; the old system is still the default")
	return res, nil
}

// logRedo says why the filesystems of the new partitions are made again.
func (m *Manager) logRedo(resume bool, efi, system string) {
	if resume {
		m.s.Logger().Info("an earlier installation did not finish: making the filesystems of %s and %s again", efi, system)
		return
	}
	m.s.Logger().Info("an earlier installation was made from files that did not verify: making the filesystems of %s and %s again",
		efi, system)
}

// flushDevices flushes the caches of the new partitions' devices: the installation synced and unmounted their
// filesystems, and the phase says the new system is there only once it is on the devices.
func (m *Manager) flushDevices(devs ...string) error {
	for _, dev := range devs {
		if err := m.sync().SyncDevice(dev); err != nil {
			return fmt.Errorf("flushing %s: %w", dev, err)
		}
	}
	return nil
}

// installState returns the state install starts from and whether it resumes an interrupted install, or why it
// cannot run. The files prepare wrote are checked before they are used: damaged or unrecorded ones send the migration
// back to prepare (an interrupted install left the partitions to be made again).
func (m *Manager) installState() (*State, bool, error) {
	st, err := m.loadState(nil, StepInstall)
	if err != nil {
		return nil, false, err
	}
	resume := st.Pending == StepInstall
	switch {
	case st.Pending != "" && !resume:
		return nil, false, fmt.Errorf("the sub-step %s did not finish; run it first", st.Pending)
	case st.Phase != PhasePrepared:
		return nil, false, fmt.Errorf("the migration is in phase %s: install runs after prepare", st.Phase)
	}
	if kind := m.hostKind(); kind != HostElemental1 {
		return nil, false, fmt.Errorf("install runs on the old system; this host is %s", kind)
	}
	if _, err = m.verifyPrepared(); err != nil {
		return nil, false, m.redoPrepare(st, StepInstall, resume, err)
	}
	return st, resume, nil
}
