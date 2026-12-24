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

package bootloader

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"github.com/joho/godotenv"

	"github.com/suse/elemental/v3/pkg/rsync"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/platform"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const grubImg = "grub.efi"

var _ Bootloader = (*Grub)(nil)

type Grub struct {
	s         *sys.System
	freeSpace FreeSpaceFunc
	// syncer makes what was written on the ESP durable; nil calls the kernel.
	syncer Syncer
	// step, if not nil, is called before each step of a write to the ESP; an error stops the write there.
	step func(name string) error
}

type grubBootEntry struct {
	Linux       string
	Initrd      string
	CmdLine     string
	DisplayName string
	ID          string
}

type Option func(*Grub)

func NewGrub(s *sys.System, opts ...Option) *Grub {
	g := &Grub{s: s, freeSpace: statfsFreeSpace(s.FS())}

	for _, opt := range opts {
		opt(g)
	}

	return g
}

const (
	OsReleasePath  = "/etc/os-release"
	Initrd         = "initrd"
	DefaultBootID  = "active"
	RecoveryBootID = "recovery"

	liveBootPath       = "/boot"
	grubEnvFile        = "grubenv"
	nextEntryVar       = "next_entry"
	netbootDisplayName = "Elemental"
)

//go:embed grubtemplates/grub.cfg
var grubCfg []byte

//go:embed grubtemplates/grub_live_efi.cfg
var grubLiveEFICfg []byte

//go:embed grubtemplates/grub_live.cfg
var grubLiveCfg []byte

//go:embed grubtemplates/grub_netboot.cfg
var grubNetbootCfg []byte

// InstallNetboot installs the necessary netboot bootloaders onto the generated ISO
func (g *Grub) InstallNetboot(i InstallCtx) error {
	g.s.Logger().Info("Preparing GRUB bootloader for netboot")

	entry, err := g.installNetbootKernelInitrd(i.RootDir, i.Target)
	if err != nil {
		return fmt.Errorf("installing netboot kernel+initrd: %w", err)
	}

	entry.CmdLine = i.KernelCmdline
	entry.DisplayName = netbootDisplayName

	efiEntryDir := filepath.Join(i.Target, "EFI", "BOOT")
	err = g.installNetbootEFIEntry(i.RootDir, efiEntryDir, grubNetbootCfg, entry)
	if err != nil {
		return fmt.Errorf("installing EFI apps: %w", err)
	}

	err = g.writeGrubConfig(filepath.Join(i.Target, liveBootPath, "grub2"), grubNetbootCfg, entry)
	if err != nil {
		return fmt.Errorf("failed writing grub config file: %w", err)
	}

	return nil
}

// InstallLive installs the live bootloader to the specified target.
func (g *Grub) InstallLive(i InstallCtx) error {
	g.s.Logger().Info("Preparing GRUB bootloader for live media")

	err := g.installGrub(i.RootDir, filepath.Join(i.Target, liveBootPath))
	if err != nil {
		return fmt.Errorf("installing grub config: %w", err)
	}

	entry, err := g.installKernelInitrd(i.RootDir, i.Target, liveBootPath)
	if err != nil {
		return fmt.Errorf("installing kernel+initrd: %w", err)
	}
	entry.CmdLine = i.KernelCmdline

	err = g.writeGrubConfig(filepath.Join(i.Target, liveBootPath, "grub2"), grubLiveCfg, entry)
	if err != nil {
		return fmt.Errorf("failed writing grub config file: %w", err)
	}

	// update cmdline variable in /boot/grubenv
	grubEnvPath := filepath.Join(i.Target, liveBootPath, grubEnvFile)
	_, err = g.s.Runner().Run("grub2-editenv", grubEnvPath, "set", fmt.Sprintf("cmdline=%s", i.KernelCmdline))
	if err != nil {
		return fmt.Errorf("failed setting kernel command line for grub: %w", err)
	}

	randomID, err := g.generateIDFile(filepath.Join(i.Target, liveBootPath))
	if err != nil {
		return fmt.Errorf("failed creating identifier file for the bootloader: %w", err)
	}

	efiEntryDir := filepath.Join(i.Target, "EFI", "BOOT")
	data := map[string]string{"IDFile": filepath.Join(liveBootPath, randomID)}
	err = g.installEFIEntry(i.RootDir, efiEntryDir, grubLiveEFICfg, data)
	if err != nil {
		return fmt.Errorf("installing elemental EFI apps: %w", err)
	}

	return nil
}

