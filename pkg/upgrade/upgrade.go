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

package upgrade

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/bootassessment"
	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/chroot"
	"github.com/suse/elemental/v3/pkg/cleanstack"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/fips"
	"github.com/suse/elemental/v3/pkg/firmware"
	"github.com/suse/elemental/v3/pkg/rsync"
	"github.com/suse/elemental/v3/pkg/selinux"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/transaction"
	"github.com/suse/elemental/v3/pkg/unpack"
)

const configFile = "/etc/elemental/config.sh"

type Interface interface {
	Upgrade(*deployment.Deployment) error
}

type Option func(*Upgrader)

type Upgrader struct {
	ctx        context.Context
	s          *sys.System
	t          transaction.Interface
	bm         *firmware.EfiBootManager
	b          bootloader.Bootloader
	unpackOpts []unpack.Opt
	trial      *bootassessment.Manager
	trialCfg   bootassessment.Config
	marker     *deployment.ReleaseMarker
}

func WithTransaction(t transaction.Interface) Option {
	return func(u *Upgrader) {
		u.t = t
	}
}

func WithBootManager(bm *firmware.EfiBootManager) Option {
	return func(u *Upgrader) {
		u.bm = bm
	}
}

func WithBootloader(b bootloader.Bootloader) Option {
	return func(u *Upgrader) {
		u.b = b
	}
}

func WithSnapshotter(s transaction.Interface) Option {
	return func(u *Upgrader) {
		u.t = s
	}
}

// WithTrial makes the upgrade boot the new snapshot once on trial: the snapshot that runs stays the default until the
// new one passed its boot assessment, and is booted again if it does not.
func WithTrial(m *bootassessment.Manager, cfg bootassessment.Config) Option {
	return func(u *Upgrader) {
		u.trial = m
		u.trialCfg = cfg
	}
}

// WithReleaseMarker makes the upgrade record the release it installs in the release marker of the new snapshot. Without
// it the new snapshot has no release marker: the one inherited from the previous snapshot names another release.
func WithReleaseMarker(m deployment.ReleaseMarker) Option {
	return func(u *Upgrader) {
		u.marker = &m
	}
}

func WithUnpackOpts(opts ...unpack.Opt) Option {
	return func(u *Upgrader) {
		u.unpackOpts = opts
	}
}

func New(ctx context.Context, s *sys.System, opts ...Option) *Upgrader {
	up := &Upgrader{
		s:   s,
		ctx: ctx,
	}
	for _, o := range opts {
		o(up)
	}
	if up.t == nil {
		up.t = transaction.NewSnapper(ctx, s)
	}
	if up.b == nil {
		up.b = bootloader.NewNone(s)
	}
	return up
}

