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

package cmd

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"
)

type ConvertEIBFlags struct {
	Release string
	Output  string
	Report  string
	Strict  bool
}

var ConvertEIBArgs ConvertEIBFlags

var convertEIBDescription = `convert-eib turns an Edge Image Builder (EIB) image definition, and the image configuration directory it sits in,
into an Elemental configuration directory for 'customize'. The operating system and Kubernetes come from the release
given with --release instead of EIB's base image and Kubernetes version. Every EIB field and directory is reported as
mapped, mapped with change, or unsupported; the report (YAML) holds no password, key or registration code. The command
prints the customize command that builds the image EIB would have built.`

func NewConvertEIBCommand(appName string, action func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:        "convert-eib",
		Usage:       "Converts an Edge Image Builder definition into a configuration directory",
		Description: fmt.Sprintf("%s %s", appName, convertEIBDescription),
		UsageText: fmt.Sprintf("%s convert-eib --release oci://registry.com/repo/manifest:version --output ./config ./eib/definition.yaml",
			appName),
		Action: action,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "release",
				Usage:       "Release manifest the image is built from (oci:// or file://); replaces EIB's base image and Kubernetes version",
				Destination: &ConvertEIBArgs.Release,
				Required:    true,
			},
			&cli.StringFlag{
				Name:        outputFlg,
				Aliases:     []string{"o"},
				Usage:       "Configuration directory to write; it must not exist or be empty",
				Destination: &ConvertEIBArgs.Output,
				Required:    true,
			},
			&cli.StringFlag{
				Name:        "report",
				Usage:       "File for the conversion report (YAML)",
				Destination: &ConvertEIBArgs.Report,
				DefaultText: "<output>.report.yaml",
			},
			&cli.BoolFlag{
				Name:        "strict",
				Usage:       "Fail when the definition uses a field or directory that is not carried over",
				Destination: &ConvertEIBArgs.Strict,
			},
		},
	}
}
