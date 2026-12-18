#!/usr/bin/env bash
# release-notes.sh VERSION [CHANGELOG]: print the body of CHANGELOG.md's "## [VERSION]" section,
# for the GitHub release (PRD-17 P17-R2). Exits 1 when the section is missing or empty, so a
# release cannot go out without its CHANGELOG entry.
set -euo pipefail
ver="${1:?usage: release-notes.sh VERSION [CHANGELOG]}"
file="${2:-CHANGELOG.md}"
ver="${ver#v}"
body=$(awk -v hdr="## [$ver]" '
  index($0, hdr) == 1 { on = 1; next }
  on && /^## \[/ { exit }
  on { print }
' "$file")
# trim leading and trailing blank lines
body=$(printf '%s\n' "$body" | sed -e '/./,$!d' | sed -e :a -e '/^\n*$/{$d;N;ba' -e '}')
if [ -z "$body" ]; then
  echo "release-notes.sh: no \"## [$ver]\" section with content in $file" >&2
  exit 1
fi
printf '%s\n' "$body"