// Install installs the bootloader to the specified root.
func (g *Grub) Install(i InstallCtx) error {
	// Somebody may have chosen what the next boot starts; read it before the environment block is touched.
	nextEntrySet := g.nextEntrySet(i.Target)

	// Nothing is written before it is known that the boot files of the new snapshot fit next to those of the
	// snapshots that can still be booted.
	bootFiles, unused, err := g.checkSnapshotBootFiles(i.RootDir, i.Target, i.InitrdExtensions...)
	if err != nil {
		return fmt.Errorf("installing kernel+initrd: %w", err)
	}

	// Nor before it is known that a trial boot can fall back.
	if i.Trial != nil {
		if err = g.checkTrial(i); err != nil {
			return fmt.Errorf("preparing the trial boot: %w", err)
		}
	}

	err = g.installElementalEFI(i.RootDir, i.Target, i.ESPLabel)
	if err != nil {
		return fmt.Errorf("installing elemental EFI apps: %w", err)
	}

	err = g.installGrub(i.RootDir, i.Target)
	if err != nil {
		return fmt.Errorf("installing grub config: %w", err)
	}

	entry, err := g.installSnapshotBootFiles(bootFiles, unused)
	if err != nil {
		return fmt.Errorf("installing kernel+initrd: %w", err)
	}

	displayName := entry.DisplayName
	entry.ID = i.EntryID
	entry.CmdLine = i.KernelCmdline
	entries := []*grubBootEntry{&entry}

	// append default entry, or on a trial the trial entry: the default entry stays on the fallback then
	entry.DisplayName = fmt.Sprintf("%s (%s)", displayName, i.EntryID)
	if i.Trial != nil {
		entries = append(entries, trialEntry(entry, displayName, i.Trial.RootWait))
	} else {
		defaultEntry := grubBootEntry{
			Linux:       entry.Linux,
			Initrd:      entry.Initrd,
			DisplayName: displayName,
			CmdLine:     entry.CmdLine,
			ID:          DefaultBootID,
		}
		entries = append(entries, &defaultEntry)
	}

	if i.RecKernelCmdline != "" {
		recoveryEntry := grubBootEntry{
			Linux:       entry.Linux,
			Initrd:      entry.Initrd,
			DisplayName: fmt.Sprintf("%s (%s)", displayName, RecoveryBootID),
			CmdLine:     i.RecKernelCmdline,
			ID:          RecoveryBootID,
		}
		entries = append(entries, &recoveryEntry)
	}

	// The EFI applications, grub's files and the new kernel and initrd are on stable storage before an entry names
	// them: the ESP has no journal, and its write-back order is not the order of the writes.
	if err = g.syncESP(i.Target); err != nil {
		return err
	}

	err = g.updateBootEntries(i.Target, entries...)
	if err != nil {
		return fmt.Errorf("updating boot entries: %w", err)
	}

	if i.Trial != nil {
		err = g.setNextEntry(i.Target, TrialBootID)
		if err != nil {
			return fmt.Errorf("setting the entry of the next boot: %w", err)
		}
		return g.syncESP(i.Target)
	}

	if i.SkipMenuOnce && !nextEntrySet {
		err = g.skipMenuOnce(i.Target)
		if err != nil {
			return fmt.Errorf("setting the entry of the next boot: %w", err)
		}
	}

	return g.syncESP(i.Target)
}

// syncESP makes the entries and the environment block written on the ESP durable.
func (g *Grub) syncESP(espDir string) error {
	if err := g.sync(espDir); err != nil {
		return fmt.Errorf("syncing the ESP: %w", err)
	}
	return nil
}

