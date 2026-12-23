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

package migrate_test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/migrate"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

func TestMigrateSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Migrate test suite")
}

const (
	e1Cmdline  = "BOOT_IMAGE=(loop0)/boot/vmlinuz console=tty1 root=LABEL=COS_STATE cos-img/filename=/cOS/active.img panic=5"
	e3Cmdline  = "BOOT_IMAGE=/sles/6.12/vmlinuz root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/1/snapshot"
	stateDir   = migrate.DefaultStateDir
	stateFile  = stateDir + "/state.json"
	legacyFile = "/usr/local/e3-migration/state"
	secureVar  = "/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"
	recStart   = 264192
	recSectors = 8192 * 2048
)

var tfs vfs.FS
var mounter *sysmock.Mounter
var cleanup func()
var runner *sysmock.Runner
var s *sys.System
var disk *fakeDisk
var cfg migrate.Config
var enabled []string
var missing []string
var m func() *migrate.Manager

// hook, when set, is what running the prepare hook does.
var hook func(args ...string) ([]byte, error)

// syncs records what the tool made durable, in order: "fs <path>" and "device <dev>"; onSync, when set, runs at each
// call (to see what was recorded at that moment), and syncErr, when set, is returned for a path it names.
var syncs []string
var onSync func(call string)
var syncErr map[string]error

type recordingSyncer struct{}

func (recordingSyncer) record(call string) error {
	syncs = append(syncs, call)
	if onSync != nil {
		onSync(call)
	}
	return syncErr[call]
}
func (r recordingSyncer) SyncFS(path string) error    { return r.record("fs " + path) }
func (r recordingSyncer) SyncDevice(dev string) error { return r.record("device " + dev) }

const hookPath = "/usr/share/integrator/migrate-hook"
const toolPath = "/usr/local/bin/elemental3ctl"

func write(path, content string) {
	ExpectWithOffset(1, vfs.MkdirAll(tfs, filepath.Dir(path), vfs.DirPerm)).To(Succeed())
	ExpectWithOffset(1, tfs.WriteFile(path, []byte(content), vfs.FilePerm)).To(Succeed())
}
func exists(path string) bool {
	ok, _ := vfs.Exists(tfs, path)
	return ok
}
func check() *migrate.Report {
	r, err := m().Check()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return r
}
func failed(r *migrate.Report) []string {
	var ids []string
	for _, c := range r.Checks {
		if c.Result == migrate.ResultFail {
			ids = append(ids, c.ID)
		}
	}
	return ids
}
func result(r *migrate.Report, id string) migrate.Check {
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	Fail("no check " + id)
	return migrate.Check{}
}

// changes lists the commands that change a disk.
func changes() [][]string {
	var out [][]string
	for _, c := range runner.GetCmds() {
		switch c[0] {
		case "wipefs", "partx", "mkfs.vfat", "mkfs.btrfs", "cp":
			out = append(out, c)
		case "sgdisk":
			if len(c) > 1 && !slices.Contains(c, "-p") && c[1][:9] != "--backup=" {
				out = append(out, c)
			}
		}
	}
	return out
}

var _ = BeforeEach(func() {
	var err error
	tfs, cleanup, err = sysmock.TestFS(map[string]any{})
	Expect(err).NotTo(HaveOccurred())
	write("/proc/cmdline", e1Cmdline)
	write("/proc/sys/kernel/random/boot_id", "boot-a\n")
	Expect(vfs.MkdirAll(tfs, "/sys/firmware/efi/efivars", vfs.DirPerm)).To(Succeed())
	write(secureVar, "\x06\x00\x00\x00\x00")
	disk = elemental1Disk(tfs)
	cfg = migrate.DefaultConfig()
	enabled, missing, hook = nil, nil, nil
	syncs, onSync, syncErr = nil, nil, nil
	// the old system's identity
	write("/proc/sys/kernel/hostname", "node1\n")
	write("/etc/machine-id", "0123456789abcdef0123456789abcdef\n")
	write("/etc/ssh/ssh_host_ed25519_key", "private")
	write("/etc/ssh/ssh_host_ed25519_key.pub", "public")
	write("/etc/ssh/sshd_config", "not carried")
	write("/etc/NetworkManager/system-connections/eth0.nmconnection", "[connection]")
	write("/etc/hosts", "127.0.0.1 localhost")
	write(toolPath, "the running tool")
	runner = sysmock.NewRunner()
	runner.SideEffect = func(cmd string, args ...string) ([]byte, error) {
		if err := disk.injected(cmd, args...); err != nil {
			return nil, err
		}
		switch {
		case cmd == "systemctl" && args[0] == "is-enabled":
			if slices.Contains(enabled, args[1]) {
				return []byte("enabled\n"), nil
			}
			return []byte("disabled\n"), fmt.Errorf("exit status 1")
		case cmd == "systemctl" && args[0] == "list-unit-files":
			var out string
			for _, u := range enabled {
				out += u + " enabled enabled\n"
			}
			return []byte(out), nil
		case cmd == hookPath && hook != nil:
			return hook(args...)
		case cmd == "grub2-editenv":
			return editenv(args...)
		case cmd == "mount" || cmd == "systemctl" && args[0] == "reboot":
			return nil, nil
		case cmd == "systemd-run" || cmd == "chcon":
			// systemd starts the boot assessment's tool copy; chcon labels it
			return nil, nil
		}
		return disk.run(cmd, args...)
	}
	mounter = sysmock.NewMounter()
	s, err = sys.NewSystem(sys.WithFS(tfs), sys.WithRunner(runner), sys.WithLogger(log.New(log.WithDiscardAll())),
		sys.WithMounter(mounter), sys.WithSyscall(&sysmock.Syscall{}))
	Expect(err).NotTo(HaveOccurred())
	m = func() *migrate.Manager {
		return migrate.New(s, cfg,
			migrate.WithClock(func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }),
			migrate.WithExecutable(func() (string, error) { return toolPath, nil }),
			migrate.WithSyncer(recordingSyncer{}),
			migrate.WithLookPath(func(name string) (string, error) {
				if slices.Contains(missing, name) {
					return "", exec.ErrNotFound
				}
				return "/usr/sbin/" + name, nil
			}))
	}
})
var _ = AfterEach(func() {
	cleanup()
})

// editenv is a grub2-editenv on the test filesystem: list, set (keeping the other variables) and unset.
func editenv(args ...string) ([]byte, error) {
	path := args[0]
	var lines []string
	if data, err := tfs.ReadFile(path); err == nil && len(data) > 0 {
		lines = strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	drop := func(key string) {
		lines = slices.DeleteFunc(lines, func(l string) bool { return strings.HasPrefix(l, key+"=") })
	}
	switch args[1] {
	case "list":
		if _, err := tfs.Stat(path); err != nil {
			return nil, err
		}
		return []byte(strings.Join(lines, "\n")), nil
	case "set":
		for _, kv := range args[2:] {
			key, _, _ := strings.Cut(kv, "=")
			drop(key)
			lines = append(lines, kv)
		}
	case "unset":
		for _, key := range args[2:] {
			drop(key)
		}
	}
	if err := vfs.MkdirAll(tfs, filepath.Dir(path), vfs.DirPerm); err != nil {
		return nil, err
	}
	return nil, tfs.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), vfs.FilePerm)
}

// grubVars reads a grubenv file of the test filesystem.
func grubVars(path string) map[string]string {
	vars := map[string]string{}
	data, _ := tfs.ReadFile(path)
	for line := range strings.SplitSeq(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			vars[k] = v
		}
	}
	return vars
}
