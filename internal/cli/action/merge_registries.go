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

package action

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/registries"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// registriesPerm is the mode of a registries.yaml: it can hold credentials.
const registriesPerm = 0o600

func MergeRegistries(_ context.Context, cmd *cli.Command) error {
	args := &cmdpkg.MergeRegistriesArgs

	if cmd.Root().Metadata == nil || cmd.Root().Metadata["system"] == nil {
		return fmt.Errorf("error setting up initial configuration")
	}
	system := cmd.Root().Metadata["system"].(*sys.System)

	output := args.Output
	if output == "" {
		output = args.Cluster
	}

	return mergeRegistries(system, args.Image, args.Cluster, output)
}

// mergeRegistries writes the merge of the two files to output. A file that does not exist names nothing. On any
// error nothing is written: output stays as it was.
func mergeRegistries(s *sys.System, imageFile, clusterFile, output string) error {
	read := func(path string) ([]byte, error) {
		data, err := s.FS().ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}

	image, err := read(imageFile)
	if err != nil {
		return fmt.Errorf("reading '%s': %w", imageFile, err)
	}
	cluster, err := read(clusterFile)
	if err != nil {
		return fmt.Errorf("reading '%s': %w", clusterFile, err)
	}

	merged, err := registries.Merge(image, cluster)
	if err != nil {
		return err
	}

	if err = vfs.MkdirAll(s.FS(), filepath.Dir(output), vfs.DirPerm); err != nil {
		return fmt.Errorf("creating directory of '%s': %w", output, err)
	}
	// Written beside the target and renamed over it, so that RKE2 never reads half a file and the mode is 0600
	// from the first byte on.
	tmp := output + ".merging"
	if err = s.FS().WriteFile(tmp, merged, registriesPerm); err != nil {
		return fmt.Errorf("writing '%s': %w", tmp, err)
	}
	if err = s.FS().Rename(tmp, output); err != nil {
		_ = s.FS().Remove(tmp)
		return fmt.Errorf("replacing '%s': %w", output, err)
	}

	s.Logger().Info("Merged the registries of the image ('%s') and of the cluster ('%s') into '%s'", imageFile, clusterFile, output)
	return nil
}
