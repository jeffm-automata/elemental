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
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/migrate"
)

const (
	toolCopy  = overlay + "/var/lib/elemental/boot-assessment/bin/elemental3ctl"
	extension = overlay + "/var/lib/extensions/harvester-host.raw"
	extBytes  = "the host extension, 7077888 bytes on a node"
)

// truncate keeps the first n bytes of a file of the test filesystem, as a power loss left the overlay on L42's n3.
func truncate(path string, n int) {
	data, err := tfs.ReadFile(path)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, tfs.WriteFile(path, data[:n], 0o644)).To(Succeed())
}

// integratorHook is a prepare hook that writes a host extension into the overlay, as Harvester's does.
func integratorHook() {
	installHook("#!/bin/sh\n")
	hook = func(args ...string) ([]byte, error) {
		write(args[0]+"/var/lib/extensions/harvester-host.raw", extBytes)
		return nil, nil
	}
}

// installCopies is an installation that copies the overlay into the new system's /var (the only part of the new
// system the tests look at) and writes the new ESP with snapshot 1, as installedSystem has it.
func installCopies(*deployment.Deployment) error {
	copyTree(overlay+"/var", newVar)
	write(newESP+"/grubenv", "entries=active recovery 1\n")
	for _, id := range []string{"active", "1"} {
		write(newESP+"/loader/entries/"+id, "linux=/sles/vmlinuz\ninitrd=/sles/initrd\ncmdline="+snapshot1+"\ndisplay_name=SLES (1)\n")
	}
	write(newESP+"/sles/vmlinuz", "kernel")
	write(newESP+"/sles/initrd", "initrd")
	return nil
}

// oldBootLoader is the old system's COS_STATE (mounted) and COS_OEM grubenv, which arm writes to.
func oldBootLoader() {
	disk.byPath("/dev/vda4").mounts = []string{stateMount}
	write(stateMount+"/grubcustom", "set timeout=5")
	write(oldGrubEnv, "saved_entry=\n")
}

// jobRun is one run of Harvester's post-drain job on an Elemental 1 node (upgrade_node.sh e3m_migrate_os): the
// sub-steps from what "migrate status" says, in order, stopping at the first that fails (the job then exits 1 and
// runs again later). It returns the sub-steps it ran and the error that stopped it.
func jobRun(install migrate.InstallFunc) ([]string, error) {
	st := status()
	from := st.Pending
	if from == "" {
		from = st.Phase
	}
	var steps []string
	switch from {
	case "", migrate.PhaseNone, migrate.PhaseCleared, migrate.PhaseUndone:
		steps = []string{"check", "repartition", "prepare", "install", "arm"}
	case migrate.StepRepartition:
		steps = []string{"repartition", "prepare", "install", "arm"}
	case migrate.PhaseRepartitioned, migrate.StepPrepare:
		steps = []string{"prepare", "install", "arm"}
	case migrate.PhasePrepared, migrate.StepInstall:
		steps = []string{"install", "arm"}
	case migrate.PhaseInstalled, migrate.StepArm:
		steps = []string{"arm"}
	default:
		return nil, fmt.Errorf("the job stops the node's upgrade in phase %s", from)
	}
	var ran []string
	for _, s := range steps {
		ran = append(ran, s)
		var err error
		switch s {
		case "check":
			_, err = m().Check()
		case "repartition":
			_, err = m().Repartition(false)
		case "prepare":
			_, err = m().Prepare()
		case "install":
			_, err = m().Install(osImage, install)
		case "arm":
			_, err = m().Arm(cfg.Trial.Assessment())
		}
		if err != nil {
			return ran, err
		}
	}
	return ran, nil
}

