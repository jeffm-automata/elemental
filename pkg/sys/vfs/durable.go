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
