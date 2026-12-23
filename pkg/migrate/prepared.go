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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// What prepare produced, and how install and arm know it is intact.
//
// prepare records every file it produced (the deployment description, the kernel command line, the configuration
// script and every file and link of the overlay, also those the hook wrote) with its size and sha256 in a manifest
// in the state directory, and makes all of it durable before it records the phase. install and arm verify the files
// against the manifest before they use them. The configuration script, run inside the installed system, verifies
// the copies of the overlay's files there against a list prepare put into the overlay. A file that does not verify,
// or a manifest that is missing (an earlier version of the tool prepared the host), sends the migration back to
// prepare: the next run of the sub-steps writes the files again and installs again from them.

const (
	preparedFile = "prepared.json"
	// overlaySumsFile lists the overlay's files with their sha256 (sha256sum format, paths relative to the root);
	// it comes with the overlay into the installed system, where the configuration script checks the copies.
	overlaySumsFile = OverlayEtcDir + "/overlay.sha256"
)

// preparedEntry is one file or link prepare produced; Path is relative to the state directory.
type preparedEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Link   string `json:"link,omitempty"`
}

// preparedManifest is the record of what prepare produced. Digest is the sha256 of the entries' JSON: a manifest
// that was cut short or changed does not verify itself.
type preparedManifest struct {
	Entries []preparedEntry `json:"entries"`
	Digest  string          `json:"digest"`
}

func (m *Manager) preparedPath() string { return filepath.Join(m.cfg.StateDir, preparedFile) }

// errNoManifest says that the state directory holds no manifest: an earlier version of the tool prepared the host.
var errNoManifest = errors.New("no record of the files prepare wrote")

// damagedError names a file prepare produced that is not as prepare wrote it.
type damagedError struct {
	path, what string
}

func (e *damagedError) Error() string { return fmt.Sprintf("'%s' %s", e.path, e.what) }

