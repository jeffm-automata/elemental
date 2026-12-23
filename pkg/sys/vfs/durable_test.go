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

package vfs_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Durable writes", Label("fs"), func() {
	var tfs vfs.FS
	var cleanup func()
	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(map[string]any{"/d/old": "old content"})
		Expect(err).NotTo(HaveOccurred())
	})
	AfterEach(func() { cleanup() })

	It("replaces a file as a whole and leaves no temporary file", func() {
		Expect(vfs.WriteFileDurable(tfs, "/d/old", []byte("new"), 0o640)).To(Succeed())
		data, err := tfs.ReadFile("/d/old")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal("new"))
		ok, _ := vfs.Exists(tfs, "/d/old.new")
		Expect(ok).To(BeFalse())
	})
	It("fails without touching the file when its directory is gone", func() {
		Expect(vfs.WriteFileDurable(tfs, "/nodir/f", []byte("x"), 0o644)).NotTo(Succeed())
	})
	It("syncs the filesystem of a file or a directory, and a file", func() {
		Expect(vfs.SyncFS(tfs, "/d")).To(Succeed())
		Expect(vfs.SyncFS(tfs, "/d/old")).To(Succeed())
		Expect(vfs.SyncDir(tfs, "/d")).To(Succeed())
		Expect(vfs.SyncFile(tfs, "/d/old")).To(Succeed())
	})
	It("reports a path that does not exist", func() {
		Expect(vfs.SyncFS(tfs, "/missing")).To(MatchError(ContainSubstring("opening '/missing' to sync its filesystem")))
		Expect(vfs.SyncFile(tfs, "/missing")).To(MatchError(ContainSubstring("opening '/missing' to sync it")))
	})

	Describe("ReplaceFile", func() {
		var syncs []string
		var steps []string
		record := func(path string) error { syncs = append(syncs, "sync "+path); return nil }
		read := func(path string) string {
			data, err := tfs.ReadFile(path)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())
			return string(data)
		}
		// heldDeleted tells whether this process holds the replaced file open: an open file whose name was taken
		// shows as '<path> (deleted)' in /proc/self/fd.
		heldDeleted := func(path string) bool {
			raw, err := tfs.RawPath(path)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())
			fds, err := os.ReadDir("/proc/self/fd")
			ExpectWithOffset(1, err).NotTo(HaveOccurred())
			for _, fd := range fds {
				if l, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && l == raw+" (deleted)" {
					return true
				}
			}
			return false
		}
		BeforeEach(func() {
			syncs, steps = nil, nil
			Expect(tfs.WriteFile("/d/.old.new", []byte("new content"), 0o644)).To(Succeed())
		})
		It("syncs the new file, renames it while the replaced one is held open, syncs, then lets the old one go", func() {
			held := map[string]bool{}
			step := func(name string) error {
				steps = append(steps, name)
				held[name] = heldDeleted("/d/old")
				return nil
			}
			Expect(vfs.ReplaceFile(tfs, "/d/.old.new", "/d/old", record, step)).To(Succeed())
			Expect(steps).To(Equal([]string{vfs.ReplaceStepSyncNew, vfs.ReplaceStepRename, vfs.ReplaceStepSyncRenamed,
				vfs.ReplaceStepCloseOld, vfs.ReplaceStepSyncFreed}))
			Expect(syncs).To(Equal([]string{"sync /d/.old.new", "sync /d/old", "sync /d/old"}))
			// the replaced file's clusters stay allocated (it is open) from the rename until the new entry is synced
			Expect(held[vfs.ReplaceStepSyncRenamed]).To(BeTrue())
			Expect(held[vfs.ReplaceStepCloseOld]).To(BeTrue())
			Expect(held[vfs.ReplaceStepSyncFreed]).To(BeFalse())
			Expect(heldDeleted("/d/old")).To(BeFalse())
			Expect(read("/d/old")).To(Equal("new content"))
			ok, _ := vfs.Exists(tfs, "/d/.old.new")
			Expect(ok).To(BeFalse())
		})
		It("creates a file that is not there, with one sync", func() {
			Expect(tfs.Rename("/d/.old.new", "/d/.fresh.new")).To(Succeed())
			Expect(vfs.ReplaceFile(tfs, "/d/.fresh.new", "/d/fresh", record, nil)).To(Succeed())
			Expect(read("/d/fresh")).To(Equal("new content"))
			Expect(syncs).To(Equal([]string{"sync /d/.fresh.new", "sync /d/fresh"}))
		})
		It("leaves the target whole, old or new, when it is cut short before any step", func() {
			for _, cut := range []string{vfs.ReplaceStepSyncNew, vfs.ReplaceStepRename, vfs.ReplaceStepSyncRenamed,
				vfs.ReplaceStepCloseOld, vfs.ReplaceStepSyncFreed} {
				Expect(tfs.WriteFile("/d/old", []byte("old content"), 0o644)).To(Succeed())
				Expect(tfs.WriteFile("/d/.old.new", []byte("new content"), 0o644)).To(Succeed())
				err := vfs.ReplaceFile(tfs, "/d/.old.new", "/d/old", record, func(name string) error {
					if name == cut {
						return errors.New("cut")
					}
					return nil
				})
				Expect(err).To(MatchError("cut"), cut)
				Expect(read("/d/old")).To(BeElementOf("old content", "new content"), cut)
				Expect(heldDeleted("/d/old")).To(BeFalse(), cut)
				before := cut == vfs.ReplaceStepSyncNew || cut == vfs.ReplaceStepRename
				Expect(read("/d/old") == "old content").To(Equal(before), cut)
				ok, _ := vfs.Exists(tfs, "/d/.old.new")
				Expect(ok).To(Equal(before), cut)
			}
		})
		It("syncs with fsync of the file and its directory by default", func() {
			Expect(vfs.ReplaceFile(tfs, "/d/.old.new", "/d/old", func(p string) error { return vfs.SyncFileAndDir(tfs, p) }, nil)).To(Succeed())
			Expect(read("/d/old")).To(Equal("new content"))
		})
		It("fails before the rename when the new file cannot be synced, and reports a failed sync after it", func() {
			sync := func(p string) error { return vfs.SyncFileAndDir(tfs, p) }
			Expect(vfs.ReplaceFile(tfs, "/d/.missing.new", "/d/old", sync, nil)).To(MatchError(ContainSubstring("opening '/d/.missing.new' to sync it")))
			Expect(read("/d/old")).To(Equal("old content"))
			failing := func(p string) error {
				if p == "/d/old" {
					return errors.New("write-back error")
				}
				return nil
			}
			Expect(vfs.ReplaceFile(tfs, "/d/.old.new", "/d/old", failing, nil)).To(MatchError("write-back error"))
			// renamed already: the error tells that it may not be durable
			Expect(strings.TrimSpace(read("/d/old"))).To(Equal("new content"))
		})
	})
})
