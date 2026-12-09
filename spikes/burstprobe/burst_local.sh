#!/usr/bin/env bash
# Is message loss under a burst the MESH's doing or the Claude session's? One machine, no mesh:
# spawn a real [LOCAL] session, send N numbered messages as fast as `rsap send` can, then count
# how many distinct BURST-nnnn markers appear anywhere in the session's transcript.
#   spikes/burstprobe/burst_local.sh [N] [PAUSE_SECONDS_BETWEEN_SENDS]
set -euo pipefail
P=$(cd "$(dirname "$0")/../.." && pwd); N=${1:-200}; PAUSE=${2:-0}
E=/tmp/rsap-burst; GATEWAY=${GATEWAY:-http://localhost:4000}; MODEL=${MODEL:-gpt-6-luna}
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN
for id in $(HOME=$E/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin) if a.get("kind")=="background"]' 2>/dev/null); do HOME=$E/home claude stop "$id" >/dev/null 2>&1 || true; done
[ -x "$E/bin/rsap" ] && RSAP_HOME=$E/home/.rsap HOME=$E/home "$E/bin/rsap" down >/dev/null 2>&1 || true
rm -rf "$E"; mkdir -p "$E/bin" "$E/home/.claude" "$E/home/proj" "$E/home/.rsap"
( cd "$P" && CGO_ENABLED=0 go build -o "$E/bin/rsap" ./cmd/rsap )
export HOME=$E/home RSAP_HOME=$E/home/.rsap RSAP_MACHINE=burst RSAP_HOOK_ADDR=127.0.0.1:47411 ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=dummy ANTHROPIC_MODEL=$MODEL
echo "{\"env\":{\"ANTHROPIC_BASE_URL\":\"$GATEWAY\",\"ANTHROPIC_AUTH_TOKEN\":\"dummy\",\"ANTHROPIC_MODEL\":\"$MODEL\",\"RSAP_DISABLE\":\"1\"}}" > "$RSAP_HOME/claude-settings.json"
echo "{\"hasCompletedOnboarding\":true,\"projects\":{\"$E/home/.rsap/work\":{\"hasTrustDialogAccepted\":true}}}" > "$HOME/.claude.json"; cp "$HOME/.claude.json" "$HOME/.claude/.claude.json"
"$E/bin/rsap" up >/dev/null
"$E/bin/rsap" spawn local --name sink --model "$MODEL" --wait 60 "Reply with exactly the word READY" >/dev/null
SID=$("$E/bin/rsap" ls --json | python3 -c 'import json,sys; print([e["id"] for e in json.load(sys.stdin)["entities"] if e["alias"]=="sink"][0])')
OK=0; T0=$(date +%s)
for i in $(seq 1 "$N"); do
  R=$("$E/bin/rsap" send "$SID" "BURST-$(printf %04d "$i") please reply ok" 2>/dev/null | tr -d '[:space:]') || true
  [ "$R" = delivered ] && OK=$((OK+1))
  [ "$PAUSE" != 0 ] && sleep "$PAUSE"
done
echo "sent $N in $(( $(date +%s) - T0 ))s; rsap reported delivered for $OK"
sleep 45
WS=$(claude agents --json --all | python3 -c 'import json,sys; print([a["sessionId"] for a in json.load(sys.stdin) if a.get("name","").startswith("[LOCAL] sink")][0])')
python3 - "$E/home/.claude/projects" "$WS" "$N" <<'PY'
import glob, json, re, sys
projects, sid, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
seen = set(); user = set()
for f in glob.glob(projects + "/*/" + sid + ".jsonl"):
    for l in open(f):
        r = json.loads(l); t = json.dumps(r)
        f2 = set(re.findall(r"BURST-(\d{4})", t)); seen |= f2
        if r.get("type") == "user": user |= f2
miss = [i for i in range(1, n + 1) if "%04d" % i not in seen]
print("distinct markers in the session transcript: %d of %d; as user messages: %d; missing %d (first: %s)" % (len(seen), n, len(user), len(miss), miss[:12]))
PY
"$E/bin/rsap" down; HOME=$E/home claude stop "$(HOME=$E/home claude agents --json --all | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])')" >/dev/null 2>&1 || true
