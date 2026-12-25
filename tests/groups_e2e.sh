#!/usr/bin/env bash
# PRD-30 on ONE host: one call that starts several sessions, and groups, on three real daemons with a fake claude. The
# Agent calls go through `rsap hook pretooluse` as the plugin's do. No Claude Code or gateway needed.
#   tests/groups_e2e.sh [WORKDIR]     (default /tmp/rsap-groups; it is WIPED)
#   GROUPS_OLD=/path/to/rsap          machine c runs this older binary: it takes part without knowing groups
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-groups}
PA=${GROUPS_PORT:-30817}
OLD=${GROUPS_OLD:-}
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "GROUPS FAIL: $*" >&2; for w in a b c; do echo "--- $w"; tail -n 6 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
m() { local w=$1 bin="$E/bin/rsap"; shift; [ "$w" != c ] || [ -z "$OLD" ] || bin=$OLD
  env -u CLAUDE_CODE_SESSION_ID PATH="$E/bin:$PATH" HOME="$E/$w" FAKE_STATE="$E/$w/state" FAKE_CLAUDE_HOME="$E/$w/.claude" FAKE_LISTEN=1 FAKE_STATUS=1 \
  RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 RSAP_DELIVERY_INTERVAL=200ms timeout 100 "$bin" "$@"; }
cleanup() { for w in a b c; do
  [ -x "$E/bin/rsap" ] || continue
  for s in $(m "$w" ls --json 2>/dev/null | python3 -c 'import json,sys
for e in json.load(sys.stdin)["entities"]:
    if e["id"].startswith(sys.argv[1]+"/") and e["status"] in ("busy","idle"): print(e["id"])' "$w" 2>/dev/null); do m "$w" stop "$s" --yes >/dev/null 2>&1 || true; done
  m "$w" down >/dev/null 2>&1 || true; done; }
trap 'cleanup; rm -rf "$E"' EXIT
rm -rf "$E"; mkdir -p "$E"/{a,b,c}/{state,.claude,.rsap} "$E/bin"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude) || fail "build"

