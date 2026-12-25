#!/usr/bin/env bash
# Tests for scripts/install.sh. No network, no real claude, no real $HOME.
#   bash tests/install_test.sh          the installer in `sh`; INSTALL_SH=bash (or "busybox sh") for another shell
set -u
read -ra SH <<<"${INSTALL_SH:-sh}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL="$ROOT/scripts/install.sh"
FIXTURE="$ROOT/tests/install/fake_rsap.sh"
T="$(mktemp -d "${TMPDIR:-/tmp}/rsap-install-test.XXXXXX")"
SERVER_PID=""
cleanup() { [ -z "$SERVER_PID" ] || kill "$SERVER_PID" 2>/dev/null; rm -rf "$T"; }
trap cleanup EXIT

pass=0; fail=0
ok()  { pass=$((pass+1)); echo "ok   - $1"; }
bad() { fail=$((fail+1)); echo "FAIL - $1"; [ -z "${2:-}" ] || sed 's/^/       | /' <<<"$2"; }
check() { # DESC CONDITION-COMMAND...
  local d="$1"; shift
  if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi
}
contains() { grep -qF -- "$2" <<<"$1"; }

# ---- fake release server ------------------------------------------------------------------
REL="$T/rel"; mkdir -p "$REL"
SYS=/usr/bin:/bin
FB="$T/fakebin-claude"; FC="$T/fakebin-cosign"; mkdir -p "$FB" "$FC"
printf '#!/bin/sh\nexit 0\n' > "$FB/claude"; chmod +x "$FB/claude"
cat > "$FC/cosign" <<'COS'
#!/bin/sh
echo "$*" >> "$COSIGN_LOG"
[ -z "${FAKE_COSIGN_FAIL:-}" ] || { echo "cosign: bad signature" >&2; exit 1; }
exit 0
COS
chmod +x "$FC/cosign"

build_release() { # VERSION(without v) -> files in $REL; binary differs per version
  local v="$1" a="rsap_$1_linux_amd64"
  sed "s/RELEASE_MARK/$v/" "$FIXTURE" > "$REL/$a"
  cp "$REL/$a" "$REL/rsap_${v}_linux_arm64"
  ( cd "$REL" && sha256sum "rsap_${v}_linux_amd64" "rsap_${v}_linux_arm64" > SHA256SUMS )
  echo fakesig > "$REL/SHA256SUMS.sig"; echo fakepem > "$REL/SHA256SUMS.pem"
}
build_release 1.2.3

python3 -I - "$REL" "$T/port" <<'PY' &
import http.server, sys, functools
class Q(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *a, **k):
        pass
h = functools.partial(Q, directory=sys.argv[1])
s = http.server.ThreadingHTTPServer(("127.0.0.1", 0), h)
open(sys.argv[2], "w").write(str(s.server_address[1]))
s.serve_forever()
PY
SERVER_PID=$!
for _ in $(seq 100); do [ -s "$T/port" ] && break; sleep 0.1; done
[ -s "$T/port" ] || { echo "release server did not start"; exit 2; }
BASE="http://127.0.0.1:$(cat "$T/port")"

# ---- runner -------------------------------------------------------------------------------
# new_case NAME: fresh HOME/prefix/logs. run ARGS...: runs install.sh with no controlling tty.
new_case() {
  CASE="$T/case-$1"; rm -rf "$CASE"; mkdir -p "$CASE/home"
  export HOME="$CASE/home" RSAP_HOME="$CASE/home/.rsap" FAKE_LOG="$CASE/rsap.log" COSIGN_LOG="$CASE/cosign.log"
  : > "$FAKE_LOG"; : > "$COSIGN_LOG"
  PFX="$CASE/prefix"; BIN="$PFX/bin/rsap"
  CPATH="$FB:$FC:$SYS"
  unset FAKE_FAIL FAKE_COSIGN_FAIL RSAP_UNAME_S RSAP_UNAME_M
}
run() { # stdout+stderr into $OUT, exit code into $RC
  OUT=$(PATH="$CPATH" RSAP_RELEASE_BASE="$BASE" setsid -w "${SH[@]}" "$INSTALL" "$@" </dev/null 2>&1); RC=$?
}
log() { cat "$FAKE_LOG"; }
export RSAP_UNAME_S=Linux

