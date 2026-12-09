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
)

type MergeRegistriesFlags struct {
	Image   string
	Cluster string
	Output  string
}

var MergeRegistriesArgs MergeRegistriesFlags

func NewMergeRegistriesCommand(appName string, action func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:  "merge-registries",
		Usage: "Merge the registries.yaml of the node image with the one the cluster brought",
		UsageText: fmt.Sprintf("%s merge-registries --image FILE --cluster FILE [--output FILE]\n\n"+
			"Neither file loses what only it names. For a registry both name, the mirrors of the image stay first.\n"+
			"The result replaces the cluster's file unless --output is given. A file that is missing names nothing.", appName),
		Action: action,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "image",
				Usage:       "registries.yaml that the node image carries",
				Destination: &MergeRegistriesArgs.Image,
				Required:    true,
			},
			&cli.StringFlag{
				Name:        "cluster",
				Usage:       "registries.yaml that was handed to the node for its cluster",
				Destination: &MergeRegistriesArgs.Cluster,
				Required:    true,
			},
			&cli.StringFlag{
				Name:        "output",
				Usage:       "Where to write the result (default: the cluster's file)",
				Destination: &MergeRegistriesArgs.Output,
			},
		},
	}
}
