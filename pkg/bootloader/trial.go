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

package bootloader

// Trial boot of an upgraded snapshot.
//
// An upgrade with a trial installs the new snapshot's entry as usual, but leaves the default entry ('active') on the
// snapshot that runs now (the fallback) and adds an entry named 'trial': the new snapshot's kernel and initrd with a
// command line that bounds the early boot. The next boot starts 'trial' once: the boot loader configuration sets the
// default to ${next_entry} and clears it before it boots. A name is used, never a number: GRUB reads a numeric
// default as a position in the menu, which is not the snapshot number once older snapshots are pruned.
//
// Confirming the trial makes the new snapshot's entry the default; ending it makes the fallback's entry the default.
// Both remove the 'trial' entry.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// TrialBootID is the name of the boot entry of a trial boot.
const TrialBootID = "trial"

// TrialCtx asks Install for a trial boot of the installed entry.
type TrialCtx struct {
	// FallbackID is the entry of the snapshot that runs now. It stays the default entry until the trial is
	// confirmed, and its kernel and initrd must be intact.
	FallbackID string
	// RootWait is the time in seconds the initrd of the trial boot waits for the root device.
	RootWait int
}

// TrialBoot is what a boot loader that can boot a snapshot once on trial offers besides Install.
type TrialBoot interface {
	// ConfirmTrial makes the entry trialID the default entry and removes the trial entry.
	ConfirmTrial(espDir, trialID string) error
	// EndTrial makes the entry fallbackID the default entry and removes the trial entry and a pending one-shot
	// boot of it.
	EndTrial(espDir, fallbackID string) error
	// BootState tells which snapshots the default and the trial entries start.
	BootState(espDir string) (BootState, error)
}

var _ TrialBoot = (*Grub)(nil)

// BootState is what the boot entries of an ESP start.
type BootState struct {
	// Entries is the list of entries of the boot menu, in menu order.
	Entries []string `json:"entries"`
	// NextEntry is the entry the next boot starts once, if any.
	NextEntry string `json:"nextEntry,omitempty"`
	// ActiveSnapshot is the snapshot the default entry starts, 0 if unknown.
	ActiveSnapshot int `json:"activeSnapshot"`
	// TrialSnapshot is the snapshot the trial entry starts, 0 if there is none.
	TrialSnapshot int `json:"trialSnapshot,omitempty"`
}

var (
	snapshotRe = regexp.MustCompile(`(?:^|\s)rootflags=(?:\S*,)?subvol=@/\.snapshots/(\d+)/snapshot(?:[,\s]|$)`)
	hashedDir  = regexp.MustCompile(`^.+-([0-9a-f]{16})$`)
	hashedFile = regexp.MustCompile(`^` + Initrd + `-([0-9a-f]{16})$`)
)

// SnapshotOfCmdline returns the snapshot a kernel command line mounts as root, 0 if it names none.
func SnapshotOfCmdline(cmdline string) int {
	m := snapshotRe.FindStringSubmatch(cmdline)
	if m == nil {
		return 0
	}
	id, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return id
}

// TrialCmdline returns the command line of a trial boot: the given one, with the initrd's wait for the root device
// limited to rootWait seconds and the initrd rebooting instead of opening a shell when it fails. When the wait
// ends, the root file system cannot be mounted, the initrd enters emergency mode and reboots, and the boot loader
// starts the default entry. A positive rd.timeout already on the line is kept: it is the operator's choice for slow
// storage. Each of the three words is on the line once.
func TrialCmdline(cmdline string, rootWait int) string {
	timeout := fmt.Sprintf("rd.timeout=%d", rootWait)
	var words []string
	for _, w := range strings.Fields(cmdline) {
		key, value, _ := strings.Cut(w, "=")
		switch key {
		case "rd.timeout":
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				timeout = w
			}
		case "rd.emergency", "rd.shell":
		default:
			words = append(words, w)
		}
	}
	return strings.Join(append(words, timeout, "rd.emergency=reboot", "rd.shell=0"), " ")
}

