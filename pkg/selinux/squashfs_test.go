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

package selinux_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/selinux"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("SquashFSLabelOptions", Label("selinux"), func() {
	var runner *sysmock.Runner
	var fs vfs.FS
	var cleanup func()
	var s *sys.System
	var stored map[string]string // raw path -> label the build host stored
	var origRead func(string) (string, error)
	const root = "/osroot"
	const pseudo = "/osroot.selinux-labels"

	BeforeEach(func() {
		var err error
		runner = sysmock.NewRunner()
		fs, cleanup, err = sysmock.TestFS(nil)
		Expect(err).ToNot(HaveOccurred())
		s, err = sys.NewSystem(sys.WithRunner(runner), sys.WithFS(fs), sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).ToNot(HaveOccurred())
		for _, d := range []string{"/usr/lib/systemd/system-generators", "/usr/bin", "/a dir", filepath.Dir(selinux.SelinuxTargetedContextFile)} {
			Expect(vfs.MkdirAll(fs, root+d, vfs.DirPerm)).To(Succeed())
		}
		for _, f := range []string{selinux.SelinuxTargetedContextFile, "/usr/lib/systemd/system-generators/nm-initrd-generator.sh", "/usr/bin/[", `/a dir/q"x`, "/usr/bin/nolabel"} {
			Expect(fs.WriteFile(root+f, []byte("x"), vfs.FilePerm)).To(Succeed())
		}
		stored = map[string]string{}
		origRead = selinux.ReadLabel
		selinux.ReadLabel = func(raw string) (string, error) {
			for p, l := range stored {
				r, _ := fs.RawPath(p)
				if r == raw {
					return l, nil
				}
			}
			if strings.HasSuffix(raw, "/nolabel") {
				return "", nil
			}
			return "system_u:object_r:usr_t:s0", nil
		}
		// the build host refused the generator's type: it kept the host's label
		stored[root+"/usr/lib/systemd/system-generators/nm-initrd-generator.sh"] = "unconfined_u:object_r:user_home_t:s0"
	})
	AfterEach(func() {
		selinux.ReadLabel = origRead
		cleanup()
	})

	It("gives mksquashfs the policy's label where the build host could not store it, and the stored label elsewhere", func() {
		runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
			Expect(cmd).To(Equal("setfiles"))
			Expect(args).To(Equal([]string{"-n", "-v", "-F", "-i", "-r", root, root + selinux.SelinuxTargetedContextFile, root}))
			return []byte(fmt.Sprintf("Would relabel %s/usr/lib/systemd/system-generators/nm-initrd-generator.sh from unconfined_u:object_r:user_home_t:s0 to system_u:object_r:systemd_nm_initrd_generator_exec_t:s0\n"+
				"Would relabel %s/a dir/q\"x from x_t to system_u:object_r:etc_t:s0\nsome other line\n", root, root)), nil
		}
		opts, err := selinux.SquashFSLabelOptions(context.Background(), s, root, pseudo)
		Expect(err).ToNot(HaveOccurred())
		Expect(opts).To(Equal([]string{"-xattrs-exclude", `^security\.selinux$`, "-pf", pseudo}))
		data, err := fs.ReadFile(pseudo)
		Expect(err).ToNot(HaveOccurred())
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		Expect(lines).To(ContainElements(
			`"/" x security.selinux=system_u:object_r:usr_t:s0`,
			`"usr/lib/systemd/system-generators/nm-initrd-generator.sh" x security.selinux=system_u:object_r:systemd_nm_initrd_generator_exec_t:s0`,
			`"usr/bin/[" x security.selinux=system_u:object_r:usr_t:s0`,
			`"a dir/q\"x" x security.selinux=system_u:object_r:etc_t:s0`,
		))
		// a path without a stored label and without one from the policy gets none
		Expect(string(data)).ToNot(ContainSubstring("nolabel"))
		Expect(string(data)).ToNot(ContainSubstring("user_home_t"))
	})
	It("returns no options for a tree without a policy", func() {
		Expect(fs.Remove(root + selinux.SelinuxTargetedContextFile)).To(Succeed())
		opts, err := selinux.SquashFSLabelOptions(context.Background(), s, root, pseudo)
		Expect(err).ToNot(HaveOccurred())
		Expect(opts).To(BeEmpty())
		Expect(runner.GetCmds()).To(BeEmpty())
	})
	It("fails when setfiles cannot list the labels", func() {
		runner.ReturnError = fmt.Errorf("setfiles failed")
		_, err := selinux.SquashFSLabelOptions(context.Background(), s, root, pseudo)
		Expect(err).To(MatchError(ContainSubstring("listing the labels")))
		Expect(vfs.Exists(fs, pseudo)).To(BeFalse())
	})
	It("fails when a stored label cannot be read", func() {
		selinux.ReadLabel = func(string) (string, error) { return "", fmt.Errorf("io error") }
		_, err := selinux.SquashFSLabelOptions(context.Background(), s, root, pseudo)
		Expect(err).To(MatchError(ContainSubstring("reading the label")))
	})
})
