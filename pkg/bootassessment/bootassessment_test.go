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

package bootassessment_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

func TestBootAssessmentSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Boot assessment test suite")
}

const (
	newRoot  = "/new/root"
	esp      = "/boot"
	stateDir = bootassessment.DefaultDir
	exe      = "/usr/bin/elemental3ctl"
	copyPath = stateDir + "/bin/elemental3ctl"
)

var _ = Describe("Boot assessment", Label("bootassessment"), func() {
	var tfs vfs.FS
	var cleanup func()
	var runner *sysmock.Runner
	var grub *bootloader.Grub
	var m *bootassessment.Manager
	var now time.Time
	var healthy func() bool
	var defaults []int
	var setDefaultErr error
	// the default snapshot as snapper reports it, whether it carries the mark of an unfinished upgrade, a read error
	var defaultSnap int
	var unfinished bool
	var defaultErr error
	var failSet func(path string, vars []string) error
	var logged *bytes.Buffer
	var cfg bootassessment.Config
	var chconErr, probeErr error
	var system *sys.System
	// what 'snapper list' reports to a manager that uses snapper itself
	var snapperList string

	write := func(path, content string) {
		ExpectWithOffset(1, vfs.MkdirAll(tfs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
		ExpectWithOffset(1, tfs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
	}
	read := func(path string) string {
		data, err := tfs.ReadFile(path)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return string(data)
	}
	exists := func(path string) bool {
		ok, _ := vfs.Exists(tfs, path)
		return ok
	}
	cmdline := func(id int) string {
		return fmt.Sprintf("root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/%d/snapshot quiet", id)
	}
	value := func(path, key string) string {
		for line := range strings.SplitSeq(read(path), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok && k == key {
				return v
			}
		}
		return ""
	}
	entry := func(id, key string) string { return value(esp+"/loader/entries/"+id, key) }
	// boot makes the running system snapshot id, booted as the given boot.
	boot := func(id int, bootID string) {
		write("/proc/cmdline", cmdline(id))
		write("/proc/sys/kernel/random/boot_id", bootID+"\n")
	}
	state := func() bootassessment.State {
		st := bootassessment.State{}
		ExpectWithOffset(1, json.Unmarshal([]byte(read(stateDir+"/state.json")), &st)).To(Succeed())
		return st
	}
	status := func() bootassessment.Status {
		st, err := m.Status()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return st
	}
	reboots := func() [][]string {
		var cmds [][]string
		for _, cmd := range runner.GetCmds() {
			if len(cmd) > 1 && cmd[0] == "systemctl" && cmd[1] == "reboot" {
				cmds = append(cmds, cmd)
			}
		}
		return cmds
	}
	// arm runs what 'upgrade --trial' runs around the upgrade: snapshot 2 on trial, snapshot 1 runs.
	arm := func() {
		fallback, err := m.Prepare(cfg)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, fallback).To(Equal(1))
		ExpectWithOffset(1, m.Begin(2, fallback, cfg)).To(Succeed())
		write(newRoot+"/usr/lib/modules/6.14.4-1-default/initrd", "initrd of snapshot 2")
		ExpectWithOffset(1, grub.Install(bootloader.InstallCtx{
			RootDir: newRoot, Target: esp, ESPLabel: "EFI", EntryID: "2", KernelCmdline: cmdline(2),
			Trial: &bootloader.TrialCtx{FallbackID: "1", RootWait: cfg.RootWait},
		})).To(Succeed())
		ExpectWithOffset(1, m.Armed()).To(Succeed())
	}

	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(map[string]any{})
		Expect(err).NotTo(HaveOccurred())
		now = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
		healthy = func() bool { return true }
		defaults = nil
		setDefaultErr = nil
		defaultSnap, unfinished, defaultErr = 0, false, nil
		failSet = nil
		cfg = bootassessment.DefaultConfig()
		chconErr, probeErr = nil, nil
		foreign = &fakeForeign{}
		runner = sysmock.NewRunner()
		grubenv := editenv(tfs, func(path string, vars []string) error {
			if failSet != nil {
				return failSet(path, vars)
			}
			return nil
		})
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			switch command {
			case "grub2-editenv", "rsync":
				return grubenv(command, args...)
			case "systemctl":
				if args[0] == "is-active" {
					if healthy() {
						return []byte("active\n"), nil
					}
					return []byte("activating\n"), fmt.Errorf("exit status 3")
				}
				return nil, nil
			case "chcon":
				if chconErr != nil {
					return []byte("chcon: failed to change context\n"), chconErr
				}
				return nil, nil
			case "systemd-run":
				if probeErr != nil {
					return []byte("Job for elemental-boot-assessment-check.service failed.\n"), probeErr
				}
				return []byte("v3.2.0\n"), nil
			case "snapper":
				if slices.Contains(args, "list") {
					return []byte(snapperList), nil
				}
				return nil, nil
			case "btrfs":
				return nil, nil
			case "/bin/sh":
				if healthy() {
					return []byte("node is Ready\n"), nil
				}
				return []byte("checking\nnode is NotReady\n"), fmt.Errorf("exit status 1")
			}
			return nil, fmt.Errorf("unexpected command %s", command)
		}
		logged = &bytes.Buffer{}
		s, err := sys.NewSystem(
			sys.WithSyscall(&sysmock.Syscall{}), sys.WithRunner(runner), sys.WithFS(tfs),
			sys.WithLogger(log.New(log.WithBuffer(logged))), sys.WithMounter(sysmock.NewMounter()),
		)
		Expect(err).NotTo(HaveOccurred())
		system = s
		snapperList = `{"root": [{"number": 1, "default": true, "active": true, "userdata": null}]}`
		grub = bootloader.NewGrub(s, bootloader.WithFreeSpace(func(string) (uint64, uint64, error) { return 1 << 30, 4096, nil }))
		m = bootassessment.New(s, grub,
			bootassessment.WithESP(esp),
			bootassessment.WithClock(
				func() time.Time { return now },
				func(ctx context.Context, d time.Duration) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					now = now.Add(d)
					return nil
				}),
			bootassessment.WithSetDefault(func(id int) error {
				if setDefaultErr != nil {
					return setDefaultErr
				}
				defaults = append(defaults, id)
				return nil
			}),
			// as after an upgrade's commit unless a test says otherwise: the tried snapshot is the default
			bootassessment.WithDefaultSnapshot(func(id int) (int, bool, error) {
				if defaultErr != nil {
					return 0, false, defaultErr
				}
				if defaultSnap == 0 {
					return id, false, nil
				}
				return defaultSnap, unfinished, nil
			}),
			bootassessment.WithExecutable(func() (string, error) { return exe, nil }),
			bootassessment.WithForeign("other-os", foreign),
		)

		// the OS tree the boot loader installs from
		write(newRoot+"/usr/share/efi/x86_64/shim.efi", "shim")
		write(newRoot+"/usr/share/efi/x86_64/MokManager.efi", "MokManager")
		write(newRoot+"/usr/share/efi/x86_64/grub.efi", "grub")
		Expect(vfs.MkdirAll(tfs, newRoot+"/usr/share/grub2", vfs.DirPerm)).To(Succeed())
		write(newRoot+"/etc/os-release", "ID=sles\nPRETTY_NAME=SLES")
		write(newRoot+"/usr/lib/modules/6.14.4-1-default/vmlinuz", "kernel")
		write(newRoot+"/usr/lib/modules/6.14.4-1-default/.vmlinuz.hmac", "hmac")
		write(newRoot+"/usr/lib/modules/6.14.4-1-default/initrd", "initrd of snapshot 1")
		write(exe, "the running tool")
		// snapshot 1 is installed and runs
		Expect(grub.Install(bootloader.InstallCtx{
			RootDir: newRoot, Target: esp, ESPLabel: "EFI", EntryID: "1", KernelCmdline: cmdline(1), RecKernelCmdline: "recovery",
		})).To(Succeed())
		boot(1, "boot-a")
	})
	AfterEach(func() {
		cleanup()
	})

	Describe("arming", func() {
		It("installs the unit and the tool copy it runs, and records the trial", func() {
			arm()
			unit := read("/etc/systemd/system/" + bootassessment.UnitName)
			Expect(unit).To(ContainSubstring("ExecStart=" + copyPath + " boot assess\n"))
			Expect(unit).To(ContainSubstring("ConditionPathExists=" + copyPath + "\n"))
			Expect(unit).To(ContainSubstring("WantedBy=sysinit.target"))
			link, err := tfs.Readlink("/etc/systemd/system/sysinit.target.wants/" + bootassessment.UnitName)
			Expect(err).NotTo(HaveOccurred())
			Expect(link).To(Equal("../" + bootassessment.UnitName))
			Expect(read(copyPath)).To(Equal("the running tool"))

			st := state()
			Expect(st.State).To(Equal(bootassessment.StateArmed))
			Expect(st.Pending).To(BeEmpty())
			Expect(st.TrialSnapshot).To(Equal(2))
			Expect(st.FallbackSnapshot).To(Equal(1))
			Expect(st.ArmedBootID).To(Equal("boot-a"))
			Expect(st.Config).To(Equal(cfg))
		})
		It("writes the unit into another root, such as the new snapshot", func() {
			Expect(m.InstallUnit(newRoot)).To(Succeed())
			Expect(exists(newRoot + "/etc/systemd/system/" + bootassessment.UnitName)).To(BeTrue())
			Expect(m.InstallUnit(newRoot)).To(Succeed())
		})
		DescribeTable("is refused before anything is written",
			func(prepare func(), message string) {
				prepare()
				_, err := m.Prepare(cfg)
				Expect(err).To(MatchError(ContainSubstring(message)))
				Expect(exists(copyPath)).To(BeFalse())
				Expect(exists("/etc/systemd/system/" + bootassessment.UnitName)).To(BeFalse())
			},
			Entry("with a timeout of 0", func() { cfg.Timeout = 0 }, "must be positive"),
			Entry("with a root device wait of 0", func() { cfg.RootWait = 0 }, "must be positive"),
			Entry("with a stable time as long as the timeout", func() { cfg.Stable = cfg.Timeout }, "must be shorter"),
			Entry("when the running snapshot is not the default entry's", func() { boot(5, "boot-a") },
				"snapshot 5 runs, but the default boot entry starts snapshot 1"),
			Entry("when the running snapshot is unknown", func() { write("/proc/cmdline", "root=/dev/sda2") },
				"cannot tell which snapshot runs"),
			Entry("while another trial is armed", func() {
				Expect(m.Begin(7, 1, cfg)).To(Succeed())
				Expect(m.Armed()).To(Succeed())
			}, "the trial of snapshot 7 is still pending"),
		)
		It("finishes the fallback of the last trial before it arms the next", func() {
			arm()
			boot(1, "boot-b") // the trial boot never reached the unit
			_, err := m.Prepare(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(defaults).To(Equal([]int{1}))
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
		})
		It("forgets a trial whose upgrade failed", func() {
			_, err := m.Prepare(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(m.Begin(2, 1, cfg)).To(Succeed())
			Expect(m.Abort()).To(Succeed())
			Expect(exists(stateDir + "/state.json")).To(BeFalse())
			Expect(exists(copyPath)).To(BeFalse())
			Expect(status().State).To(Equal(bootassessment.StateNone))
		})
	})

	Describe("the tool copy under SELinux", func() {
		probe := []string{"systemd-run", "--wait", "--collect", "--quiet", "--service-type=oneshot",
			"--unit=elemental-boot-assessment-check.service", "--property=DefaultDependencies=no", copyPath, "version"}
		chcon := []string{"chcon", "-t", "bin_t", copyPath}
		count := func(cmd []string) int {
			n := 0
			for _, c := range runner.GetCmds() {
				if slices.Equal(c, cmd) {
					n++
				}
			}
			return n
		}
		enableSELinux := func() { write("/sys/fs/selinux/enforce", "1") }

		It("has the unit set the type of the copy again before every start", func() {
			arm()
			unit := read("/etc/systemd/system/" + bootassessment.UnitName)
			Expect(unit).To(ContainSubstring("ExecStartPre=-/usr/bin/chcon -t bin_t " + copyPath + "\nExecStart=" + copyPath + " boot assess\n"))
			Expect(m.InstallUnit(newRoot)).To(Succeed())
			Expect(read(newRoot + "/etc/systemd/system/" + bootassessment.UnitName)).To(Equal(unit))
		})
		It("labels the copy bin_t and has systemd start it before it arms", func() {
			enableSELinux()
			arm()
			Expect(runner.IncludesCmds([][]string{chcon, probe})).To(Succeed())
			Expect(count(chcon)).To(Equal(1))
			cmds := runner.GetCmds()
			Expect(slices.IndexFunc(cmds, func(c []string) bool { return slices.Equal(c, chcon) })).To(
				BeNumerically("<", slices.IndexFunc(cmds, func(c []string) bool { return slices.Equal(c, probe) })))
			Expect(state().State).To(Equal(bootassessment.StateArmed))
		})
		It("checks a copy that is there already: labels it and has systemd start it, changing nothing else", func() {
			enableSELinux()
			write(copyPath, "a copy another system installed")
			runner.ClearCmds()
			Expect(m.CheckCopy()).To(Succeed())
			Expect(runner.CmdsMatch([][]string{chcon, probe})).To(Succeed())
			Expect(read(copyPath)).To(Equal("a copy another system installed"))
			Expect(exists(stateDir + "/state.json")).To(BeFalse())
			Expect(exists("/etc/systemd/system/" + bootassessment.UnitName)).To(BeFalse())
		})
		It("fails the check of a copy that is missing or that systemd cannot start, and keeps the copy", func() {
			runner.ClearCmds()
			Expect(m.CheckCopy()).To(MatchError(ContainSubstring("the tool copy '" + copyPath + "' is missing")))
			Expect(runner.GetCmds()).To(BeEmpty())
			write(copyPath, "a copy")
			probeErr = fmt.Errorf("exit status 1")
			Expect(m.CheckCopy()).To(MatchError(ContainSubstring("systemd could not start the tool copy")))
			Expect(exists(copyPath)).To(BeTrue())
		})
		It("does not label without SELinux, and still has systemd start the copy", func() {
			arm()
			Expect(count(chcon)).To(Equal(0))
			Expect(count(probe)).To(Equal(1))
		})
		It("labels the copy again on request, e.g. after a relabel, only where SELinux is enabled", func() {
			Expect(m.LabelCopy()).To(Succeed())
			Expect(count(chcon)).To(Equal(0))
			enableSELinux()
			Expect(m.LabelCopy()).To(Succeed())
			Expect(count(chcon)).To(Equal(1))
		})
		DescribeTable("refuses the trial before anything is armed when the copy cannot be made runnable",
			func(prepare func(), message string) {
				prepare()
				_, err := m.Prepare(cfg)
				Expect(err).To(MatchError(And(
					ContainSubstring("no trial is armed: the boot assessment would give no verdict"),
					ContainSubstring(message))))
				Expect(exists(copyPath)).To(BeFalse())
				Expect(exists(stateDir + "/state.json")).To(BeFalse())
				Expect(exists("/etc/systemd/system/" + bootassessment.UnitName)).To(BeFalse())
				Expect(exists("/etc/systemd/system/sysinit.target.wants/" + bootassessment.UnitName)).To(BeFalse())
				Expect(status().State).To(Equal(bootassessment.StateNone))
				Expect(value(esp+"/grubenv", "next_entry")).To(BeEmpty())
			},
			Entry("when the type cannot be set", func() {
				enableSELinux()
				chconErr = fmt.Errorf("exit status 1")
			}, "setting the SELinux type 'bin_t' of '"+copyPath+"'"),
			Entry("when systemd cannot start the labelled copy", func() {
				enableSELinux()
				probeErr = fmt.Errorf("exit status 1")
			}, "systemd could not start the tool copy '"+copyPath+"'"),
			Entry("when systemd cannot start the copy without SELinux (e.g. /var mounted noexec)", func() {
				probeErr = fmt.Errorf("exit status 1")
			}, "Job for elemental-boot-assessment-check.service failed."),
		)
	})

	Describe("the trial boot", func() {
		BeforeEach(func() {
			arm()
			boot(2, "boot-b")
		})
		It("confirms a healthy snapshot once the check held for the stable time", func() {
			start := now
			Expect(m.Assess(context.Background())).To(Succeed())

			Expect(now.Sub(start)).To(BeNumerically(">=", time.Duration(cfg.Stable)*time.Second))
			st := state()
			Expect(st.State).To(Equal(bootassessment.StateConfirmed))
			Expect(st.TrialBootID).To(Equal("boot-b"))
			Expect(entry("active", "cmdline")).To(Equal(cmdline(2)))
			Expect(entry("active", "initrd")).To(Equal(entry("2", "initrd")))
			Expect(value(esp+"/grubenv", "entries")).To(Equal("active 2 1 recovery"))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
			Expect(exists(copyPath)).To(BeFalse())
			Expect(reboots()).To(BeEmpty())
			Expect(defaults).To(BeEmpty())
			Expect(runner.IncludesCmds([][]string{{"systemctl", "is-active", "multi-user.target"}})).To(Succeed())
		})
		It("puts the default snapshot right when the upgrade's change of it did not reach the disk (L46 3b)", func() {
			defaultSnap = 1
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(value(esp+"/grubenv", "entries")).To(Equal("active 2 1 recovery"))
			Expect(defaults).To(Equal([]int{2}))
			Expect(logged.String()).To(ContainSubstring("ELEMENTAL-BOOT-ASSESSMENT: default: snapshot 2 is the default snapshot now " +
				"(it was snapshot 1; the change of the upgrade's commit had not reached the disk)"))
			Expect(logged.String()).To(ContainSubstring("ELEMENTAL-BOOT-ASSESSMENT: confirmed: snapshot 2 passed its trial"))
		})
		It("clears the mark of an unfinished upgrade from the confirmed snapshot", func() {
			defaultSnap, unfinished = 2, true
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(defaults).To(Equal([]int{2}))
			Expect(logged.String()).To(ContainSubstring("it was already, but still marked as the snapshot of an unfinished upgrade"))
		})
		It("does not confirm before the default agrees, and finishes the confirm at the next boot", func() {
			defaultSnap, defaultErr = 1, fmt.Errorf("snapper list failed")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("reading the default snapshot: snapper list failed")))
			Expect(state().State).NotTo(Equal(bootassessment.StateConfirmed))
			Expect(status().Pending).To(Equal(bootassessment.PendingConfirm))
			Expect(reboots()).To(BeEmpty())

			defaultErr, setDefaultErr = nil, fmt.Errorf("snapper modify failed")
			boot(2, "boot-c")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("making snapshot 2 the default snapshot: snapper modify failed")))
			Expect(status().Pending).To(Equal(bootassessment.PendingConfirm))

			setDefaultErr = nil
			boot(2, "boot-d")
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(defaults).To(Equal([]int{2}))
			Expect(reboots()).To(BeEmpty())
		})
		It("puts the default right when the operator confirms a snapshot confirmed by an earlier tool", func() {
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(defaults).To(BeEmpty())
			defaultSnap = 1
			Expect(m.Confirm()).To(Succeed())
			Expect(defaults).To(Equal([]int{2}))
			By("changing nothing on another snapshot")
			boot(1, "boot-c")
			Expect(m.Confirm()).To(Succeed())
			Expect(defaults).To(Equal([]int{2}))
		})
		It("uses snapper and commits btrfs when it changes the default: on a confirm and on a fallback", func() {
			own := bootassessment.New(system, grub, bootassessment.WithESP(esp),
				bootassessment.WithClock(func() time.Time { return now }, func(_ context.Context, d time.Duration) error {
					now = now.Add(d)
					return nil
				}),
				bootassessment.WithExecutable(func() (string, error) { return exe, nil }))
			snapperList = `{"root": [{"number": 1, "default": true, "active": false, "userdata": null},
				{"number": 2, "default": false, "active": true, "userdata": {"update-in-progress": "yes"}}]}`
			runner.ClearCmds()
			Expect(own.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "-c", "root", "--jsonout", "list"},
				{"snapper", "--no-dbus", "modify", "--default", "--userdata", "update-in-progress=", "2"},
				{"btrfs", "filesystem", "sync", "/"},
			})).To(Succeed())

			By("a default that agrees is left alone")
			snapperList = `{"root": [{"number": 2, "default": true, "active": true, "userdata": null}]}`
			runner.ClearCmds()
			Expect(own.Confirm()).To(Succeed())
			Expect(runner.IncludesCmds([][]string{{"snapper", "--no-dbus", "modify"}})).NotTo(Succeed())

			By("a rollback makes the fallback the default on stable storage")
			runner.ClearCmds()
			Expect(own.Rollback(false)).To(Succeed())
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "modify", "--default", "--userdata", "update-in-progress=", "1"},
				{"btrfs", "filesystem", "sync", "/"},
			})).To(Succeed())
		})
		It("needs the check to hold without a break", func() {
			results := []bool{true, true, false, true}
			var failedAt time.Time
			healthy = func() bool {
				if len(results) == 0 {
					return true
				}
				ok := results[0]
				results = results[1:]
				if !ok {
					failedAt = now
				}
				return ok
			}
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(now.Sub(failedAt)).To(BeNumerically(">=", time.Duration(cfg.Stable)*time.Second))
		})
		It("runs the integrator's health command", func() {
			st := state()
			st.Config.HealthCommand = "node-ready --boot-id"
			data, err := json.Marshal(st)
			Expect(err).NotTo(HaveOccurred())
			write(stateDir+"/state.json", string(data))
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(runner.IncludesCmds([][]string{{"/bin/sh", "-c", "node-ready --boot-id"}})).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
		})
		It("falls back when the watchdog expires, with the cause recorded on both sides", func() {
			healthy = func() bool { return false }
			start := now
			err := m.Assess(context.Background())
			Expect(err).To(MatchError(ContainSubstring("snapshot 2 failed its trial boot: the health check did not hold for 60 s within 600 s")))
			Expect(err).To(MatchError(ContainSubstring("last result: activating (exit status 3)")))
			Expect(now.Sub(start)).To(Equal(600 * time.Second))
			Expect(reboots()).To(Equal([][]string{{"systemctl", "reboot", "--force"}}))
			Expect(state().Failure).To(ContainSubstring("failed its trial boot"))
			// the default entry was never changed: the boot loader starts snapshot 1
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
			Expect(status().State).To(Equal(bootassessment.StateTrial))
			Expect(status().Pending).To(Equal(bootassessment.PendingRollback))

			boot(1, "boot-c")
			Expect(status().State).To(Equal(bootassessment.StateRolledBack))
			Expect(m.Assess(context.Background())).To(Succeed())
			st := state()
			Expect(st.State).To(Equal(bootassessment.StateRolledBack))
			Expect(st.Pending).To(BeEmpty())
			Expect(st.Cause).To(ContainSubstring("snapshot 2 failed its trial boot"))
			Expect(defaults).To(Equal([]int{1}))
			Expect(value(esp+"/grubenv", "entries")).To(Equal("active 2 1 recovery"))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
			Expect(exists(copyPath)).To(BeFalse())
		})
		It("falls back if the snapshot starts again after its trial boot without a verdict", func() {
			ctx, cancel := context.WithCancel(context.Background())
			healthy = func() bool { cancel(); return false }
			Expect(m.Assess(ctx)).To(MatchError(context.Canceled))
			Expect(state().State).To(Equal(bootassessment.StateTrial))
			Expect(reboots()).To(BeEmpty())

			boot(2, "boot-c")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("started again after its trial boot without a verdict")))
			Expect(reboots()).To(HaveLen(1))
		})
		It("continues the trial with the time left when the unit restarts on the same boot", func() {
			ctx, cancel := context.WithCancel(context.Background())
			healthy = func() bool { cancel(); return false }
			Expect(m.Assess(ctx)).To(MatchError(context.Canceled))
			now = now.Add(590 * time.Second)
			healthy = func() bool { return false }
			Expect(m.Assess(context.Background())).To(HaveOccurred())
			Expect(now.Sub(time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC))).To(Equal(600 * time.Second))
		})
		It("can be confirmed by the integrator", func() {
			Expect(m.Confirm()).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(entry("active", "cmdline")).To(Equal(cmdline(2)))
			Expect(m.Confirm()).To(Succeed())
		})
		It("cannot be confirmed once it failed", func() {
			healthy = func() bool { return false }
			Expect(m.Assess(context.Background())).To(HaveOccurred())
			Expect(m.Confirm()).To(MatchError(ContainSubstring("cannot be confirmed")))
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
		})
		It("can be rolled back by the operator, who reboots to the fallback", func() {
			Expect(m.Rollback(true)).To(Succeed())
			st := state()
			Expect(st.State).To(Equal(bootassessment.StateRolledBack))
			Expect(st.Cause).To(Equal("rolled back to snapshot 1 by the operator; the trial of snapshot 2 was armed, snapshot 2 was running"))
			Expect(defaults).To(Equal([]int{1}))
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
			Expect(reboots()).To(Equal([][]string{{"systemctl", "reboot"}}))
		})
	})

	Describe("without a trial boot", func() {
		BeforeEach(func() {
			arm()
		})
		It("falls back with its cause if the trial boot never reached the unit", func() {
			boot(1, "boot-b")
			Expect(m.Assess(context.Background())).To(Succeed())
			st := state()
			Expect(st.State).To(Equal(bootassessment.StateRolledBack))
			Expect(st.Cause).To(Equal("snapshot 2 never reached its boot assessment (kernel, initrd or root device failure, " +
				"or a reset during the trial boot); the node came back on snapshot 1"))
			Expect(defaults).To(Equal([]int{1}))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
		})
		It("does nothing on the boot that armed it", func() {
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateArmed))
			Expect(value(esp+"/grubenv", "next_entry")).To(Equal("trial"))
		})
		It("can be disarmed by the operator before the reboot", func() {
			Expect(m.Rollback(true)).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateRolledBack))
			Expect(value(esp+"/grubenv", "next_entry")).To(BeEmpty())
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
			Expect(defaults).To(Equal([]int{1}))
			Expect(reboots()).To(BeEmpty())
			Expect(m.Rollback(false)).To(Succeed())
			Expect(defaults).To(Equal([]int{1}))
		})
		It("rolls back a confirmed snapshot", func() {
			boot(2, "boot-b")
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(m.Rollback(false)).To(Succeed())
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
			Expect(defaults).To(Equal([]int{1}))
			Expect(state().Cause).To(ContainSubstring("the trial of snapshot 2 was confirmed"))
		})
		It("refuses to confirm on the fallback", func() {
			boot(1, "boot-b")
			Expect(m.Confirm()).To(MatchError(ContainSubstring("this boot runs snapshot 1")))
		})
	})

	It("has nothing to roll back or confirm before any trial", func() {
		Expect(m.Rollback(false)).To(MatchError(ContainSubstring("no trial was armed")))
		Expect(m.Confirm()).To(MatchError(ContainSubstring("no trial to confirm")))
		Expect(m.Assess(context.Background())).To(Succeed())
	})

	Describe("interrupted steps", func() {
		expectBootableDefault := func(snapshot int) {
			ExpectWithOffset(1, entry("active", "cmdline")).To(Equal(cmdline(snapshot)))
			ExpectWithOffset(1, exists(esp+entry("active", "linux"))).To(BeTrue())
			ExpectWithOffset(1, exists(esp+entry("active", "initrd"))).To(BeTrue())
		}
		It("an arm that did not finish ends on the fallback", func() {
			_, err := m.Prepare(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(m.Begin(2, 1, cfg)).To(Succeed())
			write(newRoot+"/usr/lib/modules/6.14.4-1-default/initrd", "initrd of snapshot 2")
			Expect(grub.Install(bootloader.InstallCtx{
				RootDir: newRoot, Target: esp, ESPLabel: "EFI", EntryID: "2", KernelCmdline: cmdline(2),
				Trial: &bootloader.TrialCtx{FallbackID: "1", RootWait: 300},
			})).To(Succeed())
			// power lost here: the one-shot boot starts snapshot 2
			expectBootableDefault(1)
			Expect(status().Pending).To(Equal(bootassessment.PendingArm))

			boot(2, "boot-b")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("the arm of the trial of snapshot 2 did not finish")))
			Expect(reboots()).To(HaveLen(1))

			boot(1, "boot-c")
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateRolledBack))
			Expect(state().Cause).To(ContainSubstring("the arm of the trial of snapshot 2 did not finish"))
			expectBootableDefault(1)
		})
		It("a confirm that did not finish is finished on the next boot of the confirmed snapshot", func() {
			arm()
			boot(2, "boot-b")
			failSet = func(path string, vars []string) error {
				if isGrubEnv(path) && strings.HasPrefix(vars[0], "entries=") {
					return fmt.Errorf("ESP write failed")
				}
				return nil
			}
			Expect(m.Confirm()).To(MatchError(ContainSubstring("ESP write failed")))
			expectBootableDefault(2)
			Expect(status().State).To(Equal(bootassessment.StateTrial))
			Expect(status().Pending).To(Equal(bootassessment.PendingConfirm))

			failSet = nil
			boot(2, "boot-c")
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
			Expect(reboots()).To(BeEmpty())
		})
		It("a fallback that did not finish keeps the fallback the default entry and is finished later", func() {
			arm()
			boot(1, "boot-b")
			setDefaultErr = fmt.Errorf("snapper failed")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("snapper failed")))
			expectBootableDefault(1)
			Expect(state().Pending).To(Equal(bootassessment.PendingRollback))
			Expect(status().State).To(Equal(bootassessment.StateRolledBack))
			Expect(status().Cause).To(ContainSubstring("never reached its boot assessment"))

			setDefaultErr = nil
			boot(1, "boot-c")
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateRolledBack))
			Expect(state().Cause).To(ContainSubstring("never reached its boot assessment"))
			Expect(defaults).To(Equal([]int{1}))
		})
	})

	Describe("status", func() {
		It("reports each state", func() {
			Expect(status().State).To(Equal(bootassessment.StateNone))
			Expect(status().BootedSnapshot).To(Equal(1))
			Expect(status().BootEntries.ActiveSnapshot).To(Equal(1))

			arm()
			st := status()
			Expect(st.State).To(Equal(bootassessment.StateArmed))
			Expect(st.TrialSnapshot).To(Equal(2))
			Expect(st.FallbackSnapshot).To(Equal(1))
			Expect(st.BootEntries.TrialSnapshot).To(Equal(2))
			Expect(st.BootEntries.NextEntry).To(Equal("trial"))
			Expect(st.Config.Timeout).To(Equal(600))

			boot(2, "boot-b")
			healthy = func() bool { return false }
			ctx, cancel := context.WithCancel(context.Background())
			healthy = func() bool { cancel(); return false }
			Expect(m.Assess(ctx)).To(HaveOccurred())
			Expect(status().State).To(Equal(bootassessment.StateTrial))
			Expect(status().Pending).To(BeEmpty())

			healthy = func() bool { return true }
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(status().State).To(Equal(bootassessment.StateConfirmed))
			Expect(status().BootEntries.ActiveSnapshot).To(Equal(2))
			Expect(status().Cause).To(BeEmpty())

			Expect(m.Rollback(false)).To(Succeed())
			Expect(status().State).To(Equal(bootassessment.StateRolledBack))
			Expect(status().Cause).To(HavePrefix("rolled back to snapshot 1 by the operator"))
		})
		It("only reads, also when a fallback is not finished", func() {
			arm()
			boot(1, "boot-b")
			before := read(stateDir + "/state.json")
			st := status()
			Expect(st.State).To(Equal(bootassessment.StateRolledBack))
			Expect(st.Pending).To(Equal(bootassessment.PendingRollback))
			Expect(st.Cause).To(ContainSubstring("never reached its boot assessment"))
			Expect(read(stateDir + "/state.json")).To(Equal(before))
			Expect(defaults).To(BeEmpty())
			Expect(value(esp+"/grubenv", "entries")).To(HaveSuffix(" trial"))
		})
		It("is one JSON object", func() {
			arm()
			data, err := json.Marshal(status())
			Expect(err).NotTo(HaveOccurred())
			var fields map[string]any
			Expect(json.Unmarshal(data, &fields)).To(Succeed())
			Expect(slices.Sorted(func(yield func(string) bool) {
				for k := range fields {
					if !yield(k) {
						return
					}
				}
			})).To(Equal([]string{"bootEntries", "bootedSnapshot", "config", "fallbackSnapshot", "state", "trialSnapshot", "updated"}))
		})
	})

	Describe("a trial whose fallback is another system's boot loader", func() {
		const kind, name = "other-os", "the old system"
		// armForeign does what a migration's arm does from the old system: the new system's snapshot 1 is started
		// once on trial by the old boot loader; the tool copy came with the installation.
		armForeign := func() {
			Expect(grub.ArmTrial(esp, "1", cfg.RootWait)).To(Succeed())
			write(copyPath, "the running tool")
			write("/proc/sys/kernel/random/boot_id", "boot-old\n")
			Expect(m.ArmForeign(1, kind, name, map[string]string{"entry": "e3m"}, cfg)).To(Succeed())
			boot(1, "boot-b")
		}
		It("records the trial armed by the old system's boot, with the kind and what its implementation needs", func() {
			armForeign()
			st := state()
			Expect(st.State).To(Equal(bootassessment.StateArmed))
			Expect(st.Pending).To(BeEmpty())
			Expect(st.TrialSnapshot).To(Equal(1))
			Expect(st.FallbackSnapshot).To(BeZero())
			Expect(st.ArmedBootID).To(Equal("boot-old"))
			Expect(st.Fallback).To(Equal(kind))
			Expect(st.FallbackName).To(Equal(name))
			Expect(st.FallbackData).To(MatchJSON(`{"entry":"e3m"}`))
			Expect(st.Config).To(Equal(cfg))
			Expect(status().State).To(Equal(bootassessment.StateArmed))
		})
		It("says armed only when the caller says the next boot starts the trial, after its last write", func() {
			Expect(grub.ArmTrial(esp, "1", cfg.RootWait)).To(Succeed())
			write("/proc/sys/kernel/random/boot_id", "boot-old\n")
			Expect(m.ArmForeign(1, kind, name, map[string]string{"entry": "e3m"}, cfg)).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateArmed))
			Expect(logged.String()).NotTo(ContainSubstring("ELEMENTAL-BOOT-ASSESSMENT: armed"))
			m.ForeignArmed(1, name)
			Expect(strings.Count(logged.String(),
				"ELEMENTAL-BOOT-ASSESSMENT: armed: the next boot starts snapshot 1 once on trial; the old system stays the default")).To(Equal(1))
		})
		It("confirms on the trial boot: the trial entry goes and the other boot loader is told", func() {
			armForeign()
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(foreign.calls).To(Equal([]string{"confirm"}))
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
			Expect(defaults).To(BeEmpty())
			Expect(exists(copyPath)).To(BeFalse())
			Expect(reboots()).To(BeEmpty())
		})
		It("records a failed trial for the other system before it reboots to it", func() {
			armForeign()
			healthy = func() bool { return false }
			err := m.Assess(context.Background())
			Expect(err).To(MatchError(ContainSubstring("snapshot 1 failed its trial boot")))
			Expect(foreign.calls).To(Equal([]string{"fail"}))
			Expect(foreign.cause).To(Equal(state().Failure))
			Expect(reboots()).To(Equal([][]string{{"systemctl", "reboot", "--force"}}))
			Expect(defaults).To(BeEmpty())
		})
		It("fails the trial again when the tried system starts once more without a verdict", func() {
			armForeign()
			st := state()
			st.State, st.TrialBootID = bootassessment.StateTrial, "boot-b"
			data, _ := json.Marshal(st)
			write(stateDir+"/state.json", string(data))
			boot(1, "boot-c")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("started again after its trial boot without a verdict")))
			Expect(foreign.calls).To(Equal([]string{"fail"}))
		})
		It("still reboots when the other system cannot record the failure", func() {
			armForeign()
			healthy = func() bool { return false }
			foreign.err = fmt.Errorf("COS_OEM not mounted")
			Expect(m.Assess(context.Background())).To(HaveOccurred())
			Expect(reboots()).To(HaveLen(1))
		})
		It("rolls back on the operator's request: the trial entry goes, this system keeps its default, it reboots", func() {
			armForeign()
			Expect(m.Rollback(true)).To(Succeed())
			Expect(foreign.calls).To(Equal([]string{"rollback"}))
			Expect(foreign.cause).To(Equal("rolled back to the old system by the operator; the trial of snapshot 1 was armed, snapshot 1 was running"))
			Expect(exists(esp + "/loader/entries/trial")).To(BeFalse())
			Expect(entry("active", "cmdline")).To(Equal(cmdline(1)))
			Expect(defaults).To(BeEmpty())
			Expect(state().State).To(Equal(bootassessment.StateRolledBack))
			Expect(reboots()).To(Equal([][]string{{"systemctl", "reboot"}}))
		})
		It("finishes a confirm the other boot loader refused at the next assessment", func() {
			armForeign()
			foreign.err = fmt.Errorf("grubenv not writable")
			Expect(m.Assess(context.Background())).To(MatchError(ContainSubstring("confirming snapshot 1 instead of the old system: grubenv not writable")))
			Expect(state().Pending).To(Equal(bootassessment.PendingConfirm))
			Expect(status().Pending).To(Equal(bootassessment.PendingConfirm))
			foreign.err = nil
			Expect(m.Assess(context.Background())).To(Succeed())
			Expect(state().State).To(Equal(bootassessment.StateConfirmed))
			Expect(foreign.calls).To(Equal([]string{"confirm", "confirm"}))
		})
		It("changes nothing for a kind this tool does not know", func() {
			Expect(grub.ArmTrial(esp, "1", cfg.RootWait)).To(Succeed())
			write("/proc/sys/kernel/random/boot_id", "boot-old\n")
			Expect(m.ArmForeign(1, "unknown-os", "another system", nil, cfg)).To(Succeed())
			boot(1, "boot-b")
			before := read(stateDir + "/state.json")
			Expect(m.Confirm()).To(MatchError("no fallback of kind unknown-os is known to this tool"))
			Expect(m.Rollback(false)).To(MatchError("no fallback of kind unknown-os is known to this tool"))
			Expect(read(stateDir + "/state.json")).To(Equal(before))
			Expect(exists(esp + "/loader/entries/trial")).To(BeTrue())
		})
		It("refuses a trial without a kind or with settings a trial cannot work with", func() {
			Expect(m.ArmForeign(1, "", name, nil, cfg)).To(MatchError(ContainSubstring("needs a kind")))
			cfg.Stable = cfg.Timeout
			Expect(m.ArmForeign(1, kind, name, nil, cfg)).To(MatchError(ContainSubstring("must be shorter")))
			Expect(exists(stateDir + "/state.json")).To(BeFalse())
		})
		It("puts the tool copy below another root, where the unit written there runs it", func() {
			Expect(m.InstallCopyTo(newRoot)).To(Succeed())
			Expect(m.InstallUnit(newRoot)).To(Succeed())
			Expect(read(newRoot + copyPath)).To(Equal("the running tool"))
			Expect(read(newRoot + "/etc/systemd/system/" + bootassessment.UnitName)).To(ContainSubstring("ExecStart=" + copyPath + " boot assess\n"))
			Expect(exists(copyPath)).To(BeFalse())
		})
	})
})

