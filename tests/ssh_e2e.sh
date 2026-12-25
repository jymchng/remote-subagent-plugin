#!/usr/bin/env bash
# PRD-35 on ONE host: sessions on machines that have only sshd and a claude. Real daemons, a real sshd (as this user, on
# loopback ports, with throwaway keys; each port is a "machine" with a home of its own), a fake claude. No gateway.
#   tests/ssh_e2e.sh [WORKDIR]     (default /tmp/rsap-ssh; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-ssh}
PA=${SSH_E2E_PORT:-29777}
SSHD=$(command -v sshd || echo /usr/sbin/sshd)
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
m() { local w=$1; shift; PATH="$E/bin:$PATH" HOME=$E/$w FAKE_STATE=$E/$w/state FAKE_CLAUDE_HOME=$E/$w/.claude RSAP_HOME=$E/$w/.rsap RSAP_MACHINE=$w \
  RSAP_HOOK_ADDR=127.0.0.1:0 RSAP_SSH_BINARY=$E/bin/ssh SSH_AUTH_SOCK='' timeout 100 "$E/bin/rsap" "$@"; }
on() { local h=$1; shift; env -i ${GOCOVERDIR:+GOCOVERDIR="$GOCOVERDIR"} HOME="$E/$h" PATH="$E/$h/tools:/usr/bin:/bin" "$@"; } # as somebody on that machine
fail() {
  echo "SSH E2E FAIL: $*" >&2
  for f in "$E"/[ab]/.rsap/log/rsapd.log "$E"/box*/.rsap-guest/*/log/rsapd.* "$E"/box*/.rsap/log/rsapd.log "$E"/sshd*.log; do [ -s "$f" ] && { echo "--- $f"; tail -n 8 "$f"; }; done
  exit 1
}
SSHD_PIDS=""
cleanup() {
  for w in a b; do [ -x "$E/bin/rsap" ] && m "$w" down >/dev/null 2>&1 || true; done
  for f in "$E"/box*/.rsap-guest/*/rsapd.pid "$E"/box*/.rsap/rsapd.pid; do [ -f "$f" ] && kill "$(cat "$f" 2>/dev/null)" 2>/dev/null || true; done
  for p in $SSHD_PIDS; do kill "$p" 2>/dev/null || true; done
  for h in box1 box2; do for u in $(sessions "$h"); do on "$h" claude stop "$u" >/dev/null 2>&1 || true; done; done
}
sessions() { [ -x "$E/$1/tools/claude" ] && on "$1" claude agents --json --all 2>/dev/null | python3 -c 'import json,sys
for a in json.load(sys.stdin): print(a.get("id") or a.get("sessionId","")[:8])' 2>/dev/null || true; }
trap 'cleanup; pkill -f "^$E/.*(codex|fdx|onlybash|opencode)" || true; rm -rf "$E"' EXIT # sessions of the fakes outlive the daemons
rm -rf "$E"; mkdir -p "$E"/{a,b,box1,box2}/{state,.claude} "$E"/{bin,ssh}; chmod 700 "$E/ssh"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude &&
  go build -o "$E/bin/codex" ./internal/agent/testdata/fakeagent) || fail "build"

