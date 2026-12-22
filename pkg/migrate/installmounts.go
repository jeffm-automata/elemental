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

package migrate

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// installMountPrefix starts the name of the directory below which install mounts the new partitions. The
// directory is made for each attempt and recorded in the state before the installation starts: a mount below
// the recorded directory is the tool's own, whatever its name.
const installMountPrefix = "elemental-migrate-install-"

// mountedAt is a partition mounted somewhere.
type mountedAt struct {
	dev, target string
}

// installLeftovers is what an install that did not finish left behind on this boot.
type installLeftovers struct {
	// root is the recorded directory of the pending install, "" if none is recorded or it is not one install made.
	root string
	// own are the mounts below root, deepest first.
	own []string
	// foreign are mounts of the EFI or SYSTEM partition that are not below root.
	foreign []mountedAt
	// running is the process of the pending install if it still runs on this boot, else 0.
	running int
}

// installRoot returns the directory the pending install recorded, or "" if there is none or it is not a
// directory install makes.
func installRoot(st *State) string {
	if st.InstallMounts == "" {
		return ""
	}
	root := filepath.Clean(st.InstallMounts)
	if !filepath.IsAbs(root) || !strings.HasPrefix(filepath.Base(root), installMountPrefix) {
		return ""
	}
	return root
}

// installRunning returns the process of the pending install if it still runs: the recorded process on the
// recorded boot, and its command line is a migrate install.
func (m *Manager) installRunning(st *State) int {
	pid := st.InstallPID
	if pid <= 0 || pid == os.Getpid() || st.InstallBootID == "" || st.InstallBootID != m.bootID() {
		return 0
	}
	data, err := m.s.FS().ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return 0
	}
	args := strings.Split(string(data), "\x00")
	if slices.Contains(args, "migrate") && slices.Contains(args, StepInstall) {
		return pid
	}
	return 0
}

// installLeftovers finds what the pending install left mounted: the mounts below its recorded directory, which
// are the tool's own, and the mounts of the EFI and SYSTEM partitions anywhere else, which are not.
func (m *Manager) installLeftovers(st *State, f *Facts) (*installLeftovers, error) {
	l := &installLeftovers{root: installRoot(st), running: m.installRunning(st)}
	if l.root != "" {
		mounts, err := m.mounts()
		if err != nil {
			return nil, err
		}
		for _, e := range mounts {
			if under(e.Target, l.root) {
				l.own = append(l.own, e.Target)
			}
		}
		// the deepest first: a mount below another one is unmounted before it
		slices.SortStableFunc(l.own, func(a, b string) int {
			return strings.Count(b, "/") - strings.Count(a, "/")
		})
	}
	for _, p := range []*Partition{f.EFI, f.System} {
		if p == nil {
			continue
		}
		for _, t := range p.MountPoint {
			if l.root == "" || !under(t, l.root) {
				l.foreign = append(l.foreign, mountedAt{dev: p.Path, target: t})
			}
		}
	}
	return l, nil
}

// mountedError says which of the new partitions are mounted by something else than the tool and what to do.
func mountedError(mounts []mountedAt, step string) error {
	var what, targets []string
	for _, mt := range mounts {
		what = append(what, fmt.Sprintf("%s is mounted at %s", mt.dev, mt.target))
		targets = append(targets, mt.target)
	}
	return fmt.Errorf("%s, which this tool did not mount: unmount it (umount %s) or reboot the host, then run %s again",
		strings.Join(what, ", "), strings.Join(targets, " "), step)
}

// runningError says that the pending install still runs.
func runningError(pid int, root string) error {
	return fmt.Errorf("the install started earlier still runs (process %d, mounts below %s): wait until it ends, then run install again if it did not finish",
		pid, root)
}

// cause is the one line status gives about the leftovers, "" if there are none.
func (l *installLeftovers) cause() string {
	switch {
	case l.running != 0:
		return runningError(l.running, l.root).Error()
	case len(l.foreign) > 0:
		return mountedError(l.foreign, StepInstall).Error()
	case len(l.own) > 0:
		return fmt.Sprintf("install unmounts what the earlier attempt left mounted below %s first", l.root)
	}
	return ""
}

// pendingInstallCause adds to the cause of a pending install what install will find: an earlier install that
// still runs, or a mount that is not the tool's, replaces it (install refuses with the same line); the tool's own
// mounts, which install releases, are added to it. Status only reads: if the facts cannot be read, the cause stays.
func (m *Manager) pendingInstallCause(st *State, cause string) string {
	f, err := m.Facts()
	if err != nil {
		return cause
	}
	l, err := m.installLeftovers(st, f)
	if err != nil {
		return cause
	}
	switch {
	case l.running != 0 || len(l.foreign) > 0:
		return l.cause()
	case len(l.own) > 0:
		return cause + "; " + l.cause()
	}
	return cause
}

// releaseInstallMounts unmounts what an earlier install of this migration left mounted below its recorded
// directory, and refuses if the earlier install still runs or if something else has the new partitions mounted.
// It changes nothing in those cases.
func (m *Manager) releaseInstallMounts(st *State, f *Facts) error {
	l, err := m.installLeftovers(st, f)
	if err != nil {
		return err
	}
	switch {
	case l.running != 0:
		return runningError(l.running, l.root)
	case len(l.foreign) > 0:
		return mountedError(l.foreign, StepInstall)
	}
	for _, t := range l.own {
		m.s.Logger().Info("unmounting %s, which the earlier install left mounted", t)
		if err = m.s.Mounter().Unmount(t); err != nil {
			return fmt.Errorf("unmounting %s, which the earlier install left mounted: %w; reboot the host, then run install again", t, err)
		}
	}
	if l.root == "" {
		return nil
	}
	// the directory goes only once nothing is mounted below it any more
	mounts, err := m.mounts()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(mounts, func(e mountEntry) bool { return under(e.Target, l.root) }) {
		return fmt.Errorf("something is still mounted below %s; reboot the host, then run install again", l.root)
	}
	if err = m.s.FS().RemoveAll(l.root); err != nil {
		m.s.Logger().Warn("Could not remove %s: %v", l.root, err)
	}
	return nil
}

// withTempDir runs f with the process's directory for temporary files set to dir, so that everything the
// installation mounts and unpacks is below dir.
func withTempDir(dir string, f func() error) error {
	old, had := os.LookupEnv("TMPDIR")
	if err := os.Setenv("TMPDIR", dir); err != nil {
		return err
	}
	defer func() {
		if had {
			_ = os.Setenv("TMPDIR", old)
		} else {
			_ = os.Unsetenv("TMPDIR")
		}
	}()
	return f()
}
