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

package eib_test

import (
	"os"
	"reflect"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/internal/eib"
)

// leafFields lists the yaml paths of every leaf field of a type, as PresentFields writes them.
func leafFields(t reflect.Type, prefix string) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("yaml"), ",")[0]
		p := name
		if prefix != "" {
			p = prefix + "." + name
		}
		ft := f.Type
		switch {
		case ft.Kind() == reflect.Struct:
			out = append(out, leafFields(ft, p)...)
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			out = append(out, leafFields(ft.Elem(), p+"[]")...)
		default:
			out = append(out, p)
		}
	}
	return out
}

var _ = Describe("EIB field rules", Label("eib"), func() {
	schemaFields := leafFields(reflect.TypeOf(eib.Definition{}), "")

	It("has a rule for every field of the EIB image definition", func() {
		Expect(schemaFields).To(HaveLen(67))
		for _, f := range schemaFields {
			_, ok := eib.RuleFor(f)
			Expect(ok).To(BeTrue(), "no rule for %s", f)
		}
	})

	It("has no rule for a field EIB does not have, and every directory rule ends with a slash", func() {
		for _, r := range eib.Rules {
			if strings.HasSuffix(r.Field, "/") {
				continue
			}
			Expect(schemaFields).To(ContainElement(r.Field))
		}
	})

	It("lists every rule once, with one of the three statuses, and a note for each change or unsupported field", func() {
		seen := map[string]bool{}
		for _, r := range eib.Rules {
			Expect(seen[r.Field]).To(BeFalse(), "duplicate rule %s", r.Field)
			seen[r.Field] = true
			Expect(r.Status).To(BeElementOf(eib.Mapped, eib.Changed, eib.Unsupported))
			if r.Status != eib.Mapped {
				Expect(r.Note).NotTo(BeEmpty(), r.Field)
			}
			if r.Status != eib.Unsupported && r.Field != "apiVersion" && !strings.HasSuffix(r.Field, "createNamespace") &&
				!strings.HasSuffix(r.Field, "installationNamespace") {
				Expect(r.Target).NotTo(BeEmpty(), r.Field)
			}
		}
	})

	It("is documented: every rule is a row of docs/eib-conversion.md with its status", func() {
		data, err := os.ReadFile("../../docs/eib-conversion.md")
		Expect(err).NotTo(HaveOccurred())
		doc := string(data)
		for _, r := range eib.Rules {
			Expect(doc).To(ContainSubstring("| `"+r.Field+"` | "+string(r.Status)+" |"), r.Field)
		}
	})

	It("finds the leaf fields set in a definition, with list items as []", func() {
		fields, err := eib.PresentFields([]byte(`apiVersion: "1.3"
image:
  imageType: iso
operatingSystem:
  kernelArgs: [a, b]
  users:
    - username: root
      sshKeys: [k]
    - username: other
  packages:
    packageList: []
  keymap:
madeUp:
  field: 1
`))
		Expect(err).NotTo(HaveOccurred())
		Expect(fields).To(Equal([]string{"apiVersion", "image.imageType", "operatingSystem.kernelArgs",
			"operatingSystem.users[].username", "operatingSystem.users[].sshKeys", "operatingSystem.packages.packageList",
			"madeUp.field"}))
	})

	It("reads schema 1.0 to 1.3 and refuses others", func() {
		for _, v := range []string{"1.0", "1.1", "1.2", "1.3"} {
			_, err := eib.ParseDefinition([]byte("apiVersion: \"" + v + "\"\n"))
			Expect(err).NotTo(HaveOccurred(), v)
		}
		_, err := eib.ParseDefinition([]byte("apiVersion: \"2.0\"\n"))
		Expect(err).To(MatchError(ContainSubstring("not supported")))
		_, err = eib.ParseDefinition([]byte("image:\n  imageType: iso\n"))
		Expect(err).To(MatchError(ContainSubstring("no apiVersion")))
		_, err = eib.ParseDefinition([]byte("apiVersion: [\n"))
		Expect(err).To(HaveOccurred())
	})
})
