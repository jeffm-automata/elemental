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
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/migrate"
	"github.com/suse/elemental/v3/pkg/sys"
)

// BootActions are the actions of the boot subcommands.
var BootActions = cmdpkg.BootActions{
	Status:   BootStatus,
	Confirm:  BootConfirm,
	Rollback: BootRollback,
	Assess:   BootAssess,
}

// bootSystem returns the system from the command's metadata.
func bootSystem(cmd *cli.Command) (*sys.System, error) {
	if cmd.Root().Metadata == nil || cmd.Root().Metadata["system"] == nil {
		return nil, fmt.Errorf("error setting up initial configuration")
	}
	return cmd.Root().Metadata["system"].(*sys.System), nil
}

// newTrialManager returns the trial boot manager of the installed system described by d.
func newTrialManager(s *sys.System, d *deployment.Deployment) (*bootassessment.Manager, error) {
	esp := d.GetEfiPartition()
	if esp == nil {
		return nil, fmt.Errorf("no %s partition defined in deployment", deployment.EfiLabel)
	}
	name := bootloader.BootNone
	if d.BootConfig != nil {
		name = d.BootConfig.Bootloader
	}
	bl, err := bootloader.New(name, s)
	if err != nil {
		return nil, err
	}
	tb, ok := bl.(bootloader.TrialBoot)
	if !ok {
		return nil, fmt.Errorf("the boot loader '%s' cannot boot a snapshot on trial", name)
	}
	// a migrated system's first trial falls back to the system it was migrated from
	return bootassessment.New(s, tb, bootassessment.WithESP(esp.MountPoint),
		bootassessment.WithForeign(migrate.FallbackKind, migrate.NewTrialFallback(s))), nil
}

// bootManager returns the trial boot manager of the running system.
func bootManager(cmd *cli.Command) (*bootassessment.Manager, error) {
	s, err := bootSystem(cmd)
	if err != nil {
		return nil, err
	}
	d, err := deployment.Parse(s, "/")
	if err != nil {
		return nil, fmt.Errorf("parsing deployment: %w", err)
	} else if d == nil {
		return nil, fmt.Errorf("deployment not found")
	}
	return newTrialManager(s, d)
}

func output(cmd *cli.Command) io.Writer {
	if w := cmd.Root().Writer; w != nil {
		return w
	}
	return os.Stdout
}

// BootStatus prints the state of the last trial boot as one JSON object, or only its cause.
func BootStatus(_ context.Context, cmd *cli.Command) error {
	m, err := bootManager(cmd)
	if err != nil {
		return err
	}
	status, err := m.Status()
	if err != nil {
		return err
	}
	if cmdpkg.BootArgs.Cause {
		_, err = fmt.Fprintln(output(cmd), status.Cause)
		return err
	}
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(output(cmd), string(data))
	return err
}

// BootConfirm makes the snapshot on trial the default.
func BootConfirm(_ context.Context, cmd *cli.Command) error {
	m, err := bootManager(cmd)
	if err != nil {
		return err
	}
	return m.Confirm()
}

// BootRollback makes the fallback of the last trial the default again.
func BootRollback(_ context.Context, cmd *cli.Command) error {
	m, err := bootManager(cmd)
	if err != nil {
		return err
	}
	return m.Rollback(cmdpkg.BootArgs.Reboot)
}

// BootAssess assesses this boot while a trial is pending.
func BootAssess(ctx context.Context, cmd *cli.Command) error {
	m, err := bootManager(cmd)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return m.Assess(ctx)
}
