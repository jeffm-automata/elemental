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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/migrate"
)

func status() migrate.Status {
	st, err := m().Status()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return st
}

var _ = Describe("Migration", Label("migrate"), func() {
	Describe("status", func() {
		It("reports nothing to do on an untouched host", func() {
			Expect(status()).To(Equal(migrate.Status{
				Phase: migrate.PhaseNone, Next: "check", HostKind: migrate.HostElemental1, BootID: "boot-a",
				Source: migrate.SourceNone,
			}))
		})
		It("reports the earlier script's state while the tool has none", func() {
			cfg.LegacyStateFile = legacyFile
			write("/proc/cmdline", e3Cmdline)
			write(legacyFile, "boot_id=boot-0\nphase=armed\nsince=x\nphase=confirmed\ncommit_phase=done\nsince=2026-12-19T10:00:00Z\n")
			st := status()
			Expect(st.Source).To(Equal(migrate.SourceLegacy))
			Expect(st.Phase).To(Equal(migrate.PhaseConfirmed))
			Expect(st.Cleanup).To(Equal(migrate.CleanupDone))
			Expect(st.Updated).To(Equal("2026-12-19T10:00:00Z"))
			Expect(st.Next).To(BeEmpty())
			Expect(st.Cause).To(BeEmpty())
		})
		It("reports a host that came back on the old system after it was armed as rolled back", func() {
			cfg.LegacyStateFile = legacyFile
			write(legacyFile, "phase=armed\nboot_id=boot-0\n")
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(st.Cause).To(Equal("the host was armed on boot boot-0 and runs the old system on boot boot-a: " +
				"the new system did not pass its trial boot"))
			Expect(st.Next).To(Equal("clear"))
			write(legacyFile, "phase=armed\nboot_id=boot-a\n")
			st = status()
			Expect(st.Phase).To(Equal(migrate.PhaseArmed))
			Expect(st.Next).To(Equal("reboot"))
		})
		It("fails on a damaged state file", func() {
			write(stateFile, "{")
			_, err := m().Status()
			Expect(err).To(MatchError(ContainSubstring("parsing")))
		})
	})
})
