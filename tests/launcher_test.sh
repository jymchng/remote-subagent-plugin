#!/usr/bin/env bash
# bin/rsap runs the installed rsap binary: $RSAP_BIN, else ~/.local/bin/rsap, else `rsap` on PATH (never itself).
# Uses fake binaries and a throwaway HOME: nothing real is touched.
set -u
P=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d /tmp/launcher.XXXXXX); trap 'rm -rf "$T"' EXIT
pass=0; fail=0
ok()  { pass=$((pass+1)); echo "ok   - $1"; }
bad() { fail=$((fail+1)); echo "FAIL - $1: $2"; }
mkdir -p "$T/home/.local/bin" "$T/plug/bin" "$T/elsewhere"
cp "$P/bin/rsap" "$T/plug/bin/rsap"
printf '#!/bin/sh\necho "home $*"\n' > "$T/home/.local/bin/rsap"; chmod +x "$T/home/.local/bin/rsap"
printf '#!/bin/sh\necho "path $*"\n' > "$T/elsewhere/rsap"; chmod +x "$T/elsewhere/rsap"
run() { HOME="$T/home" PATH="${RPATH:-/usr/bin:/bin}" "$T/plug/bin/rsap" "$@" 2>&1; }

out=$(run hook sessionstart); [ "$out" = "home hook sessionstart" ] && ok "runs ~/.local/bin/rsap, args passed through" || bad "home" "$out"
out=$(RPATH="$T/elsewhere:/usr/bin:/bin" run ls); [ "$out" = "home ls" ] && ok "the copy in HOME wins over PATH" || bad "order" "$out"
rm "$T/home/.local/bin/rsap"
out=$(RPATH="$T/elsewhere:/usr/bin:/bin" run ls); [ "$out" = "path ls" ] && ok "falls back to rsap on PATH" || bad "path" "$out"
out=$(RPATH="$T/plug/bin:/usr/bin:/bin" timeout 10 bash -c "HOME='$T/home' PATH='$T/plug/bin:/usr/bin:/bin' '$T/plug/bin/rsap' ls" 2>&1; echo "rc=$?")
case "$out" in *"not installed"*"rc=127") ok "never runs itself from PATH: clear error, exit 127" ;; *) bad "self" "$out" ;; esac
out=$(RSAP_BIN="$T/elsewhere/rsap" run x); [ "$out" = "path x" ] && ok "RSAP_BIN overrides the search" || bad "RSAP_BIN" "$out"
out=$(RSAP_BIN="$T/nope" run x; echo "rc=$?"); case "$out" in *"not installed"*"rc=127") ok "RSAP_BIN pointing nowhere: exit 127" ;; *) bad "bad RSAP_BIN" "$out" ;; esac
echo; echo "passed: $pass  failed: $fail"; [ "$fail" = 0 ]
