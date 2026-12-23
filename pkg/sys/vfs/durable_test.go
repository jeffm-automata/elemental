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
})
