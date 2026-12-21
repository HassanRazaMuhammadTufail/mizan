#!/usr/bin/env bash
# Render a template (deploy/kong/kong.yml, deploy/keycloak/mizan-staff-realm.json)
# into a git-ignored file, filling in certificates and secrets from .certs/ and
# .secrets/. Usage: deploy/kong/render.sh TEMPLATE OUTPUT
#
# Tokens:
#   @@FILE <path>@@           alone on a line: the file's lines, each indented like the token
#   @@SECRET <name>@@         the first line of .secrets/<name>
#   @@PEMBODY <path>@@        a PEM file's base64 body on one line (no header, footer or newlines)
#   @@ENV <NAME> <default>@@  an environment variable, or the default
# A missing file is an error; nothing half-written is left behind.
set -euo pipefail

tmpl=$1 out=$2
[ -f "$tmpl" ] || { echo "render: no template $tmpl" >&2; exit 1; }

need() { [ -r "$1" ] || { echo "render: $1 missing (make secrets certs)" >&2; exit 1; }; }

umask 077
tmp="$out.tmp.$$"
trap 'rm -f "$tmp"' EXIT

while IFS= read -r line || [ -n "$line" ]; do
  if [[ $line =~ ^([[:space:]]*)@@FILE\ ([^@]+)@@[[:space:]]*$ ]]; then
    indent=${BASH_REMATCH[1]} f=${BASH_REMATCH[2]}
    need "$f"
    while IFS= read -r l || [ -n "$l" ]; do printf '%s%s\n' "$indent" "$l"; done < "$f"
    continue
  fi
  while [[ $line =~ @@SECRET\ ([a-z0-9_]+)@@ ]]; do
    need ".secrets/${BASH_REMATCH[1]}"
    v=$(head -n 1 ".secrets/${BASH_REMATCH[1]}")
    line=${line/"${BASH_REMATCH[0]}"/$v}
  done
  while [[ $line =~ @@PEMBODY\ ([^@]+)@@ ]]; do
    need "${BASH_REMATCH[1]}"
    v=$(grep -v -- '-----' "${BASH_REMATCH[1]}" | tr -d '\n')
    line=${line/"${BASH_REMATCH[0]}"/$v}
  done
  while [[ $line =~ @@ENV\ ([A-Z_]+)\ ([^@]*)@@ ]]; do
    name=${BASH_REMATCH[1]} def=${BASH_REMATCH[2]}
    v=${!name:-$def}
    line=${line/"${BASH_REMATCH[0]}"/$v}
  done
  printf '%s\n' "$line"
done < "$tmpl" > "$tmp"

if grep -Eq '@@(FILE|SECRET|PEMBODY|ENV) [^<]' "$tmp"; then
  echo "render: unreplaced token in $out:" >&2; grep -En '@@(FILE|SECRET|PEMBODY|ENV) [^<]' "$tmp" | head -3 >&2; exit 1
fi
mv "$tmp" "$out"
trap - EXIT
echo "render: wrote $out"
