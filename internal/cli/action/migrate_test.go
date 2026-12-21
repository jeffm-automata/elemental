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

package action_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/urfave/cli/v3"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Migrate actions", Label("migrate"), func() {
	var tfs vfs.FS
	var cleanup func()
	var cliCmd *cli.Command
	var out *bytes.Buffer
	var runner *sysmock.Runner

	BeforeEach(func() {
		var err error
		cmd.MigrateArgs = cmd.MigrateFlags{Output: "text"}
		out = &bytes.Buffer{}
		// a host without an Elemental 1 layout: every check that needs one refuses
		tfs, cleanup, err = sysmock.TestFS(map[string]string{
			"/proc/cmdline":                   "root=LABEL=COS_STATE cos-img/filename=/cOS/active.img",
			"/proc/sys/kernel/random/boot_id": "boot-a",
		})
		Expect(err).NotTo(HaveOccurred())
		runner = sysmock.NewRunner()
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			if command == "lsblk" {
				return []byte(`{"blockdevices": [{"path": "/dev/vda", "type": "disk"}]}`), nil
			}
			return nil, fmt.Errorf("unexpected command %s", command)
		}
		s, err := sys.NewSystem(sys.WithFS(tfs), sys.WithRunner(runner), sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).NotTo(HaveOccurred())
		cliCmd = &cli.Command{Metadata: map[string]any{"system": s}, Writer: out}
	})
	AfterEach(func() {
		cleanup()
	})

	It("fails if no sys.System instance is in metadata", func() {
		cliCmd.Metadata["system"] = nil
		Expect(action.MigrateCheck(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateStatus(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateRepartition(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigratePrepare(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateInstall(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateArm(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateConfirm(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateRollback(context.Background(), cliCmd)).NotTo(Succeed())
		Expect(action.MigrateClear(context.Background(), cliCmd)).NotTo(Succeed())
	})
	It("fails for a configuration that does not exist", func() {
		cmd.MigrateArgs.Config = "/etc/none.yaml"
		Expect(action.MigrateCheck(context.Background(), cliCmd)).To(MatchError(ContainSubstring("not found")))
	})
	It("prints every check as text and fails when one refuses", func() {
		err := action.MigrateCheck(context.Background(), cliCmd)
		Expect(err).To(MatchError(ContainSubstring("this host cannot be migrated: not booted in UEFI mode; COS_RECOVERY or COS_STATE not found")))
		Expect(out.String()).To(ContainSubstring("FAIL uefi: not booted in UEFI mode\n"))
		Expect(out.String()).To(ContainSubstring("PASS host: this host runs Elemental 1\n"))
		Expect(out.String()).To(ContainSubstring("INFO secure-boot: the Secure Boot state is unknown\n"))
		Expect(out.String()).To(HaveSuffix("MIGRATE CHECK REFUSED (mode first)\n"))
	})
	It("prints the report as one JSON object", func() {
		cmd.MigrateArgs.Output = "json"
		Expect(action.MigrateCheck(context.Background(), cliCmd)).NotTo(Succeed())
		report := map[string]any{}
		Expect(json.Unmarshal(out.Bytes(), &report)).To(Succeed())
		Expect(report).To(HaveKeyWithValue("pass", false))
		Expect(report).To(HaveKeyWithValue("mode", "first"))
		Expect(report).To(HaveKey("checks"))
		Expect(report).To(HaveKey("facts"))
	})
	It("refuses an unknown output format", func() {
		cmd.MigrateArgs.Output = "yaml"
		Expect(action.MigrateCheck(context.Background(), cliCmd)).To(MatchError(ContainSubstring("unknown output format")))
	})
	It("prints the status as one JSON object, or only its cause", func() {
		Expect(action.MigrateStatus(context.Background(), cliCmd)).To(Succeed())
		status := map[string]any{}
		Expect(json.Unmarshal(out.Bytes(), &status)).To(Succeed())
		Expect(status).To(HaveKeyWithValue("phase", "none"))
		Expect(status).To(HaveKeyWithValue("next", "check"))
		Expect(status).To(HaveKeyWithValue("hostKind", "elemental1"))
		out.Reset()
		cmd.MigrateArgs.Cause = true
		Expect(action.MigrateStatus(context.Background(), cliCmd)).To(Succeed())
		Expect(out.String()).To(Equal("\n"))
	})
	It("refuses to repartition a host the check refuses", func() {
		cmd.MigrateArgs.DryRun = true
		Expect(action.MigrateRepartition(context.Background(), cliCmd)).To(MatchError(ContainSubstring("nothing was changed")))
		Expect(out.String()).To(BeEmpty())
	})
	It("refuses to prepare before the partitions are made", func() {
		Expect(action.MigratePrepare(context.Background(), cliCmd)).To(MatchError(ContainSubstring("prepare runs after repartition")))
		Expect(out.String()).To(BeEmpty())
	})
	It("refuses to install before prepare, without starting an installation", func() {
		cmd.MigrateArgs.OSImage = "oci://registry.example/os:1"
		Expect(action.MigrateInstall(context.Background(), cliCmd)).To(MatchError(ContainSubstring("install runs after prepare")))
		Expect(out.String()).To(BeEmpty())
		Expect(runner.GetCmds()).To(BeEmpty())
	})
	It("refuses to arm before the new system is installed", func() {
		Expect(action.MigrateArm(context.Background(), cliCmd)).To(MatchError(ContainSubstring("arm runs after install")))
		Expect(out.String()).To(BeEmpty())
	})
	It("passes arm's trial flags over the configuration's settings", func() {
		root := &cli.Command{Name: "elemental3ctl", Metadata: cliCmd.Metadata, Writer: out,
			Commands: []*cli.Command{cmd.NewMigrateCommand("elemental3ctl", action.MigrateActions)}}
		err := root.Run(context.Background(), []string{"elemental3ctl", "migrate", "arm", "--trial-timeout", "30", "--trial-stable", "60"})
		Expect(err).To(MatchError(ContainSubstring("the stable time of the health check (60 s) must be shorter than the trial timeout (30 s)")))
	})
	It("confirms only on the new system", func() {
		Expect(action.MigrateConfirm(context.Background(), cliCmd)).To(MatchError(ContainSubstring("confirm runs on the new system")))
	})
	It("rolls back on the old system only what was armed", func() {
		Expect(action.MigrateRollback(context.Background(), cliCmd)).To(MatchError(ContainSubstring("nothing to roll back")))
	})
	It("clears only a stopped migration", func() {
		Expect(action.MigrateClear(context.Background(), cliCmd)).To(MatchError(ContainSubstring("clear runs after a rollback or a refusal")))
	})
})
