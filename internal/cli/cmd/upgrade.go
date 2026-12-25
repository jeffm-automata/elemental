/*
Copyright © 2025-2026 SUSE LLC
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

	"github.com/suse/elemental/v3/pkg/bootassessment"
)

type UpgradeFlags struct {
	OperatingSystemImage string
	ConfigScript         string
	Overlay              string
	Verify               bool
	CreateBootEntry      bool
	Local                bool
	Trial                bool
	TrialTimeout         int
	TrialRootWait        int
	TrialStable          int
	TrialHealthCommand   string
	ReleaseManifest      string
}

// ReleaseManifestEnv is the environment variable that sets --release-manifest. An orchestrator that starts the upgrade
// through a script it does not control (the 'upgrader' of the OS image passes only the OS image) sets it instead.
const ReleaseManifestEnv = "ELEMENTAL_UPGRADE_RELEASE_MANIFEST"

var UpgradeArgs UpgradeFlags

func NewUpgradeCommand(appName string, action func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:      "upgrade",
		Usage:     "Upgrade system from an OS image",
		UsageText: fmt.Sprintf("%s upgrade [OPTIONS]", appName),
		Action:    action,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        osImgFlg,
				Usage:       osImgDesc,
				Destination: &UpgradeArgs.OperatingSystemImage,
				Required:    true,
			},
			&cli.StringFlag{
				Name:        configFlg,
				Usage:       configDesc,
				Destination: &UpgradeArgs.ConfigScript,
			},
			&cli.StringFlag{
				Name:        overlayFlg,
				Usage:       overlayDesc,
				Destination: &UpgradeArgs.Overlay,
			},
			&cli.BoolFlag{
				Name:        verifyFlg,
				Value:       true,
				Usage:       verifyDesc,
				Destination: &UpgradeArgs.Verify,
			},
			&cli.BoolFlag{
				Name:        createBootFlg,
				Usage:       createBootDesc,
				Destination: &UpgradeArgs.CreateBootEntry,
			},
			&cli.BoolFlag{
				Name:        localFlg,
				Usage:       localDesc,
				Destination: &UpgradeArgs.Local,
			},
			&cli.BoolFlag{
				Name: "trial",
				Usage: "Boot the new snapshot once on trial: the running snapshot stays the default until the new one " +
					"passes its health check, and boots again if it does not (see 'boot status')",
				Destination: &UpgradeArgs.Trial,
			},
			&cli.IntFlag{
				Name:        "trial-timeout",
				Usage:       "Seconds the new snapshot has to pass its health check before the node goes back",
				Value:       bootassessment.DefaultTimeout,
				Destination: &UpgradeArgs.TrialTimeout,
			},
			&cli.IntFlag{
				Name:        "trial-root-wait",
				Usage:       "Seconds the initrd of the trial boot waits for the root device (a positive rd.timeout of the kernel command line is kept)",
				Value:       bootassessment.DefaultRootWait,
				Destination: &UpgradeArgs.TrialRootWait,
			},
			&cli.IntFlag{
				Name:        "trial-stable",
				Usage:       "Seconds the health check must hold without a break",
				Value:       bootassessment.DefaultStable,
				Destination: &UpgradeArgs.TrialStable,
			},
			&cli.StringFlag{
				Name:        "trial-health-command",
				Usage:       "Command (run by /bin/sh -c) whose exit code 0 means the trial boot is healthy",
				DefaultText: "multi-user.target is active",
				Destination: &UpgradeArgs.TrialHealthCommand,
			},
			&cli.StringFlag{
				Name: "release-manifest",
				Usage: "URI of the release manifest whose OS image this upgrade installs: recorded in the release marker " +
					"(/etc/elemental/release.yaml) of the new snapshot. Without it the new snapshot has no release marker",
				Sources:     cli.EnvVars(ReleaseManifestEnv),
				Destination: &UpgradeArgs.ReleaseManifest,
			},
		},
	}
}
