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

// Writes to the EFI system partition of an installed system that stay bootable across a power loss.
//
// The ESP is FAT. FAT has no journal: the kernel writes a file's data, its directory entry and the allocation table
// back in no particular order, and only syncfs or fsync make a write durable. A file rewritten in place can be torn
// by a power loss, and a rename over an existing file is not atomic across a crash by itself either (see
// vfs.ReplaceFile). Therefore:
//
//   - Kernels and initrds are written once under names derived from their content (bootfiles.go) and are synced
//     before an entry names them.
//   - Every other file the tool rewrites on the ESP (the EFI applications, the grub.cfg next to them, the boot
//     entries, grubenv) is written under a temporary name, synced, and put in place with vfs.ReplaceFile, which
//     keeps the replaced file's clusters allocated until the new directory entry is on disk. A file that already
//     has the content is not written at all: most installations change none of the EFI applications.
//   - The EFI applications exist twice, in the firmware's fallback path EFI/BOOT and in EFI/ELEMENTAL (the firmware
//     boot entry the tool creates loads EFI/ELEMENTAL/bootx64.efi; a migrated system's old boot loader chainloads
//     it). Each directory is a complete boot path: shim loads the grub.efi next to it, which reads the grub.cfg next
//     to it. The two are updated one after the other, EFI/BOOT first, each file synced before the next, so that while
//     one directory is changed the other is whole and unchanged on disk. Within a directory shim is written last: a
//     newer shim may refuse an older grub (SBAT), an older shim verifies a newer grub signed with the same key.
//
// What this cannot close: both paths read the same grubenv and boot entries, which exist once (each is replaced as a
// whole, as above), and the switch of each file is the write of one directory entry, which relies on the disk
// writing a sector whole. Whether the firmware tries EFI/BOOT when the boot entry's EFI/ELEMENTAL fails is up to the
// firmware. A second ESP would be needed to close these.

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/runner"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// efiDirs are the directories below EFI of the ESP that hold a boot path each, in the order they are updated.
var efiDirs = []string{"BOOT", "ELEMENTAL"}

// Syncer makes what was written on the ESP durable. The default one calls the kernel; tests record the calls.
type Syncer interface {
	// SyncFS writes everything of the filesystem that holds path to stable storage.
	SyncFS(path string) error
	// SyncFile writes a file and its name to stable storage.
	SyncFile(path string) error
}

// WithSyncer sets how what was written on the ESP is made durable. Meant for tests.
func WithSyncer(s Syncer) Option {
	return func(g *Grub) {
		g.syncer = s
	}
}

// WithStepHook sets a function called before each step of a write to the ESP, with the step's name; an error stops
// the write there, as a power loss would. Meant for tests.
func WithStepHook(f func(name string) error) Option {
	return func(g *Grub) {
		g.step = f
	}
}

// sync makes everything written on the filesystem that holds path durable.
func (g *Grub) sync(path string) error {
	if g.syncer != nil {
		return g.syncer.SyncFS(path)
	}
	return vfs.SyncFS(g.s.FS(), path)
}

// syncFile makes a file and its name durable.
func (g *Grub) syncFile(path string) error {
	if g.syncer != nil {
		return g.syncer.SyncFile(path)
	}
	return vfs.SyncFileAndDir(g.s.FS(), path)
}

func (g *Grub) at(name string) error {
	if g.step == nil {
		return nil
	}
	return g.step(name)
}

// Step names passed to the step hook, followed by a space and the path the step is about.
const (
	StepWrite   = "write"
	StepDirDone = "dir-done"
)

// replaceESPFile writes target as a whole: write creates the temporary file it is given, which is then synced and
// put in the place of target with vfs.ReplaceFile. A temporary file left by an earlier, interrupted write is removed
// first.
func (g *Grub) replaceESPFile(target string, write func(tmp string) error) error {
	tmp := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+newFileSuffix)
	if err := g.s.FS().Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing '%s': %w", tmp, err)
	}
	if err := g.at(StepWrite + " " + target); err != nil {
		return err
	}
	if err := write(tmp); err != nil {
		_ = g.s.FS().Remove(tmp)
		return err
	}
	return vfs.ReplaceFile(g.s.FS(), tmp, target, g.syncFile, func(name string) error {
		return g.at(name + " " + target)
	})
}