// checkTrial fails if a trial boot of the installed entry cannot fall back to the given entry: the fallback entry
// must be listed, be what the default entry starts, and load intact files. It only reads.
func (g *Grub) checkTrial(i InstallCtx) error {
	t := i.Trial
	if t.RootWait <= 0 {
		return fmt.Errorf("the root device wait of a trial boot must be a positive number of seconds, not %d", t.RootWait)
	}
	if t.FallbackID == "" || t.FallbackID == i.EntryID || t.FallbackID == DefaultBootID || t.FallbackID == TrialBootID {
		return fmt.Errorf("'%s' cannot be the fallback of the trial boot of entry '%s'", t.FallbackID, i.EntryID)
	}
	state, err := g.BootState(i.Target)
	if err != nil {
		return err
	}
	if !slices.Contains(state.Entries, t.FallbackID) || !slices.Contains(state.Entries, DefaultBootID) {
		return fmt.Errorf("the boot menu (%q) does not list the default entry and entry '%s'", state.Entries, t.FallbackID)
	}
	if slices.Contains(state.Entries, TrialBootID) {
		return fmt.Errorf("a trial boot is already set up")
	}
	fallback, err := g.readEntry(i.Target, t.FallbackID)
	if err != nil {
		return err
	}
	active, err := g.readEntry(i.Target, DefaultBootID)
	if err != nil {
		return err
	}
	if active.Linux != fallback.Linux || active.Initrd != fallback.Initrd || active.CmdLine != fallback.CmdLine {
		return fmt.Errorf("the default entry does not start what entry '%s' starts", t.FallbackID)
	}
	return g.verifyEntryBootFiles(i.Target, fallback)
}

// trialEntry is the entry of a trial boot of the given entry.
func trialEntry(entry grubBootEntry, displayName string, rootWait int) *grubBootEntry {
	return &grubBootEntry{
		Linux:       entry.Linux,
		Initrd:      entry.Initrd,
		DisplayName: fmt.Sprintf("%s (%s, trial)", displayName, entry.ID),
		CmdLine:     TrialCmdline(entry.CmdLine, rootWait),
		ID:          TrialBootID,
	}
}

// setNextEntry makes the next boot start the given entry once.
func (g *Grub) setNextEntry(espDir, entry string) error {
	g.s.Logger().Info("Next boot starts the '%s' entry once", entry)
	stdOut, err := g.s.Runner().Run("grub2-editenv", filepath.Join(espDir, grubEnvFile), "set", fmt.Sprintf("%s=%s", nextEntryVar, entry))
	g.s.Logger().Debug("grub2-editenv stdout: %s", string(stdOut))
	return err
}

// ArmTrial makes the next boot start the installed entry id once on trial, with its early boot bounded as an
// upgrade's trial is, and leaves the default entry as it is. It is for a trial whose fallback is not on this ESP:
// the boot loader of another system starts this one once, and this one must not boot unbounded on that boot, nor
// keep the bound afterwards (a migration from another disk layout). A trial entry that is there already is
// replaced. The entry is written first, then listed, then made the next boot's: an interruption leaves the
// default entry and the next boot as they were, or the trial armed.
func (g *Grub) ArmTrial(espDir, id string, rootWait int) error {
	if rootWait <= 0 {
		return fmt.Errorf("the root device wait of a trial boot must be a positive number of seconds, not %d", rootWait)
	}
	if id == DefaultBootID || id == TrialBootID || id == RecoveryBootID {
		return fmt.Errorf("entry '%s' cannot be booted on trial", id)
	}
	state, err := g.BootState(espDir)
	if err != nil {
		return err
	}
	if !slices.Contains(state.Entries, id) {
		return fmt.Errorf("the boot menu (%q) does not list entry '%s'", state.Entries, id)
	}
	entry, err := g.readEntry(espDir, id)
	if err != nil {
		return err
	}
	if err = g.verifyEntryBootFiles(espDir, entry); err != nil {
		return err
	}
	trial := trialEntry(entry, strings.TrimSuffix(entry.DisplayName, fmt.Sprintf(" (%s)", id)), rootWait)
	if err = g.replaceBootEntry(espDir, trial); err != nil {
		return err
	}
	if !slices.Contains(state.Entries, TrialBootID) {
		entries := strings.Join(append(state.Entries, TrialBootID), " ")
		stdOut, err := g.s.Runner().Run("grub2-editenv", filepath.Join(espDir, grubEnvFile), "set", "entries="+entries)
		g.s.Logger().Debug("grub2-editenv stdout: %s", string(stdOut))
		if err != nil {
			return fmt.Errorf("adding the trial entry to the boot menu: %w", err)
		}
	}
	return g.setNextEntry(espDir, TrialBootID)
}

