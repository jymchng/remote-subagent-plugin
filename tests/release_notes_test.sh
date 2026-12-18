#!/usr/bin/env bash
# tools/release-notes.sh: the release's notes are its CHANGELOG.md section (PRD-17 P17-R2).
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
fail=0
ok()  { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }

ver=$(python3 -c 'import json; print(json.load(open(".claude-plugin/plugin.json"))["version"])')
out=$(bash tools/release-notes.sh "v$ver") && [ -n "$out" ] && ok "plugin.json $ver has notes" || bad "no notes for $ver"

T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
cat > "$T/c.md" <<'MD'
# Changelog

## [Unreleased]

- next

## [1.2.0] - 2026-01-02

Intro.

### Fixed
- a

## [1.2.0-rc1] - 2026-01-01 (pre-release)

- rc

## [1.1.0] - 2025-12-01
MD
out=$(bash tools/release-notes.sh 1.2.0 "$T/c.md")
[ "$(printf '%s\n' "$out" | head -1)" = "Intro." ] && ok "starts at the section body" || bad "first line: $out"
[ "$(printf '%s\n' "$out" | tail -1)" = "- a" ] && ok "stops before the next section, no trailing blank" || bad "last line: $out"
case "$out" in *rc*|*next*) bad "leaked another section" ;; *) ok "no other section" ;; esac
[ "$(bash tools/release-notes.sh v1.2.0-rc1 "$T/c.md")" = "- rc" ] && ok "pre-release section" || bad "pre-release"
bash tools/release-notes.sh 1.1.0 "$T/c.md" >/dev/null 2>&1 && bad "empty section accepted" || ok "empty section refused"
bash tools/release-notes.sh 9.9.9 "$T/c.md" >/dev/null 2>&1 && bad "missing section accepted" || ok "missing section refused"
exit $fail
