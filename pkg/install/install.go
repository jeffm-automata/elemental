/*
Copyright © 2025-2027 SUSE LLC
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

package install

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/suse/elemental/v3/pkg/block"
	"github.com/suse/elemental/v3/pkg/block/lsblk"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/cleanstack"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/installer"
	"github.com/suse/elemental/v3/pkg/repart"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/unpack"
	"github.com/suse/elemental/v3/pkg/upgrade"
)

type Option func(*Installer)

type Installer struct {
	s          *sys.System
	ctx        context.Context
	u          upgrade.Interface
	unpackOpts []unpack.Opt
	b          bootloader.Bootloader
	// existingParts makes Install use partitions that already exist on the target
	// disks instead of wiping and partitioning them.
	existingParts bool
}

// WithExistingPartitions makes Install adopt partitions that already exist on the target disks
// instead of wiping and partitioning the disks. It is meant for a disk that carries another
// system which must stay intact until the new one has proven itself, for instance the in-place
// conversion of a node from another OS layout.
//
// What the caller has to prepare, and what Install checks before it changes anything:
//
//   - every partition of the deployment is identified by its partition UUID and exists on the
//     target disk of the deployment;
//   - it is formatted with the filesystem of the deployment and, if the deployment sets a label,
//     carries that filesystem label;
//   - it is not mounted and not smaller than the size the deployment asks for;
//   - it is empty, unless it is the EFI system partition.
//
// What Install does with an adopted partition: it never creates, deletes, resizes or formats one
// and it changes no partition or filesystem label. The system (and recovery) partitions are
// populated as in a regular installation. An EFI system partition keeps the files it holds and
// gets the boot loader files added. Partitions of the disk that the deployment does not list
// are neither read nor written and may be mounted while the installation runs.
func WithExistingPartitions() Option {
	return func(i *Installer) {
		i.existingParts = true
	}
}

func WithUnpackOpts(opts ...unpack.Opt) Option {
	return func(i *Installer) {
		i.unpackOpts = opts
	}
}

func WithUpgrader(u upgrade.Interface) Option {
	return func(i *Installer) {
		i.u = u
	}
}

func WithBootloader(b bootloader.Bootloader) Option {
	return func(i *Installer) {
		i.b = b
	}
}

func New(ctx context.Context, s *sys.System, opts ...Option) *Installer {
	installer := &Installer{
		s:   s,
		ctx: ctx,
	}
	for _, o := range opts {
		o(installer)
	}
	if installer.u == nil {
		installer.u = upgrade.New(ctx, s, upgrade.WithUnpackOpts(installer.unpackOpts...))
	}
	if installer.b == nil {
		installer.b = bootloader.NewNone(s)
	}
	return installer
}

// IsLiveMedia returns true if the current host is a live media
func IsLiveMedia(s *sys.System) bool {
	mnt, err := s.Mounter().IsMountPoint(installer.LiveMountPoint)
	if !mnt || err != nil {
		return false
	}
	exists, _ := vfs.Exists(s.FS(), installer.SquashfsPath)
	return exists
}

// IsRecovery returns true if the current host is booted from an elemental recovery system
func IsRecovery(s *sys.System) bool {
	if IsLiveMedia(s) {
		cmdline, err := s.FS().ReadFile("/proc/cmdline")
		if err != nil {
			return false
		}
		if strings.Contains(string(cmdline), deployment.RecoveryMark) {
			return true
		}
	}
	return false
}

func (i Installer) Install(d *deployment.Deployment) (err error) {
	cleanup := cleanstack.NewCleanStack()
	defer func() { err = cleanup.Cleanup(err) }()

	if i.existingParts {
		err = i.checkExistingPartitions(d)
	} else {
		err = i.checkTargetDisks(d)
	}
	if err != nil {
		return err
	}

	for _, disk := range d.Disks {
		if !i.existingParts {
			err = repart.PartitionAndFormatDevice(i.s, disk)
			if err != nil {
				return fmt.Errorf("partitioning disk '%s': %w", disk.Device, err)
			}
		}
		for _, part := range disk.Partitions {
			i.s.Logger().Debug("creating partition volumes: %+v", part.RWVolumes)
			err = createPartitionVolumes(i.s, cleanup, part)
			if err != nil {
				return fmt.Errorf("creating partition volumes: %w", err)
			}
		}
	}

	err = i.installRecoveryPartition(cleanup, d)
	if err != nil {
		return fmt.Errorf("installing recovery system: %w", err)
	}

	err = i.u.Upgrade(d)
	if err != nil {
		return fmt.Errorf("executing transaction: %w", err)
	}

	return nil
}

// Reset installs the deployment again on the disk of the recovery system it runs from.
//
// Partitions of the deployment that are missing are created and formatted (the first boot of a
// disk image, which only holds the EFI and recovery partitions). An existing system partition is
// removed and created again, empty and formatted, with systemd-repart's factory reset. Every other
// existing partition of the deployment (EFI, recovery, configuration and generic partitions) is kept
// with its content and with the size it really has, whatever size the deployment names. Partitions
// the deployment does not list are never changed.
//
// Before anything is written Reset refuses a disk where systemd-repart could take a partition that
// is not part of the deployment for one that is, and a system partition that is mounted, see
// planDiskReset.
func (i Installer) Reset(d *deployment.Deployment) (err error) {
	cleanup := cleanstack.NewCleanStack()
	defer func() { err = cleanup.Cleanup(err) }()

	plans := make([]diskResetPlan, len(d.Disks))
	for n, disk := range d.Disks {
		plans[n], err = i.planDiskReset(disk)
		if err != nil {
			return fmt.Errorf("cannot reset disk '%s': %w", disk.Device, err)
		}
	}

	for n, disk := range d.Disks {
		err = repart.ResetDevicePartitions(i.s, disk, plans[n].recreate...)
		if err != nil {
			return fmt.Errorf("partitioning disk '%s': %w", disk.Device, err)
		}
		for _, part := range disk.Partitions {
			if slices.Contains(plans[n].keep, part) {
				// an existing partition keeps its volumes
				continue
			}
			i.s.Logger().Debug("creating partition volumes: %+v", part.RWVolumes)
			err = createPartitionVolumes(i.s, cleanup, part)
			if err != nil {
				return fmt.Errorf("creating partition volumes: %w", err)
			}
		}
	}

	err = i.u.Upgrade(d)
	if err != nil {
		return fmt.Errorf("executing transaction: %w", err)
	}

	return nil
}

// diskResetPlan tells how Reset handles the partitions of the deployment that already exist on a
// disk. Partitions of the deployment in neither list are missing and get created.
type diskResetPlan struct {
	// recreate lists the existing partitions that are removed and created again, empty and formatted
	recreate []*deployment.Partition
	// keep lists the existing partitions that are kept with their content
	keep []*deployment.Partition
}

// planDiskReset finds the partitions of the deployment that exist on the given disk (by partition
// UUID) and decides what Reset does with each, see Reset. The size of a kept partition is set to
// the size it really has: systemd-repart never shrinks a partition, and fails if it can not grow
// one to a larger size the deployment names. Nothing is written to the disk.
//
// systemd-repart matches the existing partitions to the partitions of the deployment by partition
// type, in partition table order, and never by UUID. planDiskReset does the same matching and fails
// if systemd-repart would take a partition that is not part of the deployment for one that is: it
// would recreate (wipe) it in place of the system partition, or use it for a missing partition.
// It also fails if a partition of the deployment has another type than systemd-repart gives it, if
// the type of a partition of the disk is unknown, and if the system partition is mounted.
func (i Installer) planDiskReset(disk *deployment.Disk) (plan diskResetPlan, err error) {
	parts, err := lsblk.NewLsDevice(i.s).GetDevicePartitions(disk.Device)
	if err != nil {
		return plan, fmt.Errorf("failed to list target device partitions: %w", err)
	}
	for _, p := range parts {
		if p.PartType == "" {
			return plan, fmt.Errorf("the partition type of %s is unknown", p.Path)
		}
	}

	// the partitions of the disk systemd-repart will match to each partition of the deployment
	matched := map[*deployment.Partition]*block.Partition{}
	taken := map[*block.Partition]bool{}
	for _, part := range disk.Partitions {
		pType, err := repart.PartitionTypeUUID(i.s, part.Role)
		if err != nil {
			return plan, err
		}
		for _, p := range parts {
			if !taken[p] && strings.EqualFold(p.PartType, pType) {
				matched[part], taken[p] = p, true
				break
			}
		}
		existing := partitionByUUID(parts, part.UUID)
		if existing != nil && !strings.EqualFold(existing.PartType, pType) {
			return plan, fmt.Errorf(
				"partition %s has partition type %s, expected %s for the %s partition",
				existing.Path, existing.PartType, pType, part.Role,
			)
		}
		if m := matched[part]; m != nil && (part.UUID == "" || !strings.EqualFold(m.UUID, part.UUID)) {
			return plan, fmt.Errorf(
				"partition %s would be taken for the %s partition of the deployment but is not part of it",
				m.Path, part.Role,
			)
		}
	}

	for _, part := range disk.Partitions {
		existing := matched[part]
		switch {
		case existing == nil:
			i.s.Logger().Info("Creating the missing %s partition", part.Role)
		case part.Role == deployment.System:
			// lsblk reports '[null]' for unmounted devices, which is parsed as a single empty string
			mnts := slices.DeleteFunc(slices.Clone(existing.MountPoints), func(m string) bool { return m == "" })
			if len(mnts) > 0 {
				return plan, fmt.Errorf(
					"the %s partition (%s) is mounted at %s", part.Role, existing.Path, strings.Join(mnts, ", "),
				)
			}
			i.s.Logger().Info("Recreating the %s partition %s, its content is removed", part.Role, existing.Path)
			plan.recreate = append(plan.recreate, part)
		default:
			if size := deployment.MiB(existing.Size); part.Size != size {
				i.s.Logger().Info(
					"Keeping the %s partition %s with its %d MiB (the deployment says %d MiB)",
					part.Role, existing.Path, size, part.Size,
				)
				part.Size = size
			} else {
				i.s.Logger().Info("Keeping the %s partition %s", part.Role, existing.Path)
			}
			plan.keep = append(plan.keep, part)
		}
	}
	return plan, nil
}

// partitionByUUID returns the partition with the given partition UUID, whatever the case of its
// letters, or nil if there is none or the given UUID is empty
func partitionByUUID(parts block.PartitionList, uuid string) *block.Partition {
	if uuid == "" {
		return nil
	}
	for _, p := range parts {
		if strings.EqualFold(p.UUID, uuid) {
			return p
		}
	}
	return nil
}

func (i Installer) checkTargetDisks(d *deployment.Deployment) error {
	bDev := lsblk.NewLsDevice(i.s)
	for _, disk := range d.Disks {
		parts, err := bDev.GetDevicePartitions(disk.Device)
		if err != nil {
			return fmt.Errorf("failed to list target device partitions: %w", err)
		}
		for _, part := range parts {
			if part != nil && len(part.MountPoints) > 0 {
				return fmt.Errorf("cannot install, target device (%s) has active mountpoints: %v", disk.Device, part.MountPoints)
			}
		}
	}
	return nil
}

// checkExistingPartitions verifies that every partition of the deployment is already present on
// its target disk and can be adopted, see WithExistingPartitions. Nothing is changed on any disk:
// the only action is a read-only mount of each partition that has to be empty.
func (i Installer) checkExistingPartitions(d *deployment.Deployment) error {
	const prefix = "cannot install to existing partitions"

	bDev := lsblk.NewLsDevice(i.s)
	seen := map[string]deployment.PartRole{}
	for _, disk := range d.Disks {
		parts, err := bDev.GetDevicePartitions(disk.Device)
		if err != nil {
			return fmt.Errorf("failed to list target device partitions: %w", err)
		}
		for _, part := range disk.Partitions {
			if part.UUID == "" {
				return fmt.Errorf("%s: %s partition has no UUID in deployment", prefix, part.Role)
			}
			if role, ok := seen[strings.ToLower(part.UUID)]; ok {
				return fmt.Errorf("%s: partition '%s' is used for both %s and %s", prefix, part.UUID, role, part.Role)
			}
			seen[strings.ToLower(part.UUID)] = part.Role

			bPart := parts.GetByUUID(part.UUID)
			if bPart == nil {
				return fmt.Errorf("%s: %s partition '%s' not found in '%s'", prefix, part.Role, part.UUID, disk.Device)
			}
			// lsblk reports '[null]' for unmounted devices, which is parsed as a single empty string
			mnts := slices.DeleteFunc(slices.Clone(bPart.MountPoints), func(m string) bool { return m == "" })
			if len(mnts) > 0 {
				return fmt.Errorf("%s: target partition (%s) has active mountpoints: %v", prefix, bPart.Path, mnts)
			}
			if bPart.FileSystem == "" {
				return fmt.Errorf(
					"%s: target partition (%s) is not formatted, expected '%s' (partitions are not formatted in this mode)",
					prefix, bPart.Path, part.FileSystem,
				)
			}
			if bPart.FileSystem != part.FileSystem.String() {
				return fmt.Errorf(
					"%s: target partition (%s) is formatted as '%s', expected '%s'",
					prefix, bPart.Path, bPart.FileSystem, part.FileSystem,
				)
			}
			if part.Label != "" && bPart.Label != part.Label {
				return fmt.Errorf(
					"%s: target partition (%s) has filesystem label '%s', expected '%s'",
					prefix, bPart.Path, bPart.Label, part.Label,
				)
			}
			if part.Size > 0 && deployment.MiB(bPart.Size) < part.Size {
				return fmt.Errorf(
					"%s: target partition (%s) has %d MiB, the deployment asks for %d MiB",
					prefix, bPart.Path, bPart.Size, part.Size,
				)
			}
			if part.Role != deployment.EFI {
				err = i.checkEmptyPartition(bPart.Path, part)
				if err != nil {
					return fmt.Errorf("%s: %w", prefix, err)
				}
			}
			i.s.Logger().Info("Using existing partition %s as %s partition", bPart.Path, part.Role)
		}
	}
	return nil
}

// checkEmptyPartition mounts the given partition read-only and fails if it holds anything but
// the 'lost+found' directory some filesystems create. A partition with content is either the
// wrong one or holds a previous installation, which is never overwritten silently.
func (i Installer) checkEmptyPartition(device string, part *deployment.Partition) error {
	mountPoint, err := vfs.TempDir(i.s.FS(), "", "elemental_check_"+part.Role.String())
	if err != nil {
		return fmt.Errorf("creating temporary directory to inspect partition '%s': %w", device, err)
	}

	err = i.s.Mounter().Mount(device, mountPoint, "", []string{"ro"})
	if err != nil {
		_ = i.s.FS().RemoveAll(mountPoint)
		return fmt.Errorf("mounting partition '%s' to inspect it: %w", device, err)
	}
	entries, readErr := i.s.FS().ReadDir(mountPoint)
	err = i.s.Mounter().Unmount(mountPoint)
	if err != nil {
		// The partition is still mounted there: the directory must not be removed recursively
		return fmt.Errorf("unmounting partition '%s' from '%s': %w", device, mountPoint, err)
	}
	err = i.s.FS().Remove(mountPoint)
	if err != nil {
		return fmt.Errorf("removing temporary directory '%s': %w", mountPoint, err)
	}
	if readErr != nil {
		return fmt.Errorf("reading partition '%s': %w", device, readErr)
	}

	var found []string
	for _, entry := range entries {
		if entry.Name() != "lost+found" {
			found = append(found, entry.Name())
		}
	}
	if len(found) > 0 {
		slices.Sort(found)
		if len(found) > 5 {
			found = append(found[:5], "...")
		}
		return fmt.Errorf(
			"target partition (%s) for %s is not empty (%s), format it before installing",
			device, part.Role, strings.Join(found, ", "),
		)
	}
	return nil
}

func (i Installer) installRecoveryPartition(cleanup *cleanstack.CleanStack, d *deployment.Deployment) (err error) {
	recPart := d.GetRecoveryPartition()
	if recPart == nil {
		i.s.Logger().Info("No recovery system defined, skipping recovery system installation")
		return nil
	}

	i.s.Logger().Info("Installing recovery system")
	// This is only required if the SourceOS is a remote OCI image we need to extract
	workDir, err := vfs.TempDir(i.s.FS(), "", "elemental_workdir")
	if err != nil {
		return fmt.Errorf("failed creating a temporary directory to extract the OS image: %w", err)
	}
	cleanup.Push(func() error { return i.s.FS().RemoveAll(workDir) })

	mountPoint, err := vfs.TempDir(i.s.FS(), "", "elemental_"+recPart.Role.String())
	if err != nil {
		return fmt.Errorf("creating temporary directory to mount system partition: %w", err)
	}
	cleanup.PushSuccessOnly(func() error { return i.s.FS().RemoveAll(mountPoint) })

	bPart, err := block.GetPartitionByUUID(i.s, lsblk.NewLsDevice(i.s), recPart.UUID, 4)
	if err != nil {
		return fmt.Errorf("finding partition '%s': %w", recPart.UUID, err)
	}
	err = i.s.Mounter().Mount(bPart.Path, mountPoint, "", []string{"rw"})
	if err != nil {
		return fmt.Errorf("mounting partition '%s': %w", bPart.Path, err)
	}
	cleanup.Push(func() error { return i.s.Mounter().Unmount(mountPoint) })

	media := installer.NewMedia(
		i.ctx, i.s, installer.Disk, installer.WithUnpackOpts(i.unpackOpts...),
		installer.WithRecoveryPartitionSize(deployment.MiB(bPart.Size)),
	)
	err = media.PrepareInstallerFS(mountPoint, workDir, d)
	if err != nil {
		return fmt.Errorf("failed preparing recovery partition root: %w", err)
	}
	d.SourceOS = deployment.NewRawSrc(filepath.Join(mountPoint, installer.SquashfsRelPath))
	return nil
}

func createPartitionVolumes(s *sys.System, cleanStack *cleanstack.CleanStack, part *deployment.Partition) (err error) {
	var mountPoint string

	if len(part.RWVolumes) > 0 || part.Role == deployment.System {
		mountPoint, err = vfs.TempDir(s.FS(), "", "elemental_"+part.Role.String())
		if err != nil {
			return fmt.Errorf("creating temporary directory to mount system partition: %w", err)
		}
		cleanStack.PushSuccessOnly(func() error { return s.FS().RemoveAll(mountPoint) })

		bDev := lsblk.NewLsDevice(s)
		bPart, err := block.GetPartitionByUUID(s, bDev, part.UUID, 4)
		if err != nil {
			return fmt.Errorf("finding partition '%s': %w", part.UUID, err)
		}
		err = s.Mounter().Mount(bPart.Path, mountPoint, "", []string{})
		if err != nil {
			return fmt.Errorf("mounting partition '%s': %w", bPart.Path, err)
		}
		cleanStack.Push(func() error { return s.Mounter().Unmount(mountPoint) })

		if part.FileSystem == deployment.Btrfs {
			err = btrfs.SetBtrfsPartition(s, mountPoint)
			if err != nil {
				return fmt.Errorf("setting btrfs partition volumes: %w", err)
			}
		}
	}

	if part.FileSystem == deployment.Btrfs {
		for _, rwVol := range part.RWVolumes {
			if rwVol.Snapshotted {
				continue
			}
			subvolume := filepath.Join(mountPoint, btrfs.TopSubVol, rwVol.Path)
			err = btrfs.CreateSubvolume(s, subvolume, !rwVol.NoCopyOnWrite)
			if err != nil {
				return fmt.Errorf("creating subvolume '%s': %w", subvolume, err)
			}
		}
	}

	return nil
}
