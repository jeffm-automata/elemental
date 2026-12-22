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
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// Filesystem labels of the Elemental 1 (elemental-toolkit) layout and of the partitions the migration makes.
const (
	LabelRecovery   = "COS_RECOVERY"
	LabelState      = "COS_STATE"
	LabelOEM        = "COS_OEM"
	LabelPersistent = "COS_PERSISTENT"
	LabelEFI        = "EFI"
	LabelSystem     = "SYSTEM"
)

// Defaults of the configuration.
const (
	// DefaultStateDir is on the persistent partition, which Elemental 1 mounts at /usr/local and which the
	// migrated system keeps: both systems read and write the same state.
	DefaultStateDir     = "/usr/local/lib/elemental-migrate"
	DefaultESPSizeMiB   = 1024
	DefaultMinSystemMiB = 7168
	// DefaultBootSetMiB is one kernel, its HMAC and one initrd on the ESP (124.5 MiB measured on a SLES 16.1
	// Harvester host image), rounded up.
	DefaultBootSetMiB = 125
	// DefaultMinBootSets is the boot files of the migrated snapshot plus those of one upgrade on trial.
	DefaultMinBootSets = 2
	// espFixedMiB is what the ESP holds besides boot sets (EFI applications and GRUB files, ~21 MiB measured) plus
	// the 16 MiB the boot loader keeps spare.
	espFixedMiB = 21 + 16
	// DefaultOEMMountPoint is where the migrated system mounts COS_OEM. The new image has no /oem and its root is
	// read-only, so the mount point is on /var, which is writable.
	DefaultOEMMountPoint = "/var/lib/elemental-migrate/oem"
	// DefaultBootMenuTimeout is the boot menu timeout of the migrated system in seconds, as the old system had it.
	DefaultBootMenuTimeout = 3
	// persistentMountPoint is where both systems mount COS_PERSISTENT.
	persistentMountPoint = "/usr/local"
	// persistentStateDir holds elemental-toolkit's persistent bind directories on COS_PERSISTENT.
	persistentStateDir = persistentMountPoint + "/.state"
)

// DefaultEnableUnits are enabled on the migrated system: the old system's identity (ssh host keys, network
// connections) is carried, so are the services that use it.
var DefaultEnableUnits = []string{"sshd.service", "NetworkManager.service"}

// DefaultRequiredTools are the programs the migration runs on the host.
var DefaultRequiredTools = []string{
	"sgdisk", "sfdisk", "partx", "wipefs", "mkfs.vfat", "mkfs.btrfs", "udevadm", "blkid", "lsblk", "findmnt",
	"grub2-editenv",
}

// UnitRefusal names a systemd unit whose enablement on the old system refuses the migration.
type UnitRefusal struct {
	Unit   string `yaml:"unit"`
	Reason string `yaml:"reason"`
}

// AdoptedPartition is a partition of the old system that the migrated system mounts as it is.
type AdoptedPartition struct {
	// Label is the filesystem label of the partition.
	Label string `yaml:"label"`
	// MountPoint is where the migrated system mounts it.
	MountPoint string `yaml:"mountPoint"`
	// Required refuses the migration when the partition is missing; otherwise a missing partition is skipped.
	Required bool `yaml:"required"`
}

// CarryFile is a file of the old system that the migrated system gets, possibly under another name.
type CarryFile struct {
	// From is the path on the old system; To the path on the migrated system (default: From).
	From string `yaml:"from"`
	To   string `yaml:"to"`
	// Mode is the octal mode of the copy (default: the mode of the original).
	Mode string `yaml:"mode"`
	// Required refuses prepare when the file is missing; otherwise a missing file is skipped.
	Required bool `yaml:"required"`
}

