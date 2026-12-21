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

	"go.yaml.in/yaml/v3"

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
)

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
	for _, u := range c.RefuseEnabledUnits {
		if u.Unit == "" {
			return fmt.Errorf("a unit that refuses the migration has no name")
		}
	}
	return nil
}