# 1. success path ----------------------------------------------------------------------------
new_case ok; mkdir -p "$CASE/proj"
export RSAP_UNAME_S=Linux RSAP_UNAME_M=x86_64
run --yes --version v1.2.3 --prefix "$PFX" --name Box_1 --project "$CASE/proj" --host 10.0.0.5 --listen :9443
check "success: exit 0" test "$RC" = 0 || bad "output" "$OUT"
check "success: binary installed executable" test -x "$BIN"
check "success: mode 755" test "$(stat -c %a "$BIN")" = 755
check "success: RSAP_HOME is private (700)" test "$(stat -c %a "$RSAP_HOME")" = 700
expected="trust $CASE/proj $RSAP_HOME/work
mesh init --name box-1 --listen :9443
install-plugin
install-service
up
mesh ls
mesh token --host 10.0.0.5"
[ "$(log)" = "$expected" ] && ok "success: subcommands in order with right args" || bad "argv log" "$(log)"
contains "$OUT" "curl -fsSL https://rsap.cc-plugins.uvwx.ai/install.sh | sh -s -- --token rsap1.FAKETOKEN --version v1.2.3" && ok "success: prints next-machine command" || bad "next-machine command" "$OUT"
contains "$OUT" "warning: cosign" && bad "cosign present should not warn" || ok "success: cosign present, no warning"
grep -q -- "--certificate-identity-regexp ^https://github.com/jymchng/remote-subagent-plugin/\\\\.github/workflows/release\\\\.yml@refs/tags/v" "$COSIGN_LOG" \
  && grep -q -- "--certificate-oidc-issuer https://token.actions.githubusercontent.com" "$COSIGN_LOG" \
  && ok "success: cosign called with identity and issuer" || bad "cosign args" "$(cat "$COSIGN_LOG")"
compgen -G "$PFX/bin/.rsap.*" >/dev/null && bad "temp file left" || ok "success: no temp file left in bin dir"

# 2. latest resolution via the base: no --version ---------------------------------------------
new_case latest
run --yes --prefix "$PFX" --name a
[ "$RC" = 0 ] && grep -q '1.2.3' "$BIN" && ok "latest: picks the release listed in SHA256SUMS" || bad "latest" "$OUT"

# 3. tampered binary --------------------------------------------------------------------------
new_case tamper
run --yes --version v1.2.3 --prefix "$PFX" --name a >/dev/null   # good install first
cp "$BIN" "$CASE/before"; : > "$FAKE_LOG"
cp -a "$REL" "$T/rel.good"; echo '# evil' >> "$REL/rsap_1.2.3_linux_amd64"
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 1 ] && ok "tampered: exit 1" || bad "tampered exit $RC" "$OUT"
contains "$OUT" "checksum mismatch" && ok "tampered: says checksum mismatch" || bad "tampered message" "$OUT"
cmp -s "$BIN" "$CASE/before" && ok "tampered: existing binary byte-identical" || bad "binary changed"
[ -z "$(log)" ] && ok "tampered: no rsap subcommand ran" || bad "subcommands ran" "$(log)"
rm -rf "$REL"; cp -a "$T/rel.good" "$REL"

# 4. binary not listed ------------------------------------------------------------------------
new_case unlisted
cp "$REL/SHA256SUMS" "$T/SHA256SUMS.bak"; grep -v linux_amd64 "$T/SHA256SUMS.bak" > "$REL/SHA256SUMS"
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 1 ] && contains "$OUT" "not listed in SHA256SUMS" && [ ! -e "$BIN" ] && ok "unlisted: aborts, nothing installed" || bad "unlisted rc=$RC" "$OUT"
cp "$T/SHA256SUMS.bak" "$REL/SHA256SUMS"