//nolint:gocyclo
func (u Upgrader) Upgrade(d *deployment.Deployment) (err error) {
	cleanup := cleanstack.NewCleanStack()
	defer func() { err = cleanup.Cleanup(err) }()

	var uh transaction.UpgradeHelper

	esp := d.GetEfiPartition()
	if esp == nil {
		return fmt.Errorf("no %s partition defined in deployment", deployment.EfiLabel)
	}

	uh, err = u.t.Init(*d)
	if err != nil {
		return fmt.Errorf("initializing transaction: %w", err)
	}

	// Set once the transaction is committed: the new snapshot is the default from then on.
	committed := false

	// A trial falls back to the snapshot that runs now. Nothing is changed if it cannot.
	fallback := 0
	if u.trial != nil {
		if _, ok := u.b.(bootloader.TrialBoot); !ok {
			return fmt.Errorf("preparing the trial boot: the boot loader cannot boot a snapshot on trial")
		}
		fallback, err = u.trial.Prepare(u.trialCfg)
		if err != nil {
			return fmt.Errorf("preparing the trial boot: %w", err)
		}
		cleanup.PushErrorOnly(func() error {
			if committed {
				return nil
			}
			return u.trial.Abort()
		})
	}

	trans, err := u.t.Start()
	// The transaction calls snapper with a root prefix on the snapshotted RW volumes, of the running system (the
	// pre-transaction snapshot and the comparison for the merge) and of the new snapshot (the post-transaction
	// snapshot at commit). Where SELinux is enabled snapper then labels the snapshots subvolume of the volume by the
	// prefixed path, i.e. as default_t, and the snapperd of that system is denied there from then on. Put the labels
	// back when everything else is done: on the running system in any case, also after a failure, and on the new
	// snapshot once it is committed. These are pushed first to run last, after a rollback too.
	if trans != nil {
		_, snapshottedVols := parsePersistentPaths(d)
		cleanup.PushSuccessOnly(func() error { u.relabelSnapshots(trans.Path, snapshottedVols); return nil })
		if trans.BasePath != "" {
			cleanup.Push(func() error { u.relabelSnapshots(trans.BasePath, snapshottedVols); return nil })
		}
	}
	if err != nil {
		return fmt.Errorf("starting transaction: %w", err)
	}
	cleanup.PushErrorOnly(func() error { return u.t.Rollback(trans, err) })

	if u.trial != nil {
		if trans.ID == fallback {
			return fmt.Errorf("arming the trial boot: the new snapshot %d is the running one", trans.ID)
		}
		if err = u.trial.Begin(trans.ID, fallback, u.trialCfg); err != nil {
			return fmt.Errorf("arming the trial boot: %w", err)
		}
	}

	err = uh.SyncImageContent(d.SourceOS, trans, u.unpackOpts...)
	if err != nil {
		return fmt.Errorf("syncing OS image content: %w", err)
	}

	err = uh.Merge(trans)
	if err != nil {
		return fmt.Errorf("merging RW volumes: %w", err)
	}

	err = uh.UpdateFstab(trans)
	if err != nil {
		return fmt.Errorf("updating fstab: %w", err)
	}

	// The unit that assesses the trial boot, written before the snapshot is labelled.
	if u.trial != nil {
		if err = u.trial.InstallUnit(trans.Path); err != nil {
			return fmt.Errorf("installing the boot assessment unit: %w", err)
		}
	}

	if d.IsFipsEnabled() {
		err = fips.ChrootedEnable(u.ctx, u.s, trans.Path)
		if err != nil {
			return fmt.Errorf("enabling FIPS: %w", err)
		}
	}

	err = selinux.ChrootedRefreshPolicy(u.ctx, u.s, trans.Path, selinux.SelinuxTargetedPolicyType)
	if err != nil {
		return fmt.Errorf("refreshing SELinux policy: %w", err)
	}

	// The shared RW paths are in use and keep the labels of the running system; the next boot relabels them for the
	// new policy. That walks every file of every volume in the initrd, so it is only asked for if the new policy
	// could label a file differently.
	var relabelOpts []selinux.RelabelOpt
	// An overlay tree and a configuration hook write into the snapshot after it is labelled; the relabel at boot is
	// what labels their files.
	writesAfterLabelling := (d.OverlayTree != nil && !d.OverlayTree.IsEmpty()) || d.CfgScript != ""
	if writesAfterLabelling {
		u.s.Logger().Info("Shared RW paths are relabelled at the next boot: an overlay tree or a configuration hook is applied")
	} else if trans.BasePath != "" {
		if valid, reason := selinux.SharedLabelsStillValid(u.s, trans.BasePath, trans.Path); valid {
			u.s.Logger().Info("SELinux file contexts did not change, shared RW paths keep their labels")
			relabelOpts = append(relabelOpts, selinux.WithoutAutoRelabel())
		} else {
			u.s.Logger().Info("Shared RW paths are relabelled at the next boot: %s", reason)
		}
	}

	shared, snapshotted := parsePersistentPaths(d)
	err = selinux.ChrootedSystemRelabel(u.ctx, u.s, trans.Path, snapshotted, shared, relabelOpts...)
	if err != nil {
		return fmt.Errorf("relabelling snapshot path '%s': %w", trans.Path, err)
	}

	// The relabel of the shared RW paths gives the tool copy of the boot assessment the policy's type of /var/lib
	// again, which systemd may not execute.
	if u.trial != nil {
		if err = u.trial.LabelCopy(); err != nil {
			return fmt.Errorf("labelling the tool copy of the boot assessment: %w", err)
		}
	}

	// A release marker describes the snapshot it is in. Snapshotted volumes are merged into the new snapshot, so
	// drop any marker inherited from the previous one: it names the release of that snapshot. The overlay tree,
	// which is applied later, brings the marker of an installation; an upgrade that is told its release writes
	// its own marker after the overlay tree (WithReleaseMarker).
	err = deployment.RemoveReleaseMarker(u.s, trans.Path)
	if err != nil {
		return fmt.Errorf("removing inherited release marker: %w", err)
	}

	err = d.WriteDeploymentFile(u.s, trans.Path)
	if err != nil {
		return fmt.Errorf("writing deployment file: %w", err)
	}

	err = uh.Lock(trans)
	if err != nil {
		return fmt.Errorf("locking transaction '%d': %w", trans.ID, err)
	}

	if d.OverlayTree != nil && !d.OverlayTree.IsEmpty() {
		unpacker, err := unpack.NewUnpacker(
			u.s, d.OverlayTree, unpack.WithRsyncFlags(rsync.OverlayTreeSyncFlags()...),
		)
		if err != nil {
			return fmt.Errorf("initializing unpacker: %w", err)
		}
		_, err = unpacker.Unpack(u.ctx, trans.Path)
		if err != nil {
			return fmt.Errorf("unpacking overlay tree: %w", err)
		}
	}

	if u.marker != nil {
		err = u.marker.Write(u.s, trans.Path)
		if err != nil {
			return fmt.Errorf("recording release '%s' in the new snapshot: %w", u.marker.ReleaseManifest, err)
		}
		u.s.Logger().Info("Recorded release %s (OS image %s) in the release marker of snapshot %d", u.marker.ReleaseManifest, u.marker.OSImage, trans.ID)
	}

	if d.CfgScript != "" {
		err = u.configHook(d.CfgScript, trans.Path)
		if err != nil {
			return fmt.Errorf("executing configuration hook: %w", err)
		}
	}

	cmdline := ""
	initrdExts := []string{}
	if d.BootConfig != nil {
		cmdline = d.BootConfig.KernelCmdline
		initrdExts = d.BootConfig.InitrdExtensions
	}

	kernelCmdline := strings.TrimSpace(fmt.Sprintf("%s %s %s", d.BaseKernelCmdline(), uh.GenerateKernelCmdline(trans), cmdline))
	recKernelCmdline := ""
	if d.GetRecoveryPartition() != nil {
		recKernelCmdline = strings.TrimSpace(fmt.Sprintf("%s %s", d.RecoveryKernelCmdline(), d.Installer.KernelCmdline))
	}

	espDir := filepath.Join(trans.Path, esp.MountPoint)

	// The boot loader is installed before the commit, as the snapshot is read-only and set as the default once the
	// transaction is committed, and a commit cannot be undone. Installing it makes the new snapshot the 'active'
	// entry and the entry of the next boot (with a trial only the entry of the next boot, once). A failure from here up to the commit point rolls the transaction back,
	// which deletes the new snapshot, so the entries are put back as well. Pushed after the rollback, it runs
	// before it, while the ESP is still mounted in the transaction. Past the commit point the new entries stay:
	// the new snapshot is the default then, even if the cleanup that follows the commit fails.
	restoreBootEntries, err := u.b.SaveBootEntries(espDir)
	if err != nil {
		return fmt.Errorf("saving boot entries: %w", err)
	}
	cleanup.PushErrorOnly(func() error {
		if committed {
			return nil
		}
		if rErr := restoreBootEntries(); rErr != nil {
			return fmt.Errorf("restoring boot entries: %w", rErr)
		}
		return nil
	})

	var trial *bootloader.TrialCtx
	if u.trial != nil {
		trial = &bootloader.TrialCtx{FallbackID: strconv.Itoa(fallback), RootWait: u.trialCfg.RootWait}
	}

	// The new snapshot, its RW volumes and the boot assessment's state are on stable storage before a boot entry
	// names the snapshot: a power loss after the entry is written must not find a snapshot that is not all there.
	if err = vfs.SyncFS(u.s.FS(), trans.Path); err != nil {
		return fmt.Errorf("syncing the new snapshot: %w", err)
	}

	err = u.b.Install(bootloader.InstallCtx{
		RootDir:          trans.Path,
		Target:           espDir,
		ESPLabel:         esp.Label,
		EntryID:          strconv.Itoa(trans.ID),
		KernelCmdline:    kernelCmdline,
		RecKernelCmdline: recKernelCmdline,
		InitrdExtensions: initrdExts,
		// The first transaction is an installation. Any later one upgrades an installed system, and the boot that
		// follows it is the upgrade's own reboot.
		SkipMenuOnce: trans.ID > 1,
		Trial:        trial,
	})
	if err != nil {
		return fmt.Errorf("installing bootloader: %w", err)
	}

	if d.Firmware != nil {
		err = u.bm.CreateBootEntries(d.Firmware.BootEntries)
		if err != nil {
			return fmt.Errorf("creating EFI boot entries: %w", err)
		}
	}

	// Both transaction types run this only once the transaction is committed (the new snapshot is the default).
	commitCleanup := func() error {
		committed = true
		if u.trial != nil {
			if err := u.trial.Armed(); err != nil {
				return fmt.Errorf("recording the armed trial boot: %w", err)
			}
		}
		snapshots, err := u.t.GetActiveSnapshotIDs()
		if err != nil {
			return fmt.Errorf("get active snapshots: %w", err)
		}

		return u.b.Prune(trans.Path, filepath.Join(trans.Path, esp.MountPoint), snapshots)
	}

	err = u.t.Commit(trans, commitCleanup)
	if err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}

	return nil
}

