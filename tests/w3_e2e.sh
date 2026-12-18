#!/usr/bin/env bash
# Wave 3 end-to-end test on ONE host: three real `rsap` daemons (a founder and two joiners that
# know only the founder), each with its own HOME / RSAP_HOME. No Claude Code or gateway needed.
# Checks: every machine sees every other as up (joiners found each other through the seed);
# `rsap ping` from a joiner reaches the other joiner; `rsap down` on one machine shows as "left"
# on the others; the machine comes back and is "up" again.
#   tests/w3_e2e.sh [WORKDIR]     (default /tmp/rsap-w3; it is WIPED)
set -euo pipefail
P=$(cd "$(dirname "$0")/.." && pwd)
E=${1:-/tmp/rsap-w3}
fail() { echo "W3 E2E FAIL: $*" >&2; for m in a b c; do echo "--- $m"; tail -8 "$E/$m/.rsap/log/rsapd.log" 2>/dev/null || true; done; exit 1; }
say()  { echo "== $*"; }
m() { local w=$1; shift; HOME=$E/$w RSAP_HOME=$E/$w/.rsap RSAP_MACHINE=$w RSAP_HOOK_ADDR=127.0.0.1:0 timeout 60 "$E/rsap" "$@"; }
cleanup() { for w in a b c; do [ -x "$E/rsap" ] && m "$w" down >/dev/null 2>&1 || true; done; }
trap 'cleanup; rm -rf "$E"' EXIT
rm -rf "$E"; mkdir -p "$E"/{a,b,c}
say "build rsap"
(cd "$P" && CGO_ENABLED=0 go build -buildvcs=false -o "$E/rsap" ./cmd/rsap)

PA=${W3_PORT:-27777}
say "founder a, joiners b and c"
m a mesh init --name a --listen 127.0.0.1:$PA >/dev/null
m a up >/dev/null
for w in b c; do
  port=$((PA + 10 + $(printf %d "'$w") - 97))
  tok=$(m a mesh token --host 127.0.0.1:$PA 2>&1 | grep '^rsap1\.') || fail "no token for $w"
  m "$w" mesh join "$tok" --name "$w" --listen 127.0.0.1:$port >/dev/null || fail "join $w"
  m "$w" up >/dev/null
done

up_in() { m "$1" mesh ls 2>&1 | awk -v n="$2" '$1==n {print $2}'; }
wait_for() { # machine, peer, state
  for _ in $(seq 60); do [ "$(up_in "$1" "$2")" = "$3" ] && return 0; sleep 0.5; done
  fail "$1 never saw $2 as $3 (saw: $(up_in "$1" "$2"))"
}
say "every machine sees every other as up"
for pair in "a b" "a c" "b a" "b c" "c a" "c b"; do set -- $pair; wait_for "$1" "$2" up; done
m b ping | awk '$1=="c" && $2=="up"' | grep -q . || fail "b cannot ping c"

say "c leaves gracefully"
m c down >/dev/null
wait_for a c left; wait_for b c left
say "c comes back"
m c up >/dev/null
wait_for a c up; wait_for b c up
echo "W3 E2E OK"
