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

package bootloader

// Boot files of installed snapshots.
//
// Every boot entry of an installed system names the kernel and the initrd it loads. The files are written once,
// under names derived from their content, and never rewritten in place:
//
//	/<os ID>/<kernel version>-<kernel hash>/<kernel name>        the kernel, as found in the OS tree
//	/<os ID>/<kernel version>-<kernel hash>/.<kernel name>.hmac  its HMAC, next to it for the FIPS self check
//	/<os ID>/<kernel version>-<kernel hash>/initrd-<initrd hash> the initrd with its extensions
//
// A snapshot whose files are identical to those of another snapshot names the same files, so nothing is stored
// twice. A snapshot with a different initrd or kernel, even of the same kernel version, gets its own files, and
// the files the older entries name stay as they are. Files are removed only when no boot entry names them.
//
// The kernel keeps its name, and its HMAC sits next to it: the FIPS check of the initrd looks for
// '.<name of BOOT_IMAGE>.hmac' in the directory of BOOT_IMAGE. Each kernel has a directory of its own, named after
// its version, so that a directory per kernel is what earlier versions of this tool expect as well: those remove a
// directory below /<os ID> only if no boot entry names a kernel in it.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	// hashLen is the number of hex digits of the SHA-256 sum used in the names of boot files.
	hashLen = 16

	// espSpareBytes is the space kept free on the ESP besides the new boot files: the EFI applications, the GRUB
	// files and the entries are rewritten by an installation when they changed, each under a temporary name next to
	// the file it replaces (espfiles.go).
	espSpareBytes = 16 << 20

	// newFileSuffix marks a boot file that is being written. It is renamed to its final name once complete.
	newFileSuffix = ".new"

	mib = 1 << 20
)

// FreeSpaceFunc returns the space available to unprivileged writers on the file system holding path, and the size
// of its allocation unit, both in bytes.
type FreeSpaceFunc func(path string) (free uint64, blockSize uint64, err error)

// WithFreeSpace sets how the free space of the ESP is found. Meant for tests.
func WithFreeSpace(f FreeSpaceFunc) Option {
	return func(g *Grub) {
		g.freeSpace = f
	}
}

// bootFile is a file a boot entry loads: what it is made of in the OS tree and where it is stored on the ESP.
type bootFile struct {
	// sources are concatenated, in this order, into the file.
	sources []string
	// target is the path of the file in the ESP.
	target string
	size   int64
	sum    []byte
	// present tells that target exists with this content already.
	present bool
}

// snapshotBootFiles are the boot files of one installed snapshot and the entry that loads them.
type snapshotBootFiles struct {
	osID  string
	files []*bootFile
	entry grubBootEntry
}

// missingBytes is the space the files that are not on the ESP yet take, in allocation units of blockSize.
func (b snapshotBootFiles) missingBytes(blockSize uint64) uint64 {
	var total uint64
	for _, f := range b.files {
		if !f.present {
			total += roundUp(uint64(f.size), blockSize) //nolint:gosec // a file size is never negative
		}
	}
	return total
}

func (b snapshotBootFiles) targets() map[string]bool {
	targets := map[string]bool{}
	for _, f := range b.files {
		targets[f.target] = true
	}
	return targets
}

