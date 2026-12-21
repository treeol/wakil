#!/bin/sh
# host_verify_deadcode_test.sh — self-test for the deadcode step of
# scripts/host_verify.sh (step 7) and the DEADCODE_BIN seam in
# scripts/check_deadcode.sh.
#
# Three cases, driven by stub `deadcode` binaries through the DEADCODE_BIN
# seam (no network, no real analysis):
#   - tool missing (install fails / binary absent): SKIP semantics —
#     check_deadcode.sh with no usable binary must fail, not pass;
#   - analyzer error (binary exits non-zero): FAIL — check_deadcode.sh
#     exits non-zero and prints the analyzer failure;
#   - finding + clean report: the finding path is exercised with a stub
#     that prints an un-allow-listed finding (FAIL) and with one that
#     prints only allow-listed findings (PASS).
#
# Wired into scripts/host_verify.sh step 8c; runnable standalone:
#
#   sh scripts/host_verify_deadcode_test.sh
#
# Exit: 0 when every case passes, 1 otherwise.
set -u

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root" || exit 1

pass=0; fail=0
ok()  { echo "  OK   $1"; pass=$((pass+1)); }
bad() { echo "  FAIL $1 ($2)"; fail=$((fail+1)); }

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

# --- stub binaries ---------------------------------------------------------
mkdir -p "$tmp/bin"
# Analyzer error: prints to stderr, exits non-zero.
cat > "$tmp/bin/deadcode-error" <<'EOF'
#!/bin/sh
echo "deadcode: packages contain errors" >&2
exit 1
EOF
# Un-allow-listed finding, exits 0 (deadcode exits 0 on findings).
cat > "$tmp/bin/deadcode-finding" <<'EOF'
#!/bin/sh
echo "internal/agent/mashura_levels_test.go:284:6: unreachable func: someNewHelper"
exit 0
EOF
# Allow-listed finding only (ParseContextLimitJSONForTest is in deadcode_allow.txt).
cat > "$tmp/bin/deadcode-allowed" <<'EOF'
#!/bin/sh
echo "internal/tui/ctxlimit.go:375:6: unreachable func: ParseContextLimitJSONForTest"
exit 0
EOF
# Clean report.
cat > "$tmp/bin/deadcode-clean" <<'EOF'
#!/bin/sh
exit 0
EOF
chmod +x "$tmp/bin/"*

# --- case 1: tool missing ---------------------------------------------------
# DEADCODE_BIN points at a path that does not exist: the run fails
# (non-zero, not a silent pass). host_verify.sh's SKIP decision is the
# separate `go install` failure branch, which this case cannot exercise
# without the network; the seam's contract tested here is that a missing
# binary is a failure of the check, never a vacuous PASS.
set +e
DEADCODE_BIN="$tmp/bin/does-not-exist" bash scripts/check_deadcode.sh >/dev/null 2>&1
rc=$?
set -e
if [ "$rc" -ne 0 ]; then
  ok "tool missing (no binary) fails the check, not a pass"
else
  bad "tool missing (no binary) fails the check, not a pass" "rc=0"
fi

# --- case 2: analyzer error -------------------------------------------------
set +e
out="$(DEADCODE_BIN="$tmp/bin/deadcode-error" bash scripts/check_deadcode.sh 2>&1)"
rc=$?
set -e
if [ "$rc" -ne 0 ]; then
  ok "analyzer error fails the check"
else
  bad "analyzer error fails the check" "rc=0"
fi
case "$out" in
  *"deadcode analyzer failed"*) ok "analyzer error is reported as an analyzer failure" ;;
  *) bad "analyzer error is reported as an analyzer failure" "got: $out" ;;
esac

# --- case 3a: un-allow-listed finding ---------------------------------------
set +e
out="$(DEADCODE_BIN="$tmp/bin/deadcode-finding" bash scripts/check_deadcode.sh 2>&1)"
rc=$?
set -e
if [ "$rc" -ne 0 ]; then
  ok "un-allow-listed finding fails"
else
  bad "un-allow-listed finding fails" "rc=0"
fi
case "$out" in
  *"someNewHelper"*) ok "the finding names the unreachable func" ;;
  *) bad "the finding names the unreachable func" "got: $out" ;;
esac

# --- case 3b: allow-listed finding only -------------------------------------
set +e
out="$(DEADCODE_BIN="$tmp/bin/deadcode-allowed" bash scripts/check_deadcode.sh 2>&1)"
rc=$?
set -e
if [ "$rc" -eq 0 ]; then
  ok "allow-listed findings only passes"
else
  bad "allow-listed findings only passes" "rc=$rc: $out"
fi

# --- case 3c: clean report ---------------------------------------------------
set +e
out="$(DEADCODE_BIN="$tmp/bin/deadcode-clean" bash scripts/check_deadcode.sh 2>&1)"
rc=$?
set -e
if [ "$rc" -eq 0 ]; then
  ok "clean report passes"
else
  bad "clean report passes" "rc=$rc: $out"
fi

echo "host_verify_deadcode_test: $pass pass, $fail fail"
[ "$fail" -eq 0 ]
