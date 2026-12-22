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
	"io/fs"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/migrate"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
)

const overlay = stateDir + "/overlay"

// envRunner records the environment each command runs with.
type envRunner struct {
	*sysmock.Runner
	env map[string][]string
}

func (r *envRunner) RunEnv(command string, env []string, args ...string) ([]byte, error) {
	r.env[command] = env
	return r.Runner.RunEnv(command, env, args...)
}

func read(path string) string {
	data, err := tfs.ReadFile(path)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return string(data)
}

func mode(path string) fs.FileMode {
	info, err := tfs.Lstat(path)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return info.Mode()
}

func repartitioned() {
	_, err := m().Repartition(false)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	runner.ClearCmds()
}

func prepare() *migrate.PrepareResult {
	res, err := m().Prepare()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return res
}

func description() *deployment.Deployment {
	d := &deployment.Deployment{}
	ExpectWithOffset(1, yaml.Unmarshal([]byte(read(stateDir+"/deployment.yaml")), d)).To(Succeed())
	return d
}

func volumePaths(d *deployment.Deployment) []string {
	var paths []string
	for _, v := range d.Disks[0].Partitions[1].RWVolumes {
		paths = append(paths, v.Path)
	}
	return paths
}

func installHook(content string) {
	write(hookPath, content)
	ExpectWithOffset(1, tfs.Chmod(hookPath, 0o755)).To(Succeed())
	cfg.PrepareHook = hookPath
}

