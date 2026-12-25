#!/usr/bin/env bash
# Statement coverage (PRD-38), the same command for CI and for a developer:
#   tools/coverage.sh                       the whole module: every Go test, then the end-to-end scripts
#   tools/coverage.sh ./internal/pki ...    the Go tests of these packages, counted over these packages only
#                                           (add ./cmd/rsap: only an instrumented main package writes counters)
#   tools/coverage.sh --report [DIR]        print the report of an earlier run again (used to test the threshold)
#
# Processes that tests start count too: with GOFLAGS every `go build` a test or a script runs is a `go build -cover`,
# and each such program writes its counters into GOCOVERDIR when it exits. A process that is killed with SIGKILL, or
# that replaces itself with exec, writes nothing: what only it ran counts as not covered.
#
# Nothing is left out: every package under cmd, internal and tools that has a function must be in the count, else the
# run fails. The files that count are those of the platform it runs on.
#
#   COVERAGE_OUT   directory for the results, wiped (default: coverage-out)
#   COVERAGE_MIN   fail when the total is below this percentage (default 0: report only)
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
OUT=${COVERAGE_OUT:-coverage-out}
MIN=${COVERAGE_MIN:-0}
MOD=$(go list -m)
# the scripts that run the real rsap without a model; the others need a gateway and Claude Code
SCRIPTS="w3_e2e w8_reach_e2e ssh_e2e nested_e2e results_e2e lifecycle_e2e inspect_e2e workspace_e2e agents_e2e readme_test"

# tally PROFILE [PROFILE]: per package and in total, covered and all statements. A block is counted once, whichever
# and however many processes ran it. With two profiles it also counts what both cover ("BOTH").
tally() {
  awk 'FNR==1 {f++; next}
    { k=$1; if (k in size) { if (size[k]!=$2) { print "two sizes for " k > "/dev/stderr"; exit 1 } } else size[k]=$2
      seen[f,k]=1; if ($3>0) ran[f,k]=1 }
    END { for (k in size) { p=k; sub(/\/[^\/]*$/,"",p); n=size[k]; all[p]+=n; ALL+=n
            hit=0; for (i=1;i<=f;i++) if ((i,k) in ran) { hit++; one[i]+=n }
            if (hit) { cov[p]+=n; COV+=n } if (f>1 && hit==f) both+=n }
          for (p in all) printf "%s %d %d\n", p, cov[p], all[p]
          printf "TOTAL %d %d\n", COV, ALL
          if (f>1) printf "BOTH %d %d\n", both, ALL }' "$@"
}
pct() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.1f", b ? 100*a/b : 0 }'; }
total() { tally "$1" | awk '$1=="TOTAL" {print $2, $3}'; }

report() {
  local ca na cb nb cm nm both f rc=0
  read -r cm nm < <(total "$OUT/all.txt")
  echo "| coverage | not run | statements | package |"; echo "|---:|---:|---:|---|"
  tally "$OUT/all.txt" | awk -v mod="$MOD/" '$1!="TOTAL" { sub(mod,"",$1); printf "| %.1f%% | %d | %d | %s |\n", 100*$2/$3, $3-$2, $3, $1 }' | sort -t'|' -k3,3nr
  echo
  for f in tests:"test binaries alone" gotests:"Go tests, with the processes they start" all:"everything: Go tests and end-to-end scripts"; do
    [ -f "$OUT/${f%%:*}.txt" ] || continue
    read -r ca na < <(total "$OUT/${f%%:*}.txt")
    printf '**%s%%** %s (%d of %d statements)\n\n' "$(pct "$ca" "$na")" "${f#*:}" "$ca" "$na"
  done
  # The merge must be right: the same statements in every count, and a statement that both sides cover counted once.
  if [ -f "$OUT/scripts.txt" ]; then
    read -r ca na < <(total "$OUT/gotests.txt"); read -r cb nb < <(total "$OUT/scripts.txt")
    both=$(tally "$OUT/gotests.txt" "$OUT/scripts.txt" | awk '$1=="BOTH" {print $2}')
    echo "Merge check: Go tests $ca + scripts $cb - both $both = $((ca + cb - both)), merged $cm; statements: $na and $nm (the scripts' rsap holds $nb of them)."
    if [ $((ca + cb - both)) != "$cm" ] || [ "$na" != "$nm" ]; then echo "coverage: the merge is wrong" >&2; rc=1; fi
  fi
  if awk -v c="$cm" -v n="$nm" -v m="$MIN" 'BEGIN { exit !(100*c < m*n) }'; then
    echo "coverage: $(pct "$cm" "$nm")% is below the threshold of $MIN%" >&2; rc=1
  fi
  return $rc
}

