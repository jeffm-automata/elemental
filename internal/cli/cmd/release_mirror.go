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
	"runtime"

	"github.com/urfave/cli/v3"
)

type ReleaseMirrorFlags struct {
	To                    string
	PlainHTTP             bool
	InsecureSkipTLSVerify bool
	Username              string
	KubernetesImageSets   string
	DryRun                bool
	NoRender              bool
	Images                []string
	ImagesFiles           []string
	Local                 bool
	Platform              string
}

var ReleaseMirrorArgs ReleaseMirrorFlags

// ReleaseMirrorPasswordEnv names the environment variable with the password of the registry to mirror into (a
// password is not given on the command line, where other users of the host could read it).
const ReleaseMirrorPasswordEnv = "ELEMENTAL_MIRROR_PASSWORD"

// releaseMirrorDryRunFlg lists what release-mirror would copy.
const releaseMirrorDryRunFlg = "dry-run"

// releaseMirrorImageFlg adds an extra image to copy.
const releaseMirrorImageFlg = "image"

var releaseMirrorDescription = `release-mirror copies everything a release names into one registry: the release manifest image,
the Elemental tool image, the operating system image and its installer ISO image, the Kubernetes image and the images
its image lists name, the Kubernetes upgrade image, the systemd extension images, the images of the charts and the
charts. It also renders every chart with the values of the release (helm template, so the helm binary is needed)
and copies the images the rendered resources use, which a chart does not list (cert-manager's controller, webhook and
cainjector, the system upgrade controller and its kubectl image); --no-render skips that. Images outside the release
(e.g. the agent images of Rancher) are added with --image and --images-file. In that registry an image keeps its repository path without the registry host, as a mirror of a cluster's
registries.yaml is asked for it; an OCI chart keeps its path, a chart of an HTTP repository becomes an OCI chart under
charts/<repository name>/. Set the registry as the mirror for "*" in the cluster's registry setting and every pull of
the release, at create and at upgrade, goes there. The password of the registry is read from ` + ReleaseMirrorPasswordEnv + `.`

func NewReleaseMirrorCommand(appName string, action func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:        "release-mirror",
		Usage:       "Copies a release (images and charts) into one private registry",
		Description: fmt.Sprintf("%s %s", appName, releaseMirrorDescription),
		UsageText:   fmt.Sprintf("%s release-mirror --to registry.example.com:5000 [options] oci://registry.com/repo/manifest:version", appName),
		Before: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
			return ctx, setSystemPlatform(cmd, ReleaseMirrorArgs.Platform)
		},
		Action: action,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "to",
				Usage:       "Registry to mirror into: host and optional port, no path",
				Destination: &ReleaseMirrorArgs.To,
				Required:    true,
			},
			&cli.BoolFlag{
				Name:        "plain-http",
				Usage:       "The registry to mirror into speaks HTTP without TLS",
				Destination: &ReleaseMirrorArgs.PlainHTTP,
			},
			&cli.BoolFlag{
				Name:        "insecure-skip-tls-verify",
				Usage:       "Do not verify the certificate of the registry to mirror into",
				Destination: &ReleaseMirrorArgs.InsecureSkipTLSVerify,
			},
			&cli.StringFlag{
				Name:        "username",
				Usage:       "User of the registry to mirror into (password from " + ReleaseMirrorPasswordEnv + "); default: the docker config",
				Destination: &ReleaseMirrorArgs.Username,
			},
			&cli.StringFlag{
				Name:        "kubernetes-image-sets",
				Usage:       "Comma-separated image sets of the Kubernetes image to mirror (rke2-images-<set>.linux-<arch>.txt); empty: none",
				Destination: &ReleaseMirrorArgs.KubernetesImageSets,
				Value:       "core,canal",
			},
			&cli.BoolFlag{
				Name:        releaseMirrorDryRunFlg,
				Usage:       "Only list what would be copied (the charts are still pulled into a temporary directory and rendered, so the list is complete)",
				Destination: &ReleaseMirrorArgs.DryRun,
			},
			&cli.BoolFlag{
				Name:        "no-render",
				Usage:       "Do not render the charts with helm to find the images they use; copy only the images the release and the chart values name",
				Destination: &ReleaseMirrorArgs.NoRender,
			},
			&cli.StringSliceFlag{
				Name:        releaseMirrorImageFlg,
				Usage:       "Extra image to copy, outside the release, it can be repeated",
				Destination: &ReleaseMirrorArgs.Images,
			},
			&cli.StringSliceFlag{
				Name:        "images-file",
				Usage:       "File with extra images to copy, one reference per line, '#' starts a comment; it can be repeated",
				Destination: &ReleaseMirrorArgs.ImagesFiles,
			},
			&cli.BoolFlag{
				Name:        localFlg,
				Usage:       localDesc,
				Destination: &ReleaseMirrorArgs.Local,
			},
			&cli.StringFlag{
				Name:        platformFlg,
				Usage:       platformDesc,
				Destination: &ReleaseMirrorArgs.Platform,
				Value:       fmt.Sprintf("linux/%s", runtime.GOARCH),
			},
		},
	}
}
