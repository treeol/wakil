#!/bin/sh
# remote_test_selftest.sh — self-test for scripts/remote_test_lib.sh.
#
# Exercises the pure-shell decision functions in remote_test_lib.sh against
# fabricated log text; no ssh, no network, no testbed. Wired into
# scripts/host_verify.sh step 8c; also runnable standalone:
#
#   sh scripts/remote_test_selftest.sh
#
# Exit: 0 when every case passes, 1 otherwise. Prints one line per case.
set -u

here="$(cd "$(dirname "$0")" && pwd)"
lib="$here/remote_test_lib.sh"
list="$here/known_flaky.txt"
pin="$here/golangci_pin.txt"

pass=0; fail=0
ok()   { echo "  OK   $1"; pass=$((pass+1)); }
bad()  { echo "  FAIL $1 ($2)"; fail=$((fail+1)); }
case_pass() {
  if [ "$1" = "$2" ]; then ok "$3"; else bad "$3" "got [$1] want [$2]"; fi
}

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

# A name-only list for the rerun cases (the repo list ships empty; the
# lib takes the list path as an argument, so the test does not depend on
# the repo list's contents).
testlist="$tmp/flaky.txt"
printf '%s\n' '# test list' 'github.com/treeol/wakil/internal/tui TestSelectionRawMiddle' '' > "$testlist"

# --- log fixtures ---------------------------------------------------------
# Listed failure only.
cat > "$tmp/listed.log" <<'EOF'
=== RUN   TestSelectionRawMiddle
=== RUN   TestOther
--- FAIL: TestSelectionRawMiddle (0.9s)
--- PASS: TestOther (0.1s)
FAIL	github.com/treeol/wakil/internal/tui	1.0s
EOF
# Unlisted failure.
cat > "$tmp/unlisted.log" <<'EOF'
--- FAIL: TestSomeOtherTest (0.2s)
FAIL	github.com/treeol/wakil/internal/tui	0.3s
EOF
# Listed + unlisted (mixed): no rerun.
cat > "$tmp/mixed.log" <<'EOF'
--- FAIL: TestSelectionRawMiddle (0.9s)
--- FAIL: TestSomeOtherTest (0.2s)
FAIL	github.com/treeol/wakil/internal/tui	1.1s
EOF
# Data race: no rerun even for a listed test.
cat > "$tmp/race.log" <<'EOF'
WARNING: DATA RACE
--- FAIL: TestSelectionRawMiddle (0.9s)
FAIL	github.com/treeol/wakil/internal/tui	1.0s
EOF
# Panic: no rerun.
cat > "$tmp/panic.log" <<'EOF'
panic: runtime error: index out of range
--- FAIL: TestSelectionRawMiddle (0.9s)
FAIL	github.com/treeol/wakil/internal/tui	1.0s
EOF
# Build failure: no rerun.
cat > "$tmp/build.log" <<'EOF'
# github.com/treeol/wakil/internal/tui [github.com/treeol/wakil/internal/tui.test]
./select_raw_test.go:176: undefined: something
FAIL	github.com/treeol/wakil/internal/tui [build failed]
EOF
# Package FAIL with no test name: no rerun.
cat > "$tmp/noname.log" <<'EOF'
FAIL	github.com/treeol/wakil/internal/tui	0.0s
EOF
# Subtest of a listed test: eligible (parent rule).
cat > "$tmp/subtest.log" <<'EOF'
--- FAIL: TestSelectionRawMiddle/drag (0.9s)
FAIL	github.com/treeol/wakil/internal/tui	1.0s
EOF

# --- rt_is_listed ---------------------------------------------------------
if sh -c ". \"$lib\"; rt_is_listed \"$testlist\" TestSelectionRawMiddle"; then
  ok "listed test matches"
else
  bad "listed test matches" "rt_is_listed failed"
fi
if sh -c ". \"$lib\"; rt_is_listed \"$testlist\" TestSelectionRawMiddle\/drag"; then
  ok "subtest matches parent"
else
  bad "subtest matches parent" "rt_is_listed failed"
fi
if sh -c ". \"$lib\"; rt_is_listed \"$testlist\" TestOther"; then
  bad "unlisted test does not match" "rt_is_listed succeeded"
else
  ok "unlisted test does not match"
fi
# The repo list ships empty: nothing may match.
if sh -c ". \"$lib\"; rt_is_listed \"$list\" TestSelectionRawMiddle"; then
  bad "repo list is empty (nothing listed)" "something matched"
else
  ok "repo list is empty (nothing listed)"
fi