// SaveBootEntries records the environment block of the given ESP (the list of entries, the entry of the next boot) and
// every file of its loader/entries directory, and returns a function that puts them back as they were: files the
// recorded state had are written back byte for byte, files it did not have are removed. Kernels and initrds are not
// recorded: they are never rewritten in place, so an entry that is put back names the files it named before, and
// these still exist. The kernels and initrds that only the removed entries named are removed as well. EFI
// applications are not recorded.
func (g *Grub) SaveBootEntries(espDir string) (func() error, error) {
	grubEnvPath := filepath.Join(espDir, grubEnvFile)
	entriesDir := filepath.Join(espDir, "loader", "entries")

	grubEnv, err := g.s.FS().ReadFile(grubEnvPath)
	hadGrubEnv := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading '%s': %w", grubEnvPath, err)
	}

	saved := map[string][]byte{}
	names, err := g.entryFiles(entriesDir)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		data, err := g.s.FS().ReadFile(filepath.Join(entriesDir, name))
		if err != nil {
			return nil, fmt.Errorf("reading boot entry '%s': %w", name, err)
		}
		saved[name] = data
	}

	restore := func() error {
		g.s.Logger().Info("Restoring the boot entries of %s", espDir)
		var errs error
		// What the entries load now, before they are put back: the boot files written since they were saved.
		written := g.bootFileDirs(espDir)
		// The entries first, then the block that lists them, then what the block no longer lists: the boot loader
		// finds every entry its block names at each step.
		if len(saved) > 0 {
			if err := vfs.MkdirAll(g.s.FS(), entriesDir, vfs.DirPerm); err != nil {
				return fmt.Errorf("creating '%s': %w", entriesDir, err)
			}
		}
		for name, data := range saved {
			if err := g.writeESPFile(filepath.Join(entriesDir, name), data); err != nil {
				errs = errors.Join(errs, fmt.Errorf("restoring boot entry '%s': %w", name, err))
			}
		}
		if hadGrubEnv {
			if err := g.writeESPFile(grubEnvPath, grubEnv); err != nil {
				errs = errors.Join(errs, fmt.Errorf("restoring '%s': %w", grubEnvPath, err))
			}
		} else if err := g.s.FS().Remove(grubEnvPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = errors.Join(errs, fmt.Errorf("removing '%s': %w", grubEnvPath, err))
		}
		current, err := g.entryFiles(entriesDir)
		if err != nil {
			return errors.Join(errs, err)
		}
		for _, name := range current {
			if _, ok := saved[name]; ok {
				continue
			}
			if err := g.s.FS().Remove(filepath.Join(entriesDir, name)); err != nil {
				errs = errors.Join(errs, fmt.Errorf("removing boot entry '%s': %w", name, err))
			}
		}
		if errs != nil {
			// Keep every boot file while an entry may still name it.
			return errs
		}
		// The entries are back as they were; files left over are harmless and go with the next prune.
		if err := g.removeUnusedBootFiles(espDir, written); err != nil {
			g.s.Logger().Warn("Could not remove the boot files of the restored installation: %v", err)
		}
		return nil
	}
	return restore, nil
}

// bootFileDirs returns the kernel directories the boot entries of espDir load files from. If an entry cannot be
// read it returns none: nothing is removed then.
func (g *Grub) bootFileDirs(espDir string) []string {
	files, err := g.entryBootFiles(espDir)
	if err != nil {
		g.s.Logger().Warn("Could not read which boot files the entries load: %v", err)
		return nil
	}
	return kernelDirs(espDir, files)
}

