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
		Describe("after a refused check (L46 case 6)", func() {
			refused := &migrate.Report{Pass: false, Mode: migrate.ModeFirst, Checks: []migrate.Check{
				{ID: "host", Result: migrate.ResultPass, Message: "this host runs Elemental 1"},
				{ID: "unit:multipathd.service", Result: migrate.ResultFail, Message: "multipathd.service is enabled"},
			}}
			const why = "the check on 2026-12-21T10:00:00Z refused this host: unit:multipathd.service: multipathd.service is enabled; " +
				"a refused check changes nothing on this host and needs no clear: remove the cause and run the check again"
			It("shows the refusal and what to do, records no phase and writes no state", func() {
				Expect(m().RecordCheck(refused)).To(Succeed())
				st := status()
				Expect(st.Phase).To(Equal(migrate.PhaseNone))
				Expect(st.Next).To(Equal("check"))
				Expect(st.Source).To(Equal(migrate.SourceNone))
				Expect(st.Cause).To(Equal(why))
				Expect(st.LastCheck).To(Equal(&migrate.CheckRecord{
					Time: "2026-12-21T10:00:00Z", Pass: false, Mode: migrate.ModeFirst, BootID: "boot-a",
					Failures: []string{"unit:multipathd.service: multipathd.service is enabled"},
				}))
				Expect(exists(stateFile)).To(BeFalse())
			})
			It("forgets the refusal once a check passes", func() {
				Expect(m().RecordCheck(refused)).To(Succeed())
				Expect(m().RecordCheck(&migrate.Report{Pass: true, Mode: migrate.ModeFirst})).To(Succeed())
				st := status()
				Expect(st.Cause).To(BeEmpty())
				Expect(st.LastCheck.Pass).To(BeTrue())
				Expect(st.LastCheck.Failures).To(BeEmpty())
			})
			It("does not hide the cause of a migration that has started", func() {
				Expect(m().RecordCheck(refused)).To(Succeed())
				write(stateFile, `{"phase":"repartitioned","pending":"prepare","updated":"2026-12-21T09:00:00Z"}`)
				st := status()
				Expect(st.Cause).To(Equal("the sub-step prepare started on 2026-12-21T09:00:00Z and did not finish; run it again"))
				Expect(st.LastCheck.Pass).To(BeFalse())
			})
			It("shows the refusal after a clear as well", func() {
				write(stateFile, `{"phase":"cleared"}`)
				Expect(m().RecordCheck(refused)).To(Succeed())
				Expect(status().Cause).To(Equal(why))
			})
			It("ignores a damaged record of the last check", func() {
				write(stateDir+"/last-check.json", "{")
				st := status()
				Expect(st.LastCheck).To(BeNil())
				Expect(st.Cause).To(BeEmpty())
			})
			It("has clear say that there is nothing to clear, and why", func() {
				Expect(m().RecordCheck(refused)).To(Succeed())
				err := m().Clear()
				Expect(err).To(MatchError(ContainSubstring("the migration is in phase none: clear runs after a rollback or a refusal; " +
					"nothing has started on this host, so there is nothing to clear; " + why)))
				Expect(exists(stateFile)).To(BeFalse())
			})
		})
		It("fails on a damaged state file", func() {
			write(stateFile, "{")
			_, err := m().Status()
			Expect(err).To(MatchError(ContainSubstring("parsing")))
		})
	})
})