# The machines: claude is only on the PATH of a login shell, and the login prints a greeting.
ssh-keygen -q -t ed25519 -N '' -C test -f "$E/ssh/host"; ssh-keygen -q -t ed25519 -N '' -C test -f "$E/ssh/id"
cp "$E/ssh/id.pub" "$E/ssh/authorized_keys"
for i in 1 2; do
  h=box$i; mkdir -p "$E/$h/tools"
  printf '#!/bin/sh\nFAKE_STATE=%s/state FAKE_CLAUDE_HOME=%s/.claude exec %s/bin/claude "$@"\n' "$E/$h" "$E/$h" "$E" > "$E/$h/tools/claude"
  ln -s "$E/bin/codex" "$E/$h/tools/codex"
  printf '#!/bin/sh\necho no user services here >&2\nexit 1\n' > "$E/$h/tools/systemctl"
  chmod +x "$E/$h"/tools/*
  printf 'echo "Welcome to %s"\nPATH=$HOME/tools:$PATH\n' "$h" > "$E/$h/.profile"
  cat > "$E/ssh/run$i" <<RUN
#!/bin/sh
printf '%s\n' "\$SSH_ORIGINAL_COMMAND" >> $E/ssh/commands$i
cd $E/$h || exit 1
echo "Welcome to $h"
exec env -i ${GOCOVERDIR:+GOCOVERDIR="$GOCOVERDIR"} HOME=$E/$h PATH=/usr/bin:/bin SHELL=/bin/sh /bin/sh -c "\$SSH_ORIGINAL_COMMAND"
RUN
  chmod +x "$E/ssh/run$i"
  cat > "$E/ssh/sshd$i" <<CONF
Port $((PA+100+i))
ListenAddress 127.0.0.1
HostKey $E/ssh/host
AuthorizedKeysFile $E/ssh/authorized_keys
PidFile none
UsePAM no
StrictModes no
PasswordAuthentication no
ForceCommand $E/ssh/run$i
CONF
  "$SSHD" -D -e -f "$E/ssh/sshd$i" 2>"$E/sshd$i.log" & SSHD_PIDS="$SSHD_PIDS $!"
done
# ssh takes its files from the account's real home whatever HOME says: give it ours, and note how it is called.
cat > "$E/bin/ssh" <<WRAP
#!/bin/bash
{ printf '%q ' "\$@"; echo; } >> $E/ssh/calls
exec $(command -v ssh) -F $E/ssh/config "\$@"
WRAP
chmod +x "$E/bin/ssh"; : > "$E/ssh/calls"; : > "$E/ssh/config"; : > "$E/ssh/known"
printf 'UserKnownHostsFile %s/ssh/known\nGlobalKnownHostsFile /dev/null\nIdentityFile %s/ssh/id\nIdentitiesOnly yes\n' "$E" "$E" > "$E/ssh/config"
calls() { wc -l < "$E/ssh/calls"; }
state_of() { m "$1" ssh ls --json | python3 -c 'import json,sys
print(next((h["state"] for h in json.load(sys.stdin)["hosts"] or [] if h["name"]==sys.argv[1]),"none"))' "$2"; }
wait_state() { local v=""; for _ in $(seq $(( ${4:-15} * 5 ))); do v=$(state_of "$1" "$2") || v=""; [ "$v" = "$3" ] && return 0; sleep 0.2; done; fail "$1 sees $2 as '$v', want '$3'"; }
got() { local h=$1 t=$2; for _ in $(seq $(( ${3:-15} * 5 ))); do grep -rqsF -- "$t" "$E/$h/state" "$E/$h/.claude" && return 0; sleep 0.2; done; fail "$t never reached $h"; }
send() { local w=$1 to=$2 t=$3 out; out=$(m "$w" send "$to" "$t" 2>&1) || true; has "$out" queued || has "$out" delivered || fail "$w: send $t: $out"; }
sum() { sha256sum "$1" | cut -d' ' -f1; }

say "a mesh of two; nobody has joined from box1 or box2"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"; m b up >/dev/null
m b spawn local --name bee --wait 15 "hello" >/dev/null || fail "a session on b"

say "a host key nobody accepted is refused, then the host is registered and left as it was"
snap() { (cd "$E/$1" && find . -path ./state -prune -o -path ./.claude -prune -o -path ./.fake-codex -prune -o -print | sort); }
snap box1 > "$E/before1"
OUT=$(m a ssh add box1 127.0.0.1 --port $((PA+101)) 2>&1 </dev/null) && fail "registered with an unknown host key"
has "$OUT" ssh_host_key_unknown || fail "unknown host key: $OUT"
awk -v p1=$((PA+101)) -v p2=$((PA+102)) '{print "[127.0.0.1]:"p1" "$1" "$2; print "[127.0.0.1]:"p2" "$1" "$2}' "$E/ssh/host.pub" > "$E/ssh/known"
OUT=$(m a ssh add box1 127.0.0.1 --port $((PA+101)) 2>&1) || fail "ssh add: $OUT"
has "$OUT" "2.1.339" && has "$OUT" "guest: none" || fail "the probe: $OUT"
snap box1 | diff "$E/before1" - || fail "the probe left something"
[ "$(state_of a box1)" = cold ] || fail "box1 is not cold"

say "a model cannot name an unregistered host"
N=$(calls)
OUT=$(printf '{"session_id":"x","cwd":"/","hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":"RemoteClaudeSession","description":"t","prompt":"--machine ssh://127.0.0.1:%d\\nhi"}}' $((PA+102)) | m a hook pretooluse)
has "$OUT" ssh_adhoc_disabled || fail "ad hoc host in an Agent call: $OUT"
[ "$(calls)" = "$N" ] || fail "ssh ran for the refused call"

say "first session on box1: rsap is sent, the guest starts, the prompt arrives as it is"
PROMPT="it's \"quoted\" \$(touch $E/pwned) \`touch $E/pwned\` ; touch $E/pwned
second line \\ end"
OUT=$(m a spawn remote --machine ssh:box1 --name far --wait 15 "$PROMPT" 2>&1) || fail "spawn on box1: $OUT"
has "$OUT" "guest started, rsap sent" || fail "how it started: $OUT"
[ ! -e "$E/pwned" ] || fail "a shell read the prompt"
python3 - "$E/box1" "$PROMPT" <<'PY' || fail "the prompt changed on the way"
import os, sys, json
root, want = sys.argv[1:]
for d, _, fs in os.walk(root):
    for f in fs:
        if f.endswith((".json", ".jsonl", ".log")) and "rsap-guest" not in d:
            for l in open(os.path.join(d, f), errors="replace"):
                try: s = json.dumps(json.loads(l), ensure_ascii=False)
                except ValueError: continue
                if json.dumps(want, ensure_ascii=False)[1:-1] in s: sys.exit(0)
sys.exit(1)
PY
G=$(echo "$E"/box1/.rsap-guest/????????????); ID=$(basename "$G")
[ "$(sum "$E/bin/rsap")" = "$(sum "$E"/box1/.rsap-guest/bin/*/rsap)" ] || fail "the guest runs another binary"
[ "$(stat -c %a "$G" 2>/dev/null || stat -f %Lp "$G")" = 700 ] || fail "the guest's directory is open to others"