// writeESPFile replaces target as a whole with data.
func (g *Grub) writeESPFile(target string, data []byte) error {
	return g.replaceESPFile(target, func(tmp string) error {
		if err := g.s.FS().WriteFile(tmp, data, vfs.FilePerm); err != nil {
			return fmt.Errorf("writing '%s': %w", tmp, err)
		}
		return nil
	})
}

// editGrubEnv runs grub2-editenv with args on a copy of the environment block at path and puts the copy in its
// place as a whole. grub2-editenv itself rewrites the block in place.
func (g *Grub) editGrubEnv(path string, args ...string) error {
	return g.replaceESPFile(path, func(tmp string) error {
		if ok, _ := vfs.Exists(g.s.FS(), path); ok {
			if err := vfs.CopyFile(g.s.FS(), path, tmp); err != nil {
				return fmt.Errorf("copying '%s': %w", path, err)
			}
		}
		stdOut, err := g.s.Runner().Run("grub2-editenv", append([]string{tmp}, args...)...)
		g.s.Logger().Debug("grub2-editenv stdout: %s", string(stdOut))
		if err != nil {
			return editenvError(append([]string{tmp}, args...), stdOut, err)
		}
		return nil
	})
}

// editenvError is the error of a failed grub2-editenv with the reason it printed: the runner returns only the
// standard output, and grub2-editenv says why it failed (such as "Operation not permitted") on its standard error.
func editenvError(args []string, out []byte, err error) error {
	what := "grub2-editenv " + strings.Join(args, " ")
	if text := runner.OutputOf(out, err); text != "" {
		return fmt.Errorf("%s: %w: %s", what, err, text)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// efiAppFile is a file of a boot path in an EFI directory: copied from src, or data.
type efiAppFile struct {
	name string
	src  string
	data []byte
}

// efiAppFiles lists the files of a boot path in the order they are written: the files shim loads first, the boot
// application (shim, or grub where there is no shim) last.
func efiAppFiles(srcDir, bootSrc, bootTarget string, names []string, cfg []byte) []efiAppFile {
	var files []efiAppFile
	for _, name := range names {
		files = append(files, efiAppFile{name: name, src: filepath.Join(srcDir, name)})
	}
	files = append(files, efiAppFile{name: "grub.cfg", data: cfg})
	return append(files, efiAppFile{name: bootTarget, src: filepath.Join(srcDir, bootSrc)})
}

// updateEFIDir brings the boot path in dir to the given files. A file that has the content already is left alone;
// every other one is replaced as a whole and synced before the next.
func (g *Grub) updateEFIDir(dir string, files []efiAppFile) error {
	if err := vfs.MkdirAll(g.s.FS(), dir, vfs.DirPerm); err != nil {
		return fmt.Errorf("creating dir '%s': %w", dir, err)
	}
	for _, f := range files {
		target := filepath.Join(dir, f.name)
		same, err := g.sameContent(target, f)
		if err != nil {
			return err
		}
		if same {
			g.s.Logger().Debug("EFI file '%s' has the content already", target)
			continue
		}
		g.s.Logger().Info("Writing EFI file '%s'", target)
		if f.src == "" {
			err = g.writeESPFile(target, f.data)
		} else {
			err = g.replaceESPFile(target, func(tmp string) error {
				if err := vfs.CopyFile(g.s.FS(), f.src, tmp); err != nil {
					return fmt.Errorf("copying file '%s': %w", f.src, err)
				}
				return nil
			})
		}
		if err != nil {
			return err
		}
	}
	return g.at(StepDirDone + " " + dir)
}

// sameContent tells whether target already holds what f would write.
func (g *Grub) sameContent(target string, f efiAppFile) (bool, error) {
	if f.src == "" {
		data, err := g.s.FS().ReadFile(target)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reading '%s': %w", target, err)
		}
		return slices.Equal(data, f.data), nil
	}
	sum, size, err := g.sumFiles(f.src)
	if err != nil {
		return false, err
	}
	return g.hasContent(target, sum, size)
}