// Config is what an integrator may set for its systems. Everything has a default that fits a plain Elemental 1
// system; the product-specific parts (units that refuse a migration, extra tools) come from here.
type Config struct {
	// StateDir holds the state of the migration and the copies of the old partition table. It must be on a
	// partition that both the old and the new system mount at the same place.
	StateDir string `yaml:"stateDir"`
	// LegacyStateFile is a key=value state file of an earlier migration script. It is read, never written, while
	// the tool has no state of its own, so that status reports nodes that script converted.
	LegacyStateFile string `yaml:"legacyStateFile"`
	// ESPSizeMiB is the size of the new EFI system partition.
	ESPSizeMiB uint `yaml:"espSizeMiB"`
	// MinSystemMiB is the smallest SYSTEM partition the migration makes.
	MinSystemMiB uint `yaml:"minSystemMiB"`
	// BootSetMiB is the space one kernel and initrd take on the ESP; MinBootSets how many must fit.
	BootSetMiB  uint `yaml:"bootSetMiB"`
	MinBootSets uint `yaml:"minBootSets"`
	// RequiredTools are checked before anything changes; an integrator adds the tools its own steps run.
	RequiredTools []string `yaml:"requiredTools"`
	// RefuseEnabledUnits refuse the migration while one of these units is enabled on the old system.
	RefuseEnabledUnits []UnitRefusal `yaml:"refuseEnabledUnits"`

	// OEMMountPoint is where the migrated system mounts COS_OEM (adopted, as COS_PERSISTENT, which goes to
	// /usr/local on both systems).
	OEMMountPoint string `yaml:"oemMountPoint"`
	// AdoptPartitions are further partitions the migrated system mounts as they are.
	AdoptPartitions []AdoptedPartition `yaml:"adoptPartitions"`
	// PersistentBinds are the paths elemental-toolkit keeps on COS_PERSISTENT (/usr/local/.state/<path>.bind)
	// that the migrated system binds again. A path whose directory is missing is skipped.
	PersistentBinds []string `yaml:"persistentBinds"`
	// CarryUnits are unit files of the old system's /etc/systemd/system that the migrated system gets, with their
	// drop-in directory and an environment file <name>.env next to them; each is enabled if it was on the old system.
	CarryUnits []string `yaml:"carryUnits"`
	// CarryIfShipped are units enabled on the migrated system if they were on the old one and the new OS ships them.
	CarryIfShipped []string `yaml:"carryIfShipped"`
	// EnableUnits are enabled on the migrated system in any case.
	EnableUnits []string `yaml:"enableUnits"`
	// IdentityFiles are further files of the old system the migrated system gets.
	IdentityFiles []CarryFile `yaml:"identityFiles"`
	// Cmdline is the kernel command line of the migrated system.
	Cmdline string `yaml:"cmdline"`
	// RWVolumes are read-write volumes of the SYSTEM partition besides those of the default deployment.
	RWVolumes []deployment.RWVolume `yaml:"rwVolumes"`
	// BootMenuTimeout is the boot menu timeout of the migrated system in seconds; 0 leaves the OS image's.
	BootMenuTimeout uint `yaml:"bootMenuTimeout"`
	// PrepareHook is run by prepare after the generic overlay is written: the integrator's specifics go there.
	PrepareHook string `yaml:"prepareHook"`
	// Trial is how arm sets up the trial boot of the new system; arm's flags override it.
	Trial TrialConfig `yaml:"trial"`

	// CleanupMinBoots is how many boots of the new system through the old boot loader's stub cleanup prepare
	// wants recorded before cleanup run may remove the old partitions.
	CleanupMinBoots uint `yaml:"cleanupMinBoots"`
}

// TrialConfig are the settings of the trial boot of the new system, as for an upgrade's trial.
type TrialConfig struct {
	Timeout       int    `yaml:"timeout"`
	RootWait      int    `yaml:"rootWait"`
	Stable        int    `yaml:"stable"`
	HealthCommand string `yaml:"healthCommand"`
}

// Assessment returns the settings as the boot assessment records them.
func (t TrialConfig) Assessment() bootassessment.Config {
	return bootassessment.Config{Timeout: t.Timeout, RootWait: t.RootWait, Stable: t.Stable, HealthCommand: t.HealthCommand}
}

// DefaultConfig returns the configuration of a plain Elemental 1 system.
func DefaultConfig() Config {
	return Config{
		StateDir:      DefaultStateDir,
		ESPSizeMiB:    DefaultESPSizeMiB,
		MinSystemMiB:  DefaultMinSystemMiB,
		BootSetMiB:    DefaultBootSetMiB,
		MinBootSets:   DefaultMinBootSets,
		RequiredTools: DefaultRequiredTools,

		OEMMountPoint:   DefaultOEMMountPoint,
		EnableUnits:     DefaultEnableUnits,
		BootMenuTimeout: DefaultBootMenuTimeout,
		Trial: TrialConfig{Timeout: bootassessment.DefaultTimeout, RootWait: bootassessment.DefaultRootWait,
			Stable: bootassessment.DefaultStable},
		CleanupMinBoots: DefaultCleanupMinBoots,
	}
}

