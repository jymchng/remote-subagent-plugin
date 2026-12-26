#!/usr/bin/env bash
# PRD-26 on ONE host: time limits, idle stops, turn budgets, session.max_running and rsap gc, on two real daemons with a
# fake claude. No Claude Code or gateway needed.
#   tests/lifecycle_e2e.sh [WORKDIR]     (default /tmp/rsap-lifecycle; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-lifecycle}
PA=${LIFECYCLE_PORT:-30797}
LIMIT=${LIFECYCLE_TIMEOUT:-5} # seconds; the PRD's example is 30
say()  { echo "== $*"; }
has()  { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
fail() { echo "LIFECYCLE FAIL: $*" >&2; for w in a b; do echo "--- $w"; tail -n 8 "$E/$w/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
m() { local w=$1; shift; env -u CLAUDE_CODE_SESSION_ID ${SID:+CLAUDE_CODE_SESSION_ID=$SID} PATH="$E/bin:$PATH" HOME="$E/$w" FAKE_STATE="$E/$w/state" FAKE_CLAUDE_HOME="$E/$w/.claude" \
  FAKE_STATUS=1 FAKE_LISTEN=1 RSAP_HOME="$E/$w/.rsap" RSAP_MACHINE="$w" RSAP_HOOK_ADDR=127.0.0.1:0 timeout 100 "$E/bin/rsap" "$@"; }
SID=""
cleanup() { SID=""; for w in a b; do
  [ -x "$E/bin/rsap" ] || continue
  for s in $(m "$w" ls --json 2>/dev/null | python3 -c 'import json,sys
for e in json.load(sys.stdin)["entities"]:
    if e["id"].startswith(sys.argv[1]+"/") and e["status"] in ("busy","idle","starting"): print(e["id"])' "$w" 2>/dev/null); do m "$w" stop "$s" --yes >/dev/null 2>&1 || true; done
  m "$w" down >/dev/null 2>&1 || true; done; }
trap 'cleanup; rm -rf "$E"' EXIT
rm -rf "$E"; mkdir -p "$E"/{a,b}/{state,.claude} "$E/bin"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/bin/rsap" ./cmd/rsap && go build -o "$E/bin/claude" ./internal/spawn/testdata/fakeclaude) || fail "build"

sid() { # the full Claude session ID of an alias
  local short; short=$(m "$1" resolve "@$2" --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"].split("/")[1])')
  PATH="$E/bin:$PATH" FAKE_STATE="$E/$1/state" FAKE_CLAUDE_HOME="$E/$1/.claude" claude agents --json --all | python3 -c 'import json,sys
print(next(a["sessionId"] for a in json.load(sys.stdin) if a["sessionId"].startswith(sys.argv[1])))' "$short"; }
status() { m "$1" ls --json | python3 -c 'import json,sys
print(next((e["status"] for e in json.load(sys.stdin)["entities"] if e["alias"]==sys.argv[1]), "gone"))' "$2"; }
stopped() { # machine, alias, seconds
  local end=$((SECONDS+$3)); until [ "$(status "$1" "$2")" = stopped ]; do [ $SECONDS -lt $end ] || fail "$2 is $(status "$1" "$2") after $3 s"; sleep 0.2; done; }
told() { # what the session "boss" on a has been told
  local end=$((SECONDS+20)); until grep -rqF "$1" "$E/a/.claude/projects"; do [ $SECONDS -lt $end ] || fail "the parent did not hear: $1"; sleep 0.2; done; }
setting() { printf '[session]\n%s\n' "$2" > "$E/$1/.rsap/config.toml"; m "$1" config reload >/dev/null || fail "config reload"; }

say "a mesh of two, and a parent on a"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null; m a up >/dev/null
m b mesh join "$(m a mesh token --host 127.0.0.1:$PA 2>/dev/null | grep '^rsap1\.')" --name b --no-listen >/dev/null || fail "join b"
m b up >/dev/null
m a spawn local --name boss --allow-spawn 1 --wait 10 "x" >/dev/null || fail "spawn boss"
SID=$(sid a boss)

say "--idle-stop on the other machine: stopped, the parent hears of it, a message wakes it"
m a spawn remote --machine b --name idler --idle-stop 3s --wait 10 "x" >/dev/null || fail "spawn idler"
has "$(m a ls)" "[idle stop " || fail "ls shows no deadline: $(m a ls)"
stopped a idler 20
told "stopped: idle 3s"
OUT=$(m a send --wait 30 idler "are you there?" 2>"$E/err") || fail "send: $OUT $(cat "$E/err")"
has "$OUT" "are you there?" || fail "it was not woken: $OUT"
stopped a idler 20

say "the daemon is killed while it stops a session: the next one stops it, or tells the parent"
m a spawn remote --machine b --name crash --idle-stop 2s --wait 10 "x" >/dev/null || fail "spawn crash"
python3 - "$E/b/.rsap" <<'PY' || fail "no stop was seen to begin"
import json, os, signal, sys, time
home, end = sys.argv[1], time.time() + 20
while time.time() < end:
    try:
        if any(r.get("end") == "idle 2s" for r in json.load(open(home + "/policies.json"))["sessions"].values()):
            pid = int(open(home + "/rsapd.pid").read().split()[0])
            os.kill(pid, signal.SIGKILL)
            while os.path.exists(f"/proc/{pid}") and time.time() < end + 10:  # until then `rsap up` says that it runs
                time.sleep(0.01)
            sys.exit(0)
    except (OSError, ValueError):
        pass
    time.sleep(0.01)
sys.exit(1)
PY
if grep -rqF "stopped: idle 2s" "$E/a/.claude/projects"; then fail "the parent was told before the stop"; fi
m b up >/dev/null
stopped a crash 20
told "stopped: idle 2s"

say "policy set and show, and a restart of the daemon keeps them"
m a policy set idler --idle-stop 0 --timeout 1h --max-turns 7 >/dev/null || fail "policy set"
m b down >/dev/null; m b up >/dev/null
for _ in $(seq 50); do OUT=$(m a policy show idler 2>&1) && break; sleep 0.2; done
has "$OUT" "timeout:    1h" && has "$OUT" "never, not even to make room" && has "$OUT" "7 left" || fail "policy show: $OUT"

say "--timeout ${LIMIT}s stops a session in the middle of its turn, for good"
FAKE_TURN_DELAY_MS=600000 m b down >/dev/null; FAKE_TURN_DELAY_MS=600000 m b up >/dev/null
for _ in $(seq 50); do m a policy show idler >/dev/null 2>&1 && break; sleep 0.2; done
T0=$(date +%s%N)
m a spawn remote --machine b --name sleeper --timeout "${LIMIT}s" --wait 0 "sleep" >/dev/null || fail "spawn sleeper"
stopped a sleeper $((LIMIT+5))
echo "   stopped $(( ($(date +%s%N)-T0)/1000000 )) ms after the spawn began"
told "stopped: time limit ${LIMIT}s"
RC=0; OUT=$(m a resume sleeper 2>&1) || RC=$?; [ $RC != 0 ] && has "$OUT" time_limit_reached || fail "resume: $RC $OUT"
has "$(m a ls)" "[time_limit_reached]" || fail "ls: $(m a ls)"

say "session.max_running: a third is refused while two work, and stops an idle one"
setting b "max_running = 2"
m a spawn remote --machine b --name busy1 --wait 0 x >/dev/null || fail "busy1"
m a spawn remote --machine b --name busy2 --wait 0 x >/dev/null || fail "busy2"
if OUT=$(m a spawn remote --machine b --name third --wait 0 x 2>&1); then fail "a third runs: $OUT"; fi
has "$OUT" machine_full || fail "the refusal: $OUT"
OUT=$(m a spawn remote --machine auto --exclude nobody --name elsewhere --wait 0 x) || fail "auto placement: $OUT"
has "$OUT" "id:      a/" || fail "auto placement: $OUT"
m a stop busy1 --yes >/dev/null; m a stop busy2 --yes >/dev/null
m b down >/dev/null; m b up >/dev/null # with short turns again
for _ in $(seq 50); do m a policy show idler >/dev/null 2>&1 && break; sleep 0.2; done
m a spawn remote --machine b --name idle1 --wait 10 x >/dev/null || fail "idle1"
m a spawn remote --machine b --name idle2 --wait 10 x >/dev/null || fail "idle2"
m a spawn remote --machine b --name third --wait 10 x >/dev/null || fail "the third does not get the place of an idle one"
[ "$(status b idle1) $(status b idle2)" = "stopped idle" ] || fail "idle1 is $(status b idle1), idle2 $(status b idle2)"

say "--max-turns: the answer arrives, and nothing after it"
m a spawn remote --machine b --name once --max-turns 1 --wait 0 "count" >/dev/null || fail "once"
stopped a once 20
told "stopped: turn budget 1"
told "reply to: count"
OUT=$(m b send once "more" 2>&1) || true; has "$OUT" turn_budget_exhausted || fail "send on its machine: $OUT"

say "rsap gc: what stopped sessions left, and no work that is nowhere else"
setting b "max_running = 0"
R="$E/repo"; git init -q -b main "$R"; echo one > "$R/f"; git -C "$R" add .
git -C "$R" config user.name t; git -C "$R" config user.email t@localhost; git -C "$R" commit -q -m x
m a spawn remote --machine b --name fixer --repo "$R" --wait 10 x >/dev/null || fail "spawn --repo"
COPY=$(find "$E/b/.rsap/work/fixer" -mindepth 1 -maxdepth 1 -type d)
echo two >> "$COPY/f"; echo secret.env >> "$COPY/.git/info/exclude"; echo x > "$COPY/secret.env"
mkdir "$E/named"; m a spawn remote --machine b --name named --cwd "$E/named" --wait 10 x >/dev/null || fail "spawn --cwd"
m a spawn remote --machine b --name kept --wait 10 x >/dev/null || fail "kept"
m a stop fixer --yes >/dev/null; m a stop named --yes >/dev/null; m a stop kept --yes --keep-workdir >/dev/null || fail "--keep-workdir"
has "$(m b gc)" "no session of this machine has been stopped for longer than 7d" || fail "gc without flags"
OUT=$(m b gc --dry-run --older-than 0)
for a in idler sleeper busy1 busy2 idle1 once named kept; do has "$OUT" "($a), stopped" || fail "gc --dry-run does not name $a: $OUT"; done
has "$OUT" "kept b/" && has "$OUT" "(fixer) with $COPY: it has changes that are not committed" || fail "gc --dry-run: $OUT"
has "$OUT" third && fail "gc would remove a running session: $OUT"
[ -d "$E/b/.rsap/work/idler" ] || fail "the dry run removed something"
m b gc --older-than 0 >/dev/null || fail "gc"
[ ! -e "$E/b/.rsap/work/idler" ] || fail "the work dir of idler is still there"
[ -d "$COPY" ] && [ -d "$E/named" ] && [ -d "$E/b/.rsap/work/kept" ] && [ -d "$E/b/.rsap/work/third" ] || fail "gc deleted too much"
[ "$(status b idler) $(status b named) $(status b fixer)" = "gone gone stopped" ] || fail "the entries after gc: $(m b ls)"
[ "$(find "$E/b/.claude/projects" -name '*.jsonl' | wc -l)" -ge 9 ] || fail "a transcript is gone"
m a fetch fixer --into "$R" >/dev/null || fail "fetch"
OUT=$(m b gc --older-than 0); has "$OUT" "Git ignores and no other place has, such as secret.env" && [ -e "$COPY/secret.env" ] || fail "gc of ignored files: $OUT"
OUT=$(m b gc --older-than 0 --dry-run --ignored); has "$OUT" "would remove" && has "$OUT" "such as secret.env" && [ -e "$COPY/secret.env" ] || fail "gc --dry-run --ignored: $OUT"
OUT=$(m b gc --older-than 0 --ignored); has "$OUT" "removed" && has "$OUT" "(fixer)" || fail "gc after the fetch: $OUT"
[ ! -e "$COPY" ] || fail "$COPY is still there"
git -C "$R" show rsap/fixer:f | grep -qx two || fail "the work that was fetched"
[ "$(status b third)" != gone ] || fail "third"
echo "LIFECYCLE E2E OK"