// ConfirmTrial makes the entry trialID, the snapshot that passed its trial boot, the default entry and removes the
// trial entry.
func (g *Grub) ConfirmTrial(espDir, trialID string) error {
	return g.setDefaultEntry(espDir, trialID)
}

// EndTrial makes the entry fallbackID the default entry again and removes the trial entry and a pending one-shot
// boot of it.
func (g *Grub) EndTrial(espDir, fallbackID string) error {
	return g.setDefaultEntry(espDir, fallbackID)
}

// setDefaultEntry writes the default entry from the entry id, then removes the trial entry. The default entry is
// replaced as one file, so at every step the default entry starts either the snapshot it started before or the
// one of id.
func (g *Grub) setDefaultEntry(espDir, id string) error {
	if id == DefaultBootID || id == TrialBootID || id == RecoveryBootID {
		return fmt.Errorf("entry '%s' cannot become the default entry", id)
	}
	entry, err := g.readEntry(espDir, id)
	if err != nil {
		return err
	}
	if entry.Linux == "" || entry.Initrd == "" {
		return fmt.Errorf("boot entry '%s' names no kernel or initrd", id)
	}
	entry.ID = DefaultBootID
	entry.DisplayName = strings.TrimSuffix(entry.DisplayName, fmt.Sprintf(" (%s)", id))
	if err = g.replaceBootEntry(espDir, &entry); err != nil {
		return err
	}
	g.s.Logger().Info("The default boot entry starts what entry '%s' starts", id)
	return g.removeTrialEntry(espDir)
}

// removeTrialEntry takes the trial entry off the boot menu, clears a pending one-shot boot of it and removes its
// file. The menu is changed first: the boot loader finds every entry the menu lists.
func (g *Grub) removeTrialEntry(espDir string) error {
	grubEnvPath := filepath.Join(espDir, grubEnvFile)
	grubEnv, err := g.readGrubEnv(grubEnvPath)
	if err != nil {
		return err
	}
	entries := strings.Fields(grubEnv["entries"])
	if slices.Contains(entries, TrialBootID) {
		entries = slices.DeleteFunc(entries, func(e string) bool { return e == TrialBootID })
		stdOut, err := g.s.Runner().Run("grub2-editenv", grubEnvPath, "set", fmt.Sprintf("entries=%s", strings.Join(entries, " ")))
		g.s.Logger().Debug("grub2-editenv stdout: %s", string(stdOut))
		if err != nil {
			return fmt.Errorf("removing the trial entry from the boot menu: %w", err)
		}
	}
	if grubEnv[nextEntryVar] == TrialBootID {
		stdOut, err := g.s.Runner().Run("grub2-editenv", grubEnvPath, "unset", nextEntryVar)
		g.s.Logger().Debug("grub2-editenv stdout: %s", string(stdOut))
		if err != nil {
			return fmt.Errorf("clearing the one-shot trial boot: %w", err)
		}
	}
	err = g.s.FS().Remove(filepath.Join(espDir, "loader", "entries", TrialBootID))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing the trial entry: %w", err)
	}
	return nil
}

// BootState reads which snapshots the default and the trial entries of the ESP start.
func (g *Grub) BootState(espDir string) (BootState, error) {
	state := BootState{}
	grubEnvPath := filepath.Join(espDir, grubEnvFile)
	grubEnv, err := g.readGrubEnv(grubEnvPath)
	if err != nil {
		return state, err
	}
	state.Entries = strings.Fields(grubEnv["entries"])
	state.NextEntry = grubEnv[nextEntryVar]
	if active, err := g.readEntry(espDir, DefaultBootID); err == nil {
		state.ActiveSnapshot = SnapshotOfCmdline(active.CmdLine)
	}
	if slices.Contains(state.Entries, TrialBootID) {
		if trial, err := g.readEntry(espDir, TrialBootID); err == nil {
			state.TrialSnapshot = SnapshotOfCmdline(trial.CmdLine)
		}
	}
	return state, nil
}

// readEntry reads the boot entry id of the ESP.
func (g *Grub) readEntry(espDir, id string) (grubBootEntry, error) {
	path := filepath.Join(espDir, "loader", "entries", id)
	if _, err := g.s.FS().Stat(path); err != nil {
		return grubBootEntry{}, fmt.Errorf("boot entry '%s': %w", id, err)
	}
	vars, err := g.readGrubEnv(path)
	if err != nil {
		return grubBootEntry{}, fmt.Errorf("reading boot entry '%s': %w", id, err)
	}
	return grubBootEntry{
		Linux:       vars["linux"],
		Initrd:      vars["initrd"],
		CmdLine:     vars["cmdline"],
		DisplayName: vars["display_name"],
		ID:          id,
	}, nil
}