func fileSHA256(fsys vfs.FS, path string) (string, int64, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func entriesDigest(entries []preparedEntry) (string, error) {
	data, err := json.Marshal(entries)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// entryOf records one file or link below the state directory.
func (m *Manager) entryOf(path string) (preparedEntry, error) {
	fsys := m.s.FS()
	rel, err := filepath.Rel(m.cfg.StateDir, path)
	if err != nil {
		return preparedEntry{}, err
	}
	info, err := fsys.Lstat(path)
	if err != nil {
		return preparedEntry{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := fsys.Readlink(path)
		return preparedEntry{Path: rel, Link: target}, err
	}
	sum, size, err := fileSHA256(fsys, path)
	return preparedEntry{Path: rel, Size: size, SHA256: sum}, err
}

// overlayEntries lists every file and link of the overlay, in path order.
func (m *Manager) overlayEntries() ([]preparedEntry, error) {
	var out []preparedEntry
	err := vfs.WalkDirFs(m.s.FS(), m.overlayDir(), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || (!d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0) {
			return nil
		}
		e, err := m.entryOf(path)
		if err != nil {
			return err
		}
		out = append(out, e)
		return nil
	})
	slices.SortFunc(out, func(a, b preparedEntry) int { return strings.Compare(a.Path, b.Path) })
	return out, err
}

// writeOverlaySums writes the list of the overlay's files the configuration script checks in the installed system,
// and returns its sha256.
func (m *Manager) writeOverlaySums() (string, error) {
	entries, err := m.overlayEntries()
	if err != nil {
		return "", fmt.Errorf("listing the overlay: %w", err)
	}
	var b strings.Builder
	for _, e := range entries {
		if e.Link != "" {
			continue
		}
		// relative to the root of the installed system, which the script checks from
		fmt.Fprintf(&b, "%s  %s\n", e.SHA256, strings.TrimPrefix(e.Path, overlayDir+"/"))
	}
	data := []byte(b.String())
	if err = m.s.FS().WriteFile(filepath.Join(m.overlayDir(), overlaySumsFile), data, vfs.FilePerm); err != nil {
		return "", fmt.Errorf("writing the list of the overlay's files: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// writePreparedManifest records every file prepare produced. It is written last, after the hook.
func (m *Manager) writePreparedManifest() error {
	var entries []preparedEntry
	for _, p := range []string{m.descriptionPath(), m.cmdlinePath(), m.configScript()} {
		e, err := m.entryOf(p)
		if err != nil {
			return fmt.Errorf("recording '%s': %w", p, err)
		}
		entries = append(entries, e)
	}
	overlay, err := m.overlayEntries()
	if err != nil {
		return fmt.Errorf("recording the overlay: %w", err)
	}
	entries = append(entries, overlay...)
	digest, err := entriesDigest(entries)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(preparedManifest{Entries: entries, Digest: digest}, "", "  ")
	if err != nil {
		return err
	}
	return m.s.FS().WriteFile(m.preparedPath(), append(data, '\n'), vfs.FilePerm)
}

// readPreparedManifest reads the manifest and checks it against its own digest.
func (m *Manager) readPreparedManifest() (*preparedManifest, error) {
	data, err := m.s.FS().ReadFile(m.preparedPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoManifest
	}
	if err != nil {
		return nil, fmt.Errorf("reading '%s': %w", m.preparedPath(), err)
	}
	man := &preparedManifest{}
	if err = json.Unmarshal(data, man); err != nil {
		return nil, &damagedError{path: m.preparedPath(), what: "cannot be read (" + err.Error() + ")"}
	}
	digest, err := entriesDigest(man.Entries)
	if err != nil {
		return nil, err
	}
	if len(man.Entries) == 0 || digest != man.Digest {
		return nil, &damagedError{path: m.preparedPath(), what: "does not match its own digest"}
	}
	return man, nil
}

// verifyEntry checks one recorded file or link at path (the place it was recorded at, or a copy of it).
func verifyEntry(fsys vfs.FS, e preparedEntry, path string) error {
	info, err := fsys.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &damagedError{path: path, what: "is missing"}
	}
	if err != nil {
		return &damagedError{path: path, what: "cannot be read (" + err.Error() + ")"}
	}
	if e.Link != "" {
		target, err := fsys.Readlink(path)
		if err != nil || target != e.Link {
			return &damagedError{path: path, what: fmt.Sprintf("is not the link to %s prepare wrote", e.Link)}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return &damagedError{path: path, what: "is not a regular file"}
	}
	if info.Size() != e.Size {
		return &damagedError{path: path, what: fmt.Sprintf("has %d bytes; prepare wrote %d", info.Size(), e.Size)}
	}
	sum, _, err := fileSHA256(fsys, path)
	if err != nil {
		return &damagedError{path: path, what: "cannot be read (" + err.Error() + ")"}
	}
	if sum != e.SHA256 {
		return &damagedError{path: path, what: fmt.Sprintf("has sha256 %s; prepare wrote %s", sum, e.SHA256)}
	}
	return nil
}

// verifyPrepared checks every file prepare produced against the manifest.
func (m *Manager) verifyPrepared() (*preparedManifest, error) {
	man, err := m.readPreparedManifest()
	if err != nil {
		return nil, err
	}
	for _, e := range man.Entries {
		if err = verifyEntry(m.s.FS(), e, filepath.Join(m.cfg.StateDir, e.Path)); err != nil {
			return nil, err
		}
	}
	return man, nil
}

// verifyCopies checks the copies of the overlay's files below the given prefix (a path of the installed system,
// such as /var) in dir, where that part of the installed system is mounted.
func verifyCopies(fsys vfs.FS, man *preparedManifest, prefix, dir string) (int, error) {
	n := 0
	from := filepath.Join(overlayDir, prefix) + "/"
	for _, e := range man.Entries {
		if !strings.HasPrefix(e.Path, from) {
			continue
		}
		if err := verifyEntry(fsys, e, filepath.Join(dir, strings.TrimPrefix(e.Path, from))); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// preparedCause is the cause recorded when the files prepare produced cannot be used.
func (m *Manager) preparedCause(err error) string {
	if errors.Is(err, errNoManifest) {
		return fmt.Sprintf("the files prepare wrote cannot be verified: %s is missing (an earlier version of the tool prepared "+
			"this host)", m.preparedPath())
	}
	return "a file prepare wrote is damaged: " + err.Error()
}

// redoPrepare sends the migration back to prepare: the next run of the sub-steps writes the files again, and install
// makes the filesystems of the new partitions again first when reinstall is set (they may hold an installation made
// from the damaged files). It returns the error of the sub-step that found the damage.
func (m *Manager) redoPrepare(st *State, step string, reinstall bool, err error) error {
	cause := m.preparedCause(err) + "; prepare and install run again"
	st.Phase, st.Pending, st.Error, st.Cause = PhaseRepartitioned, "", "", cause
	st.ArmedBootID, st.TrialSnapshot = "", 0
	st.Reinstall = st.Reinstall || reinstall
	if sErr := m.save(st); sErr != nil {
		return fmt.Errorf("%s: %s, and recording it failed: %w", step, cause, sErr)
	}
	m.s.Logger().Warn("%s: %s", step, cause)
	return fmt.Errorf("%s refused: %s (the migration is back in phase %s; the old system is unchanged and the default)",
		step, cause, PhaseRepartitioned)
}
