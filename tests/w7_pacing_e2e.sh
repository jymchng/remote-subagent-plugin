#!/usr/bin/env bash
# PRD-23 with a REAL Claude Code session: ten senders write 200 messages back to back to one background
# session. With pacing on every message must be in its transcript, in order per sender, and `rsap msg` must
# say "seen". PACED=0 runs the same burst with pacing off and only reports how many arrived.
# Needs: claude, go, python3, a gateway at $GATEWAY serving $MODEL. WORKDIR is WIPED.
#   [PACED=0] tests/w7_pacing_e2e.sh [WORKDIR]     (default /tmp/rsap-w7)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w7}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
PACED=${PACED:-1}
fail() { echo "W7 PACING FAIL: $*" >&2; exit 1; }
export HOME=$E/home RSAP_HOME=$E/home/.rsap RSAP_MACHINE=w7 RSAP_HOOK_ADDR=127.0.0.1:0
cleanup() {
  [ -x "$E/bin/rsap" ] || return 0
  [ -n "${ADDR:-}" ] && "$E/bin/rsap" stop "$ADDR" --yes >/dev/null 2>&1 || true
  "$E/bin/rsap" down >/dev/null 2>&1 || true
}
trap cleanup EXIT
rm -rf "$E"; mkdir -p "$E/bin" "$RSAP_HOME" "$HOME/.claude"
( cd "$P" && HOME=$(getent passwd "$(id -u)" | cut -d: -f6) CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap ) || fail "go build"
export ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL
[ "$PACED" = 1 ] || export RSAP_DELIVERY_INTERVAL=0s
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN CLAUDE_CONFIG_DIR
cat > "$RSAP_HOME/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL","RSAP_DISABLE":"1"}}
JSON
printf '{"hasCompletedOnboarding":true,"projects":{"%s":{"hasTrustDialogAccepted":true}}}' "$RSAP_HOME/work" > "$HOME/.claude.json"
"$E/bin/rsap" up || fail "rsap up"
"$E/bin/rsap" spawn local --name sinkhole --model "$MODEL" --wait 60 \
  "You will receive many short messages. Never use a tool and never send a message. Answer each with: ok" || fail "spawn"
ADDR=$("$E/bin/rsap" resolve @sinkhole --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["address"])')

python3 - "$ADDR" "$E/bin/rsap" "$HOME/.claude/projects" "$PACED" <<'PY'
import glob, json, re, socket, subprocess, sys, time
addr, rsap, projects, paced = sys.argv[1:5]
N, SENDERS = 200, 10
path = addr.removeprefix("uds:")
# one connection per sender: lines on separate connections are served at once, in no promised order
conns = [socket.socket(socket.AF_UNIX) for _ in range(SENDERS)]
for c in conns:
    c.connect(path)
t0 = time.time()
for i in range(N):
    frm = "uds:/tmp/rsap-w7-sender-%d.sock" % (i % SENDERS)
    line = json.dumps({"msgV": 1, "msg_id": "w7-%04d" % i, "type": "user", "priority": "next", "from": frm, "message": {"role": "user",
        "content": '<cross-session-message from="%s">TOKEN-%04d.</cross-session-message>' % (frm, i)}})
    conns[i % SENDERS].sendall(line.encode() + b"\n")
for c in conns:
    c.close()
print("sent %d messages in %.2f s" % (N, time.time() - t0))

def arrived():
    at, lines = {}, 0
    for f in glob.glob(projects + "/*/*.jsonl"):
        for l in open(f):
            r = json.loads(l)
            if r.get("type") == "assistant":
                continue
            toks = re.findall(r"TOKEN-(\d{4})\.", json.dumps(r))
            lines += bool(toks)
            for t in toks:
                at.setdefault(int(t), len(at))
    return at, lines
last, still = -1, 0
while still < 20 and time.time() - t0 < 150:
    at, lines = arrived()
    still = 0 if len(at) != last else still + 1
    last = len(at)
    if last == N:
        break
    time.sleep(1)
print("%d of %d in the transcript after %.0f s, in %d records" % (len(at), N, time.time() - t0, lines))
if paced != "1":
    sys.exit(0)
missing = [i for i in range(N) if i not in at]
if missing:
    sys.exit("missing: %s" % missing[:20])
for s in range(SENDERS):
    pos = [at[i] for i in range(s, N, SENDERS)]
    if pos != sorted(pos):
        sys.exit("sender %d: out of order" % s)
while True: # a message is seen once the turn that was running has ended
    states = {}
    for i in range(N):
        out = json.loads(subprocess.run([rsap, "msg", "w7-%04d" % i, "--json"], capture_output=True, text=True).stdout)
        st = out["messages"][0]["state"]
        states[st] = states.get(st, 0) + 1
    if states == {"seen": N} or time.time() - t0 > 120:
        break
    time.sleep(2)
print("receipts:", states)
if states != {"seen": N}:
    sys.exit("not every message is seen")
PY
echo "W7 PACING OK"
