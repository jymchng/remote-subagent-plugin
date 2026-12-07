#!/usr/bin/env bash
# End-to-end test on ONE host: two "remote machines" (box1, box2) and one local
# machine, each with its own throwaway HOME, set up with the real setup scripts in
# --yes mode. Then:
#   1. CLI: start a [REMOTE] background session, send follow-ups, check its memory
#      and that it shows in box1's Agents Hub (`claude agents`).
#   2. A real foreground `claude -p` uses RemoteClaudeSession on its own: starts a
#      session with a chosen model and agent, then sends to and receives from it.
#
# Needs: claude, and a gateway at $GATEWAY (default http://localhost:4000) serving $MODEL.
#   tests/e2e.sh [WORKDIR]       (default WORKDIR: ~/.cache/rsap-e2e)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-$HOME/.cache/rsap-e2e}
GATEWAY=${GATEWAY:-http://localhost:4000}
MODEL=${MODEL:-gpt-6-luna}
export ANTHROPIC_AUTH_TOKEN=${ANTHROPIC_AUTH_TOKEN:-dummy}
# Sessions this script starts must not reply into whichever Claude session runs it.
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN
fail() { echo "E2E FAIL: $*" >&2; exit 1; }

for d in b1 b2 a; do
  # stop background sessions left by an earlier run, before their HOME is deleted
  if [ -d "$E/$d/.claude" ]; then
    for id in $(HOME=$E/$d claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin)]' 2>/dev/null); do
      HOME=$E/$d claude stop "$id" >/dev/null 2>&1 || true
    done
  fi
  [ -x "$E/$d/.rsap/plugin/bin/rsap" ] && HOME=$E/$d "$E/$d/.rsap/plugin/bin/rsap" down remote >/dev/null 2>&1 || true
  [ -x "$E/$d/.rsap/plugin/bin/rsap" ] && HOME=$E/$d "$E/$d/.rsap/plugin/bin/rsap" down local >/dev/null 2>&1 || true
done
rm -rf "$E/b1" "$E/b2" "$E/a"; mkdir -p "$E/b1" "$E/b2" "$E/a/proj"

echo "== setup-remote box1, box2"
HOME=$E/b1 "$P/scripts/setup-remote.sh" --yes --name box1 --host 127.0.0.1 --port 18441 \
  --listen 127.0.0.1 --model "$MODEL" --base-url "$GATEWAY" > "$E/b1.out" 2>&1 || fail "setup-remote box1 ($E/b1.out)"
HOME=$E/b2 "$P/scripts/setup-remote.sh" --yes --name box2 --host 127.0.0.1 --port 18442 \
  --listen 127.0.0.1 --model "$MODEL" --base-url "$GATEWAY" --no-smoke > "$E/b2.out" 2>&1 || fail "setup-remote box2"

echo "== setup-local with the command each remote printed"
for i in 1 2; do
  line=$(grep '^  scripts/setup-local.sh' "$E/b$i.out" | sed 's/^  scripts\/setup-local.sh//')
  eval "set -- $line"
  HOME=$E/a "$P/scripts/setup-local.sh" --yes "$@" --project "$E/a/proj" > "$E/a$i.out" 2>&1 || fail "setup-local box$i ($E/a$i.out)"
done
R=$E/a/.rsap/plugin/bin/rsap

