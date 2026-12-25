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
V2="$(awk '/^## Install/{f=1;next} /^## Evidence/{f=0} f' "$ROOT/README.md")"   # the Install and Use sections
# the first three ```bash blocks of the Install section, each joined into one line
block() { awk -v n="$1" '/^```bash/{c++; b=(c==n); next} /^```/{b=0} b' <<<"$V2" | tr '\n' ' ' | sed 's/\\ / /g'; }
PLAIN_CMD="$(block 1)"; INSTALL_CMD="$(block 2)"; JOIN_CMD="$(block 3)"
case "$PLAIN_CMD" in *"/install.sh | sh "|*"/install.sh | sh") ok "README has a plain curl | sh install" ;; *) bad "no plain install command in README" "$PLAIN_CMD" ;; esac
case "$INSTALL_CMD" in *install.sh*"--host"*) ok "README has a first-machine install command" ;; *) bad "no install command in README" "$INSTALL_CMD"; exit 1 ;; esac
case "$INSTALL_CMD $JOIN_CMD" in *"--version"*) bad "the README's install commands pin a --version: a stable release takes the latest" ;; *) ok "the README's install commands take the latest release (no --version pin)" ;; esac
case "$JOIN_CMD" in *install.sh*"--token"*) ok "README has a join command with --token" ;; *) bad "no join command in README" "$JOIN_CMD"; exit 1 ;; esac
VER="$(grep -o '"version": *"[^"]*"' "$ROOT/.claude-plugin/plugin.json" | head -1 | sed 's/.*"\([^"]*\)"$/\1/')"   # the release under test
case "$VER" in *-*) bad "plugin.json says $VER, a pre-release: this README is written for a stable release" ;; *) ok "plugin.json says $VER, a stable release" ;; esac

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
CMD="$(sed "s#curl -fsSL [^ ]*install.sh#cat $ROOT/scripts/install.sh#; s#<ADDRESS-OTHERS-USE-TO-REACH-THIS-MACHINE>#127.0.0.1#; s#sh -s -- #sh -s -- --no-service --listen 127.0.0.1:$FREE #" <<<"$INSTALL_CMD")"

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

# the second step of the README: paste the command the installer printed on another machine
JOIN_PRINTED="$(grep -m1 'install.sh | sh -s -- --token' <<<"$OUT" | sed 's/^ *//')"
if [ -z "$JOIN_PRINTED" ]; then bad "the installer printed no 'curl ... | sh -s -- --token' command" "$OUT"; else
  FREE2="$(python3 -I -c 'import socket
a=socket.socket(); a.bind(("127.0.0.1",0)); p=a.getsockname()[1]; a.close()
print(p if p%2==0 else p+1)' 2>/dev/null || echo 47877)"
  H2="$T/home2"; mkdir -p "$H2"
  JCMD="$(sed "s#curl -fsSL [^ ]*install.sh#cat $ROOT/scripts/install.sh#; s#sh -s -- #sh -s -- --no-service --listen 127.0.0.1:$FREE2 --name box2 #" <<<"$JOIN_PRINTED")"
  JOUT="$(HOME="$H2" RSAP_HOME="$H2/.rsap" RSAP_HOOK_ADDR=127.0.0.1:0 PATH="$H2/.local/bin:$PATH" setsid -w bash -c "$JCMD" </dev/null 2>&1)"; JRC=$?
  [ "$JRC" = 0 ] && ok "the printed join command exits 0 on a second machine" || bad "join command rc=$JRC" "$JOUT"
  for _ in $(seq 1 30); do rsap mesh ls 2>/dev/null | grep -q "box2 *up" && break; sleep 1; done
  rsap mesh ls 2>&1 | grep -q "box2 *up" && ok "machine 1 sees box2 up" || bad "box1 does not see box2" "$(rsap mesh ls 2>&1)"
  HOME="$H2" RSAP_HOME="$H2/.rsap" "$H2/.local/bin/rsap" mesh ls 2>&1 | grep -q "box1 *up" && ok "box2 sees box1 up" || bad "box2 does not see box1" "$(HOME="$H2" RSAP_HOME="$H2/.rsap" "$H2/.local/bin/rsap" mesh ls 2>&1)"
  HOME="$H2" RSAP_HOME="$H2/.rsap" "$H2/.local/bin/rsap" down >/dev/null 2>&1
fi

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
