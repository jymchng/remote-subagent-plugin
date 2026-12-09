#!/usr/bin/env bash
# bin/rsap picks v2 (Go) only on a machine with a mesh identity AND the Go binary installed, and v1
# (Python) everywhere else. Uses fake binaries and a throwaway HOME: nothing real is touched.
set -u
P=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d /tmp/launcher.XXXXXX); trap 'rm -rf "$T"' EXIT
pass=0; fail=0
ok()  { pass=$((pass+1)); echo "ok   - $1"; }
bad() { fail=$((fail+1)); echo "FAIL - $1: $2"; }
mkdir -p "$T/home/.local/bin" "$T/plug/bin" "$T/plug/rsap" "$T/elsewhere"
cp "$P/bin/rsap" "$T/plug/bin/rsap"
# a fake Python package that says "v1", and a fake Go binary that says "v2"
cat > "$T/plug/rsap/__main__.py" <<'PY'
import sys; print("v1", *sys.argv[1:])
PY
touch "$T/plug/rsap/__init__.py"
printf '#!/bin/sh\necho "v2 $*"\n' > "$T/home/.local/bin/rsap"; chmod +x "$T/home/.local/bin/rsap"
run() { HOME="$T/home" RSAP_HOME="$T/home/.rsap" PATH=/usr/bin:/bin "$T/plug/bin/rsap" "$@" 2>&1; }

out=$(run status); [ "$out" = "v1 status" ] && ok "no mesh identity: runs v1 even though the Go binary exists" || bad "no identity" "$out"
mkdir -p "$T/home/.rsap/pki"; touch "$T/home/.rsap/pki/machine.crt"
out=$(run hook sessionstart); [ "$out" = "v2 hook sessionstart" ] && ok "mesh identity + Go binary: runs v2, args passed through" || bad "identity" "$out"
rm "$T/home/.local/bin/rsap"
out=$(run status); [ "$out" = "v1 status" ] && ok "mesh identity but no Go binary: falls back to v1" || bad "no binary" "$out"
out=$(RSAP_IMPL=go run status); case "$out" in *"Go binary is not installed"*) ok "RSAP_IMPL=go with no binary: clear error";; *) bad "forced go" "$out";; esac
printf '#!/bin/sh\necho "v2path $*"\n' > "$T/elsewhere/rsap"; chmod +x "$T/elsewhere/rsap"
out=$(HOME="$T/home" RSAP_HOME="$T/home/.rsap" PATH="$T/elsewhere:/usr/bin:/bin" "$T/plug/bin/rsap" ls 2>&1); [ "$out" = "v2path ls" ] && ok "finds the Go binary on PATH" || bad "path" "$out"
# the wrapper must never exec itself: put the plugin's own bin dir first on PATH, no Go binary anywhere
out=$(HOME="$T/home" RSAP_HOME="$T/home/.rsap" PATH="$T/plug/bin:/usr/bin:/bin" timeout 10 "$T/plug/bin/rsap" ls 2>&1); [ "$out" = "v1 ls" ] && ok "does not run itself from PATH (falls back to v1)" || bad "self" "$out"
out=$(RSAP_IMPL=python run ls); [ "$out" = "v1 ls" ] && ok "RSAP_IMPL=python forces v1" || bad "force python" "$out"
out=$(RSAP_BIN="$T/elsewhere/rsap" RSAP_IMPL=go run x); [ "$out" = "v2path x" ] && ok "RSAP_BIN overrides the search" || bad "RSAP_BIN" "$out"
echo; echo "passed: $pass  failed: $fail"; [ "$fail" = 0 ]
