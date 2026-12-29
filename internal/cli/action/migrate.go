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

package action

import (
	"context"
	"encoding/json"
	"fmt"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/migrate"
)

// MigrateActions are the actions of the migrate subcommands.
var MigrateActions = cmdpkg.MigrateActions{
	Check:       MigrateCheck,
	Status:      MigrateStatus,
	Repartition: MigrateRepartition,
	Prepare:     MigratePrepare,
	Install:     MigrateInstall,
	Arm:         MigrateArm,
	Confirm:     MigrateConfirm,
	Rollback:    MigrateRollback,
	Clear:       MigrateClear,

	CleanupCheck:      MigrateCleanupCheck,
	CleanupPrepare:    MigrateCleanupPrepare,
	CleanupRevert:     MigrateCleanupRevert,
	CleanupRun:        MigrateCleanupRun,
	CleanupRecordBoot: MigrateCleanupRecordBoot,
}

func migrateManager(cmd *cli.Command) (*migrate.Manager, error) {
	// the modes of what the migration writes do not depend on the caller's umask
	migrate.SetUmask()
	s, err := bootSystem(cmd)
	if err != nil {
		return nil, err
	}
	cfg, err := migrate.LoadConfig(s.FS(), cmdpkg.MigrateArgs.Config)
	if err != nil {
		return nil, err
	}
	return migrate.New(s, cfg), nil
}

func printJSON(cmd *cli.Command, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(output(cmd), string(data))
	return err
}

// MigrateCheck checks, changing nothing, whether this host can be migrated. It prints every check, as text or as
// one JSON object, and fails when one of them refuses the host.
func MigrateCheck(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	report, err := m.Check()
	if err != nil {
		return err
	}
	// 'migrate status' shows the last check's outcome; the check records no phase, so a refusal needs no clear
	// (a failure to record is logged by the manager and does not change the verdict). With --no-record nothing is
	// written: a caller that checks every node before it changes anything wants the hosts left exactly as they were.
	if !cmdpkg.MigrateArgs.NoRecord {
		_ = m.RecordCheck(report)
	}
	switch cmdpkg.MigrateArgs.Output {
	case "json":
		if err = printJSON(cmd, report); err != nil {
			return err
		}
	case "text", "":
		w := output(cmd)
		for _, c := range report.Checks {
			if _, err = fmt.Fprintf(w, "%-4s %s: %s\n", strings.ToUpper(c.Result), c.ID, c.Message); err != nil {
				return err
			}
		}
		if p := report.Plan; p != nil {
			_, _ = fmt.Fprintf(w, "PLAN %s: partition %d (%s) becomes EFI (%d MiB) and partition %d SYSTEM (%d MiB)\n",
				p.Disk, p.RecoveryNumber, migrate.LabelRecovery, p.EFIMiB(), p.SystemNumber, p.SystemMiB())
		}
		verdict := "PASS"
		if !report.Pass {
			verdict = "REFUSED"
		}
		_, _ = fmt.Fprintf(w, "MIGRATE CHECK %s (mode %s)\n", verdict, report.Mode)
	default:
		return fmt.Errorf("unknown output format '%s': text or json", cmdpkg.MigrateArgs.Output)
	}
	if !report.Pass {
		return fmt.Errorf("this host cannot be migrated: %s; %s", strings.Join(report.Failures(), "; "), migrate.RefusalNote)
	}
	return nil
}

// MigrateStatus prints the state of the migration as one JSON object, or only its cause.
func MigrateStatus(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	status, err := m.Status()
	if err != nil {
		return err
	}
	if cmdpkg.MigrateArgs.Cause {
		_, err = fmt.Fprintln(output(cmd), status.Cause)
		return err
	}
	return printJSON(cmd, status)
}

// MigrateRepartition replaces COS_RECOVERY by the EFI and SYSTEM partitions, or prints the plan on a dry run.
func MigrateRepartition(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	res, err := m.Repartition(cmdpkg.MigrateArgs.DryRun)
	if err != nil {
		return err
	}
	return printJSON(cmd, res)
}

// MigratePrepare writes what the installation of the new system needs and runs the configured prepare hook.
func MigratePrepare(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	res, err := m.Prepare()
	if err != nil {
		return err
	}
	return printJSON(cmd, res)
}

// MigrateInstall installs the new system beside the old one with the tool's installation into existing
// partitions.
func MigrateInstall(ctx context.Context, cmd *cli.Command) error {
	s, err := bootSystem(cmd)
	if err != nil {
		return err
	}
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	ctxCancel, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	flags := &cmdpkg.InstallFlags{Verify: cmdpkg.MigrateArgs.Verify, Local: cmdpkg.MigrateArgs.Local, ExistingPartitions: true}
	res, err := m.Install(cmdpkg.MigrateArgs.OSImage, func(d *deployment.Deployment) error {
		installer, err := initInstaller(ctxCancel, s, d, flags)
		if err != nil {
			return fmt.Errorf("initiating installer components: %w", err)
		}
		return installer.Install(d)
	})
	if err != nil {
		return err
	}
	return printJSON(cmd, res)
}