// entryFiles lists the files of the given boot entries directory; a missing directory has none.
func (g *Grub) entryFiles(entriesDir string) ([]string, error) {
	dirEntries, err := g.s.FS().ReadDir(entriesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading '%s': %w", entriesDir, err)
	}
	var names []string
	for _, e := range dirEntries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// nextEntrySet tells whether the environment block of the given ESP names an entry for the next boot.
func (g *Grub) nextEntrySet(espDir string) bool {
	grubEnvPath := filepath.Join(espDir, grubEnvFile)
	if ok, _ := vfs.Exists(g.s.FS(), grubEnvPath); !ok {
		return false
	}
	grubEnv, err := g.readGrubEnv(grubEnvPath)
	if err != nil {
		// Unknown: do not overwrite what may be there.
		return true
	}
	return grubEnv[nextEntryVar] != ""
}

// skipMenuOnce names the default entry as the entry of the next boot. The boot loader configuration starts such an
// entry without the menu wait and clears the variable, so that this applies to one boot only.
func (g *Grub) skipMenuOnce(espDir string) error {
	g.s.Logger().Info("Next boot starts the '%s' entry without the boot menu wait", DefaultBootID)
	return g.editGrubEnv(filepath.Join(espDir, grubEnvFile), "set", fmt.Sprintf("%s=%s", nextEntryVar, DefaultBootID))
}

// Prune prunes old boot entries and artifacts not in the passed in keepSnapshotIDs.
func (g Grub) Prune(rootPath, espDir string, keepSnapshotIDs []int) (err error) {
	g.s.Logger().Info("Pruning old boot artifacts in %s", espDir)

	grubEnvPath := filepath.Join(espDir, grubEnvFile)
	grubEnv, err := g.readGrubEnv(grubEnvPath)
	if err != nil {
		return fmt.Errorf("reading grubenv: %w", err)
	}

	toDelete := []string{}
	activeEntries := []string{}
	hasRecovery := false
	hasDefault := false
	hasTrial := false

	// While a trial boot is set up, the snapshot it tries and the one it falls back to stay bootable.
	if slices.Contains(strings.Fields(grubEnv["entries"]), TrialBootID) {
		keepSnapshotIDs = append(slices.Clone(keepSnapshotIDs), g.entrySnapshots(espDir)...)
	}

	for _, entry := range strings.Fields(grubEnv["entries"]) {
		if entry == DefaultBootID {
			hasDefault = true
			continue
		}
		if entry == RecoveryBootID {
			hasRecovery = true
			continue
		}
		if entry == TrialBootID {
			hasTrial = true
			continue
		}

		snapshotID, err := strconv.Atoi(entry)
		if err != nil {
			g.s.Logger().Warn("Failed parsing snapshot ID '%s': %s", entry, err.Error())
			continue
		}

		if slices.Contains(keepSnapshotIDs, snapshotID) {
			activeEntries = append(activeEntries, entry)
			continue
		}

		toDelete = append(toDelete, entry)
	}

	// The kernel directories of the removed entries are checked too: the OS ID may have changed since they were
	// installed.
	named, err := g.entryBootFiles(espDir)
	if err != nil {
		return err
	}

	slices.Reverse(activeEntries)
	if hasDefault {
		activeEntries = append([]string{DefaultBootID}, activeEntries...)
	}
	if hasRecovery {
		activeEntries = append(activeEntries, RecoveryBootID)
	}
	if hasTrial {
		activeEntries = append(activeEntries, TrialBootID)
	}

	// update entries variable in /boot/grubenv, then remove the files the list no longer names: the boot loader
	// finds every entry the list names at each step
	err = g.editGrubEnv(grubEnvPath, "set", fmt.Sprintf("entries=%s", strings.Join(activeEntries, " ")))
	if err != nil {
		return fmt.Errorf("failed saving %s: %w", grubEnvPath, err)
	}

	entriesDir := filepath.Join(espDir, "loader", "entries")
	for _, entry := range toDelete {
		err = g.s.FS().Remove(filepath.Join(entriesDir, entry))
		if err != nil {
			g.s.Logger().Warn("failed removing '%s'", entry)
			return err
		}
	}

	return g.pruneBootFiles(rootPath, espDir, kernelDirs(espDir, named))
}

// pruneBootFiles removes the kernels and initrds no boot entry names from the kernel directories of the OS of
// rootPath and from the given ones. A directory no entry names a file in is removed as a whole.
func (g Grub) pruneBootFiles(rootPath, espDir string, dirs []string) error {
	osVars, err := vfs.LoadEnvFile(g.s.FS(), filepath.Join(rootPath, OsReleasePath))
	if err != nil {
		return fmt.Errorf("loading %s vars: %w", OsReleasePath, err)
	}

	var (
		ok   bool
		osID string
	)
	if osID, ok = osVars["ID"]; !ok {
		return fmt.Errorf("%s ID not set", OsReleasePath)
	}

	osDirs, err := g.osKernelDirs(espDir, osID)
	if err != nil {
		return err
	}
	for _, dir := range osDirs {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}

	return g.removeUnusedBootFiles(espDir, dirs)
}

func (g Grub) generateIDFile(targetDir string) (string, error) {
	bytes := make([]byte, 4)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed generating random boot identifier: %w", err)
	}
	randomID := hex.EncodeToString(bytes)

	idFile := filepath.Join(targetDir, randomID)
	err := g.s.FS().WriteFile(idFile, []byte(randomID), vfs.FilePerm)
	if err != nil {
		return "", fmt.Errorf("failed writing file '%s': %w", idFile, err)
	}
	return randomID, nil
}

