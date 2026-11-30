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

package selinux

import (
	"container/ring"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/chroot"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	SelinuxTargetedContextFile = selinuxTargetedPath + "/contexts/files/file_contexts"
	SelinuxTargetedPolicyType  = "targeted"

	defaultStoreRoot    = "/var/lib/selinux"
	selinuxTargetedPath = "/etc/selinux/" + SelinuxTargetedPolicyType
	selinuxAutoRelabel  = "/etc/selinux/.autorelabel"
	snapshotsDirName    = ".snapshots"
	debugLines          = 10
)

// SystemRelabel applies the SE Linux labels based on the targeted policy found within the given
// root path. It force applies the labels under the given root except for the given shared RW paths.
// This is to prevent runtime changes during the upgrades as RW paths are potentially in use for current
// processes. For snapshotted RW paths it applies SE Linux labels without force flag as it might include
// customized content merged with stock OS content.
// If at least one shared RW path is provided it also sets the .autorelabel file to trigger
// relabelling at boot and relabel the excluded paths.
func SystemRelabel(ctx context.Context, s *sys.System, rootDir string, snapshotted []string, shared []string) error {
	contextFile := filepath.Join(rootDir, SelinuxTargetedContextFile)
	contextExists, _ := vfs.Exists(s.FS(), contextFile)

	if contextExists {
		var err error

		baseArgs := []string{"-i"}

		// We only keep last 10 lines of the stdout and stderr for debugging purposes
		stdOut := ring.New(debugLines)
		stdErr := ring.New(debugLines)

		if rootDir == "/" || rootDir == "" {
			rootDir = "/"
		} else {
			baseArgs = append(baseArgs, "-r", rootDir)
		}

		args := []string{"-F"}
		if len(snapshotted) > 0 {
			for _, path := range snapshotted {
				args = append(args, "-e", path)
			}
		}
		if len(shared) > 0 {
			for _, path := range shared {
				args = append(args, "-e", path)
			}
			err = s.FS().WriteFile(filepath.Join(rootDir, selinuxAutoRelabel), []byte{}, vfs.FilePerm)
			if err != nil {
				return fmt.Errorf("creating .autorelabel file: %w", err)
			}
		}
		args = append(args, contextFile, rootDir)

		s.Logger().Info("Applying SE Linux labels to the read-only root tree, forced relabelling")
		err = s.Runner().RunContextParseOutput(ctx, stdHander(stdOut), stdHander(stdErr), "setfiles", slices.Concat(baseArgs, args)...)
		logOutput(s, stdOut, stdErr)

		if len(snapshotted) > 0 {
			s.Logger().Info("Applying SE Linux labels to snapshotted RW volumes")
			for _, path := range snapshotted {
				stdOut = ring.New(debugLines)
				stdErr = ring.New(debugLines)
				paths := []string{path}
				// The snapshots of a snapshotted RW volume are kept in a nested subvolume. setfiles does not
				// cross into another subvolume, and nothing mounts this one, so a relabel at boot does not
				// reach it either: it has to be named. The snapshots inside it are subvolumes again and are
				// left alone.
				snapshotsDir := filepath.Join(path, snapshotsDirName)
				if ok, _ := vfs.IsDir(s.FS(), snapshotsDir); ok {
					paths = append(paths, snapshotsDir)
				}
				err = s.Runner().RunContextParseOutput(ctx, stdHander(stdOut), stdHander(stdErr), "setfiles", slices.Concat(baseArgs, []string{contextFile}, paths)...)
				logOutput(s, stdOut, stdErr)
			}
		}

		return err
	}

	s.Logger().Warn("Not relabelling SE Linux, no context found")
	return nil
}

// ChrootedSystemRelabel applies the SE Linux labels based on the targeted policy found within the given
// root path. Runs the same logic as RelabelSystem method but running inside a chroot environment.
func ChrootedSystemRelabel(ctx context.Context, s *sys.System, rootDir string, snapshotted []string, shared []string) error {
	callback := func() error { return SystemRelabel(ctx, s, "/", snapshotted, shared) }
	err := chroot.ChrootedCallback(s, rootDir, nil, callback, chroot.WithoutDefaultBinds())
	if err != nil {
		return fmt.Errorf("chrooted system relabel: %w", err)
	}
	return nil
}

