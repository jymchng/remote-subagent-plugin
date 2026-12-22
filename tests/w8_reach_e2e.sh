#!/usr/bin/env bash
# PRD-32 on ONE host with real daemons, a fake claude and a real sshd (as this user, on a loopback port, with
# throwaway keys). No Claude Code or gateway needed.
#   1. a founder and two outbound-only machines, one joined with --no-listen, one that joined THROUGH a member with
#      --join-at because nobody can dial the founder;
#   2. a machine whose only path to the founder is ssh: joins and links with ssh://, and the link is back within 10 s
#      after its ssh process is killed.
#   tests/w8_reach_e2e.sh [WORKDIR]     (default /tmp/rsap-w8; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w8}
PA=${W8_PORT:-28777}
SSHD=$(command -v sshd || echo /usr/sbin/sshd)
fail() { echo "W8 REACH FAIL: $*" >&2; for m in a b c d s; do echo "--- $m"; tail -n 8 "$E/$m/.rsap/log/rsapd.log" 2>/dev/null || true; done; cat "$E/sshd.log" 2>/dev/null | tail -n 5; exit 1; }
say()  { echo "== $*"; }
m() { local w=$1; shift; PATH="$E/bin:$PATH" HOME=$E/$w FAKE_STATE=$E/$w/state FAKE_CLAUDE_HOME=$E/$w/.claude RSAP_HOME=$E/$w/.rsap RSAP_MACHINE=$w RSAP_HOOK_ADDR=127.0.0.1:0 timeout 60 "$E/bin/rsap" "$@"; }
SSHD_PID=""
cleanup() {
  for w in a b c d s; do [ -x "$E/bin/rsap" ] && m "$w" down >/dev/null 2>&1 || true; done
  [ -z "$SSHD_PID" ] || kill "$SSHD_PID" 2>/dev/null || true
}
trap 'cleanup; rm -rf "$E"' EXIT
rm -rf "$E"; mkdir -p "$E"/{a,b,c,d,s}/{state,.claude} "$E"/{bin,ssh}; chmod 700 "$E/ssh"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude) || fail "build"

