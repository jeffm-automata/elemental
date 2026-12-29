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

package selinux

import (
	"container/ring"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	labelXattr        = "security.selinux"
	wouldRelabelLine  = "Would relabel "
	wouldRelabelFrom  = " from "
	wouldRelabelTo    = " to "
	initialLabelBytes = 256
)

// ReadLabel returns the SELinux label stored on the file at the raw path (the security.selinux attribute), "" when
// the file has none. A variable for tests: a test file system lives on the test host, whose labels are its own.
var ReadLabel = func(path string) (string, error) {
	buf := make([]byte, initialLabelBytes)
	for {
		n, err := unix.Lgetxattr(path, labelXattr, buf)
		switch {
		case errors.Is(err, unix.ERANGE):
			buf = make([]byte, 2*len(buf))
			continue
		case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP):
			return "", nil
		case err != nil:
			return "", err
		}
		return strings.TrimRight(string(buf[:n]), "\x00"), nil
	}
}

// SquashFSLabelOptions is for a tree that is packed into a squashfs image (the root of installer media) on a build
// host whose running SELinux policy cannot store the labels of the tree's own policy: setfiles fails with "Invalid
// argument" for every type the host's policy lacks (for instance a newer policy's systemd generator types), those
// files keep the label the host gave them, and the image would boot with them (a generator labelled user_home_t is
// not executable by init_t). It asks setfiles which labels the tree's policy gives (a dry run, -n -v, which the host
// does not check), takes the stored label of every other path, writes all of them as mksquashfs pseudo definitions
// into pseudoFile and returns the mksquashfs options that store these labels instead of the build host's. It returns
// no options when the tree has no SELinux policy.
func SquashFSLabelOptions(ctx context.Context, s *sys.System, rootDir, pseudoFile string) ([]string, error) {
	contextFile := filepath.Join(rootDir, SelinuxTargetedContextFile)
	if ok, _ := vfs.Exists(s.FS(), contextFile); !ok {
		return nil, nil
	}

	wanted := map[string]string{}
	stdErr := ring.New(debugLines)
	parse := func(line string) {
		path, label, ok := parseWouldRelabel(line)
		if ok {
			wanted[path] = label
		}
	}
	err := s.Runner().RunContextParseOutput(
		ctx, parse, stdHander(stdErr), "setfiles", "-n", "-v", "-F", "-i", "-r", rootDir, contextFile, rootDir,
	)
	if err != nil {
		logOutput(s, ring.New(1), stdErr)
		return nil, fmt.Errorf("listing the labels of the policy in %s: %w", rootDir, err)
	}

	var b strings.Builder
	paths := 0
	err = vfs.WalkDirFs(s.FS(), rootDir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		label, ok := wanted[path]
		if !ok {
			raw, err := s.FS().RawPath(path)
			if err != nil {
				return err
			}
			if label, err = ReadLabel(raw); err != nil {
				return fmt.Errorf("reading the label of %s: %w", path, err)
			}
		}
		if label == "" {
			// no label stored and none in the policy: the image keeps none, as without this function
			return nil
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			rel = "/"
		}
		fmt.Fprintf(&b, "%s x %s=%s\n", pseudoQuote(rel), labelXattr, label)
		paths++
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("collecting the labels of %s: %w", rootDir, err)
	}
	if err = s.FS().WriteFile(pseudoFile, []byte(b.String()), vfs.FilePerm); err != nil {
		return nil, fmt.Errorf("writing %s: %w", pseudoFile, err)
	}
	s.Logger().Info("Labels of %d paths (%d from the policy of the image) are given to mksquashfs", paths, len(wanted))
	return []string{"-xattrs-exclude", "^security\\.selinux$", "-pf", pseudoFile}, nil
}

// parseWouldRelabel reads a line of "setfiles -n -v": "Would relabel <path> from <old label> to <new label>".
// Labels have no spaces; a path may, so the label separators are searched from the end.
func parseWouldRelabel(line string) (path, label string, ok bool) {
	rest, found := strings.CutPrefix(line, wouldRelabelLine)
	if !found {
		return "", "", false
	}
	to := strings.LastIndex(rest, wouldRelabelTo)
	if to < 0 {
		return "", "", false
	}
	from := strings.LastIndex(rest[:to], wouldRelabelFrom)
	if from < 0 {
		return "", "", false
	}
	label = strings.TrimSpace(rest[to+len(wouldRelabelTo):])
	path = rest[:from]
	if path == "" || label == "" {
		return "", "", false
	}
	return path, label, true
}

// pseudoQuote quotes a file name for a mksquashfs pseudo definition: in double quotes, with backslash and double
// quote escaped.
func pseudoQuote(name string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(name) + `"`
}
