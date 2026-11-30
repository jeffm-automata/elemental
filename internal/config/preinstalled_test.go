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

package config

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/butane"
)

var _ = Describe("Preinstalled image configuration", func() {
	It("adds the service growing the system partition and the script it runs", func() {
		var cfg butane.Config

		Expect(configurePreinstalled(&cfg)).To(Succeed())

		Expect(cfg.Systemd.Units).To(HaveLen(1))
		unit := cfg.Systemd.Units[0]
		Expect(unit.Name).To(Equal("elemental-grow-system.service"))
		Expect(*unit.Enabled).To(BeTrue())
		Expect(*unit.Contents).To(ContainSubstring(`ExecStart=/bin/sh "/var/lib/elemental/grow-system.sh"`))
		Expect(*unit.Contents).To(ContainSubstring("Before=k8s-config-installer.service"))

		Expect(cfg.Storage.Files).To(HaveLen(1))
		script := cfg.Storage.Files[0]
		Expect(script.Path).To(Equal("/var/lib/elemental/grow-system.sh"))
		Expect(*script.Contents.Inline).To(ContainSubstring("systemd-repart --dry-run=no"))
		Expect(*script.Contents.Inline).To(ContainSubstring(`systemd-growfs "${rw:-/}"`))
	})
})
