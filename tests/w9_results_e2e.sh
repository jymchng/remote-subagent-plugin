#!/usr/bin/env bash
# PRD-24 and PRD-36 with REAL Claude Code sessions: a coordinator starts a worker in a Git worktree, does not wait, and
# is told the answer when the worker is done; a session that wants a permission is reported as needs_input.
# Needs: claude, go, git, python3, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED.
#   tests/w9_results_e2e.sh [WORKDIR]     (default /tmp/rsap-w9)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w9}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
fail() { echo "W9 RESULTS FAIL: $*" >&2; "$E/bin/rsap" ls --tree >&2 || true; exit 1; }
export HOME=$E/home RSAP_HOME=$E/home/.rsap RSAP_MACHINE=w9 RSAP_HOOK_ADDR=127.0.0.1:0
cleanup() {
  [ -x "$E/bin/rsap" ] || return 0
  for a in coord worker asker; do "$E/bin/rsap" stop "$a" --yes >/dev/null 2>&1 || true; done
  "$E/bin/rsap" down >/dev/null 2>&1 || true
}
trap cleanup EXIT
rm -rf "$E"; mkdir -p "$E/bin" "$RSAP_HOME" "$HOME/.claude"
( cd "$P" && HOME=$(getent passwd "$(id -u)" | cut -d: -f6) CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"
export PATH="$E/bin:$PATH" ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN CLAUDE_CONFIG_DIR CLAUDE_CODE_SESSION_ID
cat > "$RSAP_HOME/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL","RSAP_DISABLE":"1"}}
JSON
R=$E/repo
printf '{"hasCompletedOnboarding":true,"projects":{"%s":{"hasTrustDialogAccepted":true}}}' "$R" > "$HOME/.claude.json"
git init -q -b main "$R"; echo "The code word is PELICAN." > "$R/note.txt"; git -C "$R" add .
git -C "$R" -c user.name=t -c user.email=t@localhost commit -q -m x
rsap install-plugin >/dev/null || fail "install-plugin"
rsap up || fail "rsap up"

rsap spawn local --name coord --allow-spawn 1 --cwd "$R" --wait 0 "Call the Agent tool once, with subagent_type LocalClaudeSession, description \"read\", and exactly this prompt (four flags, then the task on the next line):
--name worker --model $MODEL --wait 0 --worktree HEAD
Run: sleep 15. Then read note.txt in the current directory, write the code word to a file answer.txt there, and tell me the code word and the output of: git branch --show-current
After that call end your turn at once: do not wait, do not call any other tool. You will get a message from the worker later. When it comes, answer it only with one line: GOT <the code word> <the branch>. Never send a message." || fail "spawn"
OUT=$(rsap wait coord --timeout 5m 2>&1) || fail "the coordinator's first turn: $OUT"
echo "coordinator, turn 1: $OUT"
OUT=$(rsap wait worker --timeout 5m 2>&1) || fail "the worker: $OUT"
echo "worker: $OUT"
[ -s "$R/.claude/worktrees/worker/answer.txt" ] && [ ! -e "$R/answer.txt" ] || fail "the worker did not work in its worktree"
OUT=""
for _ in $(seq 60); do OUT=$(rsap result coord --turn 2 2>/dev/null) && [ -n "$OUT" ] && break; sleep 2; done
echo "coordinator, turn 2: $OUT"
case "$OUT" in *GOT*PELICAN*rsap/worker*) ;; *) fail "the coordinator was not told" ;; esac
OUT=$(rsap send --wait 120 worker "What was the code word? Answer with that word only, as plain text. Do not use a tool." 2>/dev/null) || fail "send --wait"
case "$OUT" in *PELICAN*) ;; *) fail "send --wait: $OUT" ;; esac

rsap spawn local --name asker --mode default --cwd "$R" --wait 0 "Use the Bash tool to run: touch /var/tmp/rsap-w9-never" >/dev/null || fail "spawn asker"
RC=0; OUT=$(rsap wait asker --timeout 2m 2>&1) || RC=$?
echo "asker: exit $RC: $OUT"
[ $RC = 9 ] && [[ $OUT = *"permission prompt"* ]] || fail "a session that wants a permission: exit $RC, want 9"
echo "W9 RESULTS OK"
