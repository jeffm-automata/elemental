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

package vfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// SyncFS writes everything of the filesystem that holds path to stable storage: the data and the metadata of every
// file and directory changed on it, also by other processes (syncfs(2)). path may be a file or a directory. A
// write-back error of the filesystem is returned (Linux 5.8 and later report it through syncfs).
//
// It is the way to make a tree of files durable that was written by more than one program (the tool and a hook it
// runs, cp, rsync), where fsync of each file and each directory would need to know every file.
func SyncFS(fsys FS, path string) error {
	raw, err := fsys.RawPath(path)
	if err != nil {
		return err
	}
	fd, err := unix.Open(raw, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if err != nil {
		return fmt.Errorf("opening '%s' to sync its filesystem: %w", path, err)
	}
	defer unix.Close(fd)
	if err = unix.Syncfs(fd); err != nil {
		return fmt.Errorf("syncing the filesystem of '%s': %w", path, err)
	}
	return nil
}

// SyncDir writes the entries of a directory to stable storage (fsync of the directory): after a rename or a new
// file in it, the name is durable.
func SyncDir(fsys FS, dir string) error {
	raw, err := fsys.RawPath(dir)
	if err != nil {
		return err
	}
	d, err := os.Open(raw)
	if err != nil {
		return fmt.Errorf("opening '%s' to sync it: %w", dir, err)
	}
	defer d.Close()
	if err = d.Sync(); err != nil {
		return fmt.Errorf("syncing '%s': %w", dir, err)
	}
	return nil
}

// SyncFile writes a file's data and metadata to stable storage (fsync), whether it is a regular file or a block
// device; on a block device this also flushes the device's write cache.
func SyncFile(fsys FS, path string) error {
	raw, err := fsys.RawPath(path)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(raw, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("opening '%s' to sync it: %w", path, err)
	}
	defer f.Close()
	if err = f.Sync(); err != nil {
		return fmt.Errorf("syncing '%s': %w", path, err)
	}
	return nil
}

// WriteFileDurable replaces a file as a whole and makes it durable before it returns: a temporary file next to it,
// fsync, rename, fsync of the directory. After a power loss the file holds either its old or its new content.
func WriteFileDurable(fsys FS, path string, data []byte, perm fs.FileMode) (err error) {
	tmp := path + ".new"
	f, err := fsys.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cErr := f.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	if err = fsys.Rename(tmp, path); err != nil {
		return fmt.Errorf("replacing '%s': %w", path, err)
	}
	return SyncDir(fsys, filepath.Dir(path))
}

// Steps of ReplaceFile, passed to its step function before each one is taken.
const (
	ReplaceStepSyncNew     = "sync-new"
	ReplaceStepRename      = "rename"
	ReplaceStepSyncRenamed = "sync-renamed"
	ReplaceStepCloseOld    = "close-old"
	ReplaceStepSyncFreed   = "sync-freed"
)

// SyncFileAndDir makes a file and its name durable: fsync of the file, then of its directory. On FAT, fsync of a file
// also writes its directory entry and the allocation table (fs/fat/file.c fat_file_fsync).
func SyncFileAndDir(fsys FS, path string) error {
	if err := SyncFile(fsys, path); err != nil {
		return err
	}
	return SyncDir(fsys, filepath.Dir(path))
}

// ReplaceFile puts the complete file tmp in the place of target, in the same directory, on a filesystem without a
// journal (FAT, the EFI system partition) as well, so that after a power loss at any instant target is either its
// old or its new file, whole. syncFile makes a file and its name durable (SyncFileAndDir). step, if not nil, is
// called with the name of each step before it is taken; an error stops the replacement there (tests use it to cut
// the sequence short).
//
// On FAT a rename over an existing file is not atomic across a crash by itself: the kernel points the target's
// directory entry at the new file's clusters when it writes the moved inode back, but frees the clusters of the
// replaced file when the replaced inode is evicted, right after the rename, and writes both back in no particular
// order (fs/fat/namei_vfat.c vfat_rename, fs/fat/inode.c fat_evict_inode). A crash in between could leave the
// target's entry on disk pointing at clusters that the on-disk allocation table counts as free. Therefore the
// replaced file is held open across the rename until the new directory entry is durable: its clusters stay allocated
// until then, and are freed only after it. What remains is the write of one 32-byte directory entry within one
// sector, which relies on the disk writing a sector whole.
//
//  1. sync tmp: its data, size and cluster chain are durable before any name points at them;
//  2. open target (if it exists) and keep it open;
//  3. rename tmp to target;
//  4. sync target: its directory entry names the new file on disk;
//  5. close the replaced file: its clusters are freed now;
//  6. sync target again: the freed clusters are written back (not needed for a whole target; it keeps the
//     allocation table free of lost clusters).
func ReplaceFile(fsys FS, tmp, target string, syncFile func(path string) error, step func(name string) error) (err error) {
	at := func(name string) error {
		if step == nil {
			return nil
		}
		return step(name)
	}
	if err = at(ReplaceStepSyncNew); err != nil {
		return err
	}
	if err = syncFile(tmp); err != nil {
		return err
	}
	old, err := fsys.OpenFile(target, os.O_RDONLY, 0)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("opening '%s': %w", target, err)
	}
	held := err == nil
	defer func() {
		if held {
			_ = old.Close()
		}
	}()
	if err = at(ReplaceStepRename); err != nil {
		return err
	}
	if err = fsys.Rename(tmp, target); err != nil {
		return fmt.Errorf("replacing '%s': %w", target, err)
	}
	if err = at(ReplaceStepSyncRenamed); err != nil {
		return err
	}
	if err = syncFile(target); err != nil {
		return err
	}
	if !held {
		return nil
	}
	if err = at(ReplaceStepCloseOld); err != nil {
		return err
	}
	held = false
	if err = old.Close(); err != nil {
		return fmt.Errorf("closing the replaced '%s': %w", target, err)
	}
	if err = at(ReplaceStepSyncFreed); err != nil {
		return err
	}
	return syncFile(target)
}