// planSnapshotBootFiles finds the kernel, its HMAC and the initrd of the OS tree at rootPath and works out under
// which names they are stored in espDir. It only reads.
func (g *Grub) planSnapshotBootFiles(rootPath, espDir string, extensions ...string) (snapshotBootFiles, error) {
	plan := snapshotBootFiles{}

	osID, displayName, err := g.readIDAndName(rootPath)
	if err != nil {
		return plan, fmt.Errorf("failed parsing OS release: %w", err)
	}

	kernel, kernelVersion, err := vfs.FindKernel(g.s.FS(), rootPath)
	if err != nil {
		return plan, fmt.Errorf("finding kernel: %w", err)
	}

	// Copy kernel .hmac in order to enable FIPS.
	kernelHmac, err := vfs.FindKernelHmac(g.s.FS(), kernel)
	if err != nil {
		return plan, fmt.Errorf("finding kernel hmac '%s': %w", kernel, err)
	}

	initrdPath, err := g.findInitrd(kernel)
	if err != nil {
		return plan, fmt.Errorf("finding initrd path: %w", err)
	}

	kernelFile := &bootFile{sources: []string{kernel}}
	hmacFile := &bootFile{sources: []string{kernelHmac}}
	initrdFile := &bootFile{sources: append(slices.Clone(extensions), initrdPath)}
	for _, f := range []*bootFile{kernelFile, hmacFile, initrdFile} {
		f.sum, f.size, err = g.sumFiles(f.sources...)
		if err != nil {
			return plan, err
		}
	}

	// The kernel directory is named after the kernel and its HMAC, which belong together.
	kernelSum := sha256.Sum256(append(slices.Clone(kernelFile.sum), hmacFile.sum...))
	kernelDir := fmt.Sprintf("%s-%s", kernelVersion, hex.EncodeToString(kernelSum[:])[:hashLen])
	initrdName := fmt.Sprintf("%s-%s", Initrd, hex.EncodeToString(initrdFile.sum)[:hashLen])

	kernelFile.target = filepath.Join(espDir, osID, kernelDir, filepath.Base(kernel))
	hmacFile.target = filepath.Join(espDir, osID, kernelDir, filepath.Base(kernelHmac))
	initrdFile.target = filepath.Join(espDir, osID, kernelDir, initrdName)

	for _, f := range []*bootFile{kernelFile, hmacFile, initrdFile} {
		f.present, err = g.hasContent(f.target, f.sum, f.size)
		if err != nil {
			return plan, err
		}
	}

	plan.osID = osID
	plan.files = []*bootFile{kernelFile, hmacFile, initrdFile}
	plan.entry = grubBootEntry{
		Linux:       filepath.Join("/", osID, kernelDir, filepath.Base(kernel)),
		Initrd:      filepath.Join("/", osID, kernelDir, initrdName),
		DisplayName: displayName,
	}
	return plan, nil
}

// sumFiles returns the SHA-256 sum and the size of the concatenation of the given files.
func (g *Grub) sumFiles(paths ...string) ([]byte, int64, error) {
	h := sha256.New()
	var size int64
	for _, path := range paths {
		n, err := g.copyInto(h, path)
		if err != nil {
			return nil, 0, fmt.Errorf("reading '%s': %w", path, err)
		}
		size += n
	}
	return h.Sum(nil), size, nil
}

func (g *Grub) copyInto(w io.Writer, path string) (int64, error) {
	f, err := g.s.FS().Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(w, f)
}

// hasContent tells whether path is a file with the given SHA-256 sum and size.
func (g *Grub) hasContent(path string, sum []byte, size int64) (bool, error) {
	info, err := g.s.FS().Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking '%s': %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return false, nil
	}
	got, _, err := g.sumFiles(path)
	if err != nil {
		return false, err
	}
	return slices.Equal(got, sum), nil
}

// writeBootFiles writes the files of the plan that are not on the ESP yet. Each file is written under a temporary
// name, synced and renamed to its final name, so that a file under its final name is always complete.
func (g *Grub) writeBootFiles(plan snapshotBootFiles) error {
	for _, f := range plan.files {
		if f.present {
			g.s.Logger().Debug("Boot file '%s' is on the ESP already", f.target)
			continue
		}
		g.s.Logger().Info("Writing boot file '%s'", f.target)
		if err := vfs.MkdirAll(g.s.FS(), filepath.Dir(f.target), vfs.DirPerm); err != nil {
			return fmt.Errorf("creating directory of '%s': %w", f.target, err)
		}
		if err := g.writeBootFile(f); err != nil {
			return err
		}
	}
	return nil
}

func (g *Grub) writeBootFile(f *bootFile) (err error) {
	tmp := filepath.Join(filepath.Dir(f.target), "."+filepath.Base(f.target)+newFileSuffix)
	out, err := g.s.FS().Create(tmp)
	if err != nil {
		return fmt.Errorf("creating '%s': %w", tmp, err)
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			_ = g.s.FS().Remove(tmp)
		}
	}()

	h := sha256.New()
	w := io.MultiWriter(out, h)
	for _, src := range f.sources {
		if _, err = g.copyInto(w, src); err != nil {
			return fmt.Errorf("copying '%s' to '%s': %w", src, tmp, err)
		}
	}
	if err = checkSum(h, f.sum, f.target); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return fmt.Errorf("syncing '%s': %w", tmp, err)
	}
	if err = out.Close(); err != nil {
		return fmt.Errorf("closing '%s': %w", tmp, err)
	}
	if err = g.s.FS().Rename(tmp, f.target); err != nil {
		return fmt.Errorf("renaming '%s' to '%s': %w", tmp, f.target, err)
	}
	return nil
}

