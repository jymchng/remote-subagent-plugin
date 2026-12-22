#!/usr/bin/env bash
# PRD-24 and PRD-36 on ONE host: results, waiting, telling the parent, and worktrees, on two real daemons with a fake
# claude. The Agent calls go through `rsap hook pretooluse` as the plugin's do. No Claude Code or gateway needed.
#   tests/results_e2e.sh [WORKDIR]     (default /tmp/rsap-results; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-results}
PA=${RESULTS_PORT:-30787}
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "RESULTS FAIL: $*" >&2; for w in a b; do echo "--- $w"; tail -n 6 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
m() { local w=$1; shift; env -u CLAUDE_CODE_SESSION_ID ${SID:+CLAUDE_CODE_SESSION_ID=$SID} PATH="$E/bin:$PATH" HOME="$E/$w" FAKE_STATE="$E/$w/state" FAKE_CLAUDE_HOME="$E/$w/.claude" \
  RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 timeout 100 "$E/bin/rsap" "$@"; }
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

sid() { # the full Claude session ID of an alias
  local short; short=$(m "$1" resolve "@$2" --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"].split("/")[1])')
  PATH="$E/bin:$PATH" FAKE_STATE="$E/$1/state" FAKE_CLAUDE_HOME="$E/$1/.claude" claude agents --json --all | python3 -c 'import json,sys
print(next(a["sessionId"] for a in json.load(sys.stdin) if a["sessionId"].startswith(sys.argv[1])))' "$short"; }
agent() { # machine, calling session, type, prompt: what the model reads
  python3 -c 'import json,sys
print(json.dumps({"session_id":sys.argv[1],"cwd":"/","hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":sys.argv[2],"description":"t","prompt":sys.argv[3]}}))' "$2" "$3" "$4" | m "$1" hook pretooluse; }

say "a mesh of two; the sessions of b take 3 s for a turn"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
FAKE_TURN_DELAY_MS=3000 m b up >/dev/null

say "result and wait, for a session here and one on the other machine"
m a spawn local --name near --allow-spawn 1 --wait 10 "x" >/dev/null || fail "spawn near"
echo "from standard input" | m a spawn remote --machine b --name far --wait 0 - >/dev/null || fail "spawn far"
RC=0; OUT=$(m a result far 2>&1) || RC=$?; [ $RC = 8 ] && has "$OUT" working || fail "result of a working session: $RC $OUT"
RC=0; m a wait far --timeout 200ms >/dev/null 2>&1 || RC=$?; [ $RC = 8 ] || fail "a wait that times out exits $RC"
OUT=$(m a wait near far --timeout 60s) || fail "wait: $OUT"
has "$OUT" "reply to: x" && has "$OUT" "reply to: from standard input" || fail "wait: $OUT"
[ "$(m a result far --turn 1 --json | python3 -c 'import json,sys; r=json.load(sys.stdin); print(r["state"], r["turn"], r["turns"])')" = "done 1 1" ] || fail "result --json"
RC=0; m a result nobody >/dev/null 2>&1 || RC=$?; [ $RC = 6 ] || fail "result of nobody exits $RC"

say "send --wait prints the answer to that message"
m a stop far --yes >/dev/null
OUT=$(m a send --wait 60 far "what is new?" 2>"$E/err") || fail "send --wait: $OUT $(cat "$E/err")"
has "$OUT" "what is new?" || fail "send --wait: $OUT $(cat "$E/err")"

say "a session that did not wait for its worker is told when it is done"
NEAR=$(sid a near)
OUT=$(agent a "$NEAR" RemoteClaudeSession $'--machine b --name slow --wait 0\ncount the files')
has "$OUT" "Its answer will arrive" || fail "the spawn reply: $OUT"
OUT=$(agent a "$NEAR" LocalClaudeSession '/wait 30 slow'); has "$OUT" "slow (b/" && has "$OUT" "count the files" || fail "/wait: $OUT"
OUT=$(agent a "$NEAR" LocalClaudeSession '@slow /result'); has "$OUT" "finished" || fail "/result: $OUT"
for _ in $(seq 100); do TOLD=$(grep -c 'a session you started, has finished its turn' "$E/a/state/argv.jsonl" || true); [ "$TOLD" = 0 ] || break; sleep 0.2; done
[ "$TOLD" = 1 ] || fail "the parent was told $TOLD times"
[ "$(cat "$E/b/.rsap/notify.json")" = "{}" ] || fail "b still has something to tell: $(cat "$E/b/.rsap/notify.json")"
OUT=$(agent a "$NEAR" RemoteClaudeSession $'--machine b --name quiet --wait 0 --notify off\nx'); has "$OUT" "/result" || fail "--notify off: $OUT"

say "a worktree of its own, on the other machine"
R="$E/repo"; git init -q -b main "$R"; echo one > "$R/f"; git -C "$R" add .
git -C "$R" -c user.name=t -c user.email=t@localhost commit -q -m x
OUT=$(m a spawn remote --machine b --name wt --cwd "$R" --worktree main --wait 0 "x") || fail "spawn --worktree: $OUT"
has "$OUT" "branch:  rsap/wt" && has "$OUT" "$R/.claude/worktrees/wt" || fail "spawn --worktree: $OUT"
[ "$(cat "$R/.claude/worktrees/wt/f")" = one ] && [ -z "$(git -C "$R" status --porcelain)" ] || fail "the worktree"
if OUT=$(m a spawn remote --machine b --cwd "$R" --worktree nope "x" 2>&1); then fail "a base that is not there: $OUT"; fi
has "$OUT" "no branch or commit" || fail "a base that is not there: $OUT"
if OUT=$(m a spawn remote --machine b --worktree main "x" 2>&1); then fail "--worktree without --cwd: $OUT"; fi
echo "RESULTS E2E OK"