var _ = Describe("Migration", Label("migrate"), func() {
	Describe("prepare", func() {
		It("writes the description, the overlay and the configuration script, and changes no disk", func() {
			repartitioned()
			res := prepare()
			Expect(changes()).To(BeEmpty())
			Expect(res.Overlay).To(Equal(overlay))
			Expect(res.MountUnits).To(Equal([]string{`var-lib-elemental\x2dmigrate-oem.mount`, "usr-local.mount"}))
			Expect(res.EnableUnits).To(Equal([]string{"sshd.service", "NetworkManager.service"}))

			d := description()
			Expect(d.Disks).To(HaveLen(1))
			Expect(d.Disks[0].Device).To(Equal("/dev/vda"))
			efi, system := d.Disks[0].Partitions[0], d.Disks[0].Partitions[1]
			Expect(efi.Role).To(Equal(deployment.EFI))
			Expect(efi.UUID).To(Equal("uuid-3-264192"))
			Expect(efi.Size).To(BeEquivalentTo(1024))
			Expect(efi.MountPoint).To(Equal("/boot"))
			Expect(system.Role).To(Equal(deployment.System))
			Expect(system.UUID).To(Equal("uuid-6-2361344"))
			Expect(system.Size).To(BeEquivalentTo(0))
			// /usr/local is COS_PERSISTENT, adopted: it is no volume of SYSTEM
			Expect(volumePaths(d)).To(Equal([]string{"/var", "/root", "/etc", "/opt", "/srv", "/home"}))
			Expect(read(stateDir + "/cmdline")).To(Equal("\n"))

			Expect(read(overlay + "/etc/hostname")).To(Equal("node1\n"))
			Expect(read(overlay + "/etc/machine-id")).To(Equal("0123456789abcdef0123456789abcdef\n"))
			Expect(mode(overlay + "/etc/machine-id").Perm()).To(Equal(fs.FileMode(0o444)))
			Expect(read(overlay + "/etc/ssh/ssh_host_ed25519_key")).To(Equal("private"))
			Expect(read(overlay + "/etc/ssh/ssh_host_ed25519_key.pub")).To(Equal("public"))
			Expect(exists(overlay + "/etc/ssh/sshd_config")).To(BeFalse())
			Expect(read(overlay + "/etc/NetworkManager/system-connections/eth0.nmconnection")).To(Equal("[connection]"))
			Expect(read(overlay + "/etc/hosts")).To(Equal("127.0.0.1 localhost"))

			unit := read(overlay + `/etc/systemd/system/var-lib-elemental\x2dmigrate-oem.mount`)
			Expect(unit).To(ContainSubstring("What=/dev/disk/by-partuuid/uuid-2-133120\nWhere=/var/lib/elemental-migrate/oem\nType=ext4\n"))
			Expect(tfs.Readlink(overlay + `/etc/systemd/system/local-fs.target.wants/var-lib-elemental\x2dmigrate-oem.mount`)).
				To(Equal(`../var-lib-elemental\x2dmigrate-oem.mount`))
			Expect(read(overlay + "/etc/systemd/system/usr-local.mount")).
				To(ContainSubstring("What=/dev/disk/by-partuuid/uuid-5-79955968\nWhere=/usr/local\nType=ext4\n"))
			Expect(tfs.Readlink(overlay + "/etc/systemd/system/local-fs.target.requires/usr-local.mount")).To(Equal("../usr-local.mount"))
			Expect(read(overlay + "/etc/elemental-migrate/fstab.add")).To(BeEmpty())
			// the boot assessment of the trial boot comes with the installation
			Expect(read(overlay + "/var/lib/elemental/boot-assessment/bin/elemental3ctl")).To(Equal("the running tool"))
			Expect(read(overlay + "/etc/systemd/system/elemental-boot-assessment.service")).
				To(ContainSubstring("ExecStart=/var/lib/elemental/boot-assessment/bin/elemental3ctl boot assess\n"))
			Expect(tfs.Readlink(overlay + "/etc/systemd/system/sysinit.target.wants/elemental-boot-assessment.service")).
				To(Equal("../elemental-boot-assessment.service"))

			script := read(stateDir + "/config.sh")
			Expect(mode(stateDir + "/config.sh").Perm()).To(Equal(fs.FileMode(0o755)))
			Expect(script).To(HavePrefix("#!/bin/sh\n"))
			Expect(script).To(ContainSubstring("mkdir -p /var/lib/elemental-migrate/oem /usr/local\n"))
			Expect(script).To(ContainSubstring("cat /etc/elemental-migrate/fstab.add >> /etc/fstab\n"))
			Expect(script).To(ContainSubstring("systemctl enable sshd.service NetworkManager.service\n"))
			Expect(script).To(ContainSubstring("for f in /etc/elemental-migrate/post-install.d/*; do\n"))
			Expect(script).To(HaveSuffix("grub2-editenv /boot/grubenv set timeout=3\n"))

			st := readState()
			Expect(st.Phase).To(Equal(migrate.PhasePrepared))
			Expect(st.Pending).To(BeEmpty())
			Expect(read(stateDir + "/manifest/old-unit-state.txt")).To(BeEmpty())
			Expect(exists(stateDir + "/manifest/old-enabled-units.txt")).To(BeTrue())
			Expect(status().Next).To(Equal(migrate.StepInstall))
		})
		It("carries what the configuration names", func() {
			write("/usr/local/.state/opt.bind/x", "")
			write("/usr/local/.state/var-lib-rancher.bind/x", "")
			write("/etc/systemd/system/agent.service", "[Service]")
			write("/etc/systemd/system/agent.service.d/10-x.conf", "[Service]")
			write("/etc/systemd/system/agent.env", "A=1")
			write("/etc/systemd/system/other.service", "[Service]")
			write("/etc/systemd/system/other.env", "B=1")
			write("/home/admin/.ssh/authorized_keys", "ssh-ed25519 AAAA")
			Expect(tfs.Chmod("/home/admin/.ssh/authorized_keys", 0o644)).To(Succeed())
			enabled = []string{"agent.service", "auditd.service"}
			disk.table = append(disk.table, &fakePart{num: 7, start: 205785088, size: 2048, name: "data", label: "DATA_DISK", fsType: "ext4"})
			disk.sync()
			cfg.PersistentBinds = []string{"/opt", "/var/lib/rancher", "/etc/missing"}
			cfg.AdoptPartitions = []migrate.AdoptedPartition{
				{Label: "DATA_DISK", MountPoint: "/var/lib/data"},
				{Label: "NOT_THERE", MountPoint: "/var/lib/none"},
			}
			cfg.CarryUnits = []string{"agent.service", "other.service", "absent.service"}
			cfg.CarryIfShipped = []string{"auditd.service", "chronyd.service"}
			cfg.IdentityFiles = []migrate.CarryFile{
				{From: "/home/admin/.ssh/authorized_keys", To: "/root/.ssh/authorized_keys", Mode: "0600"},
				{From: "/etc/not-there"},
			}
			cfg.RWVolumes = []deployment.RWVolume{{Path: "/oem"}, {Path: "/home", NoCopyOnWrite: true}}
			cfg.Cmdline = " console=tty1 enforcing=1 "
			cfg.BootMenuTimeout = 0
			repartitioned()
			res := prepare()

			Expect(res.Binds).To(Equal([]string{"/opt", "/var/lib/rancher"}))
			Expect(read(overlay + "/etc/elemental-migrate/fstab.add")).To(Equal(
				"/usr/local/.state/opt.bind /opt none bind,x-systemd.requires-mounts-for=/usr/local 0 0\n" +
					"/usr/local/.state/var-lib-rancher.bind /var/lib/rancher none bind,x-systemd.requires-mounts-for=/usr/local 0 0\n"))
			// /opt is bound from COS_PERSISTENT: no volume; a configured volume replaces the default one of its path
			Expect(volumePaths(description())).To(Equal([]string{"/var", "/root", "/etc", "/srv", "/oem", "/home"}))
			Expect(description().Disks[0].Partitions[1].RWVolumes[5].NoCopyOnWrite).To(BeTrue())
			Expect(read(stateDir + "/cmdline")).To(Equal("console=tty1 enforcing=1\n"))

			Expect(res.MountUnits).To(ContainElement("var-lib-data.mount"))
			Expect(read(overlay + "/etc/systemd/system/var-lib-data.mount")).To(ContainSubstring("What=/dev/disk/by-partuuid/uuid-7-205785088\n"))
			Expect(exists(overlay + "/etc/systemd/system/local-fs.target.requires/var-lib-data.mount")).To(BeTrue())
			Expect(exists(overlay + "/etc/systemd/system/var-lib-none.mount")).To(BeFalse())

			Expect(read(overlay + "/etc/systemd/system/agent.service")).To(Equal("[Service]"))
			Expect(read(overlay + "/etc/systemd/system/agent.service.d/10-x.conf")).To(Equal("[Service]"))
			Expect(read(overlay + "/etc/systemd/system/agent.env")).To(Equal("A=1"))
			Expect(read(overlay + "/etc/systemd/system/other.env")).To(Equal("B=1"))
			Expect(res.EnableUnits).To(Equal([]string{"sshd.service", "NetworkManager.service", "agent.service"}))
			Expect(read(stateDir + "/manifest/old-unit-state.txt")).To(Equal(
				"agent.service enabled\nother.service not-enabled\nabsent.service absent\n"))
			Expect(res.IfShipped).To(Equal([]string{"auditd.service"}))

			Expect(read(overlay + "/root/.ssh/authorized_keys")).To(Equal("ssh-ed25519 AAAA"))
			Expect(mode(overlay + "/root/.ssh/authorized_keys").Perm()).To(Equal(fs.FileMode(0o600)))

			script := read(stateDir + "/config.sh")
			Expect(script).To(ContainSubstring("mkdir -p /var/lib/elemental-migrate/oem /usr/local /var/lib/data /opt /var/lib/rancher\n"))
			Expect(script).To(ContainSubstring("systemctl enable sshd.service NetworkManager.service agent.service\n"))
			Expect(script).To(ContainSubstring("if [ -f /usr/lib/systemd/system/auditd.service ] || [ -f /etc/systemd/system/auditd.service ]; " +
				"then systemctl enable auditd.service; fi\n"))
			Expect(script).NotTo(ContainSubstring("chronyd"))
			Expect(script).NotTo(ContainSubstring("grub2-editenv"))
		})
		It("writes the same modes whatever the caller's umask", func() {
			// L38: under sudo's umask 027 the overlay's files were 640 and its directories 750
			old := syscall.Umask(0o027)
			defer syscall.Umask(old)
			migrate.SetUmask()
			write("/etc/systemd/system/agent.service.d/env.conf", "[Service]")
			cfg.CarryUnits = []string{"agent.service"}
			repartitioned()
			prepare()
			for path, want := range map[string]fs.FileMode{
				stateDir:                      0o755,
				stateFile:                     0o644,
				stateDir + "/manifest":        0o755,
				stateDir + "/deployment.yaml": 0o644,
				stateDir + "/config.sh":       0o755,
				overlay:                       0o755,
				overlay + "/etc":              0o755,
				overlay + "/etc/hostname":     0o644,
				overlay + "/etc/systemd/system/agent.service.d":                   0o755,
				overlay + "/etc/systemd/system/usr-local.mount":                   0o644,
				overlay + "/etc/systemd/system/elemental-boot-assessment.service": 0o644,
				overlay + "/etc/elemental-migrate/fstab.add":                      0o644,
				overlay + "/var/lib/elemental/boot-assessment/bin":                0o755,
				overlay + "/var/lib/elemental/boot-assessment/bin/elemental3ctl":  0o755,
			} {
				Expect(mode(path).Perm()).To(Equal(want), path)
			}
		})
		It("carries the drop-ins and the environment file of a unit whose unit file is not there, without enabling it", func() {
			// L38: rancher-system-agent.service.d/env.conf on a node where Rancher had not installed the unit yet
			write("/etc/systemd/system/agent.service.d/env.conf", "[Service]\nEnvironment=PATH=/opt/rke2/bin")
			write("/etc/systemd/system/agent.env", "A=1")
			write("/etc/systemd/system/vendor.service.d/10-x.conf", "[Service]")
			// the unit's .wants and .requires directories are the enablement of other units: not carried
			write("/etc/systemd/system/agent.service.wants/helper.service", "")
			write("/etc/systemd/system/agent.service.requires/helper.service", "")
			enabled = []string{"agent.service", "vendor.service"}
			cfg.CarryUnits = []string{"agent.service", "vendor.service", "absent.service"}
			repartitioned()
			res := prepare()

			Expect(read(overlay + "/etc/systemd/system/agent.service.d/env.conf")).To(Equal("[Service]\nEnvironment=PATH=/opt/rke2/bin"))
			Expect(read(overlay + "/etc/systemd/system/agent.env")).To(Equal("A=1"))
			Expect(read(overlay + "/etc/systemd/system/vendor.service.d/10-x.conf")).To(Equal("[Service]"))
			Expect(exists(overlay + "/etc/systemd/system/agent.service")).To(BeFalse())
			Expect(exists(overlay + "/etc/systemd/system/agent.service.wants")).To(BeFalse())
			Expect(exists(overlay + "/etc/systemd/system/agent.service.requires")).To(BeFalse())
			Expect(exists(overlay + "/etc/systemd/system/absent.service.d")).To(BeFalse())
			// no unit file to enable on the new system
			Expect(res.EnableUnits).To(Equal([]string{"sshd.service", "NetworkManager.service"}))
			Expect(read(stateDir + "/manifest/old-unit-state.txt")).To(Equal(
				"agent.service absent; carried: agent.service.d agent.env\n" +
					"vendor.service absent; carried: vendor.service.d\n" +
					"absent.service absent\n"))
		})
		DescribeTable("refuses, writing nothing, when it cannot run",
			func(setup func(), msg string) {
				setup()
				_, err := m().Prepare()
				Expect(err).To(MatchError(ContainSubstring(msg)))
				Expect(exists(overlay)).To(BeFalse())
				Expect(changes()).To(BeEmpty())
			},
			Entry("before repartition", func() {}, "the migration is in phase none: prepare runs after repartition"),
			Entry("after install", func() { write(stateFile, `{"phase":"installed"}`) }, "the migration is in phase installed"),
			Entry("while a repartition is pending", func() { write(stateFile, `{"phase":"none","pending":"repartition"}`) },
				"the sub-step repartition did not finish; run it first"),
			Entry("on the new system", func() { repartitioned(); write("/proc/cmdline", e3Cmdline) }, "this host is elemental3"),
			Entry("when SYSTEM is mounted", func() { repartitioned(); disk.byPath("/dev/vda6").mounts = []string{"/mnt"} }, "is mounted"),
			Entry("when the script converted the host", func() {
				cfg.LegacyStateFile = legacyFile
				write(legacyFile, "phase=confirmed\n")
			}, "the earlier migration script left this host in phase confirmed"),
		)
		DescribeTable("fails with the phase unchanged and the cause recorded, and runs again",
			func(setup func(), msg string) {
				repartitioned()
				setup()
				_, err := m().Prepare()
				Expect(err).To(MatchError(ContainSubstring(msg)))
				Expect(changes()).To(BeEmpty())
				st := status()
				Expect(st.Phase).To(Equal(migrate.PhaseRepartitioned))
				Expect(st.Pending).To(Equal(migrate.StepPrepare))
				Expect(st.Next).To(Equal(migrate.StepPrepare))
				Expect(st.Cause).To(HavePrefix("the sub-step prepare failed on 2026-12-21T10:00:00Z: "))
				Expect(st.Cause).To(ContainSubstring(msg))
				cfg.AdoptPartitions, cfg.IdentityFiles, cfg.PrepareHook = nil, nil, ""
				prepare()
				Expect(status().Phase).To(Equal(migrate.PhasePrepared))
				Expect(status().Cause).To(BeEmpty())
			},
			Entry("a required partition is missing", func() {
				cfg.AdoptPartitions = []migrate.AdoptedPartition{{Label: "DATA_DISK", MountPoint: "/data", Required: true}}
			}, "the partition labelled DATA_DISK, which the new system must mount at /data, was not found"),
			Entry("a required identity file is missing", func() {
				cfg.IdentityFiles = []migrate.CarryFile{{From: "/etc/key", Required: true}}
			}, "the identity file '/etc/key' does not exist"),
			Entry("the units of the old system cannot be listed", func() {
				disk.fail["systemctl list-unit-files"] = fmt.Errorf("exit status 1")
			}, "systemctl list-unit-files"),
			Entry("the hook fails", func() {
				installHook("#!/bin/sh\nexit 3\n")
				hook = func(_ ...string) ([]byte, error) {
					return []byte("staging the extension\nno space left\n"), fmt.Errorf("exit status 3")
				}
			}, "the prepare hook '"+hookPath+"' failed: exit status 3: no space left"),
			Entry("the hook does not exist", func() { cfg.PrepareHook = hookPath }, "the prepare hook '"+hookPath+"' cannot be run"),
			Entry("the hook is not executable", func() {
				installHook("#!/bin/sh\n")
				Expect(tfs.Chmod(hookPath, 0o644)).To(Succeed())
			}, "is not an executable file"),
		)
		It("writes everything again after an interruption, dropping what the last attempt left", func() {
			repartitioned()
			prepare()
			write(stateFile, `{"phase":"repartitioned","pending":"prepare","updated":"2026-12-21T09:00:00Z"}`)
			write(overlay+"/etc/stale", "from the interrupted attempt")
			Expect(status().Cause).To(Equal("the sub-step prepare started on 2026-12-21T09:00:00Z and did not finish; run it again"))
			prepare()
			Expect(exists(overlay + "/etc/stale")).To(BeFalse())
			Expect(exists(overlay + "/etc/hostname")).To(BeTrue())
			Expect(readState().Phase).To(Equal(migrate.PhasePrepared))
		})
		It("runs again once prepared", func() {
			repartitioned()
			prepare()
			write(overlay+"/etc/stale", "")
			prepare()
			Expect(exists(overlay + "/etc/stale")).To(BeFalse())
		})
		Describe("hook", func() {
			var er *envRunner
			var hm func() *migrate.Manager
			BeforeEach(func() {
				er = &envRunner{Runner: runner, env: map[string][]string{}}
				hs, err := sys.NewSystem(sys.WithFS(tfs), sys.WithRunner(er), sys.WithLogger(log.New(log.WithDiscardAll())),
					sys.WithMounter(sysmock.NewMounter()), sys.WithSyscall(&sysmock.Syscall{}))
				Expect(err).NotTo(HaveOccurred())
				hm = func() *migrate.Manager {
					return migrate.New(hs, cfg, migrate.WithClock(func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }),
						migrate.WithExecutable(func() (string, error) { return toolPath, nil }),
						migrate.WithLookPath(func(name string) (string, error) { return "/usr/sbin/" + name, nil }))
				}
			})
			It("is run with the overlay and the old root, after the generic overlay, and may add to it", func() {
				installHook("#!/bin/sh\n")
				var sawHostname bool
				hook = func(args ...string) ([]byte, error) {
					Expect(args).To(Equal([]string{overlay, "/"}))
					sawHostname = exists(args[0] + "/etc/hostname")
					write(args[0]+"/etc/elemental-migrate/post-install.d/50-integrator", "#!/bin/sh\n")
					write(args[0]+"/var/lib/extensions/ext.raw", "ext")
					write(stateDir+"/cmdline", "console=tty1 enforcing=1\n")
					return []byte("integrator: done\n"), nil
				}
				repartitioned()
				res, err := hm().Prepare()
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Hook).To(Equal(hookPath))
				Expect(sawHostname).To(BeTrue())
				Expect(runner.GetCmds()).To(ContainElement([]string{hookPath, overlay, "/"}))
				env := er.env[hookPath]
				Expect(env).To(ContainElements(
					"ELEMENTAL_MIGRATE_OVERLAY="+overlay,
					"ELEMENTAL_MIGRATE_OLD_ROOT=/",
					"ELEMENTAL_MIGRATE_STATE_DIR="+stateDir,
					"ELEMENTAL_MIGRATE_DESCRIPTION="+stateDir+"/deployment.yaml",
					"ELEMENTAL_MIGRATE_CMDLINE_FILE="+stateDir+"/cmdline",
					"ELEMENTAL_MIGRATE_POST_INSTALL_DIR="+overlay+"/etc/elemental-migrate/post-install.d",
					"ELEMENTAL_MIGRATE_DISK=/dev/vda",
				))
				// the hook's own environment variables come first; PATH and the others of the caller follow
				Expect(slices.IndexFunc(env, func(e string) bool { return strings.HasPrefix(e, "PATH=") })).To(BeNumerically(">", 6))
				Expect(exists(overlay + "/etc/elemental-migrate/post-install.d/50-integrator")).To(BeTrue())
				Expect(read(stateDir + "/cmdline")).To(Equal("console=tty1 enforcing=1\n"))
				Expect(readState().Phase).To(Equal(migrate.PhasePrepared))
			})
			It("is not run when none is configured", func() {
				repartitioned()
				_, err := hm().Prepare()
				Expect(err).NotTo(HaveOccurred())
				Expect(er.env).NotTo(HaveKey(hookPath))
			})
		})
		DescribeTable("names mount units as systemd-escape --path does",
			func(path, unit string) {
				cfg.OEMMountPoint = path
				repartitioned()
				Expect(prepare().MountUnits[0]).To(Equal(unit + ".mount"))
			},
			Entry("plain", "/oem", "oem"),
			Entry("dashes", "/var/lib/e3m/oem-x", `var-lib-e3m-oem\x2dx`),
			Entry("a leading dot", "/var/.hidden/x", `var-\x2ehidden-x`),
			Entry("other characters", "/var/a+b@c", `var-a\x2bb\x40c`),
		)
	})
	Describe("configuration of prepare", func() {
		DescribeTable("refuses settings prepare cannot work with",
			func(yamlText, msg string) {
				write("/etc/migrate.yaml", yamlText)
				_, err := migrate.LoadConfig(tfs, "/etc/migrate.yaml")
				Expect(err).To(MatchError(ContainSubstring(msg)))
			},
			Entry("a relative mount point", "oemMountPoint: var/oem", "oemMountPoint 'var/oem' must be a clean absolute path"),
			Entry("a mount point with a space", "adoptPartitions: [{label: X, mountPoint: '/a b'}]", "must be a clean absolute path"),
			Entry("a mount point used twice", "adoptPartitions: [{label: X, mountPoint: /usr/local}]", "'/usr/local' is mounted twice"),
			Entry("a label with a quote", `adoptPartitions: [{label: "X'", mountPoint: /x}]`, "the label"),
			Entry("a bind with dots", "persistentBinds: [/var/../etc]", "must be a clean absolute path"),
			Entry("a unit with a space", "carryUnits: ['a b.service']", "carryUnits: 'a b.service' is not a unit name"),
			Entry("a unit without a type", "enableUnits: [sshd]", "enableUnits: 'sshd' is not a unit name"),
			Entry("a mode that is not octal", "identityFiles: [{from: /a, mode: '0699'}]", "is not an octal number"),
			Entry("a relative hook", "prepareHook: hook.sh", "must be an absolute path"),
		)
		It("reads every key of prepare", func() {
			write("/etc/migrate.yaml", `
oemMountPoint: /var/lib/e3m/oem
adoptPartitions: [{label: DATA_DISK, mountPoint: /var/lib/data, required: true}]
persistentBinds: [/opt, /etc/rancher]
carryUnits: [agent.service]
carryIfShipped: [auditd.service]
enableUnits: [sshd.service]
identityFiles: [{from: /home/admin/.ssh/authorized_keys, to: /root/.ssh/authorized_keys, mode: "0600", required: true}]
cmdline: console=tty1
rwVolumes: [{path: /oem}]
bootMenuTimeout: 5
prepareHook: /usr/share/integrator/hook
`)
			c, err := migrate.LoadConfig(tfs, "/etc/migrate.yaml")
			Expect(err).NotTo(HaveOccurred())
			Expect(c.OEMMountPoint).To(Equal("/var/lib/e3m/oem"))
			Expect(c.AdoptPartitions).To(Equal([]migrate.AdoptedPartition{{Label: "DATA_DISK", MountPoint: "/var/lib/data", Required: true}}))
			Expect(c.PersistentBinds).To(Equal([]string{"/opt", "/etc/rancher"}))
			Expect(c.IdentityFiles[0]).To(Equal(migrate.CarryFile{From: "/home/admin/.ssh/authorized_keys", To: "/root/.ssh/authorized_keys",
				Mode: "0600", Required: true}))
			Expect(c.RWVolumes).To(Equal([]deployment.RWVolume{{Path: "/oem"}}))
			Expect(c.BootMenuTimeout).To(BeEquivalentTo(5))
			Expect(c.PrepareHook).To(Equal("/usr/share/integrator/hook"))
			Expect(c.EnableUnits).To(Equal([]string{"sshd.service"}))
			// the defaults of the keys not given stay
			Expect(c.StateDir).To(Equal(migrate.DefaultStateDir))
		})
	})
})
