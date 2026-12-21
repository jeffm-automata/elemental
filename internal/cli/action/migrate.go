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
	"strings"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/migrate"
)

// MigrateActions are the actions of the migrate subcommands.
var MigrateActions = cmdpkg.MigrateActions{
	Check:       MigrateCheck,
	Status:      MigrateStatus,
	Repartition: MigrateRepartition,
}

func migrateManager(cmd *cli.Command) (*migrate.Manager, error) {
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
		return fmt.Errorf("this host cannot be migrated: %s", strings.Join(report.Failures(), "; "))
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
