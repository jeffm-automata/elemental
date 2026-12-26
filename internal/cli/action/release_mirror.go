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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/internal/image/kubernetes"
	"github.com/suse/elemental/v3/pkg/helm"
	"github.com/suse/elemental/v3/pkg/manifest/resolver"
	"github.com/suse/elemental/v3/pkg/manifest/source"
	"github.com/suse/elemental/v3/pkg/mirror"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/unpack"
)

func ReleaseMirror(ctx context.Context, cmd *cli.Command) error {
	if cmd.Root().Metadata == nil || cmd.Root().Metadata["system"] == nil {
		return fmt.Errorf("error setting up initial configuration")
	}
	system := cmd.Root().Metadata["system"].(*sys.System)
	args := &cmdpkg.ReleaseMirrorArgs

	if cmd.Args() == nil || cmd.Args().Len() == 0 {
		return fmt.Errorf("no release manifest given; refer usage: %s", cmd.UsageText)
	}
	to, err := mirror.CheckDestination(args.To)
	if err != nil {
		return err
	}

	arg := cmd.Args().Get(0)
	srcType, err := argSourceType(system, arg)
	if err != nil {
		return err
	}
	uri := arg
	if !strings.Contains(arg, "://") {
		uri = fmt.Sprintf("%s://%s", srcType, arg)
	}
	if srcType == source.OCI {
		if _, err := name.ParseReference(strings.TrimPrefix(uri, "oci://")); err != nil {
			return fmt.Errorf("invalid OCI image reference: %w", err)
		}
	}
	rm, err := resolveManifest(system, uri, args.Local)
	if err != nil {
		return err
	}

	// Extra images are read and checked first, so that a mistake fails before anything is pulled.
	fileImages, err := checkExtraImages(args.ImagesFiles, args.Images)
	if err != nil {
		return err
	}

	extra, err := kubernetesImageLists(ctx, system, rm, args.KubernetesImageSets, args.Local)
	if err != nil {
		return err
	}

	plan, err := mirror.NewPlan(rm, uri, to, extra)
	if err != nil {
		return err
	}

	puller := helm.NewPuller(system)
	pull := func(ctx context.Context, c mirror.Chart, dir string) (string, error) {
		return puller.Pull(ctx, helm.PullOptions{Repository: c.Repository, Chart: c.Chart, Version: c.Version}, dir)
	}

	if err = addImagesOutsideCharts(ctx, system, rm, plan, puller, pull, fileImages); err != nil {
		return err
	}

	out := cmd.Writer
	if out == nil {
		out = cmd.Root().Writer
	}
	if out == nil {
		out = os.Stdout
	}
	printPlan(out, plan)
	if args.DryRun {
		return nil
	}

	return plan.Copy(ctx, mirror.Options{
		PlainHTTP:          args.PlainHTTP,
		InsecureSkipVerify: args.InsecureSkipTLSVerify,
		Username:           args.Username,
		Password:           os.Getenv(cmdpkg.ReleaseMirrorPasswordEnv),
		Pull:               pull,
		Log:                func(format string, a ...any) { system.Logger().Info(format, a...) },
	})
}

func printPlan(out io.Writer, plan *mirror.Plan) {
	_, _ = fmt.Fprintf(out, "Mirror into %s: %d images, %d charts\n", plan.To, len(plan.Images), len(plan.Charts))
	for _, img := range plan.Images {
		_, _ = fmt.Fprintf(out, "image  %-34s %s -> %s\n", img.What, img.Source, img.Destination)
	}
	for _, c := range plan.Charts {
		_, _ = fmt.Fprintf(out, "chart  %-34s %s -> %s\n", c.Name, c.Source, c.Destination)
	}
}