// editenv is a grub2-editenv that keeps the other variables of the block on 'set', as the real one does, and knows
// 'unset'. failSet, if it returns an error for a 'set', makes that call fail without writing.
func editenv(tfs vfs.FS, failSet func(path string, vars []string) error) func(string, ...string) ([]byte, error) {
	return func(command string, args ...string) ([]byte, error) {
		if command != "grub2-editenv" {
			return nil, nil
		}
		path := args[0]
		var lines []string
		if data, err := tfs.ReadFile(path); err == nil && len(data) > 0 {
			lines = strings.Split(string(data), "\n")
		}
		drop := func(key string) {
			lines = slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, key+"=") })
		}
		switch args[1] {
		case "list":
			if _, err := tfs.Stat(path); err != nil {
				return nil, err
			}
			return []byte(strings.Join(lines, "\n")), nil
		case "set":
			if err := failSet(path, args[2:]); err != nil {
				return nil, err
			}
			for _, kv := range args[2:] {
				key, _, _ := strings.Cut(kv, "=")
				drop(key)
				lines = append(lines, kv)
			}
		case "unset":
			for _, key := range args[2:] {
				drop(key)
			}
		}
		return nil, tfs.WriteFile(path, []byte(strings.Join(lines, "\n")), vfs.FilePerm)
	}
}

// fakeForeign records what the manager asks of a foreign fallback.
type fakeForeign struct {
	calls []string
	cause string
	err   error
}

var foreign *fakeForeign

func (f *fakeForeign) Confirm(_ *bootassessment.State) error {
	f.calls = append(f.calls, "confirm")
	return f.err
}

func (f *fakeForeign) Fail(_ *bootassessment.State, cause string) error {
	f.calls, f.cause = append(f.calls, "fail"), cause
	return f.err
}

func (f *fakeForeign) RollBack(_ *bootassessment.State, cause string) error {
	f.calls, f.cause = append(f.calls, "rollback"), cause
	return f.err
}

// isGrubEnv tells whether path is an ESP's grubenv or the copy of it that the tool edits and then puts in its place.
func isGrubEnv(path string) bool {
	return strings.HasSuffix(path, "/grubenv") || strings.HasSuffix(path, "/.grubenv.new")
}