// LoadConfig reads a YAML configuration over the defaults. An empty path returns the defaults.
func LoadConfig(f vfs.FS, path string) (Config, error) {
	cfg := DefaultConfig()
	if path == "" {
		return cfg, nil
	}
	data, err := f.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, fmt.Errorf("migration configuration '%s' not found", path)
	} else if err != nil {
		return cfg, fmt.Errorf("reading '%s': %w", path, err)
	}
	if err = yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing '%s': %w", path, err)
	}
	return cfg, cfg.Validate()
}

// Validate fails for settings the migration cannot work with.
func (c Config) Validate() error {
	if c.StateDir == "" {
		return fmt.Errorf("the migration needs a state directory")
	}
	if c.ESPSizeMiB == 0 || c.MinSystemMiB == 0 {
		return fmt.Errorf("the sizes of the new EFI (%d MiB) and SYSTEM (at least %d MiB) partitions must be positive",
			c.ESPSizeMiB, c.MinSystemMiB)
	}
	if c.CleanupMinBoots == 0 {
		return fmt.Errorf("cleanupMinBoots must be at least 1: the old partitions go only after the new system booted without them")
	}
	for _, u := range c.RefuseEnabledUnits {
		if u.Unit == "" {
			return fmt.Errorf("a unit that refuses the migration has no name")
		}
	}
	return c.validatePrepare()
}

var (
	// unitNameRe is what a unit name may hold here: it is written into a shell script and a file name.
	unitNameRe = regexp.MustCompile(`^[A-Za-z0-9:_.@-]+\.(service|socket|timer|path|mount|target)$`)
	// pathRe is what a path may hold here: no white space or quotes, as it is written into fstab and a script.
	pathRe = regexp.MustCompile(`^/[A-Za-z0-9/_.@+:-]*$`)
)

func checkPath(what, p string) error {
	if !pathRe.MatchString(p) || filepath.Clean(p) != p || strings.Contains(p, "..") {
		return fmt.Errorf("%s '%s' must be a clean absolute path without white space or quotes", what, p)
	}
	return nil
}

func checkUnits(what string, units []string) error {
	for _, u := range units {
		if !unitNameRe.MatchString(u) {
			return fmt.Errorf("%s: '%s' is not a unit name", what, u)
		}
	}
	return nil
}

// validatePrepare checks the settings of prepare.
//
//nolint:gocyclo
func (c Config) validatePrepare() error {
	if err := checkPath("oemMountPoint", c.OEMMountPoint); err != nil {
		return err
	}
	seen := map[string]bool{c.OEMMountPoint: true, persistentMountPoint: true}
	for _, a := range c.AdoptPartitions {
		if a.Label == "" || strings.ContainsAny(a.Label, " \t'\"") {
			return fmt.Errorf("adoptPartitions: the label '%s' is empty or holds white space or quotes", a.Label)
		}
		if err := checkPath("adoptPartitions: mount point", a.MountPoint); err != nil {
			return err
		}
		if seen[a.MountPoint] {
			return fmt.Errorf("adoptPartitions: '%s' is mounted twice", a.MountPoint)
		}
		seen[a.MountPoint] = true
	}
	for _, b := range c.PersistentBinds {
		if err := checkPath("persistentBinds", b); err != nil {
			return err
		}
	}
	for _, l := range []struct {
		what  string
		units []string
	}{{"carryUnits", c.CarryUnits}, {"carryIfShipped", c.CarryIfShipped}, {"enableUnits", c.EnableUnits}} {
		if err := checkUnits(l.what, l.units); err != nil {
			return err
		}
	}
	for _, f := range c.IdentityFiles {
		if err := checkPath("identityFiles: from", f.From); err != nil {
			return err
		}
		if f.To != "" {
			if err := checkPath("identityFiles: to", f.To); err != nil {
				return err
			}
		}
		if f.Mode != "" {
			if _, err := strconv.ParseUint(f.Mode, 8, 32); err != nil {
				return fmt.Errorf("identityFiles: the mode '%s' of '%s' is not an octal number", f.Mode, f.From)
			}
		}
	}
	for _, v := range c.RWVolumes {
		if err := checkPath("rwVolumes", v.Path); err != nil {
			return err
		}
	}
	if c.PrepareHook != "" && !filepath.IsAbs(c.PrepareHook) {
		return fmt.Errorf("prepareHook '%s' must be an absolute path", c.PrepareHook)
	}
	if err := c.Trial.Assessment().Validate(); err != nil {
		return fmt.Errorf("trial: %w", err)
	}
	return nil
}
