#!/usr/bin/env bash
# Wave 3 acceptance (PRD-01) with REAL Claude Code on ONE host: three machines, each a real `rsap`
# daemon with its own HOME / RSAP_HOME, joined with the real `rsap mesh init|token|join`.
#   x: the founder. A foreground `claude -p` runs here.      y, z: joiners that know ONLY x.
# Scenario:
#   1. mesh forms: every machine sees every other as up (the joiners found each other by gossip);
#   2. the foreground on x spawns a Remote session on y and a Local session on x, then a Remote on z;
#   3. the y session is told to SendMessage the z session; the z session replies to the x Local session
#      (a `claude -p` foreground has ended by then and cannot receive messages);
#   4. every message arrived exactly once from the receiver's point of view (transcript records);
#   5. the four pairings, each counted in the receiver's transcript: foreground -> Remote (y), foreground ->
#      Local (x), Remote -> Remote (y -> z), Remote -> Local (z -> x). A `claude -p` foreground ends after its
#      turn and cannot receive, so "back to the foreground" is the x Local session standing in for it;
#   6. an alias race across machines: x spawns --name racerN on y while z spawns the same name on x, at the
#      same moment; afterwards x, y and z agree on ONE holder, the other session lives on without the alias,
#      and a message to @racerN reaches only the holder.
# Evidence: every command and result is appended to evidences/w3-claude-e2e.log. Real output only.
# Needs: claude, go, a gateway at $GATEWAY serving $MODEL. If the gateway refuses (rate limit, down)
# the script stops with exit 3 and "BLOCKED" in the log; it never pretends.
#   tests/w3_claude_e2e.sh [WORKDIR]     (default /var/tmp/rsap-w3c; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/var/tmp/rsap-w3c}
GATEWAY=${GATEWAY:-http://localhost:4000}
TOKEN=${GATEWAY_TOKEN:-dummy}   # never written to the log or the settings file
MODEL=${MODEL:-gpt-6-luna}
ATTEMPTS=${ATTEMPTS:-3}
LOG=${W3_LOG:-$P/evidences/w3-claude-e2e.log}
export TMPDIR=${TMPDIR:-/var/tmp} GOTMPDIR=${GOTMPDIR:-/var/tmp}
unset CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN
mkdir -p "$(dirname "$LOG")" "$TMPDIR"
: > "$LOG"
say()  { local s; s="== $(date -u +%H:%M:%S) $*"; echo "$s"; echo "$s" >> "$LOG"; }
note() { echo "$*" | tee -a "$LOG"; }
dump() { for w in x y z; do { echo "--- $w daemon log"; tail -15 "$E/$w/home/.rsap/log/rsapd.log" 2>/dev/null || true; } | tee -a "$LOG"; done; }
fail() { echo "W3 CLAUDE E2E FAIL: $*" | tee -a "$LOG" >&2; dump; exit 1; }
blocked() { echo "W3 CLAUDE E2E BLOCKED: $*" | tee -a "$LOG" >&2; exit 3; }

declare -A PORT=( [x]=47601 [y]=47602 [z]=47603 )
declare -A MESHPORT=( [x]=18651 [y]=18653 [z]=18655 )   # the join port is the mesh port + 1
m() { local who=$1; shift
  HOME=$E/$who/home RSAP_HOME=$E/$who/home/.rsap RSAP_MACHINE=$who RSAP_HOOK_ADDR=127.0.0.1:${PORT[$who]} \
  ANTHROPIC_BASE_URL=$GATEWAY ANTHROPIC_AUTH_TOKEN=$TOKEN ANTHROPIC_MODEL=$MODEL "$@"; }
rs() { local who=$1; shift; m "$who" "$E/bin/rsap" "$@"; }
cleanup() {
  for w in x y z; do
    [ -x "$E/bin/rsap" ] || continue
    for id in $(HOME=$E/$w/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; [print(a["id"]) for a in json.load(sys.stdin) if a.get("kind")=="background"]' 2>/dev/null); do
      HOME=$E/$w/home claude stop "$id" >/dev/null 2>&1 || true
    done
    rs "$w" down >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT
[ -d "$E" ] && cleanup
rm -rf "$E"; mkdir -p "$E/bin"
for w in x y z; do mkdir -p "$E/$w/home/.claude" "$E/$w/home/proj" "$E/$w/home/.rsap"; done

say "build rsap (retry while another edit leaves the tree unbuildable)"
built=0
for i in $(seq 10); do
  if ( cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap ) 2>"$E/build.err"; then built=1; break; fi
  note "build attempt $i failed: $(head -3 "$E/build.err" | tr '\n' ' ')"; sleep 60
done
[ $built = 1 ] || fail "go build"
note "claude: $(claude --version 2>&1 | head -1); rsap: $("$E/bin/rsap" version 2>&1 | head -1); model: $MODEL; gateway: $GATEWAY"

for w in x y z; do
  cat > "$E/$w/home/.rsap/claude-settings.json" <<JSON
{"env":{"ANTHROPIC_BASE_URL":"$GATEWAY","ANTHROPIC_AUTH_TOKEN":"dummy","ANTHROPIC_MODEL":"$MODEL","RSAP_DISABLE":"1"}}
JSON
  cat > "$E/$w/home/.claude.json" <<JSON
{"hasCompletedOnboarding":true,"projects":{"$E/$w/home/proj":{"hasTrustDialogAccepted":true}}}
JSON
  cp "$E/$w/home/.claude.json" "$E/$w/home/.claude/.claude.json"
done

say "x: rsap mesh init, up"
rs x mesh init --name x --listen 127.0.0.1:${MESHPORT[x]} 2>&1 | tee -a "$LOG" || fail "mesh init"
rs x up 2>&1 | tee -a "$LOG" || fail "x up"
for w in y z; do
  say "$w: join with a token from x (it learns only x), up"
  JOIN=$(rs x mesh token --host 127.0.0.1 2>/dev/null | grep '^rsap1\.') || fail "mesh token"
  rs "$w" mesh join "$JOIN" --name "$w" --listen 127.0.0.1:${MESHPORT[$w]} 2>&1 | tee -a "$LOG" || fail "join $w"
  rs "$w" up 2>&1 | tee -a "$LOG" || fail "$w up"
done

say "mesh forms: every machine sees every other as up"
up_of() { rs "$1" mesh ls --json | python3 -c 'import json,sys; d=json.load(sys.stdin); print(sum(1 for x in d["machines"] if x["name"]==sys.argv[1] and x["up"]))' "$2"; }
for pair in "x y" "x z" "y x" "y z" "z x" "z y"; do
  set -- $pair; n=0
  for _ in $(seq 60); do n=$(up_of "$1" "$2" 2>/dev/null || echo 0); [ "$n" = 1 ] && break; sleep 1; done
  [ "$n" = 1 ] || fail "$1 never saw $2 as up"
done
for w in x y z; do { echo "--- rsap mesh ls on $w"; rs "$w" mesh ls; } 2>&1 | tee -a "$LOG"; done

say "gateway preflight"
PRE=$(curl -s -m 60 -X POST "$GATEWAY/v1/messages" -H 'content-type: application/json' -H "x-api-key: $TOKEN" \
  -H 'anthropic-version: 2023-06-01' -d "{\"model\":\"$MODEL\",\"max_tokens\":20,\"messages\":[{\"role\":\"user\",\"content\":\"say ok\"}]}" || true)
note "gateway answered: $(echo "$PRE" | head -c 300)"
echo "$PRE" | grep -Eq '"type": ?"message"' || blocked "the gateway at $GATEWAY did not answer a model call (the mesh part above passed)"

PLUG=$E/plugin; mkdir -p "$PLUG/.claude-plugin" "$PLUG/hooks"
echo '{"name":"rsap","version":"0.0.0","description":"w3 claude e2e"}' > "$PLUG/.claude-plugin/plugin.json"
cat > "$PLUG/hooks/hooks.json" <<JSON
{"hooks":{
 "SessionStart":[{"hooks":[{"type":"command","command":"$E/bin/rsap hook sessionstart","timeout":45}]}],
 "PreToolUse":[{"matcher":"Agent|Task","hooks":[{"type":"http","url":"http://127.0.0.1:${PORT[x]}/v2/hook/pretooluse","headers":{"Authorization":"Bearer \$RSAP_HOOK_TOKEN"},"allowedEnvVars":["RSAP_HOOK_TOKEN"],"timeout":1800}]}]
}}
JSON
RSAP_HOOK_TOKEN=$(cat "$E/x/home/.rsap/hook.token"); export RSAP_HOOK_TOKEN

fg() { # prompt, outfile: one foreground claude -p on x
  ( cd "$E/x/home/proj" && m x timeout 900 claude -p --plugin-dir "$PLUG" --model "$MODEL" --permission-mode acceptEdits "$1" > "$2" 2>&1 ) || true
  { echo "--- foreground output ($2)"; grep -v "unrecognized_model\|doesn't recognize" "$2" | head -30; } | tee -a "$LOG"
}
alias_addr() { rs "${2:-x}" ls --json | python3 -c 'import json,sys; print(next((e["address"] for e in (json.load(sys.stdin)["entities"] or []) if e["alias"]==sys.argv[1]), ""))' "$1"; }
alias_sid() { # full session id of an alias on machine $1 (claude agents there)
  HOME=$E/$1/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; print(next((a["sessionId"] for a in json.load(sys.stdin) if sys.argv[1] in a.get("name","")), ""))' "$2"; }
count_in() { # transcript dir, session id, nonce, sender alias: how many times the session RECEIVED the nonce from that alias
  python3 - "$1" "$2" "$3" "$4" <<'PY'
import glob, json, sys
projects, sid, nonce, sender = sys.argv[1:5]
n = 0
for f in glob.glob(projects + "/*/" + sid + ".jsonl"):
    for line in open(f):
        r = json.loads(line)
        s = json.dumps(r)
        # a message from another session is enqueued with from-name="<sender alias>" ("*": any sender)
        want = 'from-name=\\"' + ('' if sender == "*" else sender + '\\"')
        if r.get("type") == "queue-operation" and r.get("operation") == "enqueue" and nonce in s and want in s and 'from-name=\\"rsap\\"' not in s:  # rsap's own notice quotes a message that could not be delivered
            n += 1
print(n)
PY
}
sends_in() { # transcript dir, session id ("*": every session except those in $4), nonce, comma list of session ids to skip or "", the socket it goes to: a model also acknowledges to others
  python3 - "$1" "$2" "$3" "$4" "${5##*/}" <<'PY'
import glob, json, os, sys
projects, sid, nonce, skip, to = sys.argv[1:6]
skip = set(x for x in skip.split(",") if x)
n = 0
for f in glob.glob(projects + "/*/" + ("*" if sid == "*" else sid) + ".jsonl"):
    if os.path.basename(f)[:-6] in skip:
        continue
    for line in open(f):
        r = json.loads(line)
        if r.get("type") != "assistant":
            continue
        for c in r.get("message", {}).get("content", []):
            if isinstance(c, dict) and c.get("type") == "tool_use" and c.get("name") == "SendMessage" and nonce in json.dumps(c.get("input")) and str(c["input"].get("to", "")).endswith("/" + to):
                n += 1
print(n)
PY
}
spawn() { # attempt, machine flag, alias, kind (Remote|Local)
  if [ "$4" = Remote ]; then
    fg "Start a RemoteClaudeSession on machine $2. Put the lines \"--machine $2\", \"--name $3\" and \"--model $MODEL\" (exact full model id) among the leading flag lines of the prompt. Its task: wait for instructions and do exactly what a message asks. Then quote the tool result." "$E/fg-$3-$1.out"
  else
    fg "Start a LocalClaudeSession. Put the lines \"--name $3\" and \"--model $MODEL\" (exact full model id) among the leading flag lines of the prompt. Its task: wait for messages and do exactly what a message asks. Then quote the tool result." "$E/fg-$3-$1.out"
  fi
}

PASS=0
for attempt in $(seq "$ATTEMPTS"); do
  say "attempt $attempt of $ATTEMPTS"
  for spec in "y ywork Remote" "x xlocal Local" "z zwork Remote"; do
    set -- $spec
    [ -n "$(alias_addr "$2")" ] && continue
    spawn "$attempt" "$1" "$2" "$3"
    sleep 3
  done
  YA=$(alias_addr ywork); XA=$(alias_addr xlocal); ZA=$(alias_addr zwork)
  note "addresses seen from x: ywork=$YA xlocal=$XA zwork=$ZA"
  rs x ls 2>&1 | tee -a "$LOG"
  if [ -z "$YA" ] || [ -z "$XA" ] || [ -z "$ZA" ]; then note "attempt $attempt: a session did not start; retrying"; continue; fi

  NONCE_YZ="W3YZ-$attempt-$(date +%s)"; NONCE_ZX="W3ZX-$attempt-$(date +%s)"
  say "tell the y session to message the z session ($NONCE_YZ); z replies to the x Local session ($NONCE_ZX)"
  # each session is given the address as ITS OWN machine knows it (a socket under that machine's ~/.rsap/peers)
  for _ in $(seq 30); do ZSOCK=$(alias_addr zwork y); XSOCK=$(alias_addr xlocal z); [ -n "$ZSOCK" ] && [ -n "$XSOCK" ] && break; sleep 1; done
  [ -n "$ZSOCK" ] && [ -n "$XSOCK" ] || { note "attempt $attempt: y or z does not know its peer yet; retrying"; continue; }
  note "y sends to $ZSOCK; z replies to $XSOCK"
  rs x send "$YA" "Use SendMessage with to=\"$ZSOCK\" to send exactly this text: $NONCE_YZ. When $NONCE_YZ arrives you (the receiver) must reply with SendMessage to the sender of the message. Report the tool result." 2>&1 | tee -a "$LOG"
  sleep 2
  rs x send "$ZA" "Instruction: if you receive the text $NONCE_YZ from another session, use SendMessage with to=\"$XSOCK\" to send exactly this text: $NONCE_ZX. Do it once only." 2>&1 | tee -a "$LOG"

  YS=$(alias_sid y ywork); ZS=$(alias_sid z zwork); XS=$(alias_sid x xlocal)
  note "session ids: y=$YS z=$ZS x=$XS"
  hops() { # sets YSEND ZRECV ZSEND XRECV
    YSEND=$(sends_in "$E/y/home/.claude/projects" "$YS" "$NONCE_YZ" "" "$ZSOCK"); ZRECV=$(count_in "$E/z/home/.claude/projects" "$ZS" "$NONCE_YZ" ywork)
    ZSEND=$(sends_in "$E/z/home/.claude/projects" "$ZS" "$NONCE_ZX" "" "$XSOCK"); XRECV=$(count_in "$E/x/home/.claude/projects" "$XS" "$NONCE_ZX" zwork)
  }
  for _ in $(seq 150); do hops; [ "$ZRECV" -ge 1 ] && [ "$XRECV" -ge 1 ] && break; sleep 1; done
  sleep 15
  hops
  note "y -> z: y called SendMessage $YSEND time(s), z received $ZRECV time(s); z -> x: z called SendMessage $ZSEND time(s), the x Local session received $XRECV time(s)"
  { echo "--- transcript excerpts"; grep -h -o ".\{0,80\}$NONCE_YZ.\{0,80\}" "$E"/z/home/.claude/projects/*/"$ZS".jsonl 2>/dev/null | head -3 || true
    grep -h -o ".\{0,80\}$NONCE_ZX.\{0,80\}" "$E"/x/home/.claude/projects/*/"$XS".jsonl 2>/dev/null | head -3 || true; } | tee -a "$LOG"
  # exactly once from the receiver's point of view: every SendMessage the sender made arrived exactly once
  if [ "$YSEND" -ge 1 ] && [ "$ZSEND" -ge 1 ] && [ "$ZRECV" = "$YSEND" ] && [ "$XRECV" = "$ZSEND" ]; then PASS=1; break; fi
  note "attempt $attempt: sends and receipts differ (y $YSEND/$ZRECV, z $ZSEND/$XRECV) or a hop never happened"
done
[ $PASS = 1 ] || fail "the y -> z -> x chain did not arrive exactly once in $ATTEMPTS attempts"
say "pairings 3 and 4 (counted above): Remote(y) -> Remote(z): sent $YSEND, received $ZRECV; Remote(z) -> Local(x): sent $ZSEND, received $XRECV"

short_sid() { # machine, entity short id (8 hex): the full Claude session id of that background session
  HOME=$E/$1/home claude agents --json --all 2>/dev/null | python3 -c 'import json,sys; print(next((a["sessionId"] for a in json.load(sys.stdin) if a.get("sessionId","").startswith(sys.argv[1])), ""))' "$2"; }

# ---- pairings 1 and 2: the foreground (claude -p on x) sends to a Remote (y) and to a Local (x) session
FGPASS=1
for pair in "1 ywork y $YS" "2 xlocal x $XS"; do
  set -- $pair; num=$1; alias=$2; mach=$3; sid=$4
  ok=0
  for att in $(seq "$ATTEMPTS"); do
    ADDR=$(alias_addr "$alias"); NONCE="W3FG$num-$att-$(date +%s)"
    say "pairing $num: foreground(x) -> $alias on $mach, attempt $att ($NONCE)"
    fg "Use SendMessage with to=\"$ADDR\" to send exactly this text: $NONCE. Do it once. Report the exact tool result." "$E/fg-pair$num-$att.out"
    for _ in $(seq 90); do R=$(count_in "$E/$mach/home/.claude/projects" "$sid" "$NONCE" "*"); [ "$R" -ge 1 ] && break; sleep 1; done
    sleep 10
    R=$(count_in "$E/$mach/home/.claude/projects" "$sid" "$NONCE" "*")
    # the foreground's own SendMessage calls: every x session except the Local one we are testing
    SENT=$(sends_in "$E/x/home/.claude/projects" "*" "$NONCE" "$XS" "$ADDR")
    note "pairing $num: the foreground called SendMessage $SENT time(s); $alias received $R time(s)"
    if [ "$SENT" -ge 1 ] && [ "$R" = "$SENT" ]; then ok=1; break; fi
  done
  [ $ok = 1 ] || { FGPASS=0; note "pairing $num FAILED in $ATTEMPTS attempts"; }
done
[ $FGPASS = 1 ] || fail "foreground pairings did not arrive exactly once"
note "pairings 1 and 2 passed. Back to the foreground: a claude -p foreground exits after its turn and cannot receive, so the x Local session (xlocal) stands in for it (pairing 4)."

# ---- the alias race: two machines claim the same alias at the same moment
RACEPASS=0
for att in $(seq "$ATTEMPTS"); do
  RN="racer$att"; NONCE_R="W3RACE-$att-$(date +%s)"
  say "alias race $att: x spawns Remote on y as $RN while z spawns Remote on x as $RN, at the same moment"
  PROMPT="Wait for messages. When one arrives, reply with the single word ok."
  rs x spawn remote --machine y --name "$RN" --model "$MODEL" --json "$PROMPT" > "$E/race-x.json" 2>"$E/race-x.err" &
  P1=$!
  rs z spawn remote --machine x --name "$RN" --model "$MODEL" --json "$PROMPT" > "$E/race-z.json" 2>"$E/race-z.err" &
  P2=$!
  wait "$P1" || true; wait "$P2" || true
  note "spawn from x: $(head -c 400 "$E/race-x.json")"; note "spawn from z: $(head -c 400 "$E/race-z.json")"
  IDX=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d.get("id","") if d.get("ok") else "")' "$E/race-x.json" 2>/dev/null || true)
  IDZ=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d.get("id","") if d.get("ok") else "")' "$E/race-z.json" 2>/dev/null || true)
  if [ -z "$IDX" ] && [ -z "$IDZ" ]; then note "race $att: neither spawn succeeded ($(head -c 200 "$E/race-x.err") / $(head -c 200 "$E/race-z.err")); trying a new alias"; continue; fi
  # Outcome A (P07-R4, the alias round): one spawn was refused with alias_taken; exactly one session exists.
  # Outcome B (partition rule): both exist and the loser was renamed <alias>-<4hex>.
  OUTCOME=B
  if [ -z "$IDX" ] || [ -z "$IDZ" ]; then
    OUTCOME=A
    REF=$E/race-z; [ -z "$IDX" ] && REF=$E/race-x
    grep -q alias_taken "$REF.json" "$REF.err" 2>/dev/null || fail "alias race: one spawn failed but not with alias_taken: $(head -c 300 "$REF.json" "$REF.err")"
    note "race $att: outcome A: the alias round refused one spawn with alias_taken: $(head -c 200 "$REF.json" "$REF.err" | tr '\n' ' ')"
  fi
  # converge, then every machine must name the same single holder
  conv=0
  for _ in $(seq 60); do
    H=""; same=1
    for w in x y z; do
      h=$(rs "$w" ls --json | python3 -c 'import json,sys; print(",".join(sorted(e["id"] for e in (json.load(sys.stdin)["entities"] or []) if e["alias"]==sys.argv[1])))' "$RN")
      case "$h" in *,*|"") same=0;; esac
      [ -z "$H" ] && H=$h; [ "$h" = "$H" ] || same=0
    done
    [ $same = 1 ] && { conv=1; break; }; sleep 1
  done
  for w in x y z; do { echo "--- rsap ls on $w"; rs "$w" ls; } 2>&1 | tee -a "$LOG"; done
  if [ $conv != 1 ]; then note "race $att: the machines did not agree on one holder of $RN"; fail "alias race: no single agreed winner for $RN (x,y,z listings above)"; fi
  LOSER=""
  if [ "$OUTCOME" = B ]; then
    [ "$H" = "$IDX" ] && LOSER=$IDZ || LOSER=$IDX
    note "race $att: outcome B: every machine names $H as the holder of $RN; the other session is $LOSER"
    # the loser's owner renames it <alias>-<4hex>; other machines may show it without an alias until that announcement
    for _ in $(seq 30); do
      okall=1
      for w in x y z; do
        l=$(rs "$w" ls --json | python3 -c 'import json,sys; print(next((e["alias"] for e in (json.load(sys.stdin)["entities"] or []) if e["id"]==sys.argv[1]), "MISSING"))' "$LOSER")
        printf '%s' "$l" | grep -Eq "^${RN}-[0-9a-f]{4}$" || okall=0
      done
      [ $okall = 1 ] && break; sleep 1
    done
    [ $okall = 1 ] || fail "alias race: the loser $LOSER was not renamed ${RN}-<4hex> on every machine"
    note "race $att: the loser $LOSER is alive on x, y and z as ${RN}-<4hex>, not as $RN"
  else
    note "race $att: outcome A: every machine names $H as the only holder of $RN and no other session exists"
  fi
  WM=${H%%/*}
  WS=$(short_sid "$WM" "${H##*/}")
  [ -n "$WS" ] || fail "alias race: no session id for the winner"
  if [ -n "$LOSER" ]; then LM=${LOSER%%/*}; LS=$(short_sid "$LM" "${LOSER##*/}"); [ -n "$LS" ] || fail "alias race: no session id for the loser"; fi
  rs x send "@$RN" "$NONCE_R" 2>&1 | tee -a "$LOG"
  for _ in $(seq 90); do WR=$(count_in "$E/$WM/home/.claude/projects" "$WS" "$NONCE_R" "*"); [ "$WR" -ge 1 ] && break; sleep 1; done
  sleep 10
  WR=$(count_in "$E/$WM/home/.claude/projects" "$WS" "$NONCE_R" "*"); LR=0
  [ -n "$LOSER" ] && LR=$(count_in "$E/$LM/home/.claude/projects" "$LS" "$NONCE_R" "*")
  note "race $att: a message to @$RN reached the winner $WR time(s) and the loser $LR time(s)"
  if [ "$WR" = 1 ] && [ "$LR" = 0 ]; then RACEPASS=1; break; fi
  fail "alias race: message to @$RN reached winner $WR time(s), loser $LR time(s); want 1 and 0"
done
[ $RACEPASS = 1 ] || fail "no alias race could be run in $ATTEMPTS attempts (no spawn succeeded)"

for w in x y z; do { echo "--- rsap mesh ls on $w"; rs "$w" mesh ls; } 2>&1 | tee -a "$LOG"; done
say "W3 CLAUDE E2E PASS (chain at attempt $attempt of $ATTEMPTS; four pairings; alias race)"
echo "W3 CLAUDE E2E PASS" | tee -a "$LOG"