func (g Grub) writeGrubConfig(targetDir string, cfgTemplate []byte, data any) error {
	err := vfs.MkdirAll(g.s.FS(), targetDir, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("failed creating grub target directory %s: %w", targetDir, err)
	}

	gCfg := filepath.Join(targetDir, "grub.cfg")
	f, err := g.s.FS().Create(gCfg)
	if err != nil {
		return fmt.Errorf("failed creating bootloader config file %s: %w", gCfg, err)
	}

	gcfg := template.New("grub")
	gcfg = template.Must(gcfg.Parse(string(cfgTemplate)))
	err = gcfg.Execute(f, data)
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("failed rendering bootloader config file: %w", err)
	}

	err = f.Close()
	if err != nil {
		return fmt.Errorf("failed closing bootloader config file %s: %w", gCfg, err)
	}
	return nil
}

// renderGrubConfig renders a grub.cfg template.
func renderGrubConfig(cfgTemplate []byte, data any) ([]byte, error) {
	var buf bytes.Buffer
	gcfg := template.New("grub")
	gcfg = template.Must(gcfg.Parse(string(cfgTemplate)))
	if err := gcfg.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("failed rendering bootloader config file: %w", err)
	}
	return buf.Bytes(), nil
}

// installElementalEFI installs the efi applications (shim, MokManager, grub.efi) and grub.cfg into the ESP, in the
// fallback path EFI/BOOT and in EFI/ELEMENTAL, as described in espfiles.go: a file that has the content already is
// not written, and the two directories are updated one after the other.
func (g *Grub) installElementalEFI(rootPath, espDir, espLabel string) error {
	g.s.Logger().Info("Installing EFI applications")

	cfg, err := renderGrubConfig(grubCfg, map[string]string{"Label": espLabel})
	if err != nil {
		return err
	}
	srcDir := filepath.Join(rootPath, "usr", "share", "efi", grubArch(g.s.Platform().Arch))
	bootSrc, bootTarget := defaultEfiBootFileName(g.s.Platform())
	files := efiAppFiles(srcDir, bootSrc, bootTarget, bootFiles(g.s.Platform().Arch), cfg)

	for _, efiEntry := range efiDirs {
		targetDir := filepath.Join(espDir, "EFI", efiEntry)
		if err = g.updateEFIDir(targetDir, files); err != nil {
			return fmt.Errorf("failed setting '%s' EFI entry: %w", efiEntry, err)
		}
	}

	return nil
}

// installNetbootEFIEntry installs the efi applications (shim, MokManager, grub.efi) and grub.cfg to the given path,
// sourcing them from the EFI/BOOT directory of an already built live media tree.
func (g *Grub) installNetbootEFIEntry(rootPath, targetDir string, grubTmpl []byte, data any) error {
	srcDir := filepath.Join(rootPath, "EFI", "BOOT")
	_, bootFile := defaultEfiBootFileName(g.s.Platform())
	return g.copyEFIEntry(srcDir, targetDir, bootFile, bootFile, grubTmpl, data)
}

// installEFIEntry installs the efi applications (shim, MokManager, grub.efi) and grub.cfg to the given path,
// sourcing them from the OS root tree.
func (g *Grub) installEFIEntry(rootPath, targetDir string, grubTmpl []byte, data any) error {
	srcDir := filepath.Join(rootPath, "usr", "share", "efi", grubArch(g.s.Platform().Arch))
	bootSrc, bootTarget := defaultEfiBootFileName(g.s.Platform())
	return g.copyEFIEntry(srcDir, targetDir, bootSrc, bootTarget, grubTmpl, data)
}

