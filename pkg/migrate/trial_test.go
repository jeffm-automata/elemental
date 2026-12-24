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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/migrate"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	// where arm mounts the new ESP and the new /var (the mock mounter mounts nothing: their content is here)
	newESP     = "/run/elemental-migrate/esp"
	newVar     = "/run/elemental-migrate/var"
	assessDir  = newVar + "/lib/elemental/boot-assessment"
	stateMount = "/run/initramfs/cos-state"
	oldGrubEnv = "/oem/grubenv"
	snapshot1  = "root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/1/snapshot console=tty1"
)

// installedSystem is what prepare and install left: the files prepare wrote with their manifest, state installed,
// the new ESP with snapshot 1 as its only entry, the copies of the overlay's /var files (the boot assessment's tool
// copy among them) in the new /var, and the old system's grubcustom and grubenv.
func installedSystem() {
	// the running tool, which prepare copies into the overlay
	write(toolPath, "the tool copy")
	Expect(m().Repartition(false)).NotTo(BeNil())
	_, err := m().Prepare()
	Expect(err).NotTo(HaveOccurred())
	write(stateFile, `{"phase":"installed","osImage":"oci://registry.example/os:1.0"}`)
	copyTree(overlay+"/var", newVar)
	write(newESP+"/grubenv", "entries=active recovery 1\n")
	for _, id := range []string{"active", "1"} {
		write(newESP+"/loader/entries/"+id, "linux=/sles/vmlinuz\ninitrd=/sles/initrd\ncmdline="+snapshot1+"\ndisplay_name=SLES (1)\n")
	}
	write(newESP+"/sles/vmlinuz", "kernel")
	write(newESP+"/sles/initrd", "initrd")
	disk.byPath("/dev/vda4").mounts = []string{stateMount}
	write(stateMount+"/grubcustom", "set timeout=5")
	write(oldGrubEnv, "saved_entry=\n")
	runner.ClearCmds()
}

// copyTree copies the files and links below src on the test filesystem to dst, as the installation copies the
// overlay into the new system.
func copyTree(src, dst string) {
	ExpectWithOffset(1, vfs.WalkDirFs(tfs, src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		to := filepath.Join(dst, strings.TrimPrefix(path, src))
		if err = vfs.MkdirAll(tfs, filepath.Dir(to), vfs.DirPerm); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := tfs.Readlink(path)
			if err != nil {
				return err
			}
			_ = tfs.Remove(to)
			return tfs.Symlink(target, to)
		}
		return vfs.CopyFile(tfs, path, to)
	})).To(Succeed())
}

// failedCommand is the error the runner returns for a command that printed stderr on its standard error and exited
// with status 1, as a real grub2-editenv does when it cannot write.
func failedCommand(stderr string) error {
	_, err := exec.Command("sh", "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", stderr).Output()
	ExpectWithOffset(1, err).To(HaveOccurred())
	return err
}

func arm() *migrate.ArmResult {
	res, err := m().Arm(cfg.Trial.Assessment())
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return res
}

func assessmentState() bootassessment.State {
	st := bootassessment.State{}
	ExpectWithOffset(1, json.Unmarshal([]byte(read(assessDir+"/state.json")), &st)).To(Succeed())
	return st
}

// bootNew makes the running system the new one, booted as bootID.
func bootNew(bootID string) {
	write("/proc/cmdline", "BOOT_IMAGE=/sles/vmlinuz "+snapshot1)
	write("/proc/sys/kernel/random/boot_id", bootID+"\n")
}

// bootOld makes the running system the old one, booted as bootID.
func bootOld(bootID string) {
	write("/proc/cmdline", e1Cmdline)
	write("/proc/sys/kernel/random/boot_id", bootID+"\n")
}

