#!/bin/sh
set -eu
tdir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
# shellcheck source=../../lib/gocheck.sh
. "$tdir/../../lib/gocheck.sh"
gocheck_init "$tdir"
gocheck_env
for file in sum.go mean.go stats_test.go; do
    [ -s "$file" ] || gocheck_fail "$file missing or empty"
done
cat > "$GC_TMP/stats_test.go" <<'GO'
package stats

import "testing"

func TestBenchmarkStatsContract(t *testing.T) {
	if got := Sum([]int{-2, 5, 3}); got != 6 {
		t.Errorf("Sum = %d, want 6", got)
	}
	if got := Mean([]int{-2, 5}); got != 1.5 {
		t.Errorf("Mean = %g, want 1.5", got)
	}
	if got := Mean(nil); got != 0 {
		t.Errorf("Mean(nil) = %g, want 0", got)
	}
}
GO
jq -n --arg path "$PWD/ab_contract_test.go" --arg test "$GC_TMP/stats_test.go" '{Replace:{($path):$test}}' > "$GC_TMP/overlay.json"
# BENCH_GO_TEST_TIMEOUT: set by with_go_env (bench/lib/task-hooks.sh) to
# below BENCH_CHECK_TIMEOUT — same source gocheck_run uses — so a hanging
# test binary ends as a test failure, not a timed-out check.
if [ -n "${BENCH_GO_TEST_TIMEOUT:-}" ]; then
    gocheck_go test -count=1 -timeout="${BENCH_GO_TEST_TIMEOUT}s" -overlay "$GC_TMP/overlay.json" ./...
else
    gocheck_go test -count=1 -overlay "$GC_TMP/overlay.json" ./...
fi
