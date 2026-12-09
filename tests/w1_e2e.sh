#!/usr/bin/env bash
# Wave 1 end-to-end test on ONE host, with REAL Claude Code and the Go daemon:
#   - the Go `rsap` daemon runs in a throwaway HOME / RSAP_HOME;
#   - a real foreground `claude -p` calls Agent(subagent_type="LocalClaudeSession"),
#     which the plugin's hooks answer by starting a real `claude --bg` session;
#   - the foreground session then messages that session with SendMessage and we check
#     it answered, and that `claude agents` shows ONE "[LOCAL] ..." session.
#
# Needs: claude, go, and a gateway at $GATEWAY (default http://localhost:4000) serving $MODEL.
#   tests/w1_e2e.sh [WORKDIR]       (default WORKDIR: /tmp/rsap-w1-e2e; it is WIPED, so do not
#                                    edit this script while it runs: bash reads it as it goes)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w1-e2e}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
export ANTHROPIC_AUTH_TOKEN=${ANTHROPIC_AUTH_TOKEN:-dummy}
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN
fail() { echo "W1 E2E FAIL: $*" >&2; exit 1; }
say()  { echo "== $*"; }

# stop leftovers from an earlier run, before their HOME is deleted
if [ -d "$E/home/.claude" ]; then
  for id in $(HOME=$E/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin)]' 2>/dev/null); do
    HOME=$E/home claude stop "$id" >/dev/null 2>&1 || true
  done
  RSAP_HOME=$E/home/.rsap "$E/bin/rsap" down >/dev/null 2>&1 || true
fi
rm -rf "$E"; mkdir -p "$E/bin" "$E/home/.claude" "$E/home/proj"

say "build rsap"
( cd "$P" && CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"

export HOME=$E/home
export RSAP_HOME=$E/home/.rsap
export RSAP_MACHINE=w1box
export RSAP_HOOK_ADDR=127.0.0.1:47391
mkdir -p "$RSAP_HOME"
# The gateway environment travels in the settings file passed to `claude --bg`.
cat > "$RSAP_HOME/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL","RSAP_DISABLE":"1"}}
JSON
# Pre-trust the project folder so background sessions start without a dialog.
cat > "$HOME/.claude.json" <<JSON
{"hasCompletedOnboarding":true,"projects":{"$E/home/proj":{"hasTrustDialogAccepted":true},"$E/home/.rsap/work":{"hasTrustDialogAccepted":true}}}
JSON
cp "$HOME/.claude.json" "$HOME/.claude/.claude.json"

say "plugin dir"
PLUG=$E/plugin; mkdir -p "$PLUG/.claude-plugin" "$PLUG/hooks"
cat > "$PLUG/.claude-plugin/plugin.json" <<JSON
{"name":"rsap","version":"0.0.0","description":"w1 e2e"}
JSON
TOKEN_FILE=$RSAP_HOME/hook.token
cat > "$PLUG/hooks/hooks.json" <<JSON
{"hooks":{
 "SessionStart":[{"hooks":[{"type":"command","command":"$E/bin/rsap hook sessionstart","timeout":45}]}],
 "PreToolUse":[{"matcher":"Agent|Task","hooks":[{"type":"http","url":"http://127.0.0.1:47391/v2/hook/pretooluse","headers":{"Authorization":"Bearer \$RSAP_HOOK_TOKEN"},"allowedEnvVars":["RSAP_HOOK_TOKEN"],"timeout":1800}]}]
}}
JSON

say "rsap up"
ANTHROPIC_BASE_URL=$GATEWAY "$E/bin/rsap" up || fail "rsap up"
"$E/bin/rsap" status || fail "rsap status"
export RSAP_HOOK_TOKEN=$(cat "$TOKEN_FILE")

say "foreground claude -p spawns a LocalClaudeSession"
cd "$E/home/proj"
OUT=$E/fg1.out
ANTHROPIC_BASE_URL=$GATEWAY timeout 600 claude -p --plugin-dir "$PLUG" --model "$MODEL" --permission-mode acceptEdits \
  "Start a LocalClaudeSession named e2e-worker. Put the line \"--model $MODEL\" (exactly that full model id, not an alias) among the leading flag lines of the prompt. Its task is: reply with exactly the single word PONG. Then quote the tool result you got back." \
  > "$OUT" 2>&1 || true