SID=11111111-1111-4111-8111-111111111111 # the session that calls; RSAP does not know this one
agent() { # machine, type, prompt: what the model reads
  python3 -c 'import json,sys
print(json.dumps({"session_id":sys.argv[4],"cwd":sys.argv[3],"hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{"subagent_type":sys.argv[1],"description":"t","prompt":sys.argv[2]}}))' "$2" "$3" "$E" "$SID" | m "$1" hook pretooluse; }
takes() { # text: every address in it is one that SendMessage of Claude Code (2.1.358) takes
  python3 - "$1" <<'PY' || fail "an address that SendMessage refuses"
import os, re, stat, sys
for a in re.findall(r"uds:(/[^\s\"'`,;)\\]+)", sys.argv[1]) + re.findall(r"uds:(~[^\s]*)", sys.argv[1]):
    if "@" in a: sys.exit(a + ": to must be a bare teammate name \u2014 there is only one team per session")
    if "<" in a: continue
    if not os.path.isabs(a) or not stat.S_ISSOCK(os.lstat(a).st_mode): sys.exit(a + ": not the path of a socket")
PY
}
members() { m "$1" group ls "$2" --json 2>/dev/null | python3 -c 'import json,sys
print(" ".join(m.get("alias") or m["id"] for g in json.load(sys.stdin)["groups"] for m in g["members"]))'; }
sorted() { members "$1" "$2" | tr ' ' '\n' | sort | xargs; }
listed() { m "$1" group ls | grep "^$2 " || true; }
machines_of() { m "$1" group ls "$2" --json | python3 -c 'import json,sys
print(" ".join(sorted(m["id"].split("/")[0] for m in json.load(sys.stdin)["groups"][0]["members"])))'; }
await() { local v="" what=$1 want=$2; shift 2; for _ in $(seq 100); do v=$("$@" 2>/dev/null) || v="(error) $v"; [ "$v" = "$want" ] && return 0; sleep 0.2; done; fail "$what: '$v', want '$want'"; }
status() { m "$1" resolve "$2" --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])'; }
count() { # machine, text: how often a session of this machine was given it
  cat "$E/$1"/.claude/projects/*/*.jsonl 2>/dev/null | grep '"type":"user"' | grep -c -- "$2" || true; }
known() { m "$1" machines --json | python3 -c 'import json,sys
print(sum(1 for x in json.load(sys.stdin)["machines"] if x.get("known")))'; }

say "a mesh of three; b and c reach each other through a only"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
for w in b c; do
  m $w mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name $w --no-listen >/dev/null || fail "join $w"
  m $w up >/dev/null
done
await "a knows the machines" 3 known a

say "one Agent call: four sessions, three machines, one reply with four addresses and the group's"
OUT=$(agent a RemoteClaudeSession $'--count 4 --spread machine --group review --name r --wait 15\nreview the change')
takes "$OUT"
has "$OUT" "Started 4 of 4 sessions, in the group review" || fail "fan-out: $OUT"
[ "$(python3 -c 'import json,re,sys
t=json.loads(sys.argv[1])["hookSpecificOutput"]["permissionDecisionReason"]
print(len(set(re.findall(r"id \S+, address (uds:\S+\.sock)", t))), t.count("first reply of"))' "$OUT")" = "4 4" ] || fail "addresses and replies: $OUT"
[ "$(machines_of a review | tr ' ' '\n' | sort -u | wc -l)" = 3 ] || fail "placed on $(machines_of a review)"
await "b knows the members" "r-1 r-2 r-3 r-4" members b review
[ -n "$OLD" ] || await "c knows the members" "r-1 r-2 r-3 r-4" members c review

if [ -n "$OLD" ]; then
  say "the older machine shows nothing of the group, and has no address for it"
  names() { m "$1" ls | awk 'NR>1 {print $2}' | sort | xargs; }
  await "sessions listed on c" "r-1 r-2 r-3 r-4" names c
  has "$(m c send @group:review x 2>&1 || true)" unknown_destination || fail "send on c: $(m c send @group:review x 2>&1)"
fi

say "a message to the group is seen by each member once, and not by the member that sends it"
await "the socket of the group on b" yes sh -c "[ -S '$E/b/.rsap/peers/group:review.sock' ] && echo yes"
OUT=$(m a send @group:review "to-all-of-you" 2>&1) || fail "send: $OUT"
ID=$(echo "$OUT" | awk '$1=="msg_id" {print $2}')
seen() { m a msg "$ID" --json | python3 -c 'import json,sys
print(sum(1 for x in json.load(sys.stdin)["messages"] if x["state"]=="seen"))'; }
SEES=4 # up to 2.15.0 a machine gives such a message an ID of its own, and cannot tell that it was seen
[ -z "$OLD" ] || SEES=$((4 - $(machines_of a review | tr ' ' '\n' | grep -cx c)))
await "seen by" "$SEES" seen
reached() { local n=0 w; for w in a b c; do n=$((n + $(count $w "$1"))); done; echo $n; }
await "members it arrived at" 4 reached to-all-of-you
python3 - "$E" "$(m a resolve r-1 --json)" <<'PY' || fail "send as a member"
import json, os, socket, sys
e, r = sys.argv[1], json.loads(sys.argv[2])
w, short = r["id"].split("/")
own = next(s["messagingSocketPath"] for s in (json.load(open(f"{e}/{w}/.claude/sessions/{f}")) for f in os.listdir(f"{e}/{w}/.claude/sessions")) if s["sessionId"].startswith(short))
if not os.path.exists(f"{e}/{w}/.rsap/peers/group:review.sock"):
    sys.exit(0)  # an older machine has no such socket
s = socket.socket(socket.AF_UNIX); s.connect(f"{e}/{w}/.rsap/peers/group:review.sock")
s.sendall((json.dumps({"msgV": 1, "type": "user", "from": "uds:" + own, "message": {"role": "user", "content": f'<cross-session-message from="uds:{own}">from-a-member</cross-session-message>'}}) + "\n").encode()); s.shutdown(socket.SHUT_WR); s.recv(1)
PY
W1=$(m a resolve r-1 --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"].split("/")[0])')
if [ "$W1" != c ] || [ -z "$OLD" ]; then
  await "a member's message arrives" 3 reached from-a-member
fi

[ "$(reached to-all-of-you)" = 4 ] || fail "it arrived $(reached to-all-of-you) times"

say "wait and result"
OUT=$(m b wait @group:review --all --timeout 30s) || fail "wait: $OUT"
[ "$(echo "$OUT" | grep -c '^== r-[1-4]: done')" = 4 ] || fail "wait --all: $OUT"
m b wait @group:review --any --timeout 30s >/dev/null || fail "wait --any"
[ "$(m b result @group:review | grep -c '^== ')" = 4 ] || fail "result of the group"
takes "$(m b group ls; m b ls; echo '{"session_id":"x","hook_event_name":"SessionStart","source":"startup"}' | m b hook sessionstart)"
MCP=$(printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mesh_sessions","arguments":{}}}' | m b mcp --all)
has "$MCP" "peers/" || fail "mcp: $MCP"; takes "$MCP"
OUT=$(agent b LocalClaudeSession "@group:review /result"); has "$OUT" "r-4 (" || fail "/result: $OUT"
if m b wait @group:nobody >/dev/null 2>&1; then fail "waited for a group that does not exist"; fi

say "one session per item"
printf 'linux\n\n{index} $(touch %s/pwned)\n' "$E" > "$E/items"
OUT=$(agent a LocalClaudeSession $'--name port --each-file items --wait 15\n{index}: port to {item}.')
takes "$OUT"
has "$OUT" "reply to: 1: port to linux." && has "$OUT" "reply to: 2: port to {index} \$(touch" || fail "--each-file: $OUT"
[ ! -e "$E/pwned" ] || fail "an item reached a shell"
OUT=$(m a spawn local --name os --each "linux|darwin" --wait 15 "build for {item}") || fail "--each: $OUT"
has "$OUT" "reply to: build for darwin" && has "$OUT" "rsap wait @group:os" || fail "--each: $OUT"
R="$E/repo"; git init -q -b main "$R"; echo x > "$R/f"; git -C "$R" add f; git -C "$R" -c user.name=t -c user.email=t@localhost commit -q -m first
OUT=$(m a spawn local --name wt --count 3 --worktree main --cwd "$R" --wait 15 "x") || fail "--worktree: $OUT"
[ "$(git -C "$R" worktree list | grep -c 'rsap/wt-[123]')" = 3 ] || fail "$(git -C "$R" worktree list)"
OUT=$(m a spawn remote --machine b --name rp --count 3 --repo "$R" --wait 15 "x") || fail "--repo: $OUT"
[ "$(echo "$OUT" | grep '  cwd:' | sort -u | wc -l)" = 3 ] || fail "--repo gave the sessions one directory: $OUT"

say "too many are refused before the first one, and a failure does not undo the others"
OUT=$(agent a RemoteClaudeSession $'--count 1000 --name many\nx'); has "$OUT" fan_out_limit || fail "--count 1000: $OUT"
if OUT=$(m a spawn local --name many --count 17 x 2>&1); then fail "17 sessions: $OUT"; fi
[ -z "$(m a group ls | grep many || true)" ] || fail "a refused call left a group"
m a spawn local --name part-2 --wait 10 x >/dev/null
if OUT=$(m a spawn local --name part --count 3 --wait 15 x 2>&1); then fail "exit code of a partial failure: $OUT"; fi
has "$OUT" "not started: part-2: [alias_taken]" && has "$OUT" "[partly_started] 2 of 3" || fail "partial failure: $OUT"
[ "$(members a part)" = "part-1 part-3" ] || fail "the group has $(members a part)"

say "a caller that goes away leaves nothing unnamed"
(FAKE_SPAWN_DELAY_MS=1000; export FAKE_SPAWN_DELAY_MS; timeout 0.7 env HOME="$E/a" RSAP_HOME="$E/a/.rsap" "$E/bin/rsap" spawn local --name gone --count 3 --wait 60 x >/dev/null 2>&1) || true
await "the group of the call that was cut off" "gone-1 gone-2 gone-3" members a gone

if [ -z "$OLD" ]; then
  say "two machines that are apart make the same group and change another"
  B=$(members b os | cut -d' ' -f1)
  m a down >/dev/null
  m b group add twin rp-1 >/dev/null || fail "add on b"
  C=$(m c ls --json | python3 -c 'import json,sys; print(next(e["alias"] for e in json.load(sys.stdin)["entities"] if e["id"].startswith("c/")))')
  m c group add twin "$C" >/dev/null || fail "add on c"
  m c group rm review r-1 >/dev/null || fail "rm on c"; m b group add review "$B" >/dev/null || fail "add on b"
  m a up >/dev/null
  for w in a b c; do
    await "$w: the group made twice" "$(printf '%s\n' rp-1 "$C" | sort | xargs)" sorted $w twin
    await "$w: the group changed twice" "$(printf '%s\n' "$B" r-2 r-3 r-4 | sort | xargs)" sorted $w review
  done
fi

say "a member that moves stays a member, once"
m b wait rp-1 --timeout 20s >/dev/null; await "rp-1 is idle" idle status b rp-1
m b group add moved rp-1 rp-2 >/dev/null
OUT=$(m b move rp-1 a) || fail "move: $OUT"
await "the group after the move" "a b" machines_of b moved
await "a knows it by its name" idle status a rp-1
m a group add moved rp-1 >/dev/null; await "added again" "a b" machines_of b moved
m b send @group:moved "after-the-move" >/dev/null 2>&1 || fail "send after the move"
both() { echo "$(count a after-the-move) $(count b after-the-move)"; }
await "each gets it once" "1 1" both

say "stop asks, and stops the whole group on all machines"
if m b stop @group:moved </dev/null >/dev/null 2>&1; then fail "it did not ask"; fi
[ "$(status b rp-2)" != stopped ] || fail "stopped without an answer"
OUT=$(m b stop @group:moved --yes) || fail "stop: $OUT"
[ "$(echo "$OUT" | grep -c '^stopped ')" = 2 ] || fail "stopped: $OUT"
await "on the other machine" stopped status a rp-1

say "a session stops only a group that it started"
OUT=$(agent b LocalClaudeSession "@group:part /kill"); has "$OUT" caller_unknown || fail "/kill by a stranger: $OUT"
m b spawn local --name lead --allow-spawn 1 --wait 10 lead >/dev/null || fail "spawn lead"
SID=$(python3 -c 'import json,sys,glob
print(next(s["sessionId"] for f in glob.glob(sys.argv[1]) for s in [json.load(open(f))] if s.get("name","").endswith("lead")))' "$E/b/.claude/sessions/*.json") || fail "the session ID of lead"
OUT=$(agent b LocalClaudeSession "--count 2 --name own
work"); has "$OUT" "Started 2 of 2" || fail "lead starts two: $OUT"
P1=$(members b part | cut -d' ' -f1); m b group add own "$P1" >/dev/null
OUT=$(agent b LocalClaudeSession "@group:own /kill")
has "$OUT" not_yours && has "$OUT" "did not start $P1:" || fail "/kill with a foreign member: $OUT"
for s in own-1 own-2 "$P1"; do [ "$(status b "$s")" != stopped ] || fail "$s was stopped"; done
m b group rm own "$P1" >/dev/null
OUT=$(agent b LocalClaudeSession "@group:own /kill"); has "$OUT" "2 session(s) stopped" || fail "/kill: $OUT"
[ "$(status b "$P1")" != stopped ] || fail "$P1 was stopped"

say "a group is forgotten after its last session"
printf '[group]\ngc_after = "1s"\n' > "$E/a/.rsap/config.toml"
m a down >/dev/null; m a up >/dev/null
m a stop @group:gone --yes >/dev/null || fail "stop gone"
OUT=$(m a gc --older-than 0s) || fail "gc: $OUT"
await "the group is gone" "" listed a gone
echo "GROUPS E2E OK"
