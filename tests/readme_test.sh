#!/usr/bin/env bash
# Runs the commands in README.md's "v2 (Go mesh)" section for real, against a local release built from
# this checkout: the one-line install, the machine's mesh, `rsap upgrade`, `rsap uninstall`. The only
# edits to the README's text are the three the sandbox needs: the download host (a local release instead
# of GitHub), the mesh port (a free one) and `claude` (a stub). Nothing touches the real $HOME.
#   bash tests/readme_test.sh
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
T="$(mktemp -d "${TMPDIR:-/tmp}/rsap-readme-test.XXXXXX")"
SERVER_PID=""
cleanup() {
  [ -z "$SERVER_PID" ] || kill "$SERVER_PID" 2>/dev/null
  [ -x "$HOME/.local/bin/rsap" ] && "$HOME/.local/bin/rsap" down >/dev/null 2>&1
  rm -rf "$T"
}
trap cleanup EXIT
pass=0; fail=0
ok()  { pass=$((pass+1)); echo "ok   - $1"; }
bad() { fail=$((fail+1)); echo "FAIL - $1"; [ -z "${2:-}" ] || sed 's/^/       | /' <<<"$2"; }

# --- the command under test, taken from the README -------------------------------------------------
V2="$(awk '/^## v2 \(Go mesh\)/{f=1;next} /^## v1 /{f=0} f' "$ROOT/README.md")"
INSTALL_CMD="$(awk '/^```bash/{b=1;next} /^```/{if(b){exit}} b' <<<"$V2" | tr '\n' ' ' | sed 's/\\ / /g')"
case "$INSTALL_CMD" in *install.sh*"--version"*) ok "README has a v2 install command with a pinned --version" ;; *) bad "no v2 install command in README" "$INSTALL_CMD"; exit 1 ;; esac
VER="$(grep -o -- '--version v[0-9][^ ]*' <<<"$INSTALL_CMD" | head -1 | sed 's/--version v//')"
PLUGIN_VER="$(grep -o '"version": *"[^"]*"' "$ROOT/.claude-plugin/plugin.json" | head -1 | sed 's/.*"\([^"]*\)"$/\1/')"
[ "$VER" = "$PLUGIN_VER" ] && ok "README pins $VER, the version in plugin.json" || bad "README pins $VER but plugin.json is $PLUGIN_VER"

# --- a local release of this checkout -----------------------------------------------------------------
case "$(uname -s)" in Linux) OS=linux ;; Darwin) OS=darwin ;; *) echo "unsupported OS"; exit 2 ;; esac
case "$(uname -m)" in x86_64|amd64) ARCH=amd64 ;; aarch64|arm64) ARCH=arm64 ;; *) echo "unsupported arch"; exit 2 ;; esac
REL="$T/rel"; mkdir -p "$REL"
ASSET="rsap_${VER}_${OS}_${ARCH}"
( cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -buildvcs=false \
    -ldflags "-X github.com/jymchng/remote-subagent-plugin/internal/version.Version=$VER" -o "$REL/$ASSET" ./cmd/rsap ) \
  || { echo "go build failed"; exit 2; }
( cd "$REL" && sha256sum "$ASSET" > SHA256SUMS )
python3 -I - "$REL" "$T/port" <<'PY' &
import http.server, sys, functools
class Q(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *a, **k): pass
s = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Q, directory=sys.argv[1]))
open(sys.argv[2], "w").write(str(s.server_address[1])); s.serve_forever()
PY
SERVER_PID=$!
for _ in $(seq 100); do [ -s "$T/port" ] && break; sleep 0.1; done
[ -s "$T/port" ] || { echo "release server did not start"; exit 2; }
RSAP_RELEASE_BASE="http://127.0.0.1:$(cat "$T/port")"; export RSAP_RELEASE_BASE