// replaceBootEntry writes the entry under a temporary name and renames it over the entry's file.
func (g *Grub) replaceBootEntry(espDir string, entry *grubBootEntry) error {
	entriesDir := filepath.Join(espDir, "loader", "entries")
	target := filepath.Join(entriesDir, entry.ID)
	tmp := filepath.Join(entriesDir, "."+entry.ID+newFileSuffix)
	if err := g.s.FS().Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing '%s': %w", tmp, err)
	}
	stdOut, err := g.s.Runner().Run("grub2-editenv", tmp, "set",
		"display_name="+entry.DisplayName, "linux="+entry.Linux, "initrd="+entry.Initrd, "cmdline="+entry.CmdLine)
	g.s.Logger().Debug("grub2-editenv stdout: %s", string(stdOut))
	if err != nil {
		return fmt.Errorf("writing boot entry '%s': %w", entry.ID, err)
	}
	if err = g.s.FS().Rename(tmp, target); err != nil {
		return fmt.Errorf("replacing boot entry '%s': %w", entry.ID, err)
	}
	return nil
}

// inBootFilesLayout reports whether an ESP path is where this version writes content-named boot files:
// /<OS ID>/<kernel directory>/<file>. Only there does a name derived from the content say what a file holds.
func inBootFilesLayout(espPath string) bool {
	return strings.Count(strings.Trim(filepath.Clean(espPath), "/"), "/") == 2
}

// verifyEntryBootFiles fails if the kernel or the initrd the entry loads is missing or empty, or if a file stored
// under a name derived from its content does not have that content. Files of the shared layout of earlier versions
// can only be checked for their presence; this version never writes them. So can files elsewhere on the ESP, for
// example copies another program keeps for an entry, even if their names look like content names.
func (g *Grub) verifyEntryBootFiles(espDir string, entry grubBootEntry) error {
	if entry.Linux == "" || entry.Initrd == "" {
		return fmt.Errorf("boot entry '%s' names no kernel or initrd", entry.ID)
	}
	kernel := filepath.Join(espDir, entry.Linux)
	initrd := filepath.Join(espDir, entry.Initrd)
	for _, path := range []string{kernel, initrd} {
		info, err := g.s.FS().Stat(path)
		if err != nil {
			return fmt.Errorf("boot file '%s' of entry '%s': %w", path, entry.ID, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("boot file '%s' of entry '%s' is not a file with content", path, entry.ID)
		}
	}
	if m := hashedFile.FindStringSubmatch(filepath.Base(initrd)); m != nil && inBootFilesLayout(entry.Initrd) {
		sum, _, err := g.sumFiles(initrd)
		if err != nil {
			return err
		}
		if hex.EncodeToString(sum)[:hashLen] != m[1] {
			return fmt.Errorf("initrd '%s' of entry '%s' does not have the content its name says", initrd, entry.ID)
		}
	}
	hmac := filepath.Join(filepath.Dir(kernel), "."+filepath.Base(kernel)+".hmac")
	if m := hashedDir.FindStringSubmatch(filepath.Base(filepath.Dir(kernel))); m != nil && inBootFilesLayout(entry.Linux) {
		kernelSum, _, err := g.sumFiles(kernel)
		if err != nil {
			return err
		}
		hmacSum, _, err := g.sumFiles(hmac)
		if err != nil {
			return fmt.Errorf("kernel HMAC of entry '%s': %w", entry.ID, err)
		}
		sum := sha256.Sum256(append(kernelSum, hmacSum...))
		if hex.EncodeToString(sum[:])[:hashLen] != m[1] {
			return fmt.Errorf("kernel '%s' of entry '%s' does not have the content its directory name says", kernel, entry.ID)
		}
	}
	return nil
}

// entrySnapshots returns the snapshots the default and the trial entries start: what a trial falls back to and
// what it tries. They are never pruned.
func (g *Grub) entrySnapshots(espDir string) []int {
	var ids []int
	for _, id := range []string{DefaultBootID, TrialBootID} {
		entry, err := g.readEntry(espDir, id)
		if err != nil {
			continue
		}
		if n := SnapshotOfCmdline(entry.CmdLine); n > 0 {
			ids = append(ids, n)
		}
	}
	return ids
}
