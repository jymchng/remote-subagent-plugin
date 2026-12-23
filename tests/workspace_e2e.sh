#!/usr/bin/env bash
# PRD-25 and PRD-28 on ONE host: a repository handed to a session, its work fetched back, single copies, sessions moved
# between machines, and the MCP server, on two real daemons with a fake claude. No Claude Code or gateway needed.
#   tests/workspace_e2e.sh [WORKDIR]     (default /tmp/rsap-workspace; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-workspace}
PA=${WORKSPACE_PORT:-30797}
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "WORKSPACE FAIL: $*" >&2; for w in a b; do echo "--- $w"; tail -n 8 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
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
get() { python3 -c 'import json,sys
v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[k]
print(v)' "$1"; }
g() { git -C "$1" -c user.name=t -c user.email=t@localhost "${@:2}"; }
id_of() { m "$1" resolve "@$2" --json | get id; }

say "a mesh of two"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
m b up >/dev/null
R="$E/repo"; git init -q -b main "$R"; echo one > "$R/f"; head -c 300000 /dev/urandom > "$R/big"; mkdir "$R/sub"; echo s > "$R/sub/s"
g "$R" add .; g "$R" commit -q -m first
echo changed > "$R/f"; echo KEY > "$R/.env"; echo new > "$R/untracked"
BEFORE=$(git -C "$R" status --porcelain=v2 --branch; cat "$R/f")

say "a hand-off to the other machine"
OUT=$(cd "$R/sub" && m a spawn remote --machine b --name w1 --repo . --wait 10 "x") || fail "spawn --repo: $OUT"
has "$OUT" "branch:  rsap/w1" && has "$OUT" "untracked" || fail "spawn --repo: $OUT"
D=$(cd "$R" && m a peek w1 --json | get cwd); [ "$(basename "$D")" = sub ] || fail "the session works in $D"
D=$(dirname "$D")
[ "$(cat "$D/f")" = changed ] && has "$(git -C "$D" diff)" "+changed" || fail "the change did not arrive"
[ ! -e "$D/.env" ] && [ ! -e "$D/untracked" ] || fail "a file that must not be sent was sent"
FIRST=$(grep '"op":"handoff"' "$E/a/.rsap/audit.log" | tail -1 | get bytes)
OUT=$(cd "$R" && m a spawn remote --machine b --name w2 --repo . --repo-untracked --wait 0 "x") || fail "second hand-off: $OUT"
SECOND=$(grep '"op":"handoff"' "$E/a/.rsap/audit.log" | tail -1 | get bytes)
[ $((SECOND * 20)) -lt "$FIRST" ] || fail "the second hand-off sent $SECOND bytes, the first $FIRST"
D2=$(m a peek w2 --json | get cwd); [ -e "$D2/untracked" ] && [ ! -e "$D2/.env" ] || fail "--repo-untracked"
if OUT=$(m a spawn remote --machine b --repo "$E/bin" "x" 2>&1); then fail "no repository: $OUT"; fi
has "$OUT" no_repository || fail "no repository: $OUT"

say "its work comes back as a branch"
echo ready > "$D/result"; g "$D" add result; g "$D" commit -q -m "by w1"; echo half > "$D/half"
OUT=$(cd "$R" && m a fetch w1) || fail "fetch: $OUT"
has "$OUT" "2 commit(s)" || fail "fetch: $OUT"
[ "$(git -C "$R" show rsap/w1:result)" = ready ] && [ "$(git -C "$R" show rsap/w1:half)" = half ] || fail "the branch"
[ "$BEFORE" = "$(git -C "$R" status --porcelain=v2 --branch; cat "$R/f")" ] || fail "fetch changed the repository's own state"
OUT=$(cd "$R" && m a fetch w1); has "$OUT" "Nothing new" || fail "fetch again: $OUT"
OUT=$(printf '%s' '{"session_id":"s","cwd":"'"$R"'","hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":"RemoteClaudeSession","description":"t","prompt":"@w2 /fetch"}}' | m a hook pretooluse)
has "$OUT" "rsap/w2" || fail "/fetch: $OUT"
git init -q "$E/other"; g "$E/other" commit -q --allow-empty -m x
if OUT=$(m a fetch w1 --into "$E/other" 2>&1); then fail "fetch into another repository: $OUT"; fi
has "$OUT" unrelated_repository || fail "fetch into another repository: $OUT"

say "single copies"
echo hello > "$E/x.txt"
m a cp "$E/x.txt" w2: >/dev/null && [ "$(cat "$D2/x.txt")" = hello ] || fail "cp to the session"
m a cp w2:sub "$E/back" >/dev/null && [ "$(cat "$E/back/s")" = s ] || fail "cp from the session"
for p in ../../etc/passwd /etc/passwd; do
  RC=0; OUT=$(m a cp "w2:$p" "$E/no" 2>&1) || RC=$?; [ $RC != 0 ] && has "$OUT" bad_path && [ ! -e "$E/no" ] || fail "cp w2:$p: $RC $OUT"
done
ln -s /etc/passwd "$D2/link"; if OUT=$(m a cp w2:link "$E/no" 2>&1); then fail "cp of a link that leads out: $OUT"; fi

say "a session moves, with its files, its conversation and its alias"
OLD=$(id_of a w2); UUIDS=$(find "$E/b/.claude/projects" -name "${OLD#b/}*.jsonl")
OUT=$(m a move w2 a) || fail "move: $OUT"
NEW=$(id_of a w2); [ "$NEW" = "a/${OLD#b/}" ] || fail "after the move, w2 is $NEW"
[ "$(id_of b w2)" = "$NEW" ] && [ "$(m b resolve "$OLD" --json | get id)" = "$NEW" ] || fail "b does not know where w2 is"
D3=$(m b peek w2 --json | get cwd); has "$D3" "$E/a/.rsap/work/w2/" || fail "it works in $D3"
[ "$(cat "$D3/f")" = changed ] && [ "$(cat "$D3/x.txt")" = hello ] && [ "$(git -C "$D3" symbolic-ref --short HEAD)" = rsap/w2 ] || fail "the files"
m a wait w2 --timeout 20s >/dev/null; [ "$(m a result w2 --json | get turns)" = 2 ] || fail "the conversation did not go on"
! has "$(cat "$E/a/state/events.log")" copy-created || fail "claude made a copy"
! has "$(m a ls)" "$OLD" || fail "ls shows the old address"
[ -n "$UUIDS" ] && ! grep -q "${OLD#b/}" <(ls "$E/b/state/db") || fail "b still has the job"
OUT=$(m b send --wait 30 "$OLD" "after the move") || fail "send to the old address: $OUT"
has "$OUT" "after the move" || fail "send to the old address: $OUT"

say "and back; a directory that is no repository; a busy one stays"
OUT=$(m b move w2 b --cwd "$D2") || fail "back: $OUT"
[ "$(id_of a w2)" = "$OLD" ] && [ "$(m a peek w2 --json | get cwd)" = "$D2" ] || fail "back"
[ "$(m a wait w2 --timeout 20s --json >/dev/null; m a result w2 --json | get turns)" = 4 ] || fail "turns after the way back"
! has "$(cat "$E/b/state/events.log")" copy-created || fail "claude made a copy on the way back"
mkdir "$E/plain"; echo p > "$E/plain/p"
m a spawn local --name plain --cwd "$E/plain" --wait 10 x >/dev/null; m a move plain auto >/dev/null || fail "move plain"
D4=$(m a peek plain --json | get cwd); has "$D4" "$E/b/.rsap/work/plain/plain" && [ "$(cat "$D4/p")" = p ] || fail "plain: $D4"
m b wait plain --timeout 20s >/dev/null
FAKE_TURN_DELAY_MS=4000 m b restart >/dev/null; m a send plain "long work" >/dev/null; sleep 1.5
if OUT=$(m a move plain a 2>&1); then fail "a busy session moved: $OUT"; fi
has "$OUT" session_busy || fail "a busy session: $OUT"
m a wait plain --timeout 30s >/dev/null || fail "plain after the refusal"
for op in handoff fetch copy move; do grep -q "\"op\":\"$op\".*\"bytes\":" "$E/a/.rsap/audit.log" "$E/b/.rsap/audit.log" || fail "no audit record of $op with its size"; done

say "MCP"
mcp() { local w=$1; shift; { echo '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}'
  echo '{"jsonrpc":"2.0","method":"notifications/initialized"}'; printf '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"%s","arguments":%s}}\n' "$1" "$2"; sleep "${3:-1}"; } | m "$w" mcp | tail -1; }
ME=$(basename "$(ls "$E"/b/.claude/projects/*/"$(id_of a w1 | cut -d/ -f2)"*.jsonl)" .jsonl)
OUT=$(mcp a mesh_sessions '{}'); has "$OUT" "$(id_of a w1)" && ! has "$OUT" isError || fail "mesh_sessions: $OUT"
SID=$ME; OUT=$(RSAP_DISABLE=1 mcp b session_result '{"session":"plain"}'); has "$OUT" "long work" || fail "session_result: $OUT"
OUT=$(mcp b session_stop '{"session":"plain"}'); has "$OUT" not_yours && has "$OUT" isError || fail "session_stop of another's: $OUT"
SID=""; OUT=$(mcp b session_stop '{"session":"plain","force":true}'); has "$OUT" caller_unknown || fail "session_stop by nobody: $OUT"
SID=$ME; OUT=$(mcp b session_stop '{"session":"plain","force":true}' 5); has "$OUT" stopped || fail "session_stop --force: $OUT"; SID=""
OUT=$(cd "$R" && mcp a workspace_fetch '{"session":"w1","branch":"via-mcp"}' 4); has "$OUT" via-mcp && git -C "$R" rev-parse -q --verify via-mcp >/dev/null || fail "workspace_fetch: $OUT"
m a down >/dev/null; OUT=$(mcp a mesh_machines '{}'); has "$OUT" "rsap up" && has "$OUT" isError || fail "with the daemon down: $OUT"
if RSAP_MCP=0 m a mcp </dev/null >/dev/null 2>&1; then fail "RSAP_MCP=0"; fi
echo "WORKSPACE E2E OK"