# --- sandbox -------------------------------------------------------------------------------------------
export HOME="$T/home" RSAP_HOME="$T/home/.rsap"; mkdir -p "$HOME" "$T/bin"
printf '#!/bin/sh\nexit 0\n' > "$T/bin/claude"; chmod +x "$T/bin/claude"
export PATH="$HOME/.local/bin:$T/bin:$PATH"
FREE="$(python3 -I -c 'import socket
a=socket.socket(); a.bind(("127.0.0.1",0)); p=a.getsockname()[1]
b=socket.socket(); b.bind(("127.0.0.1",p+1)); print(p)' 2>/dev/null || echo 47777)"
# the README's text, with: the download from this checkout's script, a free mesh port, no service unit
CMD="$(sed "s#curl -fsSL [^ ]*install.sh#cat $ROOT/scripts/install.sh#; s#0\.0\.0\.0:7777#127.0.0.1:$FREE#; s#bash -s -- #bash -s -- --no-service #" <<<"$INSTALL_CMD")"

OUT="$(setsid -w bash -c "$CMD" </dev/null 2>&1)"; RC=$?
[ "$RC" = 0 ] && ok "README install command exits 0" || bad "README install command rc=$RC" "$OUT"
[ -x "$HOME/.local/bin/rsap" ] && ok "rsap is installed in ~/.local/bin" || bad "no binary"
V="$("$HOME/.local/bin/rsap" version 2>&1)"
case "$V" in "rsap $VER "*) ok "rsap version reports $VER" ;; *) bad "version line" "$V" ;; esac
grep -q -- "--token" <<<"$OUT" \
  && ok "the installer printed the command for the next machine" || bad "no join command printed" "$OUT"
rsap status >/dev/null 2>&1 && ok "the daemon is up (rsap status)" || bad "daemon not up" "$(rsap status 2>&1)"
rsap mesh ls 2>&1 | grep -q self && ok "rsap mesh ls shows this machine" || bad "mesh ls" "$(rsap mesh ls 2>&1)"
rsap ping >/dev/null 2>&1 && ok "rsap ping exits 0" || bad "ping"

# every `rsap <word>` the v2 section names must be a real command
for c in $(grep -o '`rsap [a-z-]*' <<<"$V2" | sed 's/`rsap //' | sort -u); do
  if rsap help 2>&1 | grep -q "^  $c\b"; then ok "README command 'rsap $c' exists"; else bad "README names 'rsap $c', which the CLI does not list"; fi
done

# --- the update and remove commands the README documents -----------------------------------------------
PID1="$(cat "$RSAP_HOME/rsapd.pid" 2>/dev/null)"
UPG="$(rsap upgrade --version "$VER" --force 2>&1)"; RC=$?
[ "$RC" = 0 ] && ok "rsap upgrade --version $VER --force exits 0" || bad "upgrade rc=$RC" "$UPG"
PID2="$(cat "$RSAP_HOME/rsapd.pid" 2>/dev/null)"
[ -n "$PID2" ] && [ "$PID1" != "$PID2" ] && ok "upgrade restarted the daemon ($PID1 -> $PID2)" || bad "daemon pid $PID1 -> $PID2"
[ -f "$RSAP_HOME/pki/machine.crt" ] && ok "upgrade kept the mesh identity" || bad "identity lost"
rsap upgrade --check --version "$VER" 2>&1 | grep -q "newest release" && ok "rsap upgrade --check says up to date" || bad "check"

UN="$(rsap uninstall --yes 2>&1)"; RC=$?
[ "$RC" = 0 ] && ok "rsap uninstall --yes exits 0" || bad "uninstall rc=$RC" "$UN"
[ ! -e "$HOME/.local/bin/rsap" ] && ok "the binary is gone" || bad "binary still installed"
[ -f "$RSAP_HOME/pki/machine.key" ] && ok "the mesh identity is kept without --purge" || bad "identity deleted without --purge"
[ ! -d "$RSAP_HOME/plugin-go" ] && ok "the plugin is removed" || bad "plugin left"

echo; echo "passed: $pass  failed: $fail"
[ "$fail" = 0 ]