// copyEFIEntry copies the platform boot files and the default EFI boot application (bootSrc, stored as bootTarget)
// from srcDir into targetDir and renders the grub config there.
func (g *Grub) copyEFIEntry(srcDir, targetDir, bootSrc, bootTarget string, grubTmpl []byte, data any) error {
	g.s.Logger().Info("Copying EFI artifacts at %s", targetDir)

	err := vfs.MkdirAll(g.s.FS(), targetDir, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating dir '%s': %w", targetDir, err)
	}

	for _, name := range bootFiles(g.s.Platform().Arch) {
		src := filepath.Join(srcDir, name)
		target := filepath.Join(targetDir, name)
		err = vfs.CopyFile(g.s.FS(), src, target)
		if err != nil {
			return fmt.Errorf("copying file '%s': %w", src, err)
		}
	}

	err = vfs.CopyFile(g.s.FS(), filepath.Join(srcDir, bootSrc), filepath.Join(targetDir, bootTarget))
	if err != nil {
		return fmt.Errorf("copying file '%s': %w", bootSrc, err)
	}

	err = g.writeGrubConfig(targetDir, grubTmpl, data)
	if err != nil {
		return fmt.Errorf("failed writing EFI grub config file: %w", err)
	}

	return nil
}

func grubArch(arch string) string {
	switch arch {
	case platform.ArchArm64:
		return platform.ArchAarch64
	default:
		return arch
	}
}

func bootFiles(arch string) []string {
	switch arch {
	case platform.ArchRiscv64:
		return []string{grubImg}
	default:
		return []string{grubImg, "MokManager.efi"}
	}

}

// defaultEfiBootFileName returns the default src/target efi application name for the provided platform:
// * x86_64: bootx64.efi
// * aarch64: bootaa64.efi
// * riscv64: bootriscv64.efi
// defaults to x86_64.
func defaultEfiBootFileName(p *platform.Platform) (string, string) {
	const shimEfi = "shim.efi"

	switch p.Arch {
	case platform.ArchAarch64:
		return shimEfi, "bootaa64.efi"
	case platform.ArchArm64:
		return shimEfi, "bootaa64.efi"
	case platform.ArchRiscv64:
		// shim does not exist yet on riscv64
		return grubImg, "bootriscv64.efi"
	default:
		return shimEfi, "bootx64.efi"
	}
}

// installGrub installs grub themes and configs to $ESP/grub2
func (g *Grub) installGrub(rootPath, espDir string) error {
	g.s.Logger().Info("Syncing grub2 directory to ESP...")

	target := filepath.Join(espDir, "grub2")
	err := vfs.MkdirAll(g.s.FS(), target, vfs.DirPerm)
	if err != nil {
		return err
	}

	// Since we are copying to a vfat filesystem we have to skip symlinks.
	r := rsync.NewRsync(g.s, rsync.WithFlags("--archive", "--recursive", "--no-links"))

	err = r.SyncData(filepath.Join(rootPath, "/usr/share/grub2"), target)
	if err != nil {
		return fmt.Errorf("syncing grub files: %w", err)
	}

	return nil
}

// readIDAndName parses OS ID and OS name from os-relese file. Returns error of no OS ID is found.
func (g *Grub) readIDAndName(rootPath string) (osID string, displayName string, err error) {
	g.s.Logger().Info("Reading OS Release")

	osVars, err := vfs.LoadEnvFile(g.s.FS(), filepath.Join(rootPath, OsReleasePath))
	if err != nil {
		return "", "", fmt.Errorf("loading %s vars: %w", OsReleasePath, err)
	}

	var ok bool
	if osID, ok = osVars["ID"]; !ok {
		return "", "", fmt.Errorf("%s ID not set", OsReleasePath)
	}

	displayName, ok = osVars["PRETTY_NAME"]
	if !ok {
		displayName, ok = osVars["VARIANT"]
		if !ok {
			displayName = osVars["NAME"]
		}
	}
	return osID, displayName, nil
}

