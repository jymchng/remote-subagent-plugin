#!/usr/bin/env bash
# PRD-29 on ONE host: sessions that start sessions, on two real daemons with a fake claude. The Agent calls go through
# `rsap hook pretooluse` as the plugin's do. No Claude Code or gateway needed.
#   tests/nested_e2e.sh [WORKDIR]     (default /tmp/rsap-nested; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-nested}
PA=${NESTED_PORT:-30777}
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "NESTED FAIL: $*" >&2; for w in a b; do echo "--- $w"; tail -n 6 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
m() { local w=$1; shift; env -u CLAUDE_CODE_SESSION_ID ${SID:+CLAUDE_CODE_SESSION_ID=$SID} PATH="$E/bin:$PATH" HOME="$E/$w" FAKE_STATE="$E/$w/state" FAKE_CLAUDE_HOME="$E/$w/.claude" \
  RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 RSAP_DELIVERY_INTERVAL=0s timeout 100 "$E/bin/rsap" "$@"; }
SID=""
cleanup() { SID=""; for w in a b; do
  [ -x "$E/bin/rsap" ] || continue
  for s in $(m "$w" ls --json 2>/dev/null | python3 -c 'import json,sys
for e in json.load(sys.stdin)["entities"]:
    if e["id"].startswith(sys.argv[1]+"/") and e["status"] in ("busy","idle"): print(e["id"])' "$w" 2>/dev/null); do m "$w" stop "$s" --yes >/dev/null 2>&1 || true; done
  m "$w" down >/dev/null 2>&1 || true; done; }
trap 'cleanup; rm -rf "$E"' EXIT
rm -rf "$E"; mkdir -p "$E"/{a,b}/{state,.claude} "$E/bin"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude) || fail "build"

field() { m "$1" ls --json | python3 -c 'import json,sys
print(next((str(e.get(sys.argv[2],"")) for e in json.load(sys.stdin)["entities"] if e["alias"]==sys.argv[1]),"none"))' "$2" "$3"; }
wait_for() { local v=""; for _ in $(seq 60); do v=$(field "$1" "$2" "$3") || v=""; [ "$v" = "$4" ] && return 0; sleep 0.2; done; fail "$1 sees $3 of $2 as '$v', want '$4'"; }
sid() { # the full Claude session ID of an alias
  local short; short=$(field "$1" "$2" id); short=${short#*/}
  PATH="$E/bin:$PATH" FAKE_STATE="$E/$1/state" FAKE_CLAUDE_HOME="$E/$1/.claude" claude agents --json --all | python3 -c 'import json,sys
print(next(a["sessionId"] for a in json.load(sys.stdin) if a["sessionId"].startswith(sys.argv[1])))' "$short"; }
agent() { # machine, calling session, type, prompt: what the model reads
  python3 -c 'import json,sys
print(json.dumps({"session_id":sys.argv[1],"cwd":"/","hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":sys.argv[2],"description":"t","prompt":sys.argv[3]}}))' "$2" "$3" "$4" | m "$1" hook pretooluse; }

say "a mesh of two"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"; m b up >/dev/null

say "a session without the right starts nothing, with the Agent tool or the command"
m a spawn local --name plain --wait 10 "x" >/dev/null || fail "spawn plain"
PLAIN=$(sid a plain)
OUT=$(agent a "$PLAIN" LocalClaudeSession $'--name no1\nhello'); has "$OUT" depth_exceeded || fail "Agent call of a plain session: $OUT"
SID=$PLAIN; if OUT=$(m a spawn local --name no2 "hello" 2>&1); then fail "rsap spawn in a plain session: $OUT"; fi; SID=""
has "$OUT" depth_exceeded || fail "rsap spawn in a plain session: $OUT"

say "a coordinator with --allow-spawn 1 starts three workers on two machines"
m a spawn local --name coord --allow-spawn 1 --wait 10 "x" >/dev/null || fail "spawn coord"
CO=$(sid a coord)
grep -rqs '"RSAP_SPAWN_DEPTH":"1"' "$E/a/.rsap" || fail "the coordinator's settings lack its right"
for w in "w1 LocalClaudeSession" "w2 RemoteClaudeSession" "w3 RemoteClaudeSession"; do
  F=""; [ "${w#* }" = LocalClaudeSession ] || F=" --machine b"
  OUT=$(agent a "$CO" "${w#* }" "--name ${w% *}$F"$'\nhello '"${w% *}")
  has "$OUT" "Started" && has "$OUT" "first reply" || fail "worker ${w% *}: $OUT"
done
wait_for b w3 depth 2; wait_for b w3 root "$(field a coord id)"; wait_for a w2 parent "$(field a coord id)"
OUT=$(agent b "$(sid b w3)" LocalClaudeSession $'--name no3\nhello'); has "$OUT" depth_exceeded || fail "a worker started a session: $OUT"
OUT=$(agent a "$CO" LocalClaudeSession $'--name no4 --allow-spawn 1\nhello'); has "$OUT" depth_exceeded || fail "a right was passed on that is not there: $OUT"
OUT=$(m a ls --tree); has "$OUT" "  $(field a w1 id)" || fail "ls --tree: $OUT"
grep -q '"op":"spawn".*"root":"a/.*"depth":2' "$E/b/.rsap/audit.log" || fail "root and depth are not in b's audit trail"

say "the machine that runs the session checks for itself: a daemon with looser limits does not help"
m a down >/dev/null; export RSAP_SPAWN_MAX_DEPTH=9; m a up >/dev/null; unset RSAP_SPAWN_MAX_DEPTH
wait_for a w3 status idle
m a spawn local --name deep --allow-spawn 4 --wait 10 "x" >/dev/null || fail "spawn deep"
wait_for b deep depth 1
OUT=$(agent a "$(sid a deep)" RemoteClaudeSession $'--name no5 --machine b --allow-spawn 3\nhello'); has "$OUT" "on b (spawn.max_depth)" || fail "b accepted a session that may go 5 deep: $OUT"
m a down >/dev/null; m a up >/dev/null; wait_for a w3 status idle

say "told to start many more, the coordinator is stopped at 16 running ones"
N=3; for i in $(seq 4 20); do OUT=$(agent a "$CO" LocalClaudeSession "--name w$i --wait 0"$'\nhello'); if has "$OUT" Started; then N=$((N+1)); else break; fi; done
has "$OUT" tree_budget || fail "no limit: $OUT"; [ "$N" = 16 ] || fail "$N sessions run, not 16"

say "stop --tree ends all of it, on both machines, and nothing else"
if m a stop --tree @coord </dev/null >/dev/null 2>&1; then fail "it did not ask"; fi
OUT=$(m a stop --tree @coord --yes) || fail "stop --tree: $OUT"
[ "$(echo "$OUT" | grep -c '^stopped ')" = 17 ] || fail "stopped: $OUT"
case "$(echo "$OUT" | tail -n 1)" in *"(coord)") ;; *) fail "the coordinator was not the last: $OUT" ;; esac
wait_for b w3 status stopped; wait_for a coord status stopped
case "$(field a plain status)" in busy|idle) ;; *) fail "a session outside the tree was stopped" ;; esac
echo "NESTED E2E OK"