# 5. cosign failing / absent / skipped -------------------------------------------------------
new_case cosignfail; export FAKE_COSIGN_FAIL=1
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 1 ] && contains "$OUT" "signature verification" && [ ! -e "$BIN" ] && ok "cosign fails: aborts, nothing installed" || bad "cosign fail rc=$RC" "$OUT"
new_case nocosign; CPATH="$FB:$SYS"
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 0 ] && contains "$OUT" "warning: cosign not found" && [ -x "$BIN" ] && ok "cosign absent: warns, continues" || bad "cosign absent rc=$RC" "$OUT"
[ "$(grep -c 'warning: cosign' <<<"$OUT")" = 1 ] && ok "cosign absent: exactly one warning line" || bad "warning count"
new_case skipsig; export FAKE_COSIGN_FAIL=1
run --yes --version v1.2.3 --prefix "$PFX" --name a --no-verify-signature
[ "$RC" = 0 ] && [ ! -s "$COSIGN_LOG" ] && ok "--no-verify-signature: cosign not called" || bad "skip rc=$RC" "$OUT"

# 6. unsupported platform ---------------------------------------------------------------------
new_case os; export RSAP_UNAME_S=FreeBSD RSAP_UNAME_M=x86_64
run --yes --prefix "$PFX" --name a
[ "$RC" = 1 ] && contains "$OUT" "unsupported OS" && ok "unsupported OS: exit 1" || bad "os rc=$RC" "$OUT"
new_case arch; export RSAP_UNAME_S=Linux RSAP_UNAME_M=riscv64
run --yes --prefix "$PFX" --name a
[ "$RC" = 1 ] && contains "$OUT" "unsupported architecture" && ok "unsupported arch: exit 1" || bad "arch rc=$RC" "$OUT"
new_case arm; export RSAP_UNAME_S=Linux RSAP_UNAME_M=aarch64
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 0 ] && ok "aarch64 maps to arm64" || bad "arm rc=$RC" "$OUT"
export RSAP_UNAME_S=Linux RSAP_UNAME_M=x86_64

# 7. claude missing ---------------------------------------------------------------------------
new_case noclaude; CPATH="$FC:$SYS"
if PATH="$CPATH" command -v claude >/dev/null 2>&1; then echo "skip - a real claude is on $SYS"; else
  run --yes --version v1.2.3 --prefix "$PFX" --name a
  [ "$RC" = 1 ] && contains "$OUT" "https://docs.claude.com/en/docs/claude-code/setup" && [ ! -e "$BIN" ] && ok "no claude: exit 1 with instructions, nothing installed" || bad "noclaude rc=$RC" "$OUT"
  run --yes --version v1.2.3 --prefix "$PFX" --name a --skip-claude-check
  [ "$RC" = 0 ] && ok "--skip-claude-check proceeds" || bad "skip-claude rc=$RC" "$OUT"
fi

# 8. idempotent: second run reinstalls, no second mesh init -----------------------------------
new_case idem
run --yes --version v1.2.3 --prefix "$PFX" --name a
build_release 1.2.4
run --yes --version v1.2.4 --prefix "$PFX" --name a
[ "$RC" = 0 ] && grep -q '1.2.4' "$BIN" && ok "idempotent: second run installs the newer binary" || bad "reinstall rc=$RC" "$OUT"
[ "$(grep -c '^mesh init' "$FAKE_LOG")" = 1 ] && ok "idempotent: mesh init ran exactly once" || bad "mesh init count" "$(log)"
contains "$OUT" "leaving it alone" && ok "idempotent: says it kept the mesh identity" || bad "keep message" "$OUT"
contains "$OUT" "re-run with --host" && ok "idempotent: CA holder without --host is told to give it" || bad "host hint" "$OUT"
[ "$(tail -n +2 "$FAKE_LOG" | grep -c '^restart$')" = 1 ] && ok "idempotent: a running daemon is restarted onto the new binary" || bad "no restart" "$(log)"
rm -f "$REL"/rsap_1.2.4_* ; build_release 1.2.3