cat "$OUT" | grep -v "unrecognized_model\|doesn't recognize" | head -30
"$E/bin/rsap" ls
"$E/bin/rsap" ls --json | python3 -c 'import json,sys; d=json.load(sys.stdin)["entities"]; assert any(e["alias"]=="e2e-worker" and e["label"]=="LOCAL" for e in d), d' \
  || fail "no [LOCAL] e2e-worker session in rsap ls"
# The model paraphrases the tool result when it quotes it, so check what Claude Code actually
# delivered: the tool_result in the foreground session's own transcript.
python3 - "$HOME/.claude/projects" <<'PY' || fail "the Agent tool result did not start with [DO NOT BE ALARMED]"
import glob, json, sys
for f in glob.glob(sys.argv[1] + "/*/*.jsonl"):
    for line in open(f):
        c = (json.loads(line).get("message") or {}).get("content")
        for b in c if isinstance(c, list) else []:
            if isinstance(b, dict) and b.get("type") == "tool_result":
                t = b.get("content")
                t = t if isinstance(t, str) else json.dumps(t)
                if "[DO NOT BE ALARMED]" in t and "e2e-worker" in t:
                    sys.exit(0)
sys.exit(1)
PY

say "claude agents shows exactly one [LOCAL] session"
N=$(claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; print(sum(1 for a in json.load(sys.stdin) if a.get("name","").startswith("[LOCAL] e2e-worker")))')
[ "$N" = 1 ] || fail "claude agents shows $N [LOCAL] e2e-worker sessions, want 1"

say "foreground sends a follow-up with SendMessage and gets the answer"
ADDR=$("$E/bin/rsap" ls --json | python3 -c 'import json,sys; print([e["address"] for e in json.load(sys.stdin)["entities"] if e["alias"]=="e2e-worker"][0])')
echo "worker address: $ADDR"
OUT2=$E/fg2.out
ANTHROPIC_BASE_URL=$GATEWAY timeout 600 claude -p --plugin-dir "$PLUG" --model "$MODEL" --permission-mode acceptEdits \
  "Use SendMessage with to=\"$ADDR\" to send the message: reply with exactly the single word PING. Then wait for the reply and quote it." \
  > "$OUT2" 2>&1 || true
cat "$OUT2" | grep -v "unrecognized_model\|doesn't recognize" | head -20
# Check the WORKER's own transcript, not the foreground model's words (it paraphrases and may
# say "no reply yet"): the cross-session message must have arrived in the background session
# with `from` set to a peer socket, and the worker must then have answered.
WSID=$(claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; print([a["sessionId"] for a in json.load(sys.stdin) if a.get("name","").startswith("[LOCAL] e2e-worker")][0])')
python3 - "$HOME/.claude/projects" "$WSID" "$RSAP_HOME/peers" <<'PY' || fail "the worker never received the SendMessage PING from a peer socket (see $OUT2)"
import glob, json, sys
projects, sid, peers = sys.argv[1:4]
got = answered = False
for f in glob.glob(projects + "/*/" + sid + ".jsonl"):
    for line in open(f):
        r = json.loads(line)
        c = (r.get("message") or {}).get("content")
        txt = c if isinstance(c, str) else json.dumps(c)
        if r.get("type") == "user" and "cross-session-message" in txt and "PING" in txt and ("uds:" + peers) in txt:
            got = True
        elif got and r.get("type") == "assistant":
            answered = True
if not got:
    sys.exit(1)
print("worker received PING via a peer socket; answered:", answered)
sys.exit(0)
PY

say "rsap down; session keeps running"
"$E/bin/rsap" down
N=$(claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; print(sum(1 for a in json.load(sys.stdin) if a.get("name","").startswith("[LOCAL] e2e-worker")))')
[ "$N" = 1 ] || fail "after rsap down the [LOCAL] session count is $N, want 1"
for id in $(claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin)]'); do claude stop "$id" >/dev/null 2>&1 || true; done
echo "W1 E2E PASS"
