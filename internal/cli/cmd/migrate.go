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

package cmd

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"
)

type MigrateFlags struct {
	Config  string
	Output  string
	Cause   bool
	DryRun  bool
	OSImage string
	Verify  bool
	Local   bool
	Reboot  bool

	// NoRecord: 'migrate check' does not keep its outcome for 'migrate status' (writes nothing on the host).
	NoRecord bool

	RollbackWindowClosed bool

	TrialTimeout       int
	TrialRootWait      int
	TrialStable        int
	TrialHealthCommand string
}

var MigrateArgs MigrateFlags

// MigrateActions are the actions of the migrate subcommands.
type MigrateActions struct {
	Check       func(context.Context, *cli.Command) error
	Status      func(context.Context, *cli.Command) error
	Repartition func(context.Context, *cli.Command) error
	Prepare     func(context.Context, *cli.Command) error
	Install     func(context.Context, *cli.Command) error
	Arm         func(context.Context, *cli.Command) error
	Confirm     func(context.Context, *cli.Command) error
	Rollback    func(context.Context, *cli.Command) error
	Clear       func(context.Context, *cli.Command) error

	CleanupCheck      func(context.Context, *cli.Command) error
	CleanupPrepare    func(context.Context, *cli.Command) error
	CleanupRevert     func(context.Context, *cli.Command) error
	CleanupRun        func(context.Context, *cli.Command) error
	CleanupRecordBoot func(context.Context, *cli.Command) error
}

func migrateConfigFlag() cli.Flag {
	return &cli.StringFlag{
		Name:        "config",
		Usage:       "Path to the migration configuration (YAML); the defaults fit a plain Elemental 1 system",
		Destination: &MigrateArgs.Config,
	}
}

func rollbackWindowFlag() cli.Flag {
	return &cli.BoolFlag{
		Name:        "rollback-window-closed",
		Usage:       "Declare that the old system is no longer needed as a way back",
		Destination: &MigrateArgs.RollbackWindowClosed,
	}
}

func migrateDryRunFlag(usage string) cli.Flag {
	return &cli.BoolFlag{
		Name:        "dry-run",
		Usage:       usage,
		Destination: &MigrateArgs.DryRun,
	}
}

func newMigrateCleanupCommand(appName string, actions MigrateActions) *cli.Command {
	return &cli.Command{
		Name: "cleanup",
		Usage: "After a confirmed migration, remove the old system: COS_STATE goes and SYSTEM grows into its space " +
			"(never automatic; prepare is reversible, run is the point of no return)",
		UsageText: fmt.Sprintf("%s migrate cleanup check|prepare|revert|run|record-boot [OPTIONS]", appName),
		Commands: []*cli.Command{
			{
				Name:  "check",
				Usage: "Check, changing nothing, whether cleanup run may run now, and print its plan (exit code 1 when it may not)",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					rollbackWindowFlag(),
					&cli.StringFlag{
						Name:        outputFlg,
						Usage:       "Output format: text or json",
						Value:       "text",
						Destination: &MigrateArgs.Output,
					},
				},
				Action: actions.CleanupCheck,
			},
			{
				Name: "prepare",
				Usage: "On the new system: make the old boot loader on COS_GRUB boot the new system directly, without " +
					"COS_STATE, and record the boots of the new system (the old system stops being the way back)",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					rollbackWindowFlag(),
					migrateDryRunFlag("Print the files of COS_GRUB that would be replaced and change nothing"),
				},
				Action: actions.CleanupPrepare,
			},
			{
				Name:   "revert",
				Usage:  "Undo cleanup prepare (only before cleanup run started)",
				Flags:  []cli.Flag{migrateConfigFlag()},
				Action: actions.CleanupRevert,
			},
			{
				Name: "run",
				Usage: "On the new system, after cleanup prepare and the configured number of recorded boots: wipe and " +
					"delete COS_STATE and grow SYSTEM into its space; resumable, irreversible",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					rollbackWindowFlag(),
					migrateDryRunFlag("Check and print what would be removed and change nothing"),
				},
				Action: actions.CleanupRun,
			},
			{
				Name:   "record-boot",
				Usage:  "Record this boot of the new system (the unit cleanup prepare installs does it at every boot)",
				Flags:  []cli.Flag{migrateConfigFlag()},
				Action: actions.CleanupRecordBoot,
			},
		},
	}
}