// checkSum fails if the sources of a boot file changed between planning and writing it.
func checkSum(h hash.Hash, want []byte, target string) error {
	if got := h.Sum(nil); !slices.Equal(got, want) {
		return fmt.Errorf("the content of '%s' changed while it was written", target)
	}
	return nil
}

// checkESPSpace fails if the ESP cannot take the files of the plan that are not there yet, counting the space
// that removing reclaimable bytes (boot files no entry names) would give back. It only reads.
func (g *Grub) checkESPSpace(espDir string, plan snapshotBootFiles, reclaimable uint64) error {
	free, blockSize, err := g.freeSpace(existingParent(g.s.FS(), espDir))
	if err != nil {
		return fmt.Errorf("finding the free space of the ESP '%s': %w", espDir, err)
	}
	need := plan.missingBytes(blockSize)
	if need+espSpareBytes <= free+reclaimable {
		return nil
	}
	return fmt.Errorf(
		"not enough free space on the ESP '%s' to keep the boot files of every bootable snapshot: "+
			"the new kernel and initrd need %d MiB and %d MiB are kept spare, but only %d MiB are free "+
			"(%d MiB of it from boot files no entry names); nothing was changed: remove older snapshots "+
			"or enlarge the ESP and try again",
		espDir, ceilMiB(need), ceilMiB(espSpareBytes), (free+reclaimable)/mib, ceilMiB(reclaimable),
	)
}

// existingParent returns path or the nearest of its parents that exists.
func existingParent(fsys vfs.FS, path string) string {
	for {
		if ok, _ := vfs.Exists(fsys, path); ok || path == filepath.Dir(path) {
			return path
		}
		path = filepath.Dir(path)
	}
}

// statfsFreeSpace is the default FreeSpaceFunc.
func statfsFreeSpace(fsys vfs.FS) FreeSpaceFunc {
	return func(path string) (uint64, uint64, error) {
		raw, err := fsys.RawPath(path)
		if err != nil {
			return 0, 0, err
		}
		var st unix.Statfs_t
		if err := unix.Statfs(raw, &st); err != nil {
			return 0, 0, err
		}
		blockSize := uint64(st.Bsize) //nolint:gosec // a block size is never negative
		return st.Bavail * blockSize, blockSize, nil
	}
}

func roundUp(n, unit uint64) uint64 {
	if unit == 0 {
		return n
	}
	return (n + unit - 1) / unit * unit
}

func ceilMiB(n uint64) uint64 {
	return roundUp(n, mib) / mib
}

// entryBootFiles returns the paths, within espDir, of the kernels and initrds that the boot entry files in espDir
// name. Every entry file counts, also one the list of entries does not show: a file is only removed if nothing can
// load it.
func (g *Grub) entryBootFiles(espDir string) (map[string]bool, error) {
	entriesDir := filepath.Join(espDir, "loader", "entries")
	names, err := g.entryFiles(entriesDir)
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	for _, name := range names {
		vars, err := g.readGrubEnv(filepath.Join(entriesDir, name))
		if err != nil {
			return nil, fmt.Errorf("reading boot entry '%s': %w", name, err)
		}
		for _, key := range []string{"linux", "initrd"} {
			if vars[key] != "" {
				files[filepath.Join(espDir, vars[key])] = true
			}
		}
	}
	return files, nil
}

// bootFileDir returns the directory of a boot file path if it is a kernel directory of the ESP
// ('<espDir>/<os ID>/<name>'), or an empty string.
func bootFileDir(espDir, path string) string {
	rel, err := filepath.Rel(espDir, filepath.Dir(path))
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 2 || slices.Contains([]string{"..", ".", "EFI", "grub2", "loader"}, parts[0]) || parts[1] == ".." {
		return ""
	}
	return filepath.Dir(path)
}

