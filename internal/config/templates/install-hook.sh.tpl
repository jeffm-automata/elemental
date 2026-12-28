#!/bin/sh
# Written by elemental3 customize. The installer runs it inside the new system, once the system is written (the
# configuration hook of the installation, also run by a reset from the recovery system). It places files that hold a
# secret straight into the installed system instead of into the first-boot (Ignition) configuration, which stays on
# the EFI partition inside the initrd of the first snapshot. It prints nothing: the installer logs its output.
#
# The optional first argument is a root directory to write under (tests); the installer passes none.
set -eu

root="${1:-}"

writeFile() {
  target="${root}$1"
  (umask 022 && mkdir -p "$(dirname "$target")")
  tmp="${target}.elemental-tmp"
  rm -f "$tmp"
  (umask 077 && base64 -d > "$tmp")
  chmod "$2" "$tmp"
  chown 0:0 "$tmp" 2>/dev/null || [ -n "$root" ]
  mv -f "$tmp" "$target"
}
{{ range .Files }}
writeFile '{{ .Path }}' {{ .Mode }} <<'ELEMENTAL_FILE_END'
{{ .Content }}
ELEMENTAL_FILE_END
{{ end -}}
