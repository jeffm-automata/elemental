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
	"fmt"
	"slices"
	"strings"
)

// Modes of a check: the first migration of an Elemental 1 disk, a retry after the partitions were made, or a
// system that already runs Elemental 3.
const (
	ModeFirst     = "first"
	ModeRetry     = "retry"
	ModeConverted = "converted"
)

// Results of one check.
const (
	ResultPass = "pass"
	ResultFail = "fail"
	ResultInfo = "info"
)

const sectorsPerMiB = 2048 // 512-byte logical sectors; other sizes are refused

// Check is one precondition and its verdict.
type Check struct {
	ID      string `json:"id"`
	Result  string `json:"result"`
	Message string `json:"message"`
}

// Plan is where the new partitions go. Sectors are 512-byte logical sectors.
type Plan struct {
	Disk            string `json:"disk"`
	RecoveryPath    string `json:"recoveryPath"`
	RecoveryNumber  uint64 `json:"recoveryNumber"`
	RecoveryStart   uint64 `json:"recoveryStart"`
	RecoverySectors uint64 `json:"recoverySectors"`
	EFIStart        uint64 `json:"efiStart"`
	EFIEnd          uint64 `json:"efiEnd"`
	SystemNumber    uint64 `json:"systemNumber"`
	SystemStart     uint64 `json:"systemStart"`
	SystemEnd       uint64 `json:"systemEnd"`
}

// EFIMiB and SystemMiB are the sizes of the planned partitions.
func (p Plan) EFIMiB() uint64    { return (p.EFIEnd - p.EFIStart + 1) / sectorsPerMiB }
func (p Plan) SystemMiB() uint64 { return (p.SystemEnd - p.SystemStart + 1) / sectorsPerMiB }

// Report is the verdict of all checks. Pass is true only when no check failed.
type Report struct {
	Pass   bool    `json:"pass"`
	Mode   string  `json:"mode"`
	Checks []Check `json:"checks"`
	Plan   *Plan   `json:"plan,omitempty"`
	Facts  *Facts  `json:"facts"`
}

// Failures returns the messages of the failed checks.
func (r *Report) Failures() []string {
	var out []string
	for _, c := range r.Checks {
		if c.Result == ResultFail {
			out = append(out, c.Message)
		}
	}
	return out
}

type checker struct{ r *Report }

// add records a check: pass is its message when ok holds, fail when it does not.
func (c checker) add(id string, ok bool, pass, fail string) {
	res, msg := ResultPass, pass
	if !ok {
		res, msg = ResultFail, fail
		c.r.Pass = false
	}
	c.r.Checks = append(c.r.Checks, Check{ID: id, Result: res, Message: msg})
}

func (c checker) info(id, msg string) {
	c.r.Checks = append(c.r.Checks, Check{ID: id, Result: ResultInfo, Message: msg})
}

// Evaluate judges the facts. It changes nothing and needs nothing but the facts and the configuration, so a
// caller can judge facts gathered elsewhere.
func Evaluate(f *Facts, cfg Config) *Report {
	r := &Report{Pass: true, Facts: f}
	c := checker{r: r}

	switch {
	case f.HostKind == HostElemental3:
		r.Mode = ModeConverted
		c.add("host", false, "", "this host runs Elemental 3 already: there is nothing to migrate")
		return r
	case f.EFI != nil || f.System != nil:
		r.Mode = ModeRetry
		evalRetry(c, f, cfg)
	default:
		r.Mode = ModeFirst
		evalFirst(c, f, cfg)
	}

	c.add("oem-persistent", f.OEM != nil && f.Persistent != nil,
		fmt.Sprintf("%s and %s present", LabelOEM, LabelPersistent),
		fmt.Sprintf("%s or %s not found", LabelOEM, LabelPersistent))
	c.add("tools", len(f.ToolsMissing) == 0, "every required tool is on the host",
		"tools missing on the host: "+strings.Join(f.ToolsMissing, " "))
	for _, u := range cfg.RefuseEnabledUnits {
		reason := u.Reason
		if reason == "" {
			reason = "the migration does not carry its configuration"
		}
		c.add("unit:"+u.Unit, !slices.Contains(f.EnabledUnits, u.Unit), u.Unit+" is not enabled",
			fmt.Sprintf("%s is enabled: %s", u.Unit, reason))
	}
	evalESP(c, cfg)
	switch f.SecureBoot {
	case SecureBootEnabled:
		c.info("secure-boot", "Secure Boot is enabled: the old boot loader starts the new one through its shim (chainload)")
	case SecureBootDisabled:
		c.info("secure-boot", "Secure Boot is disabled")
	default:
		c.info("secure-boot", "the Secure Boot state is unknown")
	}
	if r.Pass && r.Mode == ModeFirst {
		r.Plan = PlanLayout(f, cfg)
	}
	return r
}