# --- rt_reject_reason / rt_rerun_candidates -------------------------------
reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/listed.log\" \"$testlist\" 1" || true)"
case "$reason" in '' ) ok "listed failure may rerun" ;; * ) bad "listed failure may rerun" "reason: $reason" ;; esac
cands="$(sh -c ". \"$lib\"; rt_rerun_candidates \"$tmp/listed.log\" \"$testlist\"")"
case_pass "$cands" "TestSelectionRawMiddle" "listed failure yields its test as the rerun candidate"

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/unlisted.log\" \"$testlist\" 1" || true)"
case "$reason" in *"not on the known-flaky list"*) ok "unlisted failure rejected" ;; * ) bad "unlisted failure rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/mixed.log\" \"$testlist\" 1" || true)"
case "$reason" in *"not on the known-flaky list"*) ok "mixed failure rejected" ;; * ) bad "mixed failure rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/race.log\" \"$testlist\" 1" || true)"
case "$reason" in *"data race"*) ok "data race rejected" ;; * ) bad "data race rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/panic.log\" \"$testlist\" 1" || true)"
case "$reason" in *"panic"*) ok "panic rejected" ;; * ) bad "panic rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/build.log\" \"$testlist\" 1" || true)"
case "$reason" in *"build/setup"*) ok "build failure rejected" ;; * ) bad "build failure rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/noname.log\" \"$testlist\" 1" || true)"
case "$reason" in *"no failing test name"*) ok "package FAIL with no test name rejected" ;; * ) bad "package FAIL with no test name rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/listed.log\" \"$testlist\" 124" || true)"
case "$reason" in *"timeout"*) ok "rc 124 rejected" ;; * ) bad "rc 124 rejected" "reason: $reason" ;; esac

reason="$(sh -c ". \"$lib\"; rt_reject_reason \"$tmp/listed.log\" \"$testlist\" 2" || true)"
case "$reason" in *"rc 2"*) ok "rc 2 rejected" ;; * ) bad "rc 2 rejected" "reason: $reason" ;; esac

cands="$(sh -c ". \"$lib\"; rt_rerun_candidates \"$tmp/subtest.log\" \"$testlist\"")"
case_pass "$cands" "TestSelectionRawMiddle" "subtest failure reruns the parent test"

# --- pin parsing / CI pin comparison --------------------------------------
v="$(sh -c ". \"$lib\"; rt_parse_pin \"$pin\" version")"
case_pass "$v" "v2.15.0" "pin version parses"
sha="$(sh -c ". \"$lib\"; rt_parse_pin \"$pin\" tarball_sha256")"
case "$sha" in
  *[!0-9a-f]* ) bad "pin tarball sha is hex" "got: $sha" ;;
  * ) [ "${#sha}" -eq 64 ] && ok "pin tarball sha is 64 hex" || bad "pin tarball sha is 64 hex" "len=${#sha}" ;;
esac

if sh -c ". \"$lib\"; rt_check_ci_pin \"$pin\" v2.15.0"; then
  ok "CI pin matches (same v)"
else
  bad "CI pin matches (same v)" "mismatch"
fi
if sh -c ". \"$lib\"; rt_check_ci_pin \"$pin\" 2.15.0"; then
  ok "CI pin matches (no v)"
else
  bad "CI pin matches (no v)" "mismatch"
fi
if sh -c ". \"$lib\"; rt_check_ci_pin \"$pin\" v2.11.1"; then
  bad "CI pin mismatch detected" "compared equal"
else
  ok "CI pin mismatch detected"
fi
if sh -c ". \"$lib\"; rt_check_ci_pin \"$pin\" v0.0.0"; then
  bad "CI pin mismatch detected (bogus)" "compared equal"
else
  ok "CI pin mismatch detected (bogus)"
fi

# --- golangci-lint version check -----------------------------------------
if sh -c ". \"$lib\"; rt_lint_version_ok 'golangci-lint has version 2.15.0 built with go1.27.0 from 25c5369a' 2.15.0"; then
  ok "lint version ok (2.15.0, go1.27)"
else
  bad "lint version ok (2.15.0, go1.27)" "rejected"
fi
if sh -c ". \"$lib\"; rt_lint_version_ok 'golangci-lint has version 2.11.1 built with go1.26.1' 2.15.0"; then
  bad "lint version rejects old release" "accepted"
else
  ok "lint version rejects old release"
fi
if sh -c ". \"$lib\"; rt_lint_version_ok 'golangci-lint has version 2.15.0 built with go1.26.1' 2.15.0"; then
  bad "lint version rejects old go build" "accepted"
else
  ok "lint version rejects old go build"
fi

echo "remote_test_selftest: $pass pass, $fail fail"
[ "$fail" -eq 0 ]
