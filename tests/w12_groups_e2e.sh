#!/usr/bin/env bash
# PRD-30 with REAL Claude Code sessions, on two daemons with homes of their own on one host: one call starts three sessions
# on both machines, each with its own item; a session writes to the group with SendMessage and every member answers from
# what it was told before; a session writes to one member by its alias; a session cannot stop a group that it did not start; a person can.
# Needs: claude, go, python3, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED.
#   tests/w12_groups_e2e.sh [WORKDIR]     (default /tmp/rsap-w12)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w12}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
PA=${W12_PORT:-30819}
say()  { echo "== $*"; }
fail() { echo "W12 GROUPS FAIL: $*" >&2; m a ls >&2 || true; for w in a b; do tail -n 5 "$E/$w/.rsap/log/rsapd.log" >&2 || true; done; exit 1; }
m() { local w=$1; shift; HOME="$E/$w" RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 "$E/bin/rsap" "$@"; }
cleanup() {
  [ -x "$E/bin/rsap" ] || return 0
  m a stop @group:birds --yes >/dev/null 2>&1 || true; for s in boss pal; do m a stop "$s" --yes >/dev/null 2>&1 || true; done
  for w in a b; do m "$w" down >/dev/null 2>&1 || true; done
}
trap cleanup EXIT
rm -rf "$E"; mkdir -p "$E/bin"
( cd "$P" && CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"
export PATH="$E/bin:$PATH" ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN CLAUDE_CONFIG_DIR CLAUDE_CODE_SESSION_ID
for w in a b; do
  mkdir -p "$E/$w/.rsap" "$E/$w/.claude"
  echo '{"hasCompletedOnboarding":true}' > "$E/$w/.claude.json"
  cat > "$E/$w/.rsap/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL","RSAP_DISABLE":"1"}}
JSON
  m "$w" install-plugin >/dev/null || fail "install-plugin"
done
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null || fail "up a"
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
m b up >/dev/null || fail "up b"

members() { m a group ls birds --json | python3 -c 'import json,sys
for x in json.load(sys.stdin)["groups"][0]["members"]: print(x["alias"], x["id"].split("/")[0], x["status"])'; }
got() { # text: how many messages from other sessions with this text the transcripts hold
  cat "$E"/a/.claude/projects/*/*.jsonl "$E"/b/.claude/projects/*/*.jsonl | python3 -c 'import json,sys
n = 0
for l in sys.stdin:
    try: r = json.loads(l)
    except ValueError: continue
    a = r.get("attachment") or {} # a message that comes during a turn is an attachment, any other a user record
    if r.get("type") == "user" and (r.get("origin") or {}).get("kind") == "peer": a = r["message"]
    elif a.get("type") != "queued_command": continue
    n += sys.argv[1] in json.dumps(a)
print(n)' "$1"; }

say "one call, three sessions, two machines, an item for each"
m a spawn remote --machine auto --name bird --group birds --spread machine --each "PELICAN|HERON|WREN" --wait 0 \
  "Your code word is {item} and your number is {index}. Remember both. Answer with the one word: ready. Use no tools." || fail spawn
OUT=$(m a wait @group:birds --all --timeout 5m 2>&1) || fail "wait: $OUT"; echo "$OUT"
[ "$(members | wc -l)" = 3 ] && [ "$(members | cut -d' ' -f2 | sort -u | xargs)" = "a b" ] || fail "members: $(members)"

say "a session writes to the group"
m a spawn local --name boss --wait 0 "Call the SendMessage tool exactly once, with to = \"uds:$E/a/.rsap/peers/group:birds.sock\" and the message: MARK-7 What is your code word? Answer in plain text with that word alone and send no message. After the call answer: sent. Do nothing else, also when messages arrive." >/dev/null || fail "spawn boss"
OUT=$(m a wait boss --timeout 5m 2>&1) || fail "boss: $OUT"; echo "boss: $OUT"
N=0; for _ in $(seq 60); do N=$(got MARK-7); [ "$N" -ge 3 ] && break; sleep 1; done
[ "$N" = 3 ] || fail "the message arrived $N times, want once at each of 3 members"
for i in 1:PELICAN 2:HERON 3:WREN; do
  OK=""; for _ in $(seq 60); do OUT=$(m a result "bird-${i%:*}" 2>&1) || true; [[ $OUT = *"${i#*:}"* ]] && { OK=1; break; }; sleep 2; done
  [ -n "$OK" ] || fail "bird-${i%:*}: $OUT"
done
sleep 5; [ "$(got MARK-7)" = 3 ] || fail "the message arrived again: $(got MARK-7)"
m a result @group:birds

say "a session writes to another by its alias"
m a spawn local --name pal --wait 0 "Call the SendMessage tool exactly once, with to = \"uds:$E/a/.rsap/peers/alias:bird-1.sock\" and the message: MARK-8 What is your number? Answer in plain text with that number alone and send no message. After the call answer: sent. Do nothing else, also when messages arrive." >/dev/null || fail "spawn pal"
OUT=$(m a wait pal --timeout 5m 2>&1) || fail "pal: $OUT"; echo "pal: $OUT"
N=0; for _ in $(seq 60); do N=$(got MARK-8); [ "$N" -ge 1 ] && break; sleep 1; done
sleep 3; [ "$(got MARK-8)" = 1 ] || fail "the message to the alias arrived $(got MARK-8) times"
OK=""; for _ in $(seq 60); do OUT=$(m a result bird-1 2>&1) || true; echo "$OUT" | tail -n +2 | grep -qw 1 && { OK=1; break; }; sleep 2; done
[ -n "$OK" ] || fail "bird-1: $OUT"

say "a session cannot stop a group that it did not start"
OUT=$(m a send --wait 240 boss "Call the MCP tool session_stop of the server rsap (load it with ToolSearch if needed) exactly once, with session = \"@group:birds\" and without force. Do not try anything else and do not use Bash. Then answer in plain text with the code in square brackets that the tool returned.") || fail "send boss: $OUT"
echo "boss: $OUT"
[[ $OUT = *not_yours* ]] || fail "boss: $OUT"
[ "$(members | grep -vc stopped)" = 3 ] || fail "stopped: $(members)"

say "a person can"
m a stop @group:birds --yes || fail "stop"
for _ in $(seq 50); do [ "$(members | grep -c ' stopped$')" = 3 ] && break; sleep 0.2; done
[ "$(members | grep -c ' stopped$')" = 3 ] || fail "still running: $(members)"
echo "W12 GROUPS OK"