grep -q '"op":"spawn".*"transport":"ssh"' "$G/audit.log" || fail "the spawn is not in the guest's audit trail"
if grep -q "127.0.0.1" "$E/a/.rsap/audit.log"; then fail "the audit trail names the SSH destination"; fi
grep -q '"op":"guest_start"' "$E/a/.rsap/audit.log" || fail "the start of the guest is not in the audit trail"

say "second session: over the same connection, nothing sent; b uses box1 as well"
N=$(calls)
OUT=$(m a spawn remote --machine box1 --name far2 --wait 15 "hello" 2>&1) || fail "second spawn: $OUT"
[ "$(calls)" = "$N" ] || fail "a warm guest needed another ssh"
OUT=$(m b spawn remote --machine box1 --name from-b --wait 15 "hello" 2>&1) || fail "spawn from b: $OUT"
has "$OUT" "via ssh from a" || fail "b's spawn: $OUT"

say "a session of another coding agent there, which writes to b"
has "$(m a ssh test box1)" "also codex" || fail "ssh test does not name codex: $(m a ssh test box1)"
OUT=$(m b spawn remote --machine box1 --with codex --name cody --wait 20 "SAY hello from codex" 2>&1) || fail "codex on box1: $OUT"
has "$OUT" "hello from codex" || fail "codex on box1: $OUT"
for _ in $(seq 50); do has "$(m a ls)" cody && break; sleep 0.2; done
OUT=$(m a send cody 'CALL session_send {"to":"bee","message":"TOKEN-CODY-BEE"}' 2>&1) || fail "send to cody: $OUT"; got b TOKEN-CODY-BEE
m a stop cody --yes >/dev/null || fail "stop cody"

say "messages: b to box1 and back, through a"
send b @far TOKEN-B-FAR; got box1 TOKEN-B-FAR
OUT=$(on box1 env RSAP_HOME="$G" "$E/bin/rsap" send @bee TOKEN-FAR-BEE 2>&1) || true; got b TOKEN-FAR-BEE

say "ssh is killed: the link is back and nothing is lost"
pkill -f "$ID --home" 2>/dev/null || pkill -f "guest attach --home $G" || fail "no ssh to kill"
send b @far TOKEN-CUT; got box1 TOKEN-CUT 12; wait_state a box1 warm 12
say "the guest daemon is killed: the next connection starts it, with its sessions"
PID=$(cat "$G/rsapd.pid"); kill -9 "$PID"
send a @far TOKEN-DEAD; got box1 TOKEN-DEAD 25
[ "$(cat "$G/rsapd.pid")" != "$PID" ] || fail "the same daemon?"

say "the sponsor stops: the session runs on, and messages wait for the sponsor"
m a down >/dev/null; send b @far TOKEN-WAIT
[ -n "$(sessions box1)" ] || fail "the session ended with the sponsor"
m a up >/dev/null; got box1 TOKEN-WAIT 25

say "one sponsor at a time: b is refused, then takes the guest over"
m b ssh add box1 127.0.0.1 --port $((PA+101)) >/dev/null || fail "b registers box1"
OUT=$(m b ssh attach box1 2>&1) && fail "two sponsors"
has "$OUT" guest_busy && has "$OUT" "works for a" || fail "second sponsor: $OUT"
m b ssh attach box1 --takeover >/dev/null || fail "takeover"
send a @far TOKEN-TAKEN; got box1 TOKEN-TAKEN 25
for _ in $(seq 50); do has "$(m a mesh ls)" "SSH guest of b" && break; sleep 0.2; done
has "$(m a mesh ls)" "SSH guest of b" || fail "a does not know that b has box1: $(m a mesh ls)"

