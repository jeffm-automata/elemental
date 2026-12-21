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

type BootFlags struct {
	Reboot bool
	Cause  bool
}

var BootArgs BootFlags

// BootActions are the actions of the boot subcommands.
type BootActions struct {
	Status   func(context.Context, *cli.Command) error
	Confirm  func(context.Context, *cli.Command) error
	Rollback func(context.Context, *cli.Command) error
	Assess   func(context.Context, *cli.Command) error
}

func NewBootCommand(appName string, actions BootActions) *cli.Command {
	return &cli.Command{
		Name:      "boot",
		Usage:     "Show, confirm or roll back the trial boot of an upgraded snapshot (upgrade --trial)",
		UsageText: fmt.Sprintf("%s boot status|confirm|rollback [OPTIONS]", appName),
		Commands: []*cli.Command{
			{
				Name:  "status",
				Usage: "Print the state of the last trial boot as JSON",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:        "cause",
						Usage:       "Print only the one-line cause of a fallback or rollback (empty if there is none)",
						Destination: &BootArgs.Cause,
					},
				},
				Action: actions.Status,
			},
			{
				Name:   "confirm",
				Usage:  "On the trial boot: make the snapshot on trial the default",
				Action: actions.Confirm,
			},
			{
				Name:  "rollback",
				Usage: "Make the snapshot the last trial falls back to the default boot entry and snapshot again",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:        "reboot",
						Usage:       "Reboot unless that snapshot runs",
						Destination: &BootArgs.Reboot,
					},
				},
				Action: actions.Rollback,
			},
			{
				Name:   "assess",
				Usage:  "Assess this boot while a trial is pending (run by elemental-boot-assessment.service)",
				Hidden: true,
				Action: actions.Assess,
			},
		},
	}
}
