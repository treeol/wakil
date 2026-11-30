#!/bin/sh
# remote_test_lib.sh — pure-shell decision functions for remote_test.sh.
#
# Every function here takes text in (a log file path, or a list file) and
# prints a verdict; none of them shell out (no ssh, no network, no clock).
# The ssh-facing credentials of remote_test.sh fetch the remote log, source
# this file and call these functions; scripts/remote_test_selftest.sh
# exercises the same functions locally with no ssh.
#
# Conventions:
#   - failing tests are `--- FAIL:` names in the FULL remote log (not the
#     tail window remote_test.sh prints for humans);
#   - the package of a failing test is the `FAIL\t<pkg>` line that follows
#     it in non-verbose go test output (one package per gate invocation —
#     a multi-package -v gate is rejected by rt_parse_failures);
#   - known_flaky.txt lines are "<full-import-path> <TestName>".

# rt_list_entries: print the test names on scripts/known_flaky.txt ($1).
# Blank lines and '#' comments are skipped. Prints nothing when the file
# is missing (an absent list means no test may rerun).
rt_list_entries() {
  list_file="$1"
  [ -f "$list_file" ] || return 0
  while IFS= read -r line; do
    case "$line" in
      ''|\#*) continue ;;
    esac
    # "<pkg> <TestName>": the name is the last whitespace-separated field.
    printf '%s\n' "$line" | awk '{print $NF}'
  done < "$list_file"
}

# rt_is_listed: succeed iff $2 (a test name, possibly "TestFoo/sub") is on
# $1's list, by exact match or by parent (subtest) match.
rt_is_listed() {
  listed="$1"; name="$2"
  parent="${name%%/*}"
  for entry in $(rt_list_entries "$listed"); do
    if [ "$entry" = "$name" ] || [ "$entry" = "$parent" ]; then
      return 0
    fi
  done
  return 1
}

# rt_reject_reason: echo the reason a gate must NOT rerun, or nothing when
# the gate MAY rerun. Args: $1 log file, $2 known_flaky.txt, $3 remote rc.
# Rules, in order:
#   rc=124 (timeout), rc=2 (go usage/build error) -> never rerun;
#   any `WARNING: DATA RACE` -> never rerun (a rerun would absorb a race);
#   any panic: line -> never rerun;
#   any `FAIL` package line with `[build failed]`/`[setup failed]` -> never;
#   any `FAIL\t<pkg>` package line with no `--- FAIL:` name before it ->
#     never (an untestable failure is not a flaky test);
#   any failing test not on the list -> never;
#   otherwise the gate may rerun exactly the listed failing tests.
rt_reject_reason() {
  log_file="$1"; listed="$2"; rc="$3"
  if [ "$rc" = "124" ]; then
    echo "timeout (rc 124) is never rerun"
    return 0
  fi
  if [ "$rc" = "2" ]; then
    echo "go usage/build error (rc 2) is never rerun"
    return 0
  fi
  if grep -q 'WARNING: DATA RACE' "$log_file"; then
    echo "data race in the log is never rerun"
    return 0
  fi
  if grep -q '^panic:' "$log_file"; then
    echo "panic in the log is never rerun"
    return 0
  fi
  if grep -q 'FAIL.*\[build failed\]\|FAIL.*\[setup failed\]' "$log_file"; then
    echo "build/setup failure is never rerun"
    return 0
  fi
  # Every `--- FAIL:` name must be listed.
  for name in $(grep '^--- FAIL: ' "$log_file" | sed 's/^--- FAIL: //' | awk '{print $1}'); do
    if ! rt_is_listed "$listed" "$name"; then
      echo "failing test $name is not on the known-flaky list"
      return 0
    fi
  done
  # Every FAIL package line must be explained by a --- FAIL: name. In
  # non-verbose output a package FAIL line follows its test failures; a
  # FAIL with no preceding --- FAIL: line is an untestable failure.
  if grep -q '^FAIL' "$log_file" && ! grep -q '^--- FAIL: ' "$log_file"; then
    echo "package failure with no failing test name in the log is never rerun"
    return 0
  fi
  return 1
}

# rt_rerun_candidates: print the failing test names in $1's log that are
# rerun-eligible (listed, subtest-parent matched), one per line,
# deduplicated. Prints nothing when nothing is eligible. Caller must have
# checked rt_reject_reason first: this is the "may rerun" set.
rt_rerun_candidates() {
  log_file="$1"; listed="$2"
  seen=""
  for name in $(grep '^--- FAIL: ' "$log_file" | sed 's/^--- FAIL: //' | awk '{print $1}'); do
    if rt_is_listed "$listed" "$name"; then
      parent="${name%%/*}"
      case " $seen " in
        *" $parent "*) continue ;;
      esac
      seen="$seen $parent"
      printf '%s\n' "$parent"
    fi
  done
}

# rt_parse_pin: print the value of "<key>:" in the pin file at $1 ($2 is
# the key). Prints nothing when the key is absent.
rt_parse_pin() {
  pin_file="$1"; key="$2"
  [ -f "$pin_file" ] || return 0
  awk -v k="$key" '$1 == k":" {print $2}' "$pin_file" | head -1
}

# rt_check_ci_pin: compare pin $1's version against CI pin $2 (the
# golangci-lint-action step's `version:` input). Succeeds iff equal,
# ignoring a leading 'v' on either side.
rt_check_ci_pin() {
  pin_file="$1"; ci_pin="$2"
  pinned="$(rt_parse_pin "$pin_file" version)"
  case "$pinned" in v*) pinned="${pinned#v}" ;; esac
  case "$ci_pin" in v*) ci_pin="${ci_pin#v}" ;; esac
  [ -n "$pinned" ] && [ "$pinned" = "$ci_pin" ]
}

# rt_lint_version_ok: succeed iff $1 is `golangci-lint version` output for
# the pinned $2 (e.g. "2.15.0") and shows a go1.27+ build
# ("built with go1.27."). golangci-lint refuses to lint a module whose go
# directive is newer than the Go it was built with, so the build toolchain
# is part of the check, not the version string alone.
rt_lint_version_ok() {
  version_out="$1"; want="$2"
  case "$version_out" in
    *"$want"*"built with go1.27."*) return 0 ;;
    *) return 1 ;;
  esac
}