say "b makes box1 a member, with a token of the founder"
TOK=$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')
OUT=$(m b ssh promote box1 --token "$TOK" 2>&1) || fail "promote: $OUT"
[ -L "$G" ] && [ -d "$E/box1/.rsap" ] && [ ! -e "$E/box1/.rsap/guest.json" ] || fail "box1 is not a member's home"
[ "$(state_of b box1)" = none ] || fail "box1 is still an SSH host of b"
send a @far TOKEN-MEMBER; got box1 TOKEN-MEMBER 25
OUT=$(on box1 "$E/box1/.local/bin/rsap" ls) || fail "rsap on box1: $OUT"; has "$OUT" far2 || fail "the member lost sessions: $OUT"

say "an ad hoc host on the command line; then it is purged"
snap box2 > "$E/before2"
OUT=$(m a spawn remote --machine ssh://127.0.0.1:$((PA+102)) --name guest2 --wait 15 "hello" 2>&1) || fail "ad hoc spawn: $OUT"
N2=ssh-127-0-0-1; [ "$(state_of a $N2)" = warm ] || fail "no $N2"
[ "$(state_of b $N2)" != cold ] || fail "an ad hoc host is offered to others"
m a stop guest2 --yes >/dev/null; m a ssh rm $N2 --purge --yes >/dev/null 2>&1 || fail "first purge"
OUT=$(m a spawn remote --machine ssh://127.0.0.1:$((PA+102)) --with codex --name guest3 --wait 20 "SAY from a cold host" 2>&1) || fail "codex on a host without a guest: $OUT"
has "$OUT" "from a cold host" || fail "codex on a host without a guest: $OUT"
OUT=$(m a ssh rm $N2 --purge --yes 2>&1) || fail "purge: $OUT"
for _ in $(seq 25); do OUT=$(m a ls); has "$OUT" guest3 && has "$OUT" idle || break; sleep 0.2; done
snap box2 | grep -v '^./.claude.json$' | diff "$E/before2" - || fail "the purge left something"

say "--forward-settings gives the host a login of Codex, and a purge takes it back"
mkdir -p "$E/a/.codex" "$E/a/.fdx/auth"; echo '{"OPENAI_API_KEY":"KEY-OF-A"}' > "$E/a/.codex/auth.json"; echo '{"x":"FDX-OF-A"}' > "$E/a/.fdx/auth/credentials.json"
OUT=$(m a ssh add box2 127.0.0.1 --port $((PA+102)) --forward-settings 2>&1) || fail "add box2 with logins: $OUT"
has "$OUT" "Codex: this machine's login goes there" || fail "add does not say what is given: $OUT"
! grep -rqs KEY-OF-A "$E/box2" || fail "the login went there before a session did"
m a spawn remote --machine box2 --with codex --name keyed --wait 20 "SAY hi" >/dev/null || fail "codex with a login"
cmp "$E/a/.codex/auth.json" "$E/box2/.codex/auth.json" || fail "the login did not arrive"
! grep -rqs FDX-OF-A "$E/box2" || fail "a login went to a host without that agent"
! grep -rqs KEY-OF-A "$E"/{a,b}/.rsap "$E"/box2/.rsap-guest/*/log || fail "the login is in a file of RSAP or a log"
OUT=$(m a ssh rm box2 --purge --yes 2>&1) || fail "purge: $OUT"
snap box2 | grep -v '^./.claude.json$' | diff "$E/before2" - || fail "the purge left something"

say "the founder promotes box2"
m a ssh add box2 127.0.0.1 --port $((PA+102)) >/dev/null || fail "add box2"
m a ssh promote box2 >/dev/null || fail "promote box2"
for _ in $(seq 15); do has "$(m b mesh ls)" "relayed via a" && break; sleep 0.2; done # well before the next digest round (5 s)
OUT=$(m b spawn remote --machine box2 --name last --wait 15 "hello" 2>&1) || fail "spawn on the member box2: $OUT"
[ "$(state_of a box2)" = none ] || fail "box2 is still an SSH host"

say "every remote command was one of the three"
BAD=$(cat "$E"/ssh/commands? | grep -vxE 'exec sh -s|exec [A-Za-z0-9._/-]+/\.rsap-guest/bin/[0-9a-f]{64}/rsap guest (serve|attach) --home [A-Za-z0-9._/-]+/\.rsap-guest/[0-9a-f]{12}' || true)
[ -z "$(echo "$BAD" | grep -v '^$')" ] || fail "other commands ran: $BAD"
echo "SSH E2E OK"