var _ = Describe("Migration, durable and verified sub-steps", Label("migrate"), func() {
	BeforeEach(func() {
		cfg.OEMMountPoint = "/oem"
		cfg.Trial = migrate.TrialConfig{Timeout: 900, RootWait: 300, Stable: 30, HealthCommand: "/bin/sh /var/lib/check.sh"}
		write("/dev/vda", "")
	})

	Describe("prepare", func() {
		It("syncs everything it and its hook wrote before it records prepared", func() {
			integratorHook()
			repartitioned()
			var phaseAtSync string
			var extAtSync bool
			onSync = func(call string) {
				if call == "fs "+stateDir {
					phaseAtSync, extAtSync = readState().Phase, exists(extension)
				}
			}
			prepare()
			Expect(syncs).To(ContainElement("fs " + stateDir))
			Expect(phaseAtSync).To(Equal(migrate.PhaseRepartitioned))
			Expect(extAtSync).To(BeTrue())
			Expect(readState().Phase).To(Equal(migrate.PhasePrepared))
		})
		It("does not record prepared when the sync fails", func() {
			repartitioned()
			syncErr = map[string]error{"fs " + stateDir: fmt.Errorf("syncfs: input/output error")}
			_, err := m().Prepare()
			Expect(err).To(MatchError(ContainSubstring("input/output error")))
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseRepartitioned))
			Expect(st.Pending).To(Equal(migrate.StepPrepare))
		})
		It("records every file it produced, the hook's too, with size and sha256", func() {
			integratorHook()
			repartitioned()
			prepare()
			man := read(stateDir + "/prepared.json")
			for _, p := range []string{"deployment.yaml", "cmdline", "config.sh", "overlay/var/lib/extensions/harvester-host.raw",
				"overlay/var/lib/elemental/boot-assessment/bin/elemental3ctl", "overlay/etc/elemental-migrate/overlay.sha256"} {
				Expect(man).To(ContainSubstring(`"path": "` + p + `"`))
			}
			Expect(man).To(ContainSubstring(`"size": ` + fmt.Sprint(len(extBytes))))
			Expect(read(overlay + "/etc/elemental-migrate/overlay.sha256")).To(ContainSubstring("  var/lib/extensions/harvester-host.raw\n"))
		})
		It("writes a configuration script that checks the copies of the overlay's files and names a damaged one", func() {
			if _, err := exec.LookPath("sha256sum"); err != nil {
				Skip("no sha256sum on this host")
			}
			integratorHook()
			repartitioned()
			prepare()
			script := read(stateDir + "/config.sh")
			// the check comes first, before anything in the script uses a file
			lines := strings.Split(script, "\n")
			Expect(lines[3]).To(Equal("cd /"))
			Expect(lines[4]).To(MatchRegexp(`^echo '[0-9a-f]{64}  etc/elemental-migrate/overlay.sha256' \| sha256sum -c --quiet -$`))
			Expect(lines[5]).To(Equal("sha256sum -c --quiet --strict etc/elemental-migrate/overlay.sha256"))
			// run the check against the overlay itself, which is what the installation copies to the root
			root, err := tfs.RawPath(overlay)
			Expect(err).NotTo(HaveOccurred())
			check := "set -e\ncd " + root + "\n" + lines[4] + "\n" + lines[5] + "\n"
			out, err := exec.Command("sh", "-c", check).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))

			truncate(extension, 4)
			out, err = exec.Command("sh", "-c", check).CombinedOutput()
			Expect(err).To(HaveOccurred())
			Expect(string(out)).To(ContainSubstring("var/lib/extensions/harvester-host.raw: FAILED"))

			// a damaged list fails its own check
			write(overlay+"/etc/elemental-migrate/overlay.sha256", "")
			out, err = exec.Command("sh", "-c", check).CombinedOutput()
			Expect(err).To(HaveOccurred())
			Expect(string(out)).To(ContainSubstring("etc/elemental-migrate/overlay.sha256: FAILED"))
		})
	})

	Describe("install", func() {
		var installed int
		count := func(d *deployment.Deployment) error { installed++; return installCopies(d) }
		BeforeEach(func() { installed = 0 })

		DescribeTable("goes back to prepare, naming the file, when a file prepare wrote does not verify",
			func(damage func(), msg string) {
				integratorHook()
				repartitioned()
				prepare()
				runner.ClearCmds()
				damage()
				_, err := m().Install(osImage, count)
				Expect(err).To(MatchError(ContainSubstring(msg)))
				Expect(err).To(MatchError(ContainSubstring("prepare and install run again")))
				Expect(installed).To(BeZero())
				Expect(changes()).To(BeEmpty())
				st := status()
				Expect(st.Phase).To(Equal(migrate.PhaseRepartitioned))
				Expect(st.Pending).To(BeEmpty())
				Expect(st.Next).To(Equal("prepare"))
				Expect(st.Cause).To(ContainSubstring(msg))
				Expect(readState().Reinstall).To(BeFalse())

				// the next run of the job's sub-steps recovers
				oldBootLoader()
				ran, err := jobRun(count)
				Expect(err).NotTo(HaveOccurred())
				Expect(ran).To(Equal([]string{"prepare", "install", "arm"}))
				Expect(installed).To(Equal(1))
				Expect(readState().Phase).To(Equal(migrate.PhaseArmed))
			},
			Entry("a truncated host extension", func() { truncate(extension, 4) },
				"'"+extension+"' has 4 bytes; prepare wrote "+fmt.Sprint(len(extBytes))),
			Entry("a changed tool copy", func() { write(toolCopy, "the running toox") }, "'"+toolCopy+"' has sha256"),
			Entry("a missing configuration script", func() { Expect(tfs.Remove(stateDir + "/config.sh")).To(Succeed()) },
				"'"+stateDir+"/config.sh' is missing"),
			Entry("a manifest cut short", func() { truncate(stateDir+"/prepared.json", 100) }, "prepared.json' cannot be read"),
			Entry("no manifest: an earlier tool prepared the host", func() { Expect(tfs.Remove(stateDir + "/prepared.json")).To(Succeed()) },
				"the files prepare wrote cannot be verified: "+stateDir+"/prepared.json is missing (an earlier version of the tool"),
		)
		It("makes the filesystems again when an interrupted installation was made from damaged files", func() {
			integratorHook()
			repartitioned()
			prepare()
			write(stateFile, `{"phase":"prepared","pending":"install","osImage":"`+osImage+`","updated":"2026-12-21T09:00:00Z"}`)
			truncate(toolCopy, 3)
			_, err := m().Install(osImage, count)
			Expect(err).To(MatchError(ContainSubstring("'" + toolCopy + "' has 3 bytes")))
			Expect(readState().Reinstall).To(BeTrue())
			prepare()
			Expect(readState().Reinstall).To(BeTrue())
			runner.ClearCmds()
			res, err := m().Install(osImage, count)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Resumed).To(BeTrue())
			Expect(changes()).To(Equal([][]string{
				{"wipefs", "-a", "/dev/vda3", "/dev/vda6"},
				{"mkfs.vfat", "-F", "32", "-n", "EFI", "/dev/vda3"},
				{"mkfs.btrfs", "-f", "-L", "SYSTEM", "/dev/vda6"},
			}))
			Expect(readState().Reinstall).To(BeFalse())
		})
		It("flushes the new partitions' devices before it records installed", func() {
			repartitioned()
			prepare()
			syncs = nil
			var phaseAtFlush []string
			onSync = func(call string) {
				if strings.HasPrefix(call, "device ") {
					phaseAtFlush = append(phaseAtFlush, readState().Phase+"/"+readState().Pending)
				}
			}
			_, err := m().Install(osImage, count)
			Expect(err).NotTo(HaveOccurred())
			Expect(syncs).To(Equal([]string{"device /dev/vda3", "device /dev/vda6"}))
			Expect(phaseAtFlush).To(Equal([]string{"prepared/install", "prepared/install"}))
			Expect(readState().Phase).To(Equal(migrate.PhaseInstalled))
		})
	})

	Describe("arm", func() {
		It("goes back to prepare when a copy in the new system is damaged, and the next boot stays the old system's", func() {
			installedSystem()
			truncate(assessDir+"/bin/elemental3ctl", 4)
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(err).To(MatchError(ContainSubstring("'" + assessDir + "/bin/elemental3ctl' has 4 bytes")))
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			Expect(exists(assessDir + "/state.json")).To(BeFalse())
			// systemd was not asked to start the damaged copy
			Expect(runner.IncludesCmds([][]string{{"systemd-run"}})).NotTo(Succeed())
			st := readState()
			Expect(st.Phase).To(Equal(migrate.PhaseRepartitioned))
			Expect(st.Reinstall).To(BeTrue())
			Expect(status().Next).To(Equal("prepare"))
			mounts, _ := mounter.List()
			Expect(mounts).To(BeEmpty())
		})
		It("disarms a one-shot boot an earlier arm on this boot set, when the files do not verify", func() {
			installedSystem()
			arm()
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("next_entry", "e3m"))
			truncate(assessDir+"/bin/elemental3ctl", 0)
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(err).To(HaveOccurred())
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			Expect(readState().Phase).To(Equal(migrate.PhaseRepartitioned))
		})
		It("keeps its refusal when the copies verify but systemd cannot start the tool copy", func() {
			installedSystem()
			write("/sys/fs/selinux/enforce", "1")
			disk.fail["systemd-run"] = fmt.Errorf("exit status 1")
			_, err := m().Arm(cfg.Trial.Assessment())
			Expect(err).To(MatchError(ContainSubstring("no trial is armed: the boot assessment of the new system would give no verdict")))
			st := status()
			Expect(st.Phase).To(Equal(migrate.PhaseInstalled))
			Expect(st.Pending).To(Equal(migrate.StepArm))
		})
		It("syncs the new ESP, the new /var and the old grubenv before it records armed", func() {
			installedSystem()
			syncs = nil
			var phaseAtGrubSync string
			onSync = func(call string) {
				if call == "fs "+oldGrubEnv {
					phaseAtGrubSync = readState().Phase
				}
			}
			arm()
			Expect(syncs).To(Equal([]string{"fs " + newESP, "fs " + newVar, "fs " + stateMount + "/grubcustom", "fs " + oldGrubEnv}))
			Expect(phaseAtGrubSync).To(Equal(migrate.PhaseInstalled))
		})
	})

	Describe("repartition", func() {
		It("syncs the copies of the old layout before it changes the partition table", func() {
			var tableChangedAtSync bool
			onSync = func(call string) {
				if call == "fs "+stateDir {
					tableChangedAtSync = slices.ContainsFunc(runner.GetCmds(), func(c []string) bool {
						return c[0] == "sgdisk" && slices.ContainsFunc(c, func(a string) bool { return strings.HasPrefix(a, "--new=") })
					})
				}
			}
			_, err := m().Repartition(false)
			Expect(err).NotTo(HaveOccurred())
			Expect(syncs[0]).To(Equal("fs " + stateDir))
			Expect(tableChangedAtSync).To(BeFalse())
			Expect(syncs).To(ContainElements("device /dev/vda3", "device /dev/vda6"))
		})
	})

	// L42's n3: a hard power-off ~43 s after prepare (written by tool g5361afd, which did not sync its overlay) left
	// the host extension and the boot assessment's tool copy truncated; install resumed and copied them into the new
	// system; arm refused, and every retry refused the same way.
	Describe("the state L42 left on n3", func() {
		var ba func() *bootassessment.Manager
		BeforeEach(func() {
			integratorHook()
			write(toolPath, strings.Repeat("T", 4096))
			repartitioned()
			prepare()
			Expect(m().Install(osImage, installCopies)).NotTo(BeNil())
			// what the earlier tool left: no manifest, truncated overlay files and copies, and its state
			Expect(tfs.Remove(stateDir + "/prepared.json")).To(Succeed())
			truncate(toolCopy, 1024)
			truncate(extension, 4)
			copyTree(overlay+"/var", newVar)
			oldBootLoader()
			write(stateFile, `{"phase":"installed","pending":"arm","error":"no trial is armed: the boot assessment of the new system `+
				`would give no verdict: systemd could not start the tool copy","osImage":"`+osImage+`","updated":"2026-12-23T14:21:59Z"}`)
			// the systemd of the old system cannot start a cut tool copy
			prev := runner.SideEffect
			runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
				if cmd == "systemd-run" {
					if data, _ := tfs.ReadFile(assessDir + "/bin/elemental3ctl"); len(data) != 4096 {
						return []byte("code=killed, status=11/SEGV\n"), fmt.Errorf("exit status 255")
					}
				}
				if cmd == "/bin/sh" {
					return []byte("node is Ready\n"), nil
				}
				return prev(cmd, args...)
			}
			clock := time.Date(2026, 12, 23, 16, 0, 0, 0, time.UTC)
			ba = func() *bootassessment.Manager {
				return bootassessment.New(s, bootloader.NewGrub(s), bootassessment.WithESP(newESP), bootassessment.WithDir(assessDir),
					bootassessment.WithClock(func() time.Time { return clock }, func(_ context.Context, d time.Duration) error {
						clock = clock.Add(d)
						return nil
					}),
					bootassessment.WithForeign(migrate.FallbackKind, migrate.NewTrialFallback(s)))
			}
			runner.ClearCmds()
		})
		It("reaches an armed trial that passes, by the job's ordinary retries, with nobody on the node", func() {
			st := status()
			Expect(st.Next).To(Equal("arm"))

			// retry 1: arm finds no record of the files and sends the migration back to prepare
			ran, err := jobRun(installCopies)
			Expect(ran).To(Equal([]string{"arm"}))
			Expect(err).To(MatchError(ContainSubstring("prepared.json is missing (an earlier version of the tool prepared this host)")))
			Expect(grubVars(oldGrubEnv)).NotTo(HaveKey("next_entry"))
			st = status()
			Expect(st.Phase).To(Equal(migrate.PhaseRepartitioned))
			Expect(st.Next).To(Equal("prepare"))

			// retry 2: prepare writes the files again, install makes the filesystems again and copies them, arm arms
			runner.ClearCmds()
			ran, err = jobRun(installCopies)
			Expect(err).NotTo(HaveOccurred())
			Expect(ran).To(Equal([]string{"prepare", "install", "arm"}))
			Expect(changes()).To(ContainElement([]string{"mkfs.btrfs", "-f", "-L", "SYSTEM", "/dev/vda6"}))
			Expect(read(newVar + "/lib/extensions/harvester-host.raw")).To(Equal(extBytes))
			Expect(read(assessDir + "/bin/elemental3ctl")).To(Equal(strings.Repeat("T", 4096)))
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("next_entry", "e3m"))
			Expect(readState().Phase).To(Equal(migrate.PhaseArmed))
			Expect(readState().Reinstall).To(BeFalse())

			// the trial boot: the new system's boot assessment confirms it
			bootNew("boot-trial")
			Expect(ba().Assess(context.Background())).To(Succeed())
			Expect(grubVars(oldGrubEnv)).To(HaveKeyWithValue("saved_entry", "e3m"))
			st = status()
			Expect(st.Phase).To(Equal(migrate.PhaseConfirmed))
			Expect(st.Cause).To(BeEmpty())
		})
		It("does the same when the damaged state has a manifest that no longer matches (a cut after this tool's prepare)", func() {
			// a manifest from a fresh prepare, then the overlay cut again
			write(stateFile, `{"phase":"repartitioned"}`)
			prepare()
			truncate(extension, 4)
			write(stateFile, `{"phase":"installed","pending":"arm","osImage":"`+osImage+`"}`)
			ran, err := jobRun(installCopies)
			Expect(ran).To(Equal([]string{"arm"}))
			Expect(err).To(MatchError(ContainSubstring("'" + extension + "' has 4 bytes")))
			ran, err = jobRun(installCopies)
			Expect(err).NotTo(HaveOccurred())
			Expect(ran).To(Equal([]string{"prepare", "install", "arm"}))
		})
	})
})
