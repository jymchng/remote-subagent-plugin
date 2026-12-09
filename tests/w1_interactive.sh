#!/usr/bin/env bash
# Wave 1 exit criteria with REAL interactive Claude Code, in tmux:
#   (a) an interactive `claude` session that RSAP did NOT spawn (no plugin loaded in it) is
#       discovered by the daemon and receives a message sent with `rsap send`;
#   (b) a background [LOCAL] session sends an UNSOLICITED message to that interactive session
#       and it arrives (background -> foreground, D7).
# Needs: claude, tmux, go, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED.
#   tests/w1_interactive.sh [WORKDIR]     (default /tmp/rsap-w1-int)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w1-int}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
SESS=rsapw1int
fail() { echo "W1 INTERACTIVE FAIL: $*" >&2; tmux capture-pane -p -t $SESS 2>/dev/null | tail -30 >&2 || true; cleanup; exit 1; }
cleanup() {
  tmux kill-session -t $SESS 2>/dev/null || true
  [ -x "$E/bin/rsap" ] && RSAP_HOME=$E/home/.rsap HOME=$E/home "$E/bin/rsap" down >/dev/null 2>&1 || true
  for id in $(HOME=$E/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin) if a.get("kind")=="background"]' 2>/dev/null); do
    HOME=$E/home claude stop "$id" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT
cleanup
rm -rf "$E"; mkdir -p "$E/bin" "$E/home/.claude" "$E/home/proj"
( cd "$P" && CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"

export HOME=$E/home RSAP_HOME=$E/home/.rsap RSAP_MACHINE=w1int RSAP_HOOK_ADDR=127.0.0.1:47392
export ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN
mkdir -p "$RSAP_HOME"
cat > "$RSAP_HOME/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL","RSAP_DISABLE":"1"}}
JSON
cat > "$HOME/.claude.json" <<JSON
{"hasCompletedOnboarding":true,"projects":{"$E/home/proj":{"hasTrustDialogAccepted":true},"$E/home/.rsap/work":{"hasTrustDialogAccepted":true}}}
JSON
cp "$HOME/.claude.json" "$HOME/.claude/.claude.json"

"$E/bin/rsap" up || fail "rsap up"

# The TUI does not echo an injected cross-session message as plain screen text, so check the
# interactive session's own transcript (what Claude Code recorded) for the marker.
FGSID=""
in_transcript() { # marker
  python3 - "$HOME/.claude/projects" "$FGSID" "$1" <<'PY'
import glob, json, sys
projects, sid, marker = sys.argv[1:4]
for f in glob.glob(projects + "/*/" + sid + "*.jsonl"):
    for line in open(f):
        r = json.loads(line)
        c = (r.get("message") or {}).get("content")
        t = c if isinstance(c, str) else json.dumps(c)
        if r.get("type") == "user" and "cross-session-message" in t and marker in t:
            sys.exit(0)
sys.exit(1)
PY
}
wait_marker() { for i in $(seq 1 90); do in_transcript "$1" && return 0; sleep 1; done; return 1; }

echo "== (a) an interactive claude WITHOUT the plugin"
tmux new-session -d -s $SESS -x 200 -y 50 -c "$E/home/proj" \
  "env HOME=$HOME ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL claude --model $MODEL --permission-mode acceptEdits"
for i in $(seq 1 60); do
  tmux capture-pane -p -t $SESS | grep -qiE "trust|bypass|Welcome|\? for shortcuts|>" && break; sleep 1
done
sleep 4
tmux send-keys -t $SESS "say hello in one word" Enter
sleep 15
FG=""
for i in $(seq 1 40); do
  FG=$("$E/bin/rsap" ls --json | python3 -c 'import json,sys; d=[e for e in json.load(sys.stdin)["entities"] if e["role"]=="fg"]; print(d[0]["address"] if d else "")')
  [ -n "$FG" ] && break; sleep 1
done
[ -n "$FG" ] || fail "the daemon never discovered the unrelated interactive session"
echo "discovered: $FG"
FGSID=$("$E/bin/rsap" ls --json | python3 -c 'import json,sys; print([e["id"] for e in json.load(sys.stdin)["entities"] if e["role"]=="fg"][0].split("/")[1])')
echo "interactive session id prefix: $FGSID"
"$E/bin/rsap" ls

echo "== rsap send reaches it"
OUT=$("$E/bin/rsap" send "$FG" "MARKER-ONE please reply with the single word ACK-ONE" || true)
echo "send result: $OUT"
[ "$(echo "$OUT" | tr -d '[:space:]')" = "delivered" ] || fail "rsap send to the interactive session was not delivered: $OUT"
wait_marker MARKER-ONE || fail "MARKER-ONE never reached the interactive session's transcript"

echo "== (b) a [LOCAL] background session messages it unprompted"
SPAWN=$("$E/bin/rsap" spawn local --name reporter --model "$MODEL" --wait 60 \
  "Use SendMessage with to=\"$FG\" to send the message: MARKER-TWO from reporter. Do not wait for a reply." 2>&1) || fail "rsap spawn local: $SPAWN"
echo "$SPAWN" | head -12
wait_marker MARKER-TWO || fail "the unsolicited MARKER-TWO never reached the interactive session's transcript"
# and it must come FROM the background session's peer socket, not from rsap send
python3 - "$HOME/.claude/projects" "$FGSID" <<'PY' || fail "MARKER-TWO did not carry a peer-socket from= of the reporter session"
import glob, json, sys
for f in glob.glob(sys.argv[1] + "/*/" + sys.argv[2] + "*.jsonl"):
    for line in open(f):
        r = json.loads(line)
        c = (r.get("message") or {}).get("content")
        t = c if isinstance(c, str) else json.dumps(c)
        if r.get("type") == "user" and "MARKER-TWO" in t and "reporter" in t and "/peers/" in t:
            print("MARKER-TWO arrived from the reporter session via a peer socket"); sys.exit(0)
sys.exit(1)
PY
echo "W1 INTERACTIVE PASS"
