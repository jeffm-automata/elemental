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
	_ "embed"
	"fmt"
	"path/filepath"

	"github.com/suse/elemental/v3/internal/butane"
	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/template"
)

const (
	growSystemUnitName   = "elemental-grow-system.service"
	growSystemScriptName = "grow-system.sh"
)

var (
	//go:embed templates/elemental-grow-system.service.tpl
	growSystemUnitTpl string

	//go:embed templates/grow-system.sh
	growSystemScript string
)

// configurePreinstalled adds what a preinstalled disk image needs at boot and installer media
// does not: the installer sizes the system partition to the disk it installs to, a preinstalled
// image was sized at build time.
func configurePreinstalled(butaneCfg *butane.Config) error {
	script := filepath.Join("/", image.ElementalPath(), growSystemScriptName)

	values := struct {
		Script string
	}{
		Script: script,
	}

	unit, err := template.Parse(growSystemUnitName, growSystemUnitTpl, &values)
	if err != nil {
		return fmt.Errorf("parsing %s unit template: %w", growSystemUnitName, err)
	}

	butaneCfg.AddFileInline(script, &growSystemScript, 0o744)
	butaneCfg.AddSystemdUnit(growSystemUnitName, unit, true)
	return nil
}