func evalRetry(c checker, f *Facts, cfg Config) {
	c.add("efi-system", f.EFI != nil && f.System != nil,
		fmt.Sprintf("%s and %s present (made by an earlier repartition)", LabelEFI, LabelSystem),
		fmt.Sprintf("%s/%s not found, nothing to reformat", LabelEFI, LabelSystem))
	if f.EFI != nil {
		c.add("efi-unmounted", !f.EFI.Mounted(), f.EFI.Path+" is not mounted", f.EFI.Path+" is mounted")
		if f.EFI.Sectors > 0 {
			msg := fmt.Sprintf("%s has %d MiB; %d MiB wanted", f.EFI.Path, f.EFI.Sectors/sectorsPerMiB, cfg.ESPSizeMiB)
			c.add("efi-size", f.EFI.Sectors/sectorsPerMiB >= uint64(cfg.ESPSizeMiB), msg, msg)
		}
	}
	if f.System != nil {
		c.add("system-unmounted", !f.System.Mounted(), f.System.Path+" is not mounted", f.System.Path+" is mounted")
	}
}

func evalFirst(c checker, f *Facts, cfg Config) {
	c.add("host", f.HostKind == HostElemental1, "this host runs Elemental 1",
		"cannot tell the OS of this host from its kernel command line")
	c.add("uefi", f.EFIBooted, "booted in UEFI mode", "not booted in UEFI mode")
	if f.Recovery == nil || f.State == nil {
		c.add("layout", false, "", fmt.Sprintf("%s or %s not found", LabelRecovery, LabelState))
		return
	}
	rec, st := f.Recovery, f.State
	c.add("same-disk", rec.Disk == st.Disk,
		fmt.Sprintf("%s and %s are on the same disk", LabelRecovery, LabelState),
		fmt.Sprintf("%s and %s are on different disks", LabelRecovery, LabelState))
	c.add("gpt", rec.PTType == "gpt", rec.Disk+" has a GPT partition table", rec.Disk+" is not GPT")
	c.add("sector-size", f.LogicalBlockSize == 512, "512-byte logical sectors",
		fmt.Sprintf("only 512-byte logical sectors handled (%d)", f.LogicalBlockSize))
	c.add("recovery-unmounted", !rec.Mounted(), LabelRecovery+" is not mounted", LabelRecovery+" is mounted")
	c.add("not-recovery", !f.BootedRecovery, "not booted from the recovery image", "booted from the recovery image")
	if rec.Start == 0 || rec.Sectors == 0 || st.Start == 0 {
		c.add("geometry", false, "", fmt.Sprintf("partition start/size of %s or %s unreadable", LabelRecovery, LabelState))
		return
	}
	c.add("adjacent", rec.Start+rec.Sectors == st.Start,
		fmt.Sprintf("%s directly follows %s", LabelState, LabelRecovery),
		fmt.Sprintf("%s does not directly follow %s", LabelState, LabelRecovery))
	need := uint64(cfg.ESPSizeMiB+cfg.MinSystemMiB) * sectorsPerMiB
	msg := fmt.Sprintf("%s has %d MiB; EFI (%d MiB) and SYSTEM (at least %d MiB) need %d MiB",
		LabelRecovery, rec.Sectors/sectorsPerMiB, cfg.ESPSizeMiB, cfg.MinSystemMiB, need/sectorsPerMiB)
	c.add("recovery-size", rec.Sectors >= need, msg, msg)
}

// evalESP checks that the planned ESP holds the boot files the tool keeps per snapshot for at least MinBootSets
// snapshots.
func evalESP(c checker, cfg Config) {
	if cfg.BootSetMiB == 0 || cfg.MinBootSets == 0 {
		c.info("esp-space", "the ESP space for boot files is not checked (no boot set size configured)")
		return
	}
	var sets uint
	if cfg.ESPSizeMiB > espFixedMiB {
		sets = (cfg.ESPSizeMiB - espFixedMiB) / cfg.BootSetMiB
	}
	msg := fmt.Sprintf("an ESP of %d MiB holds %d sets of kernel and initrd of %d MiB (%d MiB fixed and spare); %d needed",
		cfg.ESPSizeMiB, sets, cfg.BootSetMiB, espFixedMiB, cfg.MinBootSets)
	c.add("esp-space", sets >= cfg.MinBootSets, msg, msg)
}

// PlanLayout returns where EFI and SYSTEM go: EFI at the start of COS_RECOVERY, SYSTEM in the rest of it, with
// the next free partition number. It expects facts that passed the checks of a first migration.
func PlanLayout(f *Facts, cfg Config) *Plan {
	rec := f.Recovery
	p := &Plan{
		Disk: rec.Disk, RecoveryPath: rec.Path, RecoveryNumber: rec.Number,
		RecoveryStart: rec.Start, RecoverySectors: rec.Sectors,
	}
	p.EFIStart = rec.Start
	p.EFIEnd = rec.Start + uint64(cfg.ESPSizeMiB)*sectorsPerMiB - 1
	p.SystemStart = p.EFIEnd + 1
	p.SystemEnd = rec.Start + rec.Sectors - 1
	var highest uint64
	for _, n := range f.DiskPartitions {
		highest = max(highest, n)
	}
	p.SystemNumber = highest + 1
	return p
}