// installKernelInitrd copies the kernel and initrd to the given ESP path.
//
// This function takes a rootPath to find and copy kernel and initrd from there. The espDir parameter
// is the target path where artifacts will be copied to. The subfolder specifies the location under espDir
// where artifacts will be copied (mostly used on live images to specify a "boot" folder). The snapshotID parameter
// is an identifier of the non default generated grubBootEntry. Finally kernelCmdline provides the kernel arguments
// for the generated grubBootEntries.
//
// Returns a grubBootEntry list with two items, one defined as a default entry and another one identified with the provided ID.
func (g *Grub) installKernelInitrd(rootPath, espDir, subfolder string, extensions ...string) (grubBootEntry, error) {
	g.s.Logger().Info("Installing kernel/initrd")
	entry := grubBootEntry{}

	osID, displayName, err := g.readIDAndName(rootPath)
	if err != nil {
		return entry, fmt.Errorf("failed parsing OS release: %w", err)
	}

	kernel, kernelVersion, err := vfs.FindKernel(g.s.FS(), rootPath)
	if err != nil {
		return entry, fmt.Errorf("finding kernel: %w", err)
	}

	targetDir := filepath.Join(espDir, subfolder, osID, kernelVersion)
	err = vfs.MkdirAll(g.s.FS(), targetDir, vfs.DirPerm)
	if err != nil {
		return entry, fmt.Errorf("creating kernel dir '%s': %w", targetDir, err)
	}

	err = vfs.CopyFile(g.s.FS(), kernel, targetDir)
	if err != nil {
		return entry, fmt.Errorf("copying kernel '%s': %w", kernel, err)
	}

	// Copy kernel .hmac in order to enable FIPS.
	kernelHmac, err := vfs.FindKernelHmac(g.s.FS(), kernel)
	if err != nil {
		return entry, fmt.Errorf("finding kernel hmac '%s': %w", kernel, err)
	}

	err = vfs.CopyFile(g.s.FS(), kernelHmac, targetDir)
	if err != nil {
		return entry, fmt.Errorf("copying kernel hmac '%s': %w", kernelHmac, err)
	}

	initrdPath, err := g.findInitrd(kernel)
	if err != nil {
		return entry, fmt.Errorf("finding initrd path: %w", err)
	}

	g.s.Logger().Debug("Concatenating extensions %v and initrd %q", extensions, initrdPath)
	err = vfs.ConcatFiles(g.s.FS(), append(extensions, initrdPath), filepath.Join(targetDir, Initrd))
	if err != nil {
		return entry, fmt.Errorf("copying initrd '%s': %w", initrdPath, err)
	}
	entry.Linux = filepath.Join("/", subfolder, osID, kernelVersion, filepath.Base(kernel))
	entry.Initrd = filepath.Join("/", subfolder, osID, kernelVersion, Initrd)
	entry.DisplayName = displayName

	return entry, nil
}

// installNetbootKernelInitrd copies the kernel and initrd from the media to the boot folder of a target.
//
// While installKernelInitrd looks at the OS root, this function uses a LiveMedia tree created by InstallLive. Files are
// found then copied world readable to make them work with HTTP.
//
// Returns a grubBootEntry with Kernel and Initrd paths relative to root of target.
func (g *Grub) installNetbootKernelInitrd(rootPath, target string) (grubBootEntry, error) {
	g.s.Logger().Info("Installing kernel/initrd")
	entry := grubBootEntry{}

	targetDir := filepath.Join(target, liveBootPath)
	err := vfs.MkdirAll(g.s.FS(), targetDir, vfs.DirPerm)
	if err != nil {
		return entry, fmt.Errorf("creating netboot target dir: %w", err)
	}

	kernelPath, err := vfs.FindFile(g.s.FS(), rootPath, vfs.KernelPatterns(filepath.Join(liveBootPath, "*/*"))...)
	if err != nil {
		return entry, fmt.Errorf("finding kernel: %w", err)
	}

	kernelTarget := filepath.Join(targetDir, "vmlinuz")
	err = vfs.CopyFile(g.s.FS(), kernelPath, kernelTarget)
	if err != nil {
		return entry, fmt.Errorf("copying kernel '%s': %w", kernelPath, err)
	}

	initrdPath, err := g.findInitrd(kernelPath)
	if err != nil {
		return entry, fmt.Errorf("finding initrd path: %w", err)
	}

	initrdTarget := filepath.Join(targetDir, Initrd)
	err = vfs.CopyFile(g.s.FS(), initrdPath, initrdTarget)
	if err != nil {
		return entry, fmt.Errorf("copying initrd '%s': %w", initrdPath, err)
	}

	for _, file := range []string{kernelTarget, initrdTarget} {
		err = g.s.FS().Chmod(file, 0o644)
		if err != nil {
			return entry, fmt.Errorf("setting permissions for '%s': %w", file, err)
		}
	}

	entry.Linux = filepath.Join("/", liveBootPath, "vmlinuz")
	entry.Initrd = filepath.Join("/", liveBootPath, Initrd)

	return entry, nil
}