# 9. join with a token ------------------------------------------------------------------------
new_case join
run --yes --version v1.2.3 --prefix "$PFX" --name Second --token rsap1.ABC --no-service --no-plugin
exp2="trust $RSAP_HOME/work
mesh join rsap1.ABC --name second
up
mesh ls"
[ "$RC" = 0 ] && [ "$(log)" = "$exp2" ] && ok "join: mesh join, no init, --no-service/--no-plugin honoured" || bad "join log rc=$RC" "$(log)
$OUT"

# 10. step failure is named -------------------------------------------------------------------
new_case stepfail; export FAKE_FAIL="install-plugin "
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 7 ] && contains "$OUT" "step 'install Claude Code plugin' failed" && ok "failing step is named, exit non-zero" || bad "stepfail rc=$RC" "$OUT"

# 11. piped mode, no TTY ----------------------------------------------------------------------
new_case piped
OUT=$(cat "$INSTALL" | PATH="$CPATH" RSAP_RELEASE_BASE="$BASE" setsid -w "${SH[@]}" -s -- --yes --version v1.2.3 --prefix "$PFX" 2>&1); RC=$?
[ "$RC" = 0 ] && [ -x "$BIN" ] && grep -q '^mesh init --name ' "$FAKE_LOG" && ok "piped: cat install.sh | sh -s -- --yes works without a tty" || bad "piped rc=$RC" "$OUT"
new_case piped2
OUT=$(cat "$INSTALL" | PATH="$CPATH" RSAP_RELEASE_BASE="$BASE" setsid -w "${SH[@]}" -s -- --version v1.2.3 --prefix "$PFX" 2>&1); RC=$?
[ "$RC" = 0 ] && contains "$OUT" "no terminal to ask on" && ok "piped without --yes: uses defaults, says so" || bad "piped2 rc=$RC" "$OUT"

# 11b. curl | sh in a terminal: it asks, and prints the command for the next machine ------------
new_case tty
cat > "$T/tty.py" <<'PY'
import os, pty, sys
pid, fd = pty.fork()
if pid == 0:
    os.execvp("bash", ["bash", "-c", sys.argv[1]])
out, answers = b"", [(b"Machine name", b"Desk\n"), (b"background service", b"n\n"), (b"reach this one", sys.argv[2].encode() + b"\n")]
while True:
    try: d = os.read(fd, 4096)
    except OSError: break
    if not d: break
    out += d
    if answers and answers[0][0] in out and out.rstrip().endswith(b"]:"): os.write(fd, answers.pop(0)[1])
sys.stdout.buffer.write(out); sys.exit(os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]))
PY
tty_run() { OUT=$(PATH="$CPATH" RSAP_RELEASE_BASE="$BASE" timeout 30 python3 -I "$T/tty.py" "cat '$INSTALL' | ${SH[*]} -s -- --prefix '$PFX'" "$1" 2>&1); RC=$?; }
tty_run 10.9.8.7
[ "$RC" = 0 ] && grep -q '^mesh init --name desk$' "$FAKE_LOG" && ! grep -q install-service "$FAKE_LOG" && ok "terminal: the answers are used" || bad "tty rc=$RC" "$OUT"
grep -q '^mesh token --host 10.9.8.7$' "$FAKE_LOG" && contains "$OUT" "| sh -s -- --token rsap1.FAKETOKEN" && ok "terminal: prints the next machine's command" || bad "tty token" "$OUT"
new_case tty-none; tty_run none
[ "$RC" = 0 ] && ! grep -q '^mesh token' "$FAKE_LOG" && contains "$OUT" "re-run with --host" && ok "terminal: 'none' makes no token" || bad "tty none rc=$RC" "$OUT"