func NewMigrateCommand(appName string, actions MigrateActions) *cli.Command {
	return &cli.Command{
		Name:      "migrate",
		Usage:     "Move this host from an Elemental 1 (elemental-toolkit) disk layout to Elemental 3 in place",
		UsageText: fmt.Sprintf("%s migrate check|status|repartition|prepare|install|arm|confirm|rollback|clear|cleanup [OPTIONS]", appName),
		Commands: []*cli.Command{
			{
				Name:  "check",
				Usage: "Check, changing nothing, that this host can be migrated (exit code 1 when it cannot)",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					&cli.StringFlag{
						Name:        "output",
						Usage:       "Output format: text or json",
						Value:       "text",
						Destination: &MigrateArgs.Output,
					},
					&cli.BoolFlag{
						Name: "no-record",
						Usage: "Do not keep the outcome for 'migrate status' (by default it is kept in the state " +
							"directory): the check then writes nothing on this host, for a pre-check before a migration",
						Destination: &MigrateArgs.NoRecord,
					},
				},
				Action: actions.Check,
			},
			{
				Name:  "status",
				Usage: "Print the state of the migration of this host as JSON",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					&cli.BoolFlag{
						Name:        "cause",
						Usage:       "Print only the one-line cause of a stop or of an unfinished sub-step (empty if there is none)",
						Destination: &MigrateArgs.Cause,
					},
				},
				Action: actions.Status,
			},
			{
				Name:  "repartition",
				Usage: "Replace COS_RECOVERY by the EFI and SYSTEM partitions of Elemental 3 (the old system stays bootable)",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					&cli.BoolFlag{
						Name:        "dry-run",
						Usage:       "Print the plan and change nothing",
						Destination: &MigrateArgs.DryRun,
					},
				},
				Action: actions.Repartition,
			},
			{
				Name: "prepare",
				Usage: "Write the description, overlay and configuration script of the new system into the state directory " +
					"and run the configured prepare hook (the old system is not changed)",
				Flags:  []cli.Flag{migrateConfigFlag()},
				Action: actions.Prepare,
			},
			{
				Name: "install",
				Usage: "Install the new system into the EFI and SYSTEM partitions, beside the old system, which stays " +
					"the default boot entry",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					&cli.StringFlag{
						Name:        osImgFlg,
						Usage:       osImgDesc,
						Required:    true,
						Destination: &MigrateArgs.OSImage,
					},
					&cli.BoolFlag{
						Name:        verifyFlg,
						Value:       true,
						Usage:       verifyDesc,
						Destination: &MigrateArgs.Verify,
					},
					&cli.BoolFlag{
						Name:        localFlg,
						Usage:       localDesc,
						Destination: &MigrateArgs.Local,
					},
				},
				Action: actions.Install,
			},
			{
				Name: "arm",
				Usage: "Make the next boot start the new system once on trial; the old system stays the default and starts " +
					"again if the new one does not pass its health check (the trial settings default to the configuration's)",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					&cli.IntFlag{
						Name:        "trial-timeout",
						Usage:       "Seconds the new system has to pass its health check before the host goes back to the old one",
						Destination: &MigrateArgs.TrialTimeout,
					},
					&cli.IntFlag{
						Name:        "trial-root-wait",
						Usage:       "Seconds the initrd of the trial boot waits for the root device",
						Destination: &MigrateArgs.TrialRootWait,
					},
					&cli.IntFlag{
						Name:        "trial-stable",
						Usage:       "Seconds the health check must hold without a break",
						Destination: &MigrateArgs.TrialStable,
					},
					&cli.StringFlag{
						Name:        "trial-health-command",
						Usage:       "Command (run by /bin/sh -c) whose exit code 0 means the new system is healthy",
						Destination: &MigrateArgs.TrialHealthCommand,
					},
				},
				Action: actions.Arm,
			},
			{
				Name: "confirm",
				Usage: "On the new system during its trial: make it the default of the old boot loader (the boot " +
					"assessment does this by itself once the health check holds)",
				Flags:  []cli.Flag{migrateConfigFlag()},
				Action: actions.Confirm,
			},
			{
				Name: "rollback",
				Usage: "Make the old system the default again: on the new system during or after its trial, or on the " +
					"old system before the trial boot or after a confirm (refused once the old partitions are being removed)",
				Flags: []cli.Flag{
					migrateConfigFlag(),
					&cli.BoolFlag{
						Name:        "reboot",
						Usage:       "On the new system, reboot to the old one",
						Destination: &MigrateArgs.Reboot,
					},
				},
				Action: actions.Rollback,
			},
			{
				Name:   "clear",
				Usage:  "On the old system, after a rollback or a refusal: end the migration so that a new attempt can start",
				Flags:  []cli.Flag{migrateConfigFlag()},
				Action: actions.Clear,
			},
			newMigrateCleanupCommand(appName, actions),
		},
	}
}