// findInitrd returns the initrd sitting next to the given kernel file
func (g *Grub) findInitrd(kernel string) (string, error) {
	initrd := filepath.Join(filepath.Dir(kernel), Initrd)
	if exists, _ := vfs.Exists(g.s.FS(), initrd); !exists {
		return "", fmt.Errorf("initrd not found")
	}
	return initrd, nil
}

func (g *Grub) readGrubEnv(path string) (map[string]string, error) {
	stdOut, err := g.s.Runner().Run("grub2-editenv", path, "list")
	if err != nil {
		return nil, fmt.Errorf("reading grubenv '%s': %w", path, editenvError([]string{path, "list"}, stdOut, err))
	}

	val, err := godotenv.UnmarshalBytes(stdOut)
	if err != nil {
		return nil, fmt.Errorf("unmarshalling '%s': %w", path, err)
	}

	return val, nil
}

func (g *Grub) updateBootEntries(espDir string, newEntries ...*grubBootEntry) error {
	grubEnvPath := filepath.Join(espDir, grubEnvFile)
	activeEntries := []string{}
	hasRecovery := false
	hasDefault := false
	hasTrial := false

	// Read current entries
	if ok, _ := vfs.Exists(g.s.FS(), grubEnvPath); ok {
		grubEnv, err := g.readGrubEnv(grubEnvPath)
		if err != nil {
			return fmt.Errorf("loading grubenv '%s': %w", grubEnvPath, err)
		}

		for _, entry := range strings.Fields(grubEnv["entries"]) {
			if entry == DefaultBootID {
				hasDefault = true
				continue
			}
			if entry == RecoveryBootID {
				hasRecovery = true
				continue
			}
			if entry == TrialBootID {
				hasTrial = true
				continue
			}

			activeEntries = append(activeEntries, entry)
		}
	}

	err := vfs.MkdirAll(g.s.FS(), filepath.Join(espDir, "loader", "entries"), vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating loader dir: %w", err)
	}

	// create boot entries
	added := false
	for _, entry := range newEntries {
		// do not update recovery entry if already exists
		if entry.ID == RecoveryBootID && hasRecovery {
			continue
		}

		err = g.replaceBootEntry(espDir, entry)
		if err != nil {
			return err
		}

		if entry.ID == DefaultBootID {
			hasDefault = true
			continue
		}
		if entry.ID == TrialBootID {
			hasTrial = true
			continue
		}
		// listed already when an installation that was cut short after the list was written is run again
		if !slices.Contains(activeEntries, entry.ID) {
			activeEntries = append(activeEntries, entry.ID)
			added = true
		}
	}

	if added {
		slices.Reverse(activeEntries)
	}
	if hasDefault {
		activeEntries = append([]string{DefaultBootID}, activeEntries...)
	}
	if hasRecovery {
		activeEntries = append(activeEntries, RecoveryBootID)
	}
	// Last, so that the menu positions of the other entries do not change.
	if hasTrial {
		activeEntries = append(activeEntries, TrialBootID)
	}

	// update entries variable in /boot/grubenv
	return g.editGrubEnv(grubEnvPath, "set", fmt.Sprintf("entries=%s", strings.Join(activeEntries, " ")))
}