# text DIR... : one text profile of the raw counters in these directories
text() { local o=$1; shift; (IFS=,; go tool covdata textfmt -i="$*" -o "$o"); }

if [ "${1:-}" = --report ]; then OUT=${2:-$OUT}; report; exit; fi

PKGS=("$@")
[ $# -gt 0 ] || PKGS=(./cmd/... ./internal/... ./tools/...)
rm -rf "$OUT"; mkdir -p "$OUT/raw"/{tests,procs,scripts}; OUT=$(cd "$OUT" && pwd)
# full import paths: a test builds the programs it needs from its own directory
COVERPKG=$(go list "${PKGS[@]}" | paste -sd, -)
export GOFLAGS="${GOFLAGS:-} -cover -covermode=atomic -coverpkg=$COVERPKG"

# This one test times the start of rsap, which counters make slower; the CI job `go` runs it. What it runs still counts.
FAILED= # measure to the end all the same: a run in CI should show everything that is wrong
SKIP='^TestStartupSpeed$'
# go test points GOCOVERDIR at a directory that it deletes, so -exec sets it once more, behind go test's back
go test -exec "env GOCOVERDIR=$OUT/raw/procs" -count=1 -skip "$SKIP" "${PKGS[@]}" -args -test.gocoverdir="$OUT/raw/tests" || FAILED="Go tests"
text "$OUT/tests.txt" "$OUT/raw/tests"
RAW=("$OUT/raw/tests")
[ -z "$(ls "$OUT/raw/procs")" ] || RAW+=("$OUT/raw/procs")
text "$OUT/gotests.txt" "${RAW[@]}"
if [ $# = 0 ]; then
  for s in $SCRIPTS; do
    echo "== tests/$s.sh"; t0=$SECONDS
    GOCOVERDIR="$OUT/raw/scripts" bash "tests/$s.sh" >"$OUT/$s.log" 2>&1 || { cat "$OUT/$s.log"; FAILED="$FAILED tests/$s.sh"; }
    echo "   $((SECONDS - t0)) s"
  done
  for d in procs scripts; do
    [ -n "$(ls "$OUT/raw/$d")" ] || { echo "coverage: no process wrote its counters into raw/$d" >&2; exit 1; }
  done
  text "$OUT/scripts.txt" "$OUT/raw/scripts"; RAW+=("$OUT/raw/scripts")
fi
text "$OUT/all.txt" "${RAW[@]}"
rm -rf "$OUT/raw"

# a package that no profile knows would silently shrink the count
for d in $(go list -f '{{.ImportPath}}={{.Dir}}' "${PKGS[@]}"); do
  grep -q "^${d%%=*}/[^/]*:" "$OUT/all.txt" && continue
  if (cd "${d#*=}" && go list -f '{{range .GoFiles}}{{.}}{{"\n"}}{{end}}' . | xargs -r grep -l '^func .*{') >/dev/null; then
    echo "coverage: ${d%%=*} has functions and is not in the count" >&2; exit 1
  fi
done
RC=0; report | tee "$OUT/report.md" || RC=1
[ -z "$FAILED" ] || { echo "coverage: failed: $FAILED" >&2; RC=1; }
exit $RC
