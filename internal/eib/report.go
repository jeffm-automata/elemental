/*
Copyright © 2026 SUSE LLC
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

package eib

import (
	"fmt"
	"io"
	"strings"
)

// FieldResult is one row of the report: a rule, and whether the converted definition or directory used it.
type FieldResult struct {
	Rule    `yaml:",inline"`
	Present bool `yaml:"present"`
}

// Finding is something the conversion did or dropped for one value of the definition or one file.
type Finding struct {
	Field   string `yaml:"field"`
	Status  Status `yaml:"status"`
	Message string `yaml:"message"`
}

// Report says what the conversion did with every EIB field and directory. It never holds a password, key or
// registration code: only field names.
type Report struct {
	Definition string `yaml:"definition"`
	APIVersion string `yaml:"apiVersion"`
	Release    string `yaml:"release"`
	ConfigDir  string `yaml:"configDir"`
	// BuildCommand is the elemental3 customize command that builds the image EIB would have built.
	BuildCommand []string `yaml:"buildCommand"`
	// Fields lists every EIB field and directory (Rules), then the fields of the definition that EIB does not know.
	Fields   []FieldResult `yaml:"fields"`
	Findings []Finding     `yaml:"findings,omitempty"`
}

func (r *Report) addFinding(field string, status Status, message string) {
	r.Findings = append(r.Findings, Finding{Field: field, Status: status, Message: message})
}

// markPresent records that a field or directory was used. A field EIB does not know is added as unsupported.
func (r *Report) markPresent(field string) {
	for i := range r.Fields {
		if r.Fields[i].Field == field {
			r.Fields[i].Present = true
			return
		}
	}
	r.Fields = append(r.Fields, FieldResult{
		Rule:    Rule{Field: field, Status: Unsupported, Note: "Not a field of the EIB image definition schema 1.3. " + noteNotCopied},
		Present: true,
	})
}

// UnsupportedUsed returns the used fields and directories that were not carried over, and the findings that
// dropped a value or a file.
func (r *Report) UnsupportedUsed() []string {
	var out []string
	for _, f := range r.Fields {
		if f.Present && f.Status == Unsupported {
			out = append(out, f.Field)
		}
	}
	for _, f := range r.Findings {
		if f.Status == Unsupported {
			out = append(out, fmt.Sprintf("%s: %s", f.Field, f.Message))
		}
	}
	return out
}

// WriteSummary writes the used fields by status, the findings and the build command, for a person.
func (r *Report) WriteSummary(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Converted %s (EIB apiVersion %s) into %s\n", r.Definition, r.APIVersion, r.ConfigDir)
	for _, status := range []Status{Mapped, Changed, Unsupported} {
		var rows []FieldResult
		for _, f := range r.Fields {
			if f.Present && f.Status == status {
				rows = append(rows, f)
			}
		}
		fmt.Fprintf(&b, "\n%s (%d):\n", status, len(rows))
		for _, f := range rows {
			line := "  " + f.Field
			if f.Target != "" {
				line += " -> " + f.Target
			}
			if f.Status != Mapped && f.Note != "" {
				line += ": " + f.Note
			}
			b.WriteString(line + "\n")
		}
	}
	if len(r.Findings) > 0 {
		b.WriteString("\nfindings:\n")
		for _, f := range r.Findings {
			fmt.Fprintf(&b, "  [%s] %s: %s\n", f.Status, f.Field, f.Message)
		}
	}
	fmt.Fprintf(&b, "\nbuild the image with:\n  %s\n", strings.Join(r.BuildCommand, " "))
	_, err := io.WriteString(w, b.String())
	return err
}