var _ = Describe("Migration", Label("migrate"), func() {
	BeforeEach(func() {
		// on the new system COS_OEM is where the old one has it, so that both see the same grubenv here
		cfg.OEMMountPoint = "/oem"
		cfg.Trial = migrate.TrialConfig{Timeout: 900, RootWait: 300, Stable: 30, HealthCommand: "/bin/sh /var/lib/check.sh"}
	})

	Describe("arm", func() {
		It("starts the new system once, bounded, with the old system staying the default", func() {
			installedSystem()
			res := arm()
			Expect(res.TrialSnapshot).To(Equal(1))
			Expect(res.Entry).To(Equal("e3m"))

			// the new ESP: a bounded trial entry, started once; its default entry as it was
			Expect(grubVars(newESP + "/grubenv")).To(HaveKeyWithValue("entries", "active recovery 1 trial"))
			Expect(grubVars(newESP + "/grubenv")).To(HaveKeyWithValue("next_entry", "trial"))
			Expect(grubVars(newESP + "/loader/entries/trial")["cmdline"]).To(Equal(snapshot1 + " rd.timeout=300 rd.emergency=reboot rd.shell=0"))
			Expect(grubVars(newESP + "/loader/entries/active")["cmdline"]).To(Equal(snapshot1))

			// the new /var: the trial, with the old system as its fallback
			st := assessmentState()
			Expect(st.State).To(Equal(bootassessment.StateArmed))
			Expect(st.TrialSnapshot).To(Equal(1))
			Expect(st.ArmedBootID).To(Equal("boot-a"))
			Expect(st.Fallback).To(Equal(migrate.FallbackKind))
			Expect(st.FallbackName).To(Equal(migrate.FallbackName))
			Expect(st.FallbackData).To(MatchJSON(`{"grubEnv":"/oem/grubenv","stateDir":"` + stateDir + `","entry":"e3m"}`))
			Expect(st.Config).To(Equal(bootassessment.Config{Timeout: 900, RootWait: 300, Stable: 30, HealthCommand: "/bin/sh /var/lib/check.sh"}))

			// the old boot loader: the menu entry once, the one-shot boot; its default unchanged
			grubcustom := read(stateMount + "/grubcustom")
			Expect(grubcustom).To(HavePrefix("set timeout=5\nmenuentry \"Elemental 3 (migrated system)\" --id e3m {\n"))
			Expect(grubcustom).To(ContainSubstring("  search --no-floppy --label --set=e3esp EFI\n  chainloader ($e3esp)/EFI/ELEMENTAL/bootx64.efi\n"))
			// if EFI/ELEMENTAL cannot be started, the new ESP's second boot path is
			Expect(grubcustom).To(ContainSubstring("  chainloader ($e3esp)/EFI/ELEMENTAL/bootx64.efi\n  boot\n  chainloader ($e3esp)/EFI/BOOT/bootx64.efi\n}\n"))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("next_entry", "e3m"))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", ""))
			Expect(runner.MatchMilestones([][]string{
				{"grub2-editenv", newESP + "/.grubenv.new", "set", "entries=active recovery 1 trial"},
				{"grub2-editenv", newESP + "/.grubenv.new", "set", "next_entry=trial"},
				{"mount", "-o", "remount,rw", stateMount},
				{"mount", "-o", "remount,ro", stateMount},
				{"grub2-editenv", oldGrubEnv, "set", "next_entry=e3m"},
			})).To(Succeed())
			mounts, err := mounter.List()
			Expect(err).NotTo(HaveOccurred())
			Expect(mounts).To(BeEmpty())

			ms := readState()
			Expect(ms.Phase).To(Equal(migrate.PhaseArmed))
			Expect(ms.ArmedBootID).To(Equal("boot-a"))
			Expect(ms.TrialSnapshot).To(Equal(1))
			Expect(status().Next).To(Equal("reboot"))
			Expect(changes()).To(BeEmpty())
		})
		It("can be repeated before the reboot, adding the menu entry once", func() {
			installedSystem()
			arm()
			arm()
			Expect(strings.Count(read(stateMount+"/grubcustom"), "--id e3m ")).To(Equal(1))
			Expect(grubVars(newESP + "/grubenv")).To(HaveKeyWithValue("entries", "active recovery 1 trial"))
			Expect(readState().Phase).To(Equal(migrate.PhaseArmed))
		})
		DescribeTable("refuses, changing nothing",
			func(setup func(), msg string) {
				installedSystem()
				setup()
				before := read(stateFile)
				_, err := m().Arm(cfg.Trial.Assessment())
				Expect(err).To(MatchError(ContainSubstring(msg)))
				Expect(read(stateFile)).To(Equal(before))
				Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
				Expect(exists(newESP + "/loader/entries/trial")).To(BeFalse())
			},
			Entry("before install", func() { write(stateFile, `{"phase":"prepared"}`) }, "the migration is in phase prepared: arm runs after install"),
			Entry("while install is pending", func() { write(stateFile, `{"phase":"prepared","pending":"install"}`) },
				"the sub-step install did not finish"),
			Entry("on the new system", func() { bootNew("boot-b") }, "arm runs on the old system; this host is elemental3"),
			Entry("after a trial that ended", func() { write(stateFile, `{"phase":"armed","armedBootID":"boot-0"}`) },
				"the new system was armed on boot boot-0 and the old system runs"),
			Entry("after a failed trial", func() {
				write(stateFile, `{"phase":"installed","pending":"arm","armedBootID":"boot-a","trialFailure":"snapshot 1 failed"}`)
			}, "the last trial of the new system failed (snapshot 1 failed)"),
			Entry("when COS_STATE is not mounted", func() { disk.byPath("/dev/vda4").mounts = nil }, "COS_STATE and COS_OEM must be mounted"),
			Entry("with trial settings that cannot work", func() { cfg.Trial.Stable = 900 }, "must be shorter than the trial timeout"),
		)
		DescribeTable("leaves the old system the next boot when it stops, records why, and finishes when run again",
			func(setup func(), msg string) {
				installedSystem()
				setup()
				_, err := m().Arm(cfg.Trial.Assessment())
				Expect(err).To(MatchError(ContainSubstring(msg)))
				Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
				Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", ""))
				st := status()
				Expect(st.Phase).To(Equal(migrate.PhaseInstalled))
				Expect(st.Pending).To(Equal(migrate.StepArm))
				Expect(st.Next).To(Equal(migrate.StepArm))
				Expect(st.Cause).To(ContainSubstring(msg))
				mounts, _ := mounter.List()
				Expect(mounts).To(BeEmpty())

				disk.fail = map[string]error{}
				write(assessDir+"/bin/elemental3ctl", "the tool copy")
				arm()
				Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("next_entry", "e3m"))
				Expect(readState().Phase).To(Equal(migrate.PhaseArmed))
			},
			Entry("the trial entry cannot be listed on the new ESP", func() {
				disk.fail["grub2-editenv "+newESP+"/.grubenv.new set entries"] = fmt.Errorf("ESP write failed")
			}, "ESP write failed"),
			Entry("the new system has no boot assessment", func() {
				Expect(tfs.RemoveAll(assessDir)).To(Succeed())
			}, "the new system has no boot assessment"),
			Entry("COS_STATE cannot be made writable", func() {
				disk.fail["mount -o remount,rw"] = fmt.Errorf("read-only file system")
			}, "read-only file system"),
			Entry("the one-shot boot cannot be written", func() {
				disk.fail["grub2-editenv "+oldGrubEnv+" set next_entry"] = fmt.Errorf("no space left on device")
			}, "no space left on device"),
		)
		It("says why the one-shot boot could not be written, and logs armed only once it is written", func() {
			installedSystem()
			logged := &bytes.Buffer{}
			s.Logger().SetOutput(logged)
			// L45: COS_OEM's grubenv made immutable; grub2-editenv says why on its standard error only (its text there)
			disk.fail["grub2-editenv "+oldGrubEnv+" set next_entry"] = failedCommand(
				"grub2-editenv: error: cannot open `/oem/grubenv': Operation not permitted.")
			_, err := m().Arm(cfg.Trial.Assessment())
			const cause = "grub2-editenv " + oldGrubEnv + " set next_entry=e3m: exit status 1: " +
				"grub2-editenv: error: cannot open `/oem/grubenv': Operation not permitted."
			Expect(err).To(MatchError(ContainSubstring(cause)))
			Expect(status().Cause).To(ContainSubstring(cause))
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			// the boot assessment's state is in the new /var, but nothing says armed
			Expect(assessmentState().State).To(Equal(bootassessment.StateArmed))
			Expect(logged.String()).NotTo(ContainSubstring("ELEMENTAL-BOOT-ASSESSMENT: armed"))
			Expect(logged.String()).NotTo(ContainSubstring("armed: the next boot"))

			logged.Reset()
			arm()
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("next_entry", "e3m"))
			Expect(strings.Count(logged.String(), "ELEMENTAL-BOOT-ASSESSMENT: armed: the next boot starts snapshot 1 once on trial; "+
				migrate.FallbackName+" stays the default")).To(Equal(1))
			Expect(strings.Count(logged.String(), "armed: the next boot starts the new system (snapshot 1) once on trial")).To(Equal(1))
		})
		It("ends the error with how the command ended when it printed nothing", func() {
			installedSystem()
			disk.fail["grub2-editenv "+oldGrubEnv+" set next_entry"] = failedCommand("")
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(err).To(MatchError(ContainSubstring("set next_entry=e3m: exit status 1")))
			Expect(err.Error()).NotTo(ContainSubstring("exit status 1: "))
		})
		It("makes COS_STATE read-only again when the menu entry cannot be written", func() {
			installedSystem()
			Expect(tfs.Chmod(stateMount, 0o555)).To(Succeed())
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(tfs.Chmod(stateMount, 0o755)).To(Succeed())
			if err == nil {
				Skip("the test runs as root: the directory stays writable")
			}
			Expect(runner.IncludesCmds([][]string{{"mount", "-o", "remount,ro", stateMount}})).To(Succeed())
		})
	})

	Describe("the trial boot of the new system", func() {
		var ba func() *bootassessment.Manager
		var healthy bool
		BeforeEach(func() {
			healthy = true
			clock := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
			prev := runner.SideEffect
			runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
				if cmd == "/bin/sh" {
					if healthy {
						return []byte("node is Ready\n"), nil
					}
					return []byte("node is NotReady\n"), fmt.Errorf("exit status 1")
				}
				return prev(cmd, args...)
			}
			ba = func() *bootassessment.Manager {
				// the new system sees its ESP and /var where arm wrote them
				return bootassessment.New(s, bootloader.NewGrub(s), bootassessment.WithESP(newESP), bootassessment.WithDir(assessDir),
					bootassessment.WithClock(func() time.Time { return clock }, func(_ context.Context, d time.Duration) error {
						clock = clock.Add(d)
						return nil
					}),
					bootassessment.WithForeign(migrate.FallbackKind, migrate.NewTrialFallback(s,
						migrate.WithClock(func() time.Time { return time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC) }))))
			}
			installedSystem()
			arm()
			bootNew("boot-b")
			runner.ClearCmds()
		})
		It("passes: the new system becomes the old boot loader's default, without the bound", func() {
			Expect(status().Next).To(Equal("confirm"))
			Expect(ba().Assess(context.Background())).To(Succeed())
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
			Expect(grubVars(newESP + "/loader/entries/active")["cmdline"]).To(Equal(snapshot1))
			Expect(exists(newESP + "/loader/entries/trial")).To(BeFalse())
			Expect(assessmentState().State).To(Equal(bootassessment.StateConfirmed))
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseConfirmed))
			Expect(st.Next).To(Equal("cleanup"))
			Expect(st.Cause).To(BeEmpty())
		})
		It("fails: the cause is recorded for the old system, which the reboot starts", func() {
			healthy = false
			Expect(ba().Assess(context.Background())).To(MatchError(ContainSubstring("snapshot 1 failed its trial boot")))
			Expect(runner.IncludesCmds([][]string{{"systemctl", "reboot", "--force"}})).To(Succeed())
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", ""))
			Expect(readState().TrialFailure).To(ContainSubstring("the health check did not hold for 30 s within 900 s"))

			bootOld("boot-c")
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(st.Cause).To(HavePrefix("snapshot 1 failed its trial boot: the health check did not hold"))
			Expect(st.Cause).To(HaveSuffix("; the host runs the old system"))
			Expect(st.Next).To(Equal("clear"))
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(err).To(MatchError(ContainSubstring("the last trial of the new system failed")))

			Expect(m().RollBackOld()).To(Succeed())
			Expect(readState().Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(readState().Cause).To(Equal(st.Cause))
			Expect(m().Clear()).To(Succeed())
			Expect(readState()).To(Equal(migrate.State{Phase: migrate.PhaseCleared, Plan: readState().Plan, Updated: "2026-12-21T10:00:00Z"}))
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			Expect(status().Next).To(Equal("check"))
			_, err = m().Repartition(true)
			Expect(err).NotTo(HaveOccurred())
		})
		It("never reached its assessment: the old system reports it rolled back", func() {
			bootOld("boot-c")
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(st.Cause).To(Equal("the host was armed on boot boot-a and runs the old system on boot boot-c: " +
				"the new system did not pass its trial boot"))
			Expect(m().Clear()).To(Succeed())
			Expect(readState().Phase).To(Equal(migrate.PhaseCleared))
		})
		It("is rolled back by the operator on the new system after the confirm, with the cause recorded", func() {
			Expect(ba().Assess(context.Background())).To(Succeed())
			Expect(m().CheckTrialStep("rollback")).To(Succeed())
			Expect(ba().Rollback(true)).To(Succeed())
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("saved_entry"))
			Expect(runner.IncludesCmds([][]string{{"systemctl", "reboot"}})).To(Succeed())
			st := readState()
			Expect(st.Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(st.Cause).To(Equal("rolled back to the old system (Elemental 1) by the operator; the trial of snapshot 1 was confirmed, " +
				"snapshot 1 was running"))
			bootOld("boot-c")
			Expect(status().Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(status().Next).To(Equal("clear"))
		})
		It("finishes a confirm the old boot loader's grubenv refused, and the old system stays the default meanwhile", func() {
			disk.fail["grub2-editenv "+oldGrubEnv+" set saved_entry"] = fmt.Errorf("COS_OEM is read-only")
			Expect(ba().Assess(context.Background())).To(MatchError(ContainSubstring("COS_OEM is read-only")))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", ""))
			Expect(readState().Phase).To(Equal(migrate.PhaseArmed))
			Expect(ba().Assess(context.Background())).To(Succeed())
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
			Expect(readState().Phase).To(Equal(migrate.PhaseConfirmed))
		})
		It("refuses a rollback once the removal of the old partitions started", func() {
			Expect(ba().Assess(context.Background())).To(Succeed())
			st := readState()
			st.Cleanup = "prepared"
			data, _ := json.Marshal(st)
			write(stateFile, string(data))
			Expect(m().CheckTrialStep("rollback")).To(MatchError(ContainSubstring("there is no way back")))
			Expect(ba().Rollback(false)).To(MatchError(ContainSubstring("there is no way back")))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
		})
		It("fails when COS_PERSISTENT does not hold the migration's state", func() {
			Expect(tfs.Remove(stateFile)).To(Succeed())
			Expect(ba().Assess(context.Background())).To(MatchError(ContainSubstring("no migration state in " + stateDir)))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", ""))
		})
	})

	Describe("rollback on the old system", func() {
		BeforeEach(func() {
			installedSystem()
		})
		It("disarms the one-shot boot of the new system before the reboot", func() {
			arm()
			Expect(m().RollBackOld()).To(Succeed())
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseRolledBack))
			Expect(st.Cause).To(Equal("the trial boot of the new system was disarmed by the operator before it started"))
			Expect(m().RollBackOld()).To(Succeed())
		})
		It("makes the old system the default again after a confirm", func() {
			write(stateFile, `{"phase":"confirmed"}`)
			write(oldGrubEnv, "saved_entry=e3m\n")
			Expect(m().RollBackOld()).To(Succeed())
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("saved_entry"))
			Expect(readState().Cause).To(Equal("rolled back to the old system by the operator, on the old system, after the confirm"))
		})
		DescribeTable("refuses",
			func(state, msg string) {
				write(stateFile, state)
				Expect(m().RollBackOld()).To(MatchError(ContainSubstring(msg)))
			},
			Entry("before arm", `{"phase":"installed"}`, "nothing to roll back: the migration is in phase installed"),
			Entry("after cleanup started", `{"phase":"confirmed","cleanup":"prepared"}`, "there is no way back"),
		)
		It("runs on the old system only", func() {
			bootNew("boot-b")
			Expect(m().RollBackOld()).To(MatchError(ContainSubstring("this host is elemental3")))
		})
	})

	Describe("clear", func() {
		DescribeTable("refuses while the migration has not stopped",
			func(state, msg string) {
				installedSystem()
				write(stateFile, state)
				Expect(m().Clear()).To(MatchError(ContainSubstring(msg)))
			},
			Entry("installed", `{"phase":"installed"}`, "the migration is in phase installed: clear runs after a rollback or a refusal"),
			Entry("armed on this boot", `{"phase":"armed","armedBootID":"boot-a"}`, "in phase armed"),
			Entry("confirmed", `{"phase":"confirmed"}`, "in phase confirmed"),
		)
		It("runs on the old system only", func() {
			write(stateFile, `{"phase":"rolled-back"}`)
			write("/proc/cmdline", e3Cmdline)
			Expect(m().Clear()).To(MatchError(ContainSubstring("clear runs on the old system")))
		})
		It("clears a refusal", func() {
			write(stateFile, `{"phase":"refused","cause":"multipathd.service is enabled"}`)
			Expect(m().Clear()).To(Succeed())
			Expect(status().Phase).To(Equal(migrate.PhaseCleared))
			Expect(status().Cause).To(BeEmpty())
		})
	})

	Describe("configuration of the trial", func() {
		It("has the boot assessment's defaults", func() {
			Expect(migrate.DefaultConfig().Trial.Assessment()).To(Equal(bootassessment.DefaultConfig()))
		})
		It("reads the trial settings and refuses ones a trial cannot work with", func() {
			write("/etc/migrate.yaml", "trial: {timeout: 1500, rootWait: 300, stable: 30, healthCommand: /bin/true}\n")
			c, err := migrate.LoadConfig(tfs, "/etc/migrate.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Trial).To(Equal(migrate.TrialConfig{Timeout: 1500, RootWait: 300, Stable: 30, HealthCommand: "/bin/true"}))
			write("/etc/migrate.yaml", "trial: {timeout: 0}\n")
			_, err = migrate.LoadConfig(tfs, "/etc/migrate.yaml")
			Expect(err).To(MatchError(ContainSubstring("trial: ")))
		})
	})
})