echo "== 1. CLI round trips"
out=$(HOME=$E/a "$R" ask 'on:box1 Remember the secret word PELICAN. Reply with just: noted')
handle=$(grep -o '@\[REMOTE\]box1/[0-9a-f]*' <<< "$out" | head -1); [ -n "$handle" ] || fail "no @[REMOTE] handle: $out"
out=$(HOME=$E/a "$R" ask "$handle What was the secret word? One word.")
grep -q PELICAN <<< "$out" || fail "remote session forgot: $out"
id=${handle#@\[REMOTE\]box1/}
HOME=$E/b1 claude agents --json --all | grep -q "\"name\": \"\[REMOTE\]" || fail "[REMOTE] session not in box1's Agents Hub"
HOME=$E/b1 claude agents --json --all | python3 -c "import json,sys; ids=[a['id'] for a in json.load(sys.stdin)]; sys.exit('$id' not in ids or len(ids) != 1)" \
  || fail "expected exactly session $id in box1's hub (a copy was started?)"
HOME=$E/a "$R" ask "$handle /kill" >/dev/null
echo "   ok: $handle remembered PELICAN, single [REMOTE] session in the hub"

echo "== 1b. model: and agent: reach the remote claude --bg (read back from its transcript)"
out=$(HOME=$E/a "$R" ask "on:box2 agent:Explore model:$MODEL List the tool names you have, one line.")
grep -q "Running with model=$MODEL agent=Explore" <<< "$out" || fail "agent/model not applied: $out"
grep -q "asked for" <<< "$out" && fail "settings differ from what was asked: $out"
tools=$(sed -n '/----- remote output -----/,/----- end -----/p' <<< "$out")
grep -qw Edit <<< "$tools" && fail "Explore agent should not have Edit: $tools"
h2=$(grep -o '@\[REMOTE\]box2/[0-9a-f]*' <<< "$out" | head -1)
HOME=$E/b2 claude agents --json --all | grep -q '"\[REMOTE\] ' || fail "box2 hub lacks the [REMOTE] session"
HOME=$E/a "$R" ask "$h2 /kill" >/dev/null
echo "   ok: $h2 runs as agent=Explore model=$MODEL (no Edit tool)"

echo "== 2. foreground claude sends to and receives from a RemoteClaudeSession"
(cd "$E/a/proj" && HOME=$E/a ANTHROPIC_BASE_URL=$GATEWAY claude -p --model "$MODEL" --allowedTools Agent \
  --output-format stream-json --verbose -- \
  'Using a RemoteClaudeSession on the remote machine with the most free disk, running the general-purpose agent type with model '"$MODEL"', ask it to run `python3 -c "print(6*7)"` with Bash. Then send that same remote session a follow-up asking for the result plus 1. Reply with both numbers and the model and agent the remote session reported running with.' \
  < /dev/null > "$E/fg-short.jsonl" 2>/dev/null) || fail "foreground claude exited non-zero"
python3 - "$E/fg-short.jsonl" <<'PY' || fail "foreground run did not use RemoteClaudeSession as expected ($E/fg-short.jsonl)"
import json, sys
calls, results, final = [], [], ""
for line in open(sys.argv[1]):
    r = json.loads(line)
    for b in (r.get("message") or {}).get("content") or []:
        if isinstance(b, dict) and b.get("type") == "tool_use" and b["name"] == "Agent":
            calls.append(b["input"])
        if isinstance(b, dict) and b.get("type") == "tool_result":
            results.append(str(b.get("content")))
    if r.get("type") == "result":
        final = r.get("result") or ""
assert any(c.get("subagent_type") in ("RemoteClaudeSession", "remote") for c in calls), calls
assert any("agent:general-purpose" in c.get("prompt", "") for c in calls), calls
assert any("agent=general-purpose" in t for t in results), "agent not applied remotely"
assert any("[DO NOT BE ALARMED]" in t for t in results), results
assert any(c.get("prompt", "").startswith("@[REMOTE]") for c in calls), "no @[REMOTE] follow-up"
assert "42" in final and "43" in final, final
print("   ok:", final.strip().splitlines()[-1][:200])
PY
echo "== 3. SendMessage both ways through a peer UDS (the foreground's socket is simulated)"
python3 - "$E/a" "$R" <<'PY' || fail "SendMessage relay"
import json, os, socket, subprocess, sys, threading, time, uuid
home, rsap = sys.argv[1], sys.argv[2]
me = os.path.join(home, "fg.sock")                 # stands for the foreground's messaging socket
srv = socket.socket(socket.AF_UNIX); srv.bind(me); srv.listen(4); srv.settimeout(400)
env = dict(os.environ, HOME=home, CLAUDE_CODE_MESSAGING_SOCKET=me)
out = subprocess.run([rsap, "ask", "on:box1 You keep notes. Reply: ready"], env=env,
                     capture_output=True, text=True, timeout=900).stdout
peer = out.split("It listens on uds:", 1)[1].split()[0]
for _ in range(30):
    if os.path.exists(peer): break
    time.sleep(1)
line = {"msgV": 1, "msg_id": str(uuid.uuid4()), "type": "user", "priority": "next", "from": "uds:" + me,
        "message": {"role": "user", "content": '<cross-session-message from="uds:%s" from-name="e2e">\n'
                    'Reply to me now with SendMessage, to the from address above, with exactly: HERON-7\n'
                    '</cross-session-message>' % me}}
c = socket.socket(socket.AF_UNIX); c.connect(peer); c.sendall(json.dumps(line).encode() + b"\n"); c.close()
deadline = time.time() + 400
while time.time() < deadline:
    conn, _ = srv.accept(); data = b""
    conn.settimeout(10)
    while True:
        chunk = conn.recv(65536)
        if not chunk: break
        data += chunk
    for raw in data.splitlines():
        msg = json.loads(raw)
        text = json.dumps(msg)
        if "HERON-7" in text:
            assert msg["from"] == "uds:" + peer, msg["from"]
            print("   ok: reply came back from", msg["from"])
            sys.exit(0)
sys.exit("no HERON-7 reply")
PY

echo "E2E PASS"