// ChrootedRelabelSnapshots applies the SE Linux labels of the targeted policy found within the given root path
// to the snapshots subvolumes snapper keeps: the one of each given snapshotted RW volume and, if the root is itself
// a snapshot (<top>/.snapshots/<id>/snapshot), the one of the root, which is bound to /.snapshots for that. It runs
// in a chroot of the root. The snapshots themselves are nested subvolumes: they are not crossed into and keep their
// content as it is.
//
// It is for the end of whatever called snapper with a root prefix: snapper, when SE Linux is enabled where it
// runs, labels the snapshots subvolume and every snapshot's info by the path it was given, prefix included, and
// no file context matches such a path but the default one (default_t). A confined snapperd of the system that
// owns the volume can then neither relabel the directory nor create in it.
// Does nothing if the root has no targeted file contexts or there is no snapshots subvolume.
func ChrootedRelabelSnapshots(ctx context.Context, s *sys.System, rootDir string, snapshotted []string) error {
	rootSnapshots := filepath.Join("/", snapshotsDirName)
	volumes := snapshotted
	binds := map[string]string{}
	// <top>/.snapshots/<id>/snapshot: the root's own snapshots are two levels up
	top := filepath.Dir(filepath.Dir(filepath.Clean(rootDir)))
	if filepath.Base(top) == snapshotsDirName && filepath.Base(filepath.Clean(rootDir)) == "snapshot" {
		if ok, _ := vfs.IsDir(s.FS(), filepath.Join(rootDir, rootSnapshots)); ok {
			binds[top] = rootSnapshots
			volumes = slices.Concat([]string{"/"}, snapshotted)
		}
	}

	callback := func() error {
		if ok, _ := vfs.Exists(s.FS(), SelinuxTargetedContextFile); !ok {
			s.Logger().Debug("Not relabelling snapshots subvolumes, no context found")
			return nil
		}
		var dirs []string
		for _, path := range volumes {
			snapshotsDir := filepath.Join(path, snapshotsDirName)
			if ok, _ := vfs.IsDir(s.FS(), snapshotsDir); ok {
				dirs = append(dirs, snapshotsDir)
			}
		}
		if len(dirs) == 0 {
			return nil
		}
		stdOut := ring.New(debugLines)
		stdErr := ring.New(debugLines)
		s.Logger().Info("Applying SE Linux labels to the snapshots subvolumes that snapper keeps")
		err := s.Runner().RunContextParseOutput(
			ctx, stdHander(stdOut), stdHander(stdErr), "setfiles", slices.Concat([]string{"-i", SelinuxTargetedContextFile}, dirs)...,
		)
		logOutput(s, stdOut, stdErr)
		return err
	}
	err := chroot.ChrootedCallback(s, rootDir, binds, callback, chroot.WithoutDefaultBinds())
	if err != nil {
		return fmt.Errorf("chrooted relabel of snapshots subvolumes: %w", err)
	}
	return nil
}

// RefreshPolicy recompiles the policy if its modules changed and otherwise regenerates
// the installed policy from the linked policy and local customizations.
func RefreshPolicy(ctx context.Context, s *sys.System, policyType string) error {
	const cmd = "semodule"
	args := []string{"-n", "--refresh", "-s", policyType}

	stdOut := ring.New(debugLines)
	stdErr := ring.New(debugLines)

	s.Logger().Info("Refreshing SE Linux policy from store '%s'", policyType)
	err := s.Runner().RunContextParseOutput(ctx, stdHander(stdOut), stdHander(stdErr), cmd, args...)
	logOutput(s, stdOut, stdErr)

	return err
}

// ChrootedRefreshPolicy runs RefreshPolicy for the specified policy in a chroot of the given
// root path. The refresh is skipped if the store root is the default policy store
// (/var/lib/selinux), or the custom store root has no active policy store.
func ChrootedRefreshPolicy(ctx context.Context, s *sys.System, rootDir, policyType string) error {
	callback := func() error {
		storeRoot, err := getStoreRoot(s)
		if err != nil {
			return fmt.Errorf("parsing store-root from policy configuration: %w", err)
		}

		// Do not refresh when the store is under /var, as it still holds old base modules and
		// rebuilding it would compile them into the new snapshot.
		if storeRoot == defaultStoreRoot {
			s.Logger().Info("SE Linux policy store is in the default %q, skipping policy refresh", storeRoot)
			return nil
		}

		// Refresh only on active policy store entry.
		store := filepath.Join(storeRoot, policyType, "active")
		if exists, _ := vfs.Exists(s.FS(), store); !exists {
			s.Logger().Info("No SE Linux policy store found at %q, skipping policy refresh", store)
			return nil
		}

		return RefreshPolicy(ctx, s, policyType)
	}
	err := chroot.ChrootedCallback(s, rootDir, nil, callback, chroot.WithoutDefaultBinds())
	if err != nil {
		return fmt.Errorf("chrooted policy refresh: %w", err)
	}
	return nil
}

// getStoreRoot parses the 'semanage.conf' file and returns the value of the
// 'store-root' property. In the event of a missing 'store-root' returns the default
// policy store - /var/lib/selinux.
func getStoreRoot(s *sys.System) (string, error) {
	const (
		semanageConf = "/etc/selinux/semanage.conf"
	)

	policyStoreRoot := defaultStoreRoot
	data, err := s.FS().ReadFile(semanageConf)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return policyStoreRoot, nil
		}
		return "", fmt.Errorf("reading policy store configuration: %w", err)
	}

	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "store-root" {
			continue
		}
		policyStoreRoot = filepath.Clean(strings.Trim(strings.TrimSpace(value), `"`))
	}

	return policyStoreRoot, nil
}

func stdHander(r *ring.Ring) func(string) {
	return func(line string) {
		r.Value = line
		r = r.Next()
	}
}

func logOutput(s *sys.System, stdOut, stdErr *ring.Ring) {
	output := "\n------- stdOut -------\n"
	stdOut.Do(func(v any) {
		if v != nil {
			output += v.(string) + "\n"
		}
	})
	output += "------- stdErr -------\n"
	stdErr.Do(func(v any) {
		if v != nil {
			output += v.(string) + "\n"
		}
	})
	output += "----------------------\n"
	s.Logger().Debug("SE Linux command output: %s", output)
}