has() { case "$1" in *"$2"*) return 0 ;; esac; return 1; } # not `| grep -q`: with pipefail its early exit fails the pipe
ls_field() { m "$1" mesh ls --json | python3 -c 'import json,sys
r=json.load(sys.stdin); x=[k for k in r["machines"] if k["name"]==sys.argv[1]]; print(x[0].get(sys.argv[2],"") if x else "")' "$2" "$3"; }
wait_field() { # machine, about, field, value, seconds
  local v=""
  for _ in $(seq $(( ${5:-20} * 4 ))); do v=$(ls_field "$1" "$2" "$3") || v=""; [ "$v" = "$4" ] && return 0; sleep 0.25; done
  fail "$1 shows $3 of $2 as '$v', want '$4'"
}
token() { local w=$1; shift; m "$w" mesh token "$@" >"$E/token.out" 2>"$E/token.err" || true; grep '^rsap1\.' "$E/token.out" || fail "no token: $(cat "$E/token.err")"; }

say "founder a listens; b listens; c joins with --no-listen"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(token a --host 127.0.0.1:$PA)" --name b --listen 127.0.0.1:$((PA+10)) >/dev/null || fail "join b"; m b up >/dev/null
OUT=$(m c mesh join "$(token a --host 127.0.0.1:$PA)" --name c --no-listen) || fail "join c"
has "$OUT" outbound-only || fail "join c does not say outbound-only: $OUT"; m c up >/dev/null
wait_field c a up True; wait_field c b up True
wait_field a c outbound_only True; wait_field a c path direct
OUT=$(m c status); has "$OUT" "reachable: no (outbound-only)" || fail "status of c: $OUT"

say "founder stops listening; d joins at b, which passes the join on"
m b mesh peer a 127.0.0.1:$PA >/dev/null || fail "mesh peer"
m a down >/dev/null
python3 - "$E/a/.rsap/mesh.json" 127.0.0.1:$((PA+10)) <<'PY'
import json, sys
p, b = sys.argv[1:]
c = json.load(open(p)); c["listen"] = "none"; c["peers"] = [{"machine": "b", "addr": b}]; json.dump(c, open(p, "w"))
PY
m a up >/dev/null; wait_field a b up True
if m a mesh token --host 127.0.0.1:$PA >/dev/null 2>"$E/refused"; then fail "a token for a founder nobody can dial"; fi
grep -q -- --join-at "$E/refused" || fail "the refusal does not say what to do"
TOK=$(token a --join-at b)
m d mesh join "$TOK" --name d --no-listen >/dev/null || fail "join d through b"; m d up >/dev/null
wait_field d b up True
if m d mesh join "$TOK" --name d2 --no-listen --replace >/dev/null 2>&1; then fail "the token worked twice"; fi
wait_field a d path "relayed via b"; wait_field d a path "relayed via b"
say "neither a nor d accepts connections: a starts a session on d and writes to it"
OUT=$(m a spawn remote --machine d --name far --wait 15 "hello" 2>&1) || fail "spawn on d: $OUT"
has "$OUT" "on d" || fail "spawn landed elsewhere: $OUT"
OUT=$(m a send @far "TOKEN-FAR" 2>/dev/null) || true
has "$OUT" queued || has "$OUT" delivered || fail "send to d: $OUT"
for _ in $(seq 80); do grep -rqs TOKEN-FAR "$E/d/state" "$E/d/.claude" && break; sleep 0.25; done
grep -rqs TOKEN-FAR "$E/d/state" "$E/d/.claude" || fail "the message never reached the session on d"
m a stop @far --yes >/dev/null || fail "stop on d"

say "s reaches b only with ssh"
ssh-keygen -q -t ed25519 -N '' -C test -f "$E/ssh/host"; ssh-keygen -q -t ed25519 -N '' -C test -f "$E/ssh/id"
cp "$E/ssh/id.pub" "$E/ssh/authorized_keys"
SP=$((PA+50))
cat > "$E/ssh/sshd_config" <<CONF
Port $SP
ListenAddress 127.0.0.1
HostKey $E/ssh/host
AuthorizedKeysFile $E/ssh/authorized_keys
PasswordAuthentication no
KbdInteractiveAuthentication no
StrictModes no
UsePAM no
PidFile none
CONF
echo "[127.0.0.1]:$SP $(cut -d' ' -f1,2 "$E/ssh/host.pub")" > "$E/ssh/known_hosts"
printf 'Host *\n  IdentityFile %s\n  IdentitiesOnly yes\n  UserKnownHostsFile %s\n' "$E/ssh/id" "$E/ssh/known_hosts" > "$E/ssh/config"
# ssh finds its configuration through the password database, not $HOME: give it this test's
printf '#!/bin/sh\nexec %s -F %s "$@"\n' "$(command -v ssh)" "$E/ssh/config" > "$E/bin/ssh"; chmod +x "$E/bin/ssh"
"$SSHD" -D -f "$E/ssh/sshd_config" -E "$E/sshd.log" & SSHD_PID=$!
for _ in $(seq 40); do (exec 3<>/dev/tcp/127.0.0.1/$SP) 2>/dev/null && break; sleep 0.1; done
# a founder that listens on loopback only, as behind ssh
m a down >/dev/null; python3 - "$E/a/.rsap/mesh.json" $PA <<'PY'
import json, sys
c = json.load(open(sys.argv[1])); c["listen"] = "127.0.0.1:" + sys.argv[2]; json.dump(c, open(sys.argv[1], "w"))
PY
m a up >/dev/null
VIA="ssh://$(id -un)@127.0.0.1:$SP"
m s mesh join "$(token a --join-via "$VIA")" --name s --no-listen >/dev/null || fail "join over ssh"
grep -q "ssh://" "$E/s/.rsap/mesh.json" || fail "s does not remember the ssh address"
m s up >/dev/null
wait_field s a path ssh
SSH_PID=$(pgrep -o -f "$E/ssh/config.*-W 127.0.0.1:$PA") || true; [ -n "$SSH_PID" ] || fail "no ssh process carries the link"
SINCE=$(ls_field s a since)
kill -9 "$SSH_PID"
for _ in $(seq 40); do NOW=$(ls_field s a since); [ -n "$NOW" ] && [ "$NOW" != "$SINCE" ] && [ "$(ls_field s a up)" = True ] && break; sleep 0.25; done
[ "$NOW" != "$SINCE" ] && [ "$(ls_field s a path)" = ssh ] || fail "the ssh link is not back within 10 s"
m s down >/dev/null
sleep 0.5; if pgrep -f "$E/ssh/config.*-W" >/dev/null; then fail "ssh outlives the daemon"; fi

say "what ssh complains about is shown"
: > "$E/ssh/authorized_keys"; m s up >/dev/null
for _ in $(seq 40); do OUT=$(m s mesh ls); has "$OUT" "Permission denied" && break; sleep 0.25; done
has "$OUT" "cannot dial ssh://" && has "$OUT" "Permission denied" || fail "mesh ls does not say why: $OUT"
echo "W8 REACH OK"