// MigrateArm makes the next boot start the new system once on trial.
func MigrateArm(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	trial := m.Config().Trial
	args := &cmdpkg.MigrateArgs
	if cmd.IsSet("trial-timeout") {
		trial.Timeout = args.TrialTimeout
	}
	if cmd.IsSet("trial-root-wait") {
		trial.RootWait = args.TrialRootWait
	}
	if cmd.IsSet("trial-stable") {
		trial.Stable = args.TrialStable
	}
	if cmd.IsSet("trial-health-command") {
		trial.HealthCommand = args.TrialHealthCommand
	}
	res, err := m.Arm(trial.Assessment())
	if err != nil {
		return err
	}
	return printJSON(cmd, res)
}

// MigrateConfirm confirms the trial of the new system, on the new system.
func MigrateConfirm(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	if err = m.CheckTrialStep("confirm"); err != nil {
		return err
	}
	ba, err := bootManager(cmd)
	if err != nil {
		return err
	}
	return ba.Confirm()
}

// MigrateRollback makes the old system the default again, from either system.
func MigrateRollback(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	status, err := m.Status()
	if err != nil {
		return err
	}
	if status.HostKind != migrate.HostElemental3 {
		return m.RollBackOld()
	}
	if err = m.CheckTrialStep("rollback"); err != nil {
		return err
	}
	ba, err := bootManager(cmd)
	if err != nil {
		return err
	}
	return ba.Rollback(cmdpkg.MigrateArgs.Reboot)
}

// MigrateClear ends a stopped migration so that a new attempt can start.
func MigrateClear(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	return m.Clear()
}

// MigrateCleanupCheck checks, changing nothing, whether the old partitions may be removed now, and prints every
// check and the plan, as text or as one JSON object. It fails when one of the checks refuses.
func MigrateCleanupCheck(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	report, err := m.CleanupCheck(cmdpkg.MigrateArgs.RollbackWindowClosed)
	if err != nil {
		return err
	}
	switch cmdpkg.MigrateArgs.Output {
	case "json":
		if err = printJSON(cmd, report); err != nil {
			return err
		}
	case "text", "":
		w := output(cmd)
		for _, c := range report.Checks {
			if _, err = fmt.Fprintf(w, "%-4s %s: %s\n", strings.ToUpper(c.Result), c.ID, c.Message); err != nil {
				return err
			}
		}
		if report.Plan != nil {
			_, _ = fmt.Fprintf(w, "PLAN %s\n", report.Plan.Summary())
		}
		verdict := "PASS"
		if !report.Pass {
			verdict = "REFUSED"
		}
		_, _ = fmt.Fprintf(w, "CLEANUP CHECK %s (mode %s)\n", verdict, report.Mode)
	default:
		return fmt.Errorf("unknown output format '%s': text or json", cmdpkg.MigrateArgs.Output)
	}
	if !report.Pass {
		return fmt.Errorf("the old partitions cannot be removed now: %s", strings.Join(report.Failures(), "; "))
	}
	return nil
}

// MigrateCleanupPrepare makes the old boot loader boot the new system directly and has its boots recorded.
func MigrateCleanupPrepare(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	res, err := m.CleanupPrepare(cmdpkg.MigrateArgs.RollbackWindowClosed, cmdpkg.MigrateArgs.DryRun)
	if err != nil {
		return err
	}
	return printJSON(cmd, res)
}

// MigrateCleanupRevert undoes cleanup prepare.
func MigrateCleanupRevert(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	return m.CleanupRevert()
}

// MigrateCleanupRun removes COS_STATE and grows SYSTEM, or states what it would do on a dry run. The plan is printed
// before anything is removed.
func MigrateCleanupRun(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	report, err := m.CleanupCheck(cmdpkg.MigrateArgs.RollbackWindowClosed)
	if err != nil {
		return err
	}
	if report.Pass && report.Plan != nil && report.Mode == migrate.CleanupModeRemove {
		verb := "removes"
		if cmdpkg.MigrateArgs.DryRun {
			verb = "would remove"
		}
		_, _ = fmt.Fprintf(output(cmd), "cleanup run %s: %s\n", verb, report.Plan.Summary())
	}
	res, err := m.CleanupRun(cmdpkg.MigrateArgs.RollbackWindowClosed, cmdpkg.MigrateArgs.DryRun)
	if err != nil {
		return err
	}
	return printJSON(cmd, res)
}

// MigrateCleanupRecordBoot records this boot of the new system.
func MigrateCleanupRecordBoot(_ context.Context, cmd *cli.Command) error {
	m, err := migrateManager(cmd)
	if err != nil {
		return err
	}
	return m.RecordBoot()
}