// kubernetesImageLists unpacks the Kubernetes image of the release and returns the images that the lists of the
// given image sets name (rke2-images-<set>.linux-<arch>.txt). An empty set list mirrors none.
func kubernetesImageLists(ctx context.Context, s *sys.System, rm *resolver.ResolvedManifest, sets string, local bool) ([]string, error) {
	var wanted []string
	for _, set := range strings.Split(sets, ",") {
		if set = strings.TrimSpace(set); set != "" {
			wanted = append(wanted, set)
		}
	}
	if len(wanted) == 0 || rm.CorePlatform == nil || rm.CorePlatform.Components.Kubernetes == nil {
		return nil, nil
	}
	k8s := rm.CorePlatform.Components.Kubernetes

	dir, err := os.MkdirTemp("", "release-mirror-k8s-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	s.Logger().Info("Reading the image lists of the Kubernetes image %s", k8s.Image)
	unpacker := unpack.NewOCIUnpacker(s, k8s.Image, unpack.WithLocalOCI(local), unpack.WithNoSameOwnerOCI(true))
	if _, err := unpacker.Unpack(ctx, dir); err != nil {
		return nil, fmt.Errorf("unpacking the Kubernetes image %s: %w", k8s.Image, err)
	}

	var images []string
	for _, set := range wanted {
		list := filepath.Join(dir, kubernetes.ImageListName(set, s.Platform().GolangArch))
		data, err := os.ReadFile(list)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("the Kubernetes image %s has no image list for set %q (%s)", k8s.Image, set, filepath.Base(list))
		}
		if err != nil {
			return nil, err
		}
		images = append(images, ParseImageList(string(data))...)
	}
	return images, nil
}

// ParseImageList returns the images of an RKE2 image list: one per line, '#' starts a comment line.
func ParseImageList(data string) []string {
	var images []string
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		images = append(images, line)
	}
	return images
}

// ExtraImage is an image of an images file with the label it is shown under.
type ExtraImage struct{ What, Ref string }

// ReadImagesFiles reads the images files: one reference per line, comments and blank lines left out.
func ReadImagesFiles(paths []string) ([]ExtraImage, error) {
	var out []ExtraImage
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading the images file: %w", err)
		}
		for _, ref := range ParseImageList(string(data)) {
			out = append(out, ExtraImage{What: "extra (file " + filepath.Base(path) + ")", Ref: ref})
		}
	}
	return out, nil
}

// checkExtraImages reads the images files and checks every extra image, the files' and the flag's.
func checkExtraImages(files, flagImages []string) ([]ExtraImage, error) {
	fileImages, err := ReadImagesFiles(files)
	if err != nil {
		return nil, err
	}
	for _, e := range fileImages {
		if _, err = mirror.NormalizeImage(e.Ref); err != nil {
			return nil, fmt.Errorf("%s: %w", e.What, err)
		}
	}
	for _, ref := range flagImages {
		if _, err = mirror.NormalizeImage(ref); err != nil {
			return nil, fmt.Errorf("extra (flag): %w", err)
		}
	}
	return fileImages, nil
}

// addImagesOutsideCharts adds to the plan the images the charts use when rendered with the values of the release
// (unless --no-render), those of the images files and those of --image.
func addImagesOutsideCharts(ctx context.Context, system *sys.System, rm *resolver.ResolvedManifest, plan *mirror.Plan,
	templater mirror.Templater, pull mirror.PullChart, fileImages []ExtraImage) error {
	args := &cmdpkg.ReleaseMirrorArgs
	if !args.NoRender {
		kubeVersion := ""
		if rm.CorePlatform != nil && rm.CorePlatform.Components.Kubernetes != nil {
			kubeVersion = rm.CorePlatform.Components.Kubernetes.Version
		}
		system.Logger().Info("Rendering the charts to find the images they use")
		if err := plan.RenderImages(ctx, mirror.RenderOptions{Pull: pull, Templater: templater, KubeVersion: kubeVersion}); err != nil {
			return err
		}
	}
	for _, e := range fileImages {
		if err := plan.AddImages(e.What, []string{e.Ref}); err != nil {
			return err
		}
	}
	return plan.AddImages("extra (flag)", args.Images)
}
