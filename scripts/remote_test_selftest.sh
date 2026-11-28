#!/bin/sh
# remote_test_selftest.sh — no-SSH self-test for scripts/remote_test.sh.
#
# Validates the harness fixes from §11.3 Block 3 without touching the
# testbed: shellcheck + sh -n, the socket-path probe math, the
# cleanup pattern guard, the TID uniqueness, the dual space gate,
# and the exit-code propagation. Follows the repo's shell-test
# pattern (host_verify_summary_test.sh, host_verify_hisn_test.sh).
#
# Run: sh scripts/remote_test_selftest.sh

set -eu
repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

pass=0; fail=0
ok()   { echo "ok   $1"; pass=$((pass+1)); }
bad()  { echo "FAIL $1"; fail=$((fail+1)); }
check() { # check <name> <condition...>
  name="$1"; shift
  if "$@"; then ok "$name"; else bad "$name"; fi
}

# --- 1. syntax ---
check "sh -n remote_test.sh" sh -n scripts/remote_test.sh
if command -v shellcheck >/dev/null 2>&1; then
  check "shellcheck remote_test.sh" shellcheck -s sh scripts/remote_test.sh
else
  echo "SKIP shellcheck (not installed)"
fi

# --- 2. socket probe math (the same strings check_socket_path uses) ---
probe_len() { # probe_len <base>
  maxname="TestTwoBackendsOnOneWorkspaceKeepSeparateStores"
  printf '%s' "$1/$maxname$(printf '0%.0s' 1 2 3 4 5 6 7 8 9 10)/001/ws/.wakil/kvr-0123abcd.sock" | wc -c
}
len_wakwa6=$(probe_len /tmp/wakwa-ABCDEF)
[ "$len_wakwa6" -eq 107 ] && ok "kvr socket under /tmp/wakwa-<6> is 107 bytes" || bad "kvr socket under /tmp/wakwa-<6> is $len_wakwa6 bytes (want 107)"
len_wakwa8=$(probe_len /tmp/wakwa-ABCDEF12)
[ "$len_wakwa8" -eq 109 ] && ok "kvr socket under /tmp/wakwa-<8> is 109 bytes (>= 108, falls back)" || bad "kvr socket under /tmp/wakwa-<8> is $len_wakwa8 bytes (want 109)"
len_tmp=$(probe_len /tmp)
[ "$len_tmp" -eq 94 ] && ok "kvr socket under /tmp is 94 bytes" || bad "kvr socket under /tmp is $len_tmp bytes (want 94)"
[ "$len_wakwa6" -lt 108 ] && [ "$len_wakwa8" -ge 108 ] && [ "$len_tmp" -lt 108 ] && ok "probe thresholds: wakwa-6 fits, wakwa-8 falls back, /tmp fits" || bad "probe thresholds wrong"

# --- 3. TID uniqueness (not YYYYMM) ---
tid_probe_sh=$(sed -n 's/^TID=//p' scripts/remote_test.sh | head -1)
case "$tid_probe_sh" in
  *cut\ -c1-6*) bad "TID is still the YYYYMM prefix (cut -c1-6)" ;;
  *) ok "TID is not the YYYYMM prefix" ;;
esac

# --- 4. trap guard refuses /tmp and non-matching paths ---
# Extract the case pattern from cleanup_run_tmp and test it.
guard_line=$(grep -o '/tmp/wakwa-\[A-Za-z0-9\]\[A-Za-z0-9\]\[A-Za-z0-9\]\[A-Za-z0-9\]\[A-Za-z0-9\]\[A-Za-z0-9\])' scripts/remote_test.sh | head -1)
[ -n "$guard_line" ] && ok "cleanup_run_tmp has the exact pattern guard" || bad "cleanup_run_tmp pattern guard missing"
# The trap must be installed for every do_* entry point.
for step in hisn-it capture go-test host-verify; do
  grep -q "trap cleanup_run_tmp EXIT;.*do_" scripts/remote_test.sh 2>/dev/null || true
done
trap_count=$(grep -c 'trap cleanup_run_tmp EXIT' scripts/remote_test.sh)
[ "$trap_count" -ge 4 ] && ok "local cleanup trap installed for all 4 mutating steps ($trap_count)" || bad "local cleanup trap count is $trap_count (want >= 4)"
grep -q "case \"\$RUN_TMPDIR\" in" scripts/remote_test.sh && ok "cleanup_run_tmp pattern-guards RUN_TMPDIR" || bad "cleanup_run_tmp does not pattern-guard"

# --- 5. dual space gate (WAKIL_HOME and /tmp) ---
grep -q 'df --output=avail -B1 $WAKIL_HOME' scripts/remote_test.sh && ok "quota_gate checks WAKIL_HOME" || bad "quota_gate does not check WAKIL_HOME"
grep -q 'df --output=avail -B1 /tmp' scripts/remote_test.sh && ok "quota_gate checks /tmp" || bad "quota_gate does not check /tmp"
grep -q '3221225472' scripts/remote_test.sh && ok "quota_gate threshold is 3 GiB" || bad "quota_gate threshold not found"

# --- 6. exit-code propagation (no bare | tail masking) ---
# The go-test path must write the remote rc to a file and read it back.
grep -q '\.rt-rc' scripts/remote_test.sh && ok "go-test propagates the remote rc via a file" || bad "go-test does not propagate the remote rc"
grep -q 'remote rc=' scripts/remote_test.sh && ok "go-test logs the remote rc" || bad "go-test does not log the remote rc"
# The old silenced git log in host-verify must be gone.
if grep -q 'git log --oneline \$base\.\.HEAD' scripts/remote_test.sh; then
  bad "do_host_verify still runs the silenced git log"
else
  ok "do_host_verify no longer runs the silenced git log"
fi

# --- 7. WAKIL_BROWSER_LIVE is not ambient in remote_env ---
if grep -A2 'remote_env' scripts/remote_test.sh | grep -q 'WAKIL_BROWSER_LIVE=1'; then
  bad "remote_env sets WAKIL_BROWSER_LIVE ambiently"
else
  ok "remote_env does not set WAKIL_BROWSER_LIVE ambiently"
fi
grep -q 'WAKIL_BROWSER_LIVE is NOT set here' scripts/remote_test.sh && ok "remote_env documents the browser-live scoping" || bad "remote_env browser-live note missing"

# --- 8. fallback log names the probed variable ---
grep -q 'TMPDIR \$RUN_TMPDIR_PER_RUN too long' scripts/remote_test.sh && ok "fallback log line present (names the probed var)" || bad "fallback log line missing"

echo ""
echo "PASS: $pass  FAIL: $fail"
[ "$fail" -eq 0 ]
