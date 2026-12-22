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

package migrate_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/migrate"
)

var _ = Describe("Migration arm, the boot assessment's copy", Label("migrate"), func() {
	const copyPath = assessDir + "/bin/elemental3ctl"
	systemdStart := []string{"systemd-run", "--wait", "--collect", "--quiet", "--service-type=oneshot",
		"--unit=elemental-boot-assessment-check.service", "--property=DefaultDependencies=no", copyPath, "version"}

	BeforeEach(func() {
		cfg.OEMMountPoint = "/oem"
		installedSystem()
	})
	It("is started by systemd before the one-shot boot of the new system is written", func() {
		arm()
		Expect(runner.MatchMilestones([][]string{
			systemdStart,
			{"mount", "-o", "remount,rw", stateMount},
			{"grub2-editenv", oldGrubEnv, "set", "next_entry=e3m"},
		})).To(Succeed())
		Expect(runner.IncludesCmds([][]string{{"chcon"}})).NotTo(Succeed())
	})
	It("gets the type systemd may execute first, where SELinux is enabled", func() {
		write("/sys/fs/selinux/enforce", "1")
		arm()
		Expect(runner.MatchMilestones([][]string{
			{"chcon", "-t", "bin_t", copyPath},
			systemdStart,
			{"grub2-editenv", oldGrubEnv, "set", "next_entry=e3m"},
		})).To(Succeed())
	})
	DescribeTable("refuses the trial when systemd cannot start it: the next boot stays the old system's",
		func(fail string) {
			write("/sys/fs/selinux/enforce", "1")
			disk.fail[fail] = fmt.Errorf("exit status 1")
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(err).To(MatchError(ContainSubstring("no trial is armed: the boot assessment of the new system would give no verdict")))
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			Expect(read(stateMount + "/grubcustom")).To(Equal("set timeout=5"))
			Expect(exists(assessDir + "/state.json")).To(BeFalse())
			// the copy is the installed system's: it stays
			Expect(exists(copyPath)).To(BeTrue())
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseInstalled))
			Expect(st.Pending).To(Equal(migrate.StepArm))
			Expect(st.Cause).To(ContainSubstring("would give no verdict"))
			mounts, _ := mounter.List()
			Expect(mounts).To(BeEmpty())

			arm()
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("next_entry", "e3m"))
		},
		Entry("systemd cannot start it", "systemd-run"),
		Entry("it cannot be labelled", "chcon"),
	)
})