// relabelSnapshots puts the SELinux labels of the snapshots subvolumes of the snapshotted RW volumes of the given
// root back to what the policy of that root assigns. A failure is logged and does not fail the upgrade: the
// transaction is already committed, or already failed for another reason.
func (u Upgrader) relabelSnapshots(root string, snapshotted []string) {
	// The upgrade may have been cancelled: the labels are still put back.
	err := selinux.ChrootedRelabelSnapshots(context.WithoutCancel(u.ctx), u.s, root, snapshotted)
	if err != nil {
		u.s.Logger().Warn("Could not label the snapshots subvolumes of '%s': %v", root, err)
	}
}

func (u Upgrader) configHook(config string, root string) error {
	u.s.Logger().Info("Running transaction hook")
	callback := func() error {
		var stdOut, stdErr *string
		stdOut = new(string)
		stdErr = new(string)
		defer func() {
			logOutput(u.s, *stdOut, *stdErr)
		}()
		return u.s.Runner().RunContextParseOutput(u.ctx, stdHandler(stdOut), stdHandler(stdErr), configFile)
	}
	binds := map[string]string{config: configFile}
	return chroot.ChrootedCallback(u.s, root, binds, callback)
}

func stdHandler(out *string) func(string) {
	return func(line string) {
		*out += line + "\n"
	}
}

func logOutput(s *sys.System, stdOut, stdErr string) {
	output := "------- stdOut -------\n"
	output += stdOut
	output += "------- stdErr -------\n"
	output += stdErr
	output += "----------------------\n"
	s.Logger().Debug("Install config hook output:\n%s", output)
}

func parsePersistentPaths(d *deployment.Deployment) (shared, snapshotted []string) {
	isRO := func(opts []string) bool {
		return slices.ContainsFunc(opts, func(s string) bool {
			return s == "ro" || strings.HasPrefix(s, "ro=")
		})
	}

	for _, part := range d.GetSELinuxSupportedPartitions() {
		if part.MountPoint != "" && !isRO(part.MountOpts) {
			shared = append(shared, part.MountPoint)
		}

		for _, rwVol := range part.RWVolumes {
			if !rwVol.Snapshotted {
				shared = append(shared, rwVol.Path)
			} else {
				snapshotted = append(snapshotted, rwVol.Path)
			}
		}
	}

	return shared, snapshotted
}
