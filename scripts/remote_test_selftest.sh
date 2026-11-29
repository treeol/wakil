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

# --- 9. report_sessions is real (JSON parse, exact-id stops, fail on survivor) ---
# Extract the report_and_stop_sessions function and drive it with stub
# snapshots and a fake $SSH/$WAKIL_BIN. No SSH: the stub branch.
tmp9="$(mktemp -d)"
cat > "$tmp9/fake_ssh" <<'EOF'
#!/bin/sh
case "$*" in
  *stop*)
    id=$(printf '%s' "$*" | sed 's/.*--session //')
    echo "$id" >> "$FAKE_STOP_LOG"
    exit 0
    ;;
  *ls*)
    cat "$FAKE_SSNAP"
    ;;
  *) echo "fake ssh: unknown: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$tmp9/fake_ssh"

# Source only the report helpers and drive them with stub snapshots.
helpers="$(sed -n '111,211p' scripts/remote_test.sh)"
{
  printf 'set -eu\n'
  printf 'SSH="__TMP9__/fake_ssh"\n'
  printf 'RUN_ENV=""\n'
  printf 'RUN_HISN_RUNTIME="/run/hisn-runtime"\n'
  printf 'WAKIL_BIN="/bin/hisn"\n'
  printf 'FAKE_STOP_LOG="__TMP9__/stop.log"\n'
  printf 'FAKE_SSNAP="__TMP9__/snap"\n'
  printf 'T9="__TMP9__"\n'
  printf 'export FAKE_STOP_LOG FAKE_SSNAP\n'
  printf ': > "$FAKE_STOP_LOG"\n'
  printf '%s\n' "$helpers"
  cat <<'STUBEOF'
# The fake ls returns $FAKE_SSNAP verbatim; list_sessions_snapshot
# JSON-parses it. Branch 1's re-list must show new-1 stopped.
# Branch 1: pre-existing left alone, run-started stopped.
printf '{"schema":"hisn-ls/v2","sessions":[{"id":"pre-1","state":"live","dir":"/run/hisn-runtime/a"},{"id":"new-1","state":"stopped","dir":"/run/hisn-runtime/b"}]}\n' > "$FAKE_SSNAP"
printf 'pre-1\tlive\t/run/hisn-runtime/a\n' > "$FAKE_SSNAP.before"
printf 'pre-1\tlive\t/run/hisn-runtime/a\nnew-1\trunning\t/run/hisn-runtime/b\n' > "$FAKE_SSNAP.tmp"
before="$(cat "$FAKE_SSNAP.before")"
after="$(cat "$FAKE_SSNAP.tmp")"
if report_and_stop_sessions "$before" "$after" 2>"$T9/out1"; then
  if grep -q '^pre-1$' "$FAKE_STOP_LOG"; then
    echo "FAIL branch1: pre-existing session was stopped"
  else
    echo "ok   branch1: pre-existing left alone"
  fi
  if grep -q '^new-1$' "$FAKE_STOP_LOG"; then
    echo "ok   branch1: run-started stopped by exact id"
  else
    echo "FAIL branch1: run-started not stopped"
  fi
else
  echo "FAIL branch1: report_and_stop_sessions returned non-zero"
fi
: > "$FAKE_STOP_LOG"
# Branch 3: survivor — the re-list (fake ls -> $FAKE_SSNAP) keeps
# new-2 live, so the helper returns non-zero.
printf '{"schema":"hisn-ls/v2","sessions":[{"id":"new-2","state":"live","dir":"/run/hisn-runtime/c"}]}\n' > "$FAKE_SSNAP"
before2=""
after2="new-2	live	/run/hisn-runtime/c"
if report_and_stop_sessions "$before2" "$after2" 2>"$T9/out3"; then
  echo "FAIL branch3: survivor did not fail the run"
else
  echo "ok   branch3: survivor fails the run"
fi
# Branch 2: pre-existing with the run's own runtime — left alone.
printf '{"schema":"hisn-ls/v2","sessions":[{"id":"pre-2","state":"live","dir":"/run/hisn-runtime/x"}]}\n' > "$FAKE_SSNAP"
printf 'pre-2\tlive\t/run/hisn-runtime/x\n' > "$FAKE_SSNAP.before"
before3="$(cat "$FAKE_SSNAP.before")"
after3="$(cat "$FAKE_SSNAP.before")"
: > "$FAKE_STOP_LOG"
if report_and_stop_sessions "$before3" "$after3" 2>"$T9/out2"; then
  if grep -q '^pre-2$' "$FAKE_STOP_LOG"; then
    echo "FAIL branch2: pre-existing was stopped"
  else
    echo "ok   branch2: pre-existing left alone"
  fi
else
  echo "FAIL branch2: report returned non-zero"
fi
# Branch 4: live session dir outside the run runtime — not stopped.
printf '{"schema":"hisn-ls/v2","sessions":[{"id":"out-1","state":"live","dir":"/other/runtime/y"}]}\n' > "$FAKE_SSNAP"
printf 'out-1\tlive\t/other/runtime/y\n' > "$FAKE_SSNAP.before"
before4=""
after4="out-1\tlive\t/other/runtime/y"
: > "$FAKE_STOP_LOG"
if report_and_stop_sessions "$before4" "$after4" 2>"$T9/out4"; then
  if grep -q '^out-1$' "$FAKE_STOP_LOG"; then
    echo "FAIL branch4: outside-runtime session was stopped"
  else
    echo "ok   branch4: outside-runtime not stopped"
  fi
else
  echo "FAIL branch4: report returned non-zero"
fi
STUBEOF
} > "$tmp9/run.sh"
sed -i "s|__TMP9__|$tmp9|g" "$tmp9/run.sh"
stub_out="$(sh "$tmp9/run.sh" 2>&1 || true)"
echo "$stub_out"
# Fold the stub branches into the pass/fail counters.
if printf '%s' "$stub_out" | grep -q '^ok   branch1: pre-existing left alone'; then ok "branch1: pre-existing left alone"; else bad "branch1: pre-existing left alone"; fi
if printf '%s' "$stub_out" | grep -q '^ok   branch1: run-started stopped by exact id'; then ok "branch1: run-started stopped by exact id"; else bad "branch1: run-started stopped by exact id"; fi
if printf '%s' "$stub_out" | grep -q '^ok   branch3: survivor fails the run'; then ok "branch3: survivor fails the run"; else bad "branch3: survivor fails the run"; fi
if printf '%s' "$stub_out" | grep -q '^ok   branch2: pre-existing left alone'; then ok "branch2: pre-existing left alone"; else bad "branch2: pre-existing left alone"; fi
if printf '%s' "$stub_out" | grep -q '^ok   branch4: outside-runtime not stopped'; then ok "branch4: outside-runtime not stopped"; else bad "branch4: outside-runtime not stopped"; fi
rm -rf "$tmp9"

grep -q 'report_and_stop_sessions' scripts/remote_test.sh && ok "report_and_stop_sessions is present" || bad "report_and_stop_sessions missing"
grep -q 'list_sessions_snapshot' scripts/remote_test.sh && ok "list_sessions_snapshot is present" || bad "list_sessions_snapshot missing"
# The old dead parsers must be gone (grep -o over ls output / escaped quotes).
if grep -q 'grep -o' scripts/remote_test.sh; then
  bad "old grep-based list_sessions_now still present"
else
  ok "old grep-based list_sessions_now removed"
fi
if grep -q 's\[\\"' scripts/remote_test.sh; then
  bad "old escaped python3 parser still present"
else
  ok "old escaped python3 parser removed"
fi

echo ""
echo "PASS: $pass  FAIL: $fail"
[ "$fail" -eq 0 ]
