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

package bootassessment

import (
	"fmt"
	"path/filepath"
)

const (
	// UnitName is the systemd unit that assesses each boot while a trial is pending.
	UnitName = "elemental-boot-assessment.service"

	unitDir   = "/etc/systemd/system"
	wantsDir  = "sysinit.target.wants"
	unitTempl = `# Written by elemental3ctl upgrade --trial. It does nothing unless a trial is pending.
[Unit]
Description=Elemental boot assessment of a trial boot
DefaultDependencies=no
After=local-fs.target
IgnoreOnIsolate=yes
ConditionPathExists=%[1]s

[Service]
Type=simple
ExecStart=%[1]s boot assess

[Install]
WantedBy=sysinit.target
`
)

// unitText returns the unit that runs the tool copy at binary.
func unitText(binary string) string {
	return fmt.Sprintf(unitTempl, binary)
}

// unitPaths returns where the unit and its enablement go below root.
func unitPaths(root string) (unit, link string) {
	unit = filepath.Join(root, unitDir, UnitName)
	link = filepath.Join(root, unitDir, wantsDir, UnitName)
	return unit, link
}
