#!/usr/bin/env bash
# Fails when the repository contains personal data: real names or email addresses, hostnames, home paths, API
# keys. Edit the patterns below when a new kind of leak is found. (The Git history is outside this check.)
#   bash tests/pii_test.sh
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 2
# files to scan: tracked files, minus binaries and lock/sum files
FILES="$(git ls-files | grep -vE '\.(png|jpg|gif)$|(^|/)go\.sum$')"
bad=0
check() { # DESCRIPTION REGEX
  local hits
  hits="$(grep -nIE -- "$2" $FILES 2>/dev/null | grep -v '^tests/pii_test.sh:')"
  if [ -n "$hits" ]; then bad=$((bad+1)); echo "FAIL - $1"; sed 's/^/       | /' <<<"$hits" | head -8; else echo "ok   - $1"; fi
}
check "no personal names"                 'Jim Chng|Jim  *Chng'
check "no real email addresses"           '[A-Za-z0-9._%+-]+@(outlook|hotmail|gmail|yahoo|icloud|proton|protonmail)\.[a-z]+|jimchng@|jymchng@(hotmail|outlook|gmail)'
check "no other email addresses (except noreply)" '[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+\.[A-Za-z.]{2,}'
check "no machine hostnames"              'vmi[0-9]{5,}|ai-slave|codespaces-[0-9a-f]{6}'
check "no home or work paths of a real user" '/root/|/home/(codespace|jim|jymchng|ubuntu)|golang_projects'
check "no API keys or tokens"             'sk_agt_|sk-ant-[A-Za-z0-9]|sk-[A-Za-z0-9]{20,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}'
echo
[ "$bad" = 0 ] && echo "no personal data found" || { echo "$bad check(s) failed"; exit 1; }