# 12. service sandbox (PRD-22 P22-R5) ----------------------------------------------------------
new_case harden; mkdir -p "$CASE/my proj%1"
run --yes --version v1.2.3 --prefix "$PFX" --name a --project "$CASE/my proj%1"
DROPIN="$HOME/.config/systemd/user/rsap.service.d/10-hardening.conf"
if [ "$RC" = 0 ] && [ -f "$DROPIN" ]; then ok "harden: linux service gets the systemd drop-in"; else bad "harden rc=$RC" "$OUT"; fi
D="$(cat "$DROPIN" 2>/dev/null)"
for want in "[Service]" "NoNewPrivileges=true" "ProtectSystem=strict" "ReadWritePaths=-%h -/tmp -/var/tmp -%t" \
  "\"-$RSAP_HOME\"" "\"-$CASE/my proj%%1\"" "\"-$RSAP_HOME/work\""; do
  contains "$D" "$want" && ok "harden: drop-in has $want" || bad "harden: drop-in lacks $want" "$D"
done
[ "$(stat -c %a "$DROPIN" 2>/dev/null)" = 644 ] && ok "harden: drop-in mode 644" || bad "drop-in mode"
compgen -G "$(dirname "$DROPIN")/.10-hardening.*" >/dev/null && bad "harden: temp file left" || ok "harden: no temp file left"
grep -q '^install-service$' "$FAKE_LOG" && ok "harden: install-service still runs" || bad "install-service missing" "$(log)"
if command -v systemd-analyze >/dev/null 2>&1; then
  mkdir -p "$CASE/unit/rsap.service.d"
  printf '[Unit]\nDescription=t\n[Service]\nExecStart=/bin/true\n' > "$CASE/unit/rsap.service"
  cp "$DROPIN" "$CASE/unit/rsap.service.d/"
  V=$(systemd-analyze verify --man=no "$CASE/unit/rsap.service" 2>&1); VRC=$?
  if [ "$VRC" = 0 ] && ! grep -q "10-hardening.conf" <<<"$V"; then ok "harden: systemd-analyze verify accepts the drop-in"; else bad "systemd-analyze verify" "$V"; fi
fi
run --yes --version v1.2.3 --prefix "$PFX" --name a --no-harden
[ "$RC" = 0 ] && [ ! -e "$DROPIN" ] && contains "$OUT" "removed the service sandbox" && ok "--no-harden: removes the drop-in" || bad "no-harden rc=$RC" "$OUT"
new_case harden-nosvc
run --yes --version v1.2.3 --prefix "$PFX" --name a --no-service
[ "$RC" = 0 ] && [ ! -e "$HOME/.config/systemd/user/rsap.service.d" ] && ok "harden: no service, no drop-in" || bad "nosvc rc=$RC" "$OUT"
new_case harden-mac; export RSAP_UNAME_S=Darwin RSAP_UNAME_M=arm64
build_mac() { local v=1.2.3; cp "$REL/rsap_${v}_linux_amd64" "$REL/rsap_${v}_darwin_arm64"; ( cd "$REL" && sha256sum rsap_${v}_linux_amd64 rsap_${v}_linux_arm64 rsap_${v}_darwin_arm64 > SHA256SUMS ); }
build_mac
run --yes --version v1.2.3 --prefix "$PFX" --name a
[ "$RC" = 0 ] && [ ! -e "$HOME/.config/systemd" ] && ok "harden: macOS writes no systemd drop-in" || bad "mac rc=$RC" "$OUT"
rm -f "$REL"/rsap_1.2.3_darwin_*; build_release 1.2.3
export RSAP_UNAME_S=Linux RSAP_UNAME_M=x86_64

echo
echo "passed: $pass  failed: $fail"
[ "$fail" = 0 ]