// kernelDirs returns the kernel directories of the given files.
func kernelDirs(espDir string, files map[string]bool) []string {
	var dirs []string
	for f := range files {
		if dir := bootFileDir(espDir, f); dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// osKernelDirs returns the directories below espDir/osID.
func (g *Grub) osKernelDirs(espDir, osID string) ([]string, error) {
	osDir := filepath.Join(espDir, osID)
	dirEntries, err := g.s.FS().ReadDir(osDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading '%s': %w", osDir, err)
	}
	var dirs []string
	for _, d := range dirEntries {
		if d.IsDir() {
			dirs = append(dirs, filepath.Join(osDir, d.Name()))
		}
	}
	return dirs, nil
}

// unusedBootFiles returns what can be removed from the given kernel directories: a directory no entry names a file
// in as a whole, otherwise each file in it no entry names, except the HMAC of a kernel an entry names. Paths in keep
// are never returned. The second value is the space it takes. It only reads.
func (g *Grub) unusedBootFiles(dirs []string, used, keep map[string]bool) ([]string, uint64, error) {
	var remove []string
	var size uint64
	for _, dir := range dirs {
		dirEntries, err := g.s.FS().ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("reading '%s': %w", dir, err)
		}
		protected := map[string]bool{}
		for _, d := range dirEntries {
			path := filepath.Join(dir, d.Name())
			if used[path] || keep[path] {
				protected[path] = true
				protected[filepath.Join(dir, "."+d.Name()+".hmac")] = true
			}
		}
		if len(protected) == 0 {
			dirSize, err := vfs.DirSize(g.s.FS(), dir)
			if err != nil {
				return nil, 0, fmt.Errorf("finding the size of '%s': %w", dir, err)
			}
			remove = append(remove, dir)
			size += uint64(dirSize) //nolint:gosec // a size is never negative
			continue
		}
		for _, d := range dirEntries {
			path := filepath.Join(dir, d.Name())
			if protected[path] || d.IsDir() {
				continue
			}
			info, err := d.Info()
			if err != nil {
				return nil, 0, fmt.Errorf("checking '%s': %w", path, err)
			}
			remove = append(remove, path)
			size += uint64(info.Size()) //nolint:gosec // a size is never negative
		}
	}
	return remove, size, nil
}

func (g *Grub) removeBootFiles(paths []string) error {
	var errs error
	for _, path := range paths {
		g.s.Logger().Info("Removing boot files '%s' that no boot entry loads", path)
		if err := g.s.FS().RemoveAll(path); err != nil {
			errs = errors.Join(errs, fmt.Errorf("removing '%s': %w", path, err))
		}
	}
	return errs
}

// removeUnusedBootFiles removes from the given kernel directories what no boot entry file of espDir names.
func (g *Grub) removeUnusedBootFiles(espDir string, dirs []string) error {
	used, err := g.entryBootFiles(espDir)
	if err != nil {
		return err
	}
	remove, _, err := g.unusedBootFiles(dirs, used, nil)
	if err != nil {
		return err
	}
	return g.removeBootFiles(remove)
}

// checkSnapshotBootFiles works out how the boot files of the OS tree at rootPath are stored on the ESP (see the top
// of this file) and checks that they fit, counting the space of the boot files no entry names (left behind by an
// interrupted installation, for example). It returns the plan and those unused files, and only reads: if the files
// do not fit, nothing on the ESP has changed.
func (g *Grub) checkSnapshotBootFiles(rootPath, espDir string, extensions ...string) (snapshotBootFiles, []string, error) {
	plan, err := g.planSnapshotBootFiles(rootPath, espDir, extensions...)
	if err != nil {
		return plan, nil, err
	}
	used, err := g.entryBootFiles(espDir)
	if err != nil {
		return plan, nil, err
	}
	dirs, err := g.osKernelDirs(espDir, plan.osID)
	if err != nil {
		return plan, nil, err
	}
	unused, reclaimable, err := g.unusedBootFiles(dirs, used, plan.targets())
	if err != nil {
		return plan, nil, err
	}
	if err := g.checkESPSpace(espDir, plan, reclaimable); err != nil {
		return plan, nil, err
	}
	return plan, unused, nil
}

// installSnapshotBootFiles removes the unused boot files found by checkSnapshotBootFiles and writes the missing files
// of the plan.
func (g *Grub) installSnapshotBootFiles(plan snapshotBootFiles, unused []string) (grubBootEntry, error) {
	if err := g.removeBootFiles(unused); err != nil {
		return grubBootEntry{}, err
	}
	if err := g.writeBootFiles(plan); err != nil {
		return grubBootEntry{}, err
	}
	return plan.entry, nil
}
