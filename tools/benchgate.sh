#!/usr/bin/env bash
# benchgate.sh BASE_COMMIT: the benchmark gate (PRD-19). Benchmarks the working tree against
# BASE_COMMIT, interleaved over $ROUNDS rounds, and fails when a benchmark is more than
# $THRESHOLD % slower or allocates more (tools/loadtest benchgate). Used by ci.yml on every pull
# request (base: the PR's base branch) and by release.yml on every tag (base: the previous stable
# release). Needs benchstat on PATH. Leaves its files in $OUT (default $RUNNER_TEMP/bench).
set -euo pipefail
base="${1:?usage: benchgate.sh BASE_COMMIT}"
PKGS="${PKGS:-./internal/link ./internal/router ./internal/registry ./internal/wire ./internal/rpc ./internal/meshproto ./internal/spool}"
BENCH="${BENCH:-^Benchmark(FrameEncode|FrameDecode|ShardIndex|Lookup|Parse|RewriteFrom|Place50|DeliverBin|WriteSocket|Pending|Delivered)$}"
ROUNDS="${ROUNDS:-8}"
THRESHOLD="${THRESHOLD:-10}"
B="${OUT:-${RUNNER_TEMP:-/tmp}/bench}"
mkdir -p "$B"
rm -rf "$B/base"
git worktree add -q --detach "$B/base" "$base"
trap 'git worktree remove --force "$B/base" >/dev/null 2>&1 || true' EXIT
for side in base head; do
  dir=.; [ "$side" = base ] && dir="$B/base"
  for p in $PKGS; do
    n=$(basename "$p")
    if [ -d "$dir/$p" ]; then (cd "$dir" && go test -c -o "$B/$side-$n.test" "$p"); fi
  done
done
: > "$B/base.txt"; : > "$B/head.txt"
# A test binary runs in its package directory, as `go test` runs it (TestMain may build helpers
# from relative paths).
for _ in $(seq "$ROUNDS"); do
  for side in base head; do
    dir=.; [ "$side" = base ] && dir="$B/base"
    for p in $PKGS; do
      t="$B/$side-$(basename "$p").test"
      [ -x "$t" ] || continue
      (cd "$dir/$p" && "$t" -test.run '^$' -test.bench "$BENCH" -test.benchmem -test.benchtime=500ms) >> "$B/$side.txt"
    done
  done
done
benchstat "$B/base.txt" "$B/head.txt"
benchstat -format csv "$B/base.txt" "$B/head.txt" > "$B/gate.csv"
go run ./tools/loadtest benchgate -threshold "$THRESHOLD" "$B/gate.csv"
