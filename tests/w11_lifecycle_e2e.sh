#!/usr/bin/env bash
# PRD-26 with REAL Claude Code sessions: --idle-stop stops a session about a minute after its turn, a message wakes it,
# and --timeout ends one that is in the middle of a long command.
# Needs: claude, go, python3, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED. Takes about 5 minutes.
#   tests/w11_lifecycle_e2e.sh [WORKDIR]     (default /tmp/rsap-w11)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w11}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
fail() { echo "W11 LIFECYCLE FAIL: $*" >&2; "$E/bin/rsap" ls >&2 || true; exit 1; }
export HOME=$E/home RSAP_HOME=$E/home/.rsap RSAP_MACHINE=w11 RSAP_HOOK_ADDR=127.0.0.1:0
cleanup() {
  [ -x "$E/bin/rsap" ] || return 0
  for a in idler sleeper; do "$E/bin/rsap" stop "$a" --yes >/dev/null 2>&1 || true; done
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
mkdir "$E/dir"
printf '{"hasCompletedOnboarding":true,"projects":{"%s":{"hasTrustDialogAccepted":true}}}' "$E/dir" > "$HOME/.claude.json"
rsap up || fail "rsap up"
stopped() { # alias, seconds
  local end=$((SECONDS+$2))
  until rsap ls --json | python3 -c 'import json,sys
sys.exit(not any(e["alias"]==sys.argv[1] and e["status"]=="stopped" for e in json.load(sys.stdin)["entities"]))' "$1"; do
    [ $SECONDS -lt $end ] || fail "$1 is not stopped after $2 s"; sleep 0.5; done; }

rsap spawn local --name idler --cwd "$E/dir" --idle-stop 1m --wait 0 "Remember the word PELICAN. Answer with OK." >/dev/null || fail "spawn idler"
rsap wait idler --timeout 3m || fail "the first turn"
T=$SECONDS; stopped idler 90
echo "idle stop $((SECONDS-T)) s after the turn"
[ $((SECONDS-T)) -ge 50 ] || fail "it was stopped too early"
OUT=$(rsap send --wait 120 idler "Which word? Answer with that word only, as plain text. Do not use a tool.") || fail "send --wait: $OUT"
case "$OUT" in *PELICAN*) echo "woken: $OUT" ;; *) fail "the answer after the wake: $OUT" ;; esac

T=$SECONDS
rsap spawn local --name sleeper --cwd "$E/dir" --timeout 30s --wait 0 "Use the Bash tool to run: sleep 300" >/dev/null || fail "spawn sleeper"
stopped sleeper 45
echo "time limit $((SECONDS-T)) s after the spawn began"
if OUT=$(rsap resume sleeper 2>&1); then fail "it was resumed: $OUT"; fi
case "$OUT" in *time_limit_reached*) ;; *) fail "resume: $OUT" ;; esac
echo "W11 LIFECYCLE OK"
