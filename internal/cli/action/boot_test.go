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

package action_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/urfave/cli/v3"

	"github.com/suse/elemental/v3/internal/cli/action"
	"github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("Boot actions", Label("boot"), func() {
	var s *sys.System
	var tfs vfs.FS
	var cleanup func()
	var cliCmd *cli.Command
	var out *bytes.Buffer
	var d *deployment.Deployment

	BeforeEach(func() {
		var err error
		cmd.BootArgs = cmd.BootFlags{}
		out = &bytes.Buffer{}
		tfs, cleanup, err = sysmock.TestFS(map[string]string{
			"/proc/cmdline":                   "root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/3/snapshot",
			"/proc/sys/kernel/random/boot_id": "boot-a",
			"/boot/grubenv":                   "entries=active 3",
			"/boot/loader/entries/active":     "cmdline=root=LABEL=SYSTEM rootflags=subvol=@/.snapshots/3/snapshot",
		})
		Expect(err).NotTo(HaveOccurred())
		runner := sysmock.NewRunner()
		runner.SideEffect = func(command string, args ...string) ([]byte, error) {
			if command == "grub2-editenv" && args[1] == "list" {
				return tfs.ReadFile(args[0])
			}
			return nil, fmt.Errorf("unexpected command %s", command)
		}
		s, err = sys.NewSystem(sys.WithFS(tfs), sys.WithRunner(runner), sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).NotTo(HaveOccurred())
		d = deployment.DefaultDeployment()
		d.BootConfig.Bootloader = "grub"
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())
		cliCmd = &cli.Command{Metadata: map[string]any{"system": s}, Writer: out}
	})
	AfterEach(func() {
		cleanup()
	})

	It("fails if no sys.System instance is in metadata", func() {
		cliCmd.Metadata["system"] = nil
		Expect(action.BootStatus(context.Background(), cliCmd)).NotTo(Succeed())
	})
	It("fails if the deployment file does not exist", func() {
		Expect(tfs.RemoveAll("/etc/elemental")).To(Succeed())
		Expect(action.BootStatus(context.Background(), cliCmd)).To(MatchError("deployment not found"))
	})
	It("fails if the boot loader cannot boot a snapshot on trial", func() {
		d.BootConfig.Bootloader = "none"
		Expect(d.WriteDeploymentFile(s, "/")).To(Succeed())
		Expect(action.BootStatus(context.Background(), cliCmd)).To(MatchError(ContainSubstring("cannot boot a snapshot on trial")))
	})
	It("prints the status as one JSON object", func() {
		Expect(action.BootStatus(context.Background(), cliCmd)).To(Succeed())
		status := map[string]any{}
		Expect(json.Unmarshal(out.Bytes(), &status)).To(Succeed())
		Expect(status).To(HaveKeyWithValue("state", "none"))
		Expect(status).To(HaveKeyWithValue("bootedSnapshot", BeNumerically("==", 3)))
		Expect(status).To(HaveKey("bootEntries"))
	})
	It("prints only the cause when asked to", func() {
		cmd.BootArgs.Cause = true
		Expect(action.BootStatus(context.Background(), cliCmd)).To(Succeed())
		Expect(out.String()).To(Equal("\n"))
	})
	It("has nothing to confirm, roll back or assess without a trial", func() {
		Expect(action.BootConfirm(context.Background(), cliCmd)).To(MatchError(ContainSubstring("no trial to confirm")))
		Expect(action.BootRollback(context.Background(), cliCmd)).To(MatchError(ContainSubstring("no trial was armed")))
		Expect(action.BootAssess(context.Background(), cliCmd)).To(Succeed())
	})
})
