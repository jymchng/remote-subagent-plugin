#!/usr/bin/env bash
# PRD-25 and PRD-28 with REAL Claude Code sessions, on two daemons with homes of their own on one host: a session gets a
# repository, works on it, its work is fetched; it moves to the other machine and back and still knows what was said; a
# session that RSAP started reads another one's answer with the MCP tools.
# Needs: claude, go, git, python3, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED.
#   tests/w10_workspace_e2e.sh [WORKDIR]     (default /tmp/rsap-w10)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w10}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
PA=${W10_PORT:-30817}
say()  { echo "== $*"; }
fail() { echo "W10 WORKSPACE FAIL: $*" >&2; m a ls >&2 || true; for w in a b; do tail -n 5 "$E/$w/.rsap/log/rsapd.log" >&2 || true; done; exit 1; }
m() { local w=$1; shift; HOME="$E/$w" RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 "$E/bin/rsap" "$@"; }
cleanup() {
  [ -x "$E/bin/rsap" ] || return 0
  for s in w1 iso reader; do m a stop "$s" --yes >/dev/null 2>&1 || true; done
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
R=$E/repo; git init -q -b main "$R"; echo "The code word is PELICAN." > "$R/note.txt"; git -C "$R" add .
git -C "$R" -c user.name=t -c user.email=t@localhost commit -q -m x
echo "The second code word is HERON." >> "$R/note.txt"
git -C "$R" config user.name t; git -C "$R" config user.email t@localhost

say "a repository goes to b, the work comes back"
m a spawn remote --machine b --name w1 --repo "$R" --wait 0 "Read note.txt. Write only the first code word to a new file answer.txt and commit that file alone with git (git add answer.txt; git commit -m answer). Then answer with the output of: git diff --stat" || fail "spawn"
OUT=$(m a wait w1 --timeout 5m 2>&1) || fail "w1: $OUT"; echo "w1: $OUT"
(cd "$R" && m a fetch w1) || fail "fetch"
[[ $(git -C "$R" show rsap/w1:answer.txt) = *PELICAN* ]] && [[ $(git -C "$R" show rsap/w1:note.txt) = *HERON* ]] || fail "the branch"
[ ! -e "$R/answer.txt" ] && [ "$(git -C "$R" symbolic-ref --short HEAD)" = main ] || fail "the repository was touched"
m a peek w1

say "it moves to a, and back"
OLD=$(m a resolve w1 --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
for to in a b; do
  m a move w1 $to || fail "move to $to"
  m a wait w1 --timeout 3m >/dev/null 2>&1 || fail "the turn after the move to $to"
  OUT=$(m a send --wait 180 "$OLD" "Without reading any file: what was the SECOND code word in note.txt? Then run pwd. Answer in one line: <word> <directory>. Plain text, do not send a message." 2>/dev/null) || fail "send after the move to $to"
  echo "on $to: $OUT"
  [[ $OUT = *HERON* ]] && [[ $OUT = *"$E/$to/.rsap/work/w1/"* ]] || fail "after the move to $to: $OUT"
done
[ "$(m a ls | grep -c '/')" -ge 1 ] || fail ls

say "a session in a repository that was there works in a worktree of its own; its work is fetched and moves all the same"
S=$E/shared; git clone -q "$R" "$S"; git -C "$S" config user.name t; git -C "$S" config user.email t@localhost
m b trust "$S" "$E/b/.rsap/work" >/dev/null || fail trust
m a spawn remote --machine b --name iso --cwd "$S" --wait 0 "Create the file made.txt with the text FINCH in this repository. Do not commit it. Then answer: done." >/dev/null || fail "spawn iso"
m a wait iso --timeout 5m >/dev/null 2>&1 || fail "iso"
echo "iso works in $(m a peek iso --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["cwd"])')"
(cd "$R" && m a fetch iso) || fail "fetch iso"
[[ $(git -C "$R" show rsap/iso:made.txt) = *FINCH* ]] || fail "iso: the branch"
m a move iso a || fail "move iso"
m a wait iso --timeout 3m >/dev/null 2>&1 || fail "iso after the move"
OUT=$(m a send --wait 300 iso "Append the line WREN to made.txt, then run: pwd; cat made.txt. Answer with their output as plain text." 2>/dev/null) || fail "send iso"
echo "iso: $OUT"
[[ $OUT = *WREN* ]] && [[ $OUT = *"$E/a/.rsap/work/iso/"* ]] || fail "iso after the move: $OUT"
[[ $(cat "$E"/a/.rsap/work/iso/*/made.txt) = *WREN* ]] || fail "iso does not work in the directory it moved to"

say "a session that RSAP started uses the MCP tools"
m b spawn local --name reader --wait 0 "Use the MCP tools of the server rsap (load them with ToolSearch if needed; do not use Bash or the rsap command). First call mesh_sessions, then session_result with session w1. Answer in one line: the number of sessions, and the bird that w1 named. Plain text." >/dev/null || fail "spawn reader"
for _ in $(seq 50); do m a ls | grep -q " reader " && break; sleep 0.2; done # b started it: a hears its name a moment later
OUT=$(m a wait reader --timeout 5m 2>&1) || fail "reader: $OUT"; echo "reader: $OUT"
[[ $OUT = *HERON* || $OUT = *eron* ]] || fail "reader: $OUT"
grep -h -o '"name":"mcp__[a-z_]*rsap[a-z_]*"' "$E"/b/.claude/projects/*/*.jsonl | sort | uniq -c | grep session_result || fail "the MCP tool was not called"
echo "W10 WORKSPACE OK"
