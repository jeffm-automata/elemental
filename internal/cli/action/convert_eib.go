/*
Copyright © 2026 SUSE LLC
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
	"fmt"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/internal/eib"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

func ConvertEIB(_ context.Context, cmd *cli.Command) error {
	if cmd.Root().Metadata == nil || cmd.Root().Metadata["system"] == nil {
		return fmt.Errorf("error setting up initial configuration")
	}
	system := cmd.Root().Metadata["system"].(*sys.System)
	args := &cmdpkg.ConvertEIBArgs

	if cmd.Args() == nil || cmd.Args().Len() == 0 {
		return fmt.Errorf("no EIB image definition given; refer usage: %s", cmd.UsageText)
	}
	definition, err := absPath(cmd.Args().Get(0))
	if err != nil {
		return err
	}
	output, err := absPath(args.Output)
	if err != nil {
		return err
	}
	reportPath := args.Report
	if reportPath == "" {
		reportPath = strings.TrimSuffix(output, string(filepath.Separator)) + ".report.yaml"
	}

	report, convErr := eib.Convert(system.FS(), definition, eib.Options{Release: args.Release, OutputDir: output})
	if report == nil {
		return convErr
	}
	if err := writeReport(system.FS(), reportPath, report); err != nil {
		return err
	}
	if convErr != nil {
		return fmt.Errorf("%w (report: %s)", convErr, reportPath)
	}
	if err := report.WriteSummary(cmd.Root().Writer); err != nil {
		return err
	}
	system.Logger().Info("Conversion report written to %s", reportPath)

	if unsupported := report.UnsupportedUsed(); args.Strict && len(unsupported) > 0 {
		return fmt.Errorf("--strict: %d settings are not carried over: %s", len(unsupported), strings.Join(unsupported, "; "))
	}
	return nil
}

func absPath(p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	return filepath.Abs(p)
}

func writeReport(fsys vfs.FS, path string, report *eib.Report) error {
	data, err := yaml.Marshal(report)
	if err != nil {
		return fmt.Errorf("marshalling the conversion report: %w", err)
	}
	if err := vfs.MkdirAll(fsys, filepath.Dir(path), vfs.DirPerm); err != nil {
		return fmt.Errorf("creating the directory of the conversion report: %w", err)
	}
	if err := fsys.WriteFile(path, data, vfs.FilePerm); err != nil {
		return fmt.Errorf("writing the conversion report: %w", err)
	}
	return nil
}
