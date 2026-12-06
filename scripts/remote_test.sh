#!/bin/sh
# remote_test.sh — drive the hisn integration tests (and the shape capture)
# on the 192.168.1.213 testbed via plain ssh, with a private XDG runtime and
# state home so hisn sessions never touch the shared /tmp/hisn-$UID root or
# the host's own hisn workspaces, and the live hisn binary is never altered.
#
# Usage:
#   scripts/remote_test.sh inventory
#   scripts/remote_test.sh hisn-it [go test -run regex]
#   scripts/remote_test.sh capture
#   scripts/remote_test.sh go-test [pkgs]
#   scripts/remote_test.sh host-verify <base-ref>
#   scripts/remote_test.sh ensure-lint
#
# Host identity: the script uses the plain
# `ssh -o BatchMode=yes -o ConnectTimeout=10 <host>` form; the host key must
# already be in the user's known_hosts. If it is not, ssh fails with
# "Host key verification failed" and the user can trust it explicitly first:
#   ssh -o StrictHostKeyChecking=accept-new 192.168.1.213 true
# (after comparing the fingerprint; the script itself never changes host-key
# policy or trust).
#
# Testbed layout (everything Wakil creates lives here, nothing outside it):
#   /home/valon/wakil/wakil.git            bare repo (push target)
#   /home/valon/wakil/bin/hisn-0.6.7       released hisn binary (copied in,
#                                           sha256 verified both sides)
#   /home/valon/wakil/cache/{gomod,gobuild}  GOMODCACHE/GOCACHE, shared
#   /home/valon/wakil/runs/<run-id>/       checkout + hisn-runtime + state
#   /home/valon/wakil/tmp/wakwa-<id>/      per-run TMPDIR (0.8.21; NOT /tmp:
#                                          /tmp is a quota'd tmpfs)
# No /tmp workdirs, no ~/.config, no ~/.cache, no ~/.local Go installs
# (the Go toolchain the harness needs is the user's already-installed
# ~/.local/go — that is pre-existing, not created here).
#
# Runtime-root relocation (hisn 0.6.7 source, verified):
# - session runtime root: src/session.rs:32-39 `runtime_roots()` = the
#   first element is "$XDG_RUNTIME_DIR/hisn" (when the var is absolute),
#   else "/tmp/hisn-$UID". pick_root (42-48) takes the first whose parent
#   exists. So setting XDG_RUNTIME_DIR relocates sessions.
# - workspace journal state: src/workspace.rs:49-70 `state_home_*` =
#   "$XDG_STATE_HOME/hisn" (absolute-only; relative is ignored), else
#   "$HOME/.local/state/hisn", else a /tmp per-uid fallback. Setting
#   XDG_STATE_HOME relocates workspace state.
# - The per-user name registry is FIXED at "/tmp/hisn-$UID/names.json"
#   (src/registry.rs:31-35 `registry_root()`); it is not relocated by any
#   env var. Wakil's integration tests start sessions by --session-id, so
#   they never reserve a name and never write it; hisn only *reads* the
#   fallback root to discover sessions. Nothing outside /home/valon/wakil
#   is written.
#
# Socket path limit: hisn checks sockaddr_un.sun_path >= 108 at
# src/session.rs:401 (refuses "socket path too long"). Every hisn client
# must have XDG_RUNTIME_DIR/hisn/<id>/control.sock < 108 chars; the
# harness asserts the length before any test runs.
#
# Session hygiene: the harness only ever stops sessions it started, by
# exact id (the test binaries' own sweeps already scope to wakil-it-*
# ids). It never runs a bare `hisn ls --prune`.
set -eu

# The decision functions (rerun eligibility, pin parsing) are pure shell
# logic in scripts/remote_test_lib.sh; this script is the ssh-facing
# wrapper (fetch logs, sync, run gates). The lib is sourced from the repo
# this script lives in; its self-test (scripts/remote_test_selftest.sh)
# exercises it with no ssh.
REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=remote_test_lib.sh
. "$REPO_ROOT/scripts/remote_test_lib.sh"
KNOWN_FLAKY="$REPO_ROOT/scripts/known_flaky.txt"
GOLANGCI_PIN="$REPO_ROOT/scripts/golangci_pin.txt"

HOST="${WAKIL_TESTBED_HOST:-192.168.1.213}"
# Plain BatchMode form: the user's ssh config and agent decide user/key.
SSH="ssh -o BatchMode=yes -o ConnectTimeout=10 $HOST"

# Testbed layout. WAKIL_HOME is the only tree this script mutates.
# Absolute path: the script runs on rubin where $HOME is /run/hisn/home,
# while on the testbed $HOME is /home/valon and the brief pins the tree
# at /home/valon/wakil. Never use $HOME for the remote tree.
WAKIL_HOME="/home/valon/wakil"
WAKIL_GIT_REPO="$WAKIL_HOME/wakil.git"
WAKIL_BIN_DIR="$WAKIL_HOME/bin"
WAKIL_BIN="$WAKIL_BIN_DIR/hisn-0.6.7"
WAKIL_CACHE_GOMOD="$WAKIL_HOME/cache/gomod"
WAKIL_CACHE_GOBUILD="$WAKIL_HOME/cache/gobuild"
WAKIL_RUNS_DIR="$WAKIL_HOME/runs"
RUN_ID="$(date +%Y%m%dT%H%M%S)-$$"
RUN_DIR="$WAKIL_RUNS_DIR/$RUN_ID"
RUN_CHECKOUT="$RUN_DIR"
RUN_HISN_RUNTIME="$RUN_DIR/hisn-runtime"
RUN_STATE="$RUN_DIR/state"
RUN_TMP="$RUN_DIR/tmp"
# Env for every hisn client of this run. The test binaries inherit these
# from their own env, so XDG_RUNTIME_DIR reaches the itclean sweep and
# every `hisn ls` subprocess as well as the Backend's scrubbed env.
# XDG_* values are absolute, as hisn requires (session.rs:34,
# workspace.rs:50-52).
RUN_ENV="XDG_RUNTIME_DIR=$RUN_HISN_RUNTIME XDG_STATE_HOME=$RUN_STATE"

# Short TMPDIR base for socket paths (Block 1 + §10.1.4 evidence): the
# per-run /home/valon/wakil/t/<6-char> prefix (26 bytes) makes the 47-char
# test name's kvr socket 112-116 bytes (>= 108), and even the shared
# /home/valon/wakil/.tmp base (22 bytes) leaves it at 112. /tmp/wakwa-<6>
# (16 bytes) leaves it at 107 — the longest socket passes by 1 byte under
# the 108 limit. /tmp/wakwa-<8> (18 bytes) leaves it at 109, so the id is
# capped at 6 chars. The measured-evidence base is /tmp itself (94 bytes):
# on the testbed, under TMPDIR=/tmp the test sees 93–94-byte sockets and
# PASSES (evidence, §10.1.4).
#
# 0.8.21: the per-run dir lives at $WAKIL_HOME/tmp/wakwa-<6> instead of
# /tmp/wakwa-<6>. /tmp on the testbed is a quota'd tmpfs exhausted by
# other projects' trees (6.3/6.5 GB usrquota), which broke the G3 race
# gate with "disk quota exceeded" on tempfile writes. $WAKIL_HOME/tmp
# keeps the exact wakwa-<6> shape (cleanup guard, id scheme, uniqueness)
# with a 26-byte base — safe now because since 0.8.15 the default kvr
# socket is <runtime>/wakil-kvr/<16hex>.sock and TMPDIR shape no longer
# reaches it (kvr_test.go:127 proves a long TMPDIR does not affect the
# socket path); the remaining socket probe (control.sock) is under
# XDG_RUNTIME_DIR, not TMPDIR. Harness location change only: same tests,
# same flags, same timeouts.
#
# Uniqueness: TID is the last 6 chars of the dash-stripped run id (the
# PID part), so it is per-run, not the YYYYMM prefix the earlier version
# produced. The pattern guard in cleanup_run_tmp refuses any path not
# matching $WAKIL_HOME/tmp/wakwa-<6-alnum> (and the old /tmp/wakwa-*
# shape is no longer created at all).
TID="$(printf '%s' "$RUN_ID" | tr -d '-' | tail -c 6)"
RUN_TMPDIR="$WAKIL_HOME/tmp/wakwa-$TID"
RUN_TMPDIR_PER_RUN="$WAKIL_HOME/t/$TID"

red() { echo "remote_test: $*" >&2; }
die() { red "error: $*"; exit 1; }

# ensure_lint: install the pinned golangci-lint user-local under
# $WAKIL_BIN_DIR and verify it on every run. The pin (version, tarball,
# both sha256 digests) is scripts/golangci_pin.txt; the version must equal
# the CI pin (.github/workflows/ci.yml, enforced by the CI step and by
# scripts/remote_test_selftest.sh locally).
#   - A non-symlink file at $WAKIL_BIN_DIR/golangci-lint whose sha256
#     matches the committed binary digest is trusted (no re-download).
#   - Otherwise the official release tarball is downloaded on the testbed
#     (curl), verified against the committed tarball digest, extracted to
#     a temp dir under $WAKIL_BIN_DIR and the binary is moved with mv -f
#     over any existing file/symlink — never written through a symlink, so
#     the hand-made symlink this replaces cannot be followed.
#   - After install, `golangci-lint version` must print the pinned version
#     built with go1.27+ (rt_lint_version_ok); anything else is a failure,
#     never a fallback to a different version.
# Dies on any failure; prints the version line on success.
ensure_lint() {
  ver="$(rt_parse_pin "$GOLANGCI_PIN" version)"
  [ -n "$ver" ] || die "ensure-lint: version not found in $GOLANGCI_PIN"
  tarball="$(rt_parse_pin "$GOLANGCI_PIN" tarball)"
  tarball_sha="$(rt_parse_pin "$GOLANGCI_PIN" tarball_sha256)"
  binary_sha="$(rt_parse_pin "$GOLANGCI_PIN" binary_sha256)"
  [ -n "$tarball" ] && [ -n "$tarball_sha" ] && [ -n "$binary_sha" ] \
    || die "ensure-lint: pin file incomplete (tarball/tarball_sha256/binary_sha256)"
  lint_bin="$WAKIL_BIN_DIR/golangci-lint"
  release_url="https://github.com/golangci/golangci-lint/releases/download/$ver/$tarball"
  # Idempotence: a regular file (not a symlink) with the committed binary
  # digest is the pinned release; nothing to do. Use ssh test -f/-L:
  # a local [ -f ] on this machine would follow nothing on the testbed.
  is_real="$($SSH "if [ -f $lint_bin ] && [ ! -L $lint_bin ]; then echo yes; fi" 2>&1)"
  if [ "$is_real" = "yes" ]; then
    have="$($SSH "sha256sum $lint_bin" | awk '{print $1}')"
    if [ "$have" = "$binary_sha" ]; then
      red "ensure-lint: $lint_bin already matches the pinned binary (sha256 $binary_sha)"
      vout="$($SSH "$lint_bin version" 2>&1 | head -1)"
      red "ensure-lint: $vout"
      rt_lint_version_ok "$vout" "${ver#v}" \
        || die "ensure-lint: $vout does not match the pin ($ver, built with go1.27+)"
      return 0
    fi
    red "ensure-lint: existing $lint_bin does not match the pinned binary; replacing"
  fi
  $SSH "mkdir -p $WAKIL_BIN_DIR"
  # Download + verify the tarball against the committed digest.
  $SSH "curl -sfL --max-time 300 -o $WAKIL_BIN_DIR/$tarball $release_url" \
    || die "ensure-lint: download of $release_url failed"
  have_tar="$($SSH "sha256sum $WAKIL_BIN_DIR/$tarball" | awk '{print $1}')"
  [ "$have_tar" = "$tarball_sha" ] \
    || die "ensure-lint: tarball sha256 mismatch (got $have_tar, want $tarball_sha)"
  red "ensure-lint: tarball verified (sha256 $tarball_sha)"
  $SSH "rm -rf $WAKIL_BIN_DIR/.lint-tmp && mkdir -p $WAKIL_BIN_DIR/.lint-tmp && tar -xzf $WAKIL_BIN_DIR/$tarball -C $WAKIL_BIN_DIR/.lint-tmp --strip-components=1"
  have_bin="$($SSH "sha256sum $WAKIL_BIN_DIR/.lint-tmp/golangci-lint" | awk '{print $1}')"
  [ "$have_bin" = "$binary_sha" ] \
    || die "ensure-lint: extracted binary sha256 mismatch (got $have_bin, want $binary_sha)"
  # Atomic replace: never write through an existing symlink.
  $SSH "mv -f $WAKIL_BIN_DIR/.lint-tmp/golangci-lint $lint_bin && chmod 755 $lint_bin && rm -rf $WAKIL_BIN_DIR/.lint-tmp $WAKIL_BIN_DIR/$tarball"
  vout="$($SSH "$lint_bin version" 2>&1 | head -1)"
  red "ensure-lint: $vout"
  rt_lint_version_ok "$vout" "${ver#v}" \
    || die "ensure-lint: $vout does not match the pin ($ver, built with go1.27+)"
  red "ensure-lint: pinned golangci-lint $ver installed at $lint_bin"
}

# rerun_gate: the one-rerun rule (0.8.17). Args:
#   $1 log file (the FULL remote log, already fetched), $2 remote rc,
#   $3 gate name, $4.. rerun command template (the caller runs it itself
#   with the candidates substituted — see do_go_test / do_hisn_it).
# Returns 0 when the gate may proceed (no rerun needed, or a rerun
# passed), non-zero when the gate must fail. Prints the verdict to stderr.
# A gate may rerun ONLY failing tests on scripts/known_flaky.txt, once,
# and the rerun is reported here. Any other failure fails the gate.
# The candidate list and the reject reason come from remote_test_lib.sh
# (self-tested by scripts/remote_test_selftest.sh).
rerun_gate() {
  log_file="$1"; rc="$2"; gate="$3"; shift 3
  if [ "$rc" = "0" ]; then
    return 0
  fi
  reason="$(rt_reject_reason "$log_file" "$KNOWN_FLAKY" "$rc" || true)"
  if [ -n "$reason" ]; then
    red "$gate: no rerun ($reason)"
    return 1
  fi
  cands="$(rt_rerun_candidates "$log_file" "$KNOWN_FLAKY")"
  [ -n "$cands" ] || { red "$gate: no rerunable (listed) failure in the log"; return 1; }
  for test_name in $cands; do
    red "$gate: RERUN $test_name (known-flaky, once)"
    out="$("$@" "$test_name" 2>&1)" || true
    printf '%s\n' "$out" | tail -n 5
    # The rerun invocation returns its own rc as its last output line
    # (see do_go_test / do_hisn_it: they echo rc after running the
    # candidate); a non-zero rc fails the gate.
    last="$(printf '%s\n' "$out" | tail -1)"
    if [ "$last" != "0" ]; then
      red "$gate: RERUN $test_name failed (rerun rc=$last)"
      return 1
    fi
    red "$gate: RERUN $test_name passed (known-flaky, reported)"
  done
  return 0
}

# list_sessions_snapshot: print "id<TAB>state<TAB>dir", one row per
# session, from `hisn ls --json` under the run's env. The JSON parse is
# a hard failure (no swallow): a failed listing or a malformed
# document is an error, never "no sessions". Parses compact JSON;
# the old grep for the pretty-printed "id": " shape never matched a
# real row, and the old python3 -c with \" escapes inside single
# quotes SyntaxErrored on every run.
list_sessions_snapshot() {
  $SSH "$RUN_ENV $WAKIL_BIN ls --json" | python3 -c 'import sys,json
d=json.load(sys.stdin)
for s in d.get("sessions",[]):
    print(s["id"]+"\t"+s.get("state","")+"\t"+s.get("dir",""))'
}

# run_live_ids: print the ids (with dirs) whose state is live/running
# (session.go Live()) from a snapshot text on stdin.
run_live_ids() {
  awk -F '	' '$2=="live" || $2=="running" || $2=="creating" || $2=="stopping" { print $1"\t"$3 }'
}

# run_not_ended_ids: same, but any state that is not one of the three
# ended states (stopped, crashed, stale) — session.go Ended(). Used
# for the post-stop re-list so a transitional survivor is not missed.
run_not_ended_ids() {
  awk -F '	' '$2!="stopped" && $2!="crashed" && $2!="stale" { print $1"\t"$3 }'
}

# ids_of: print only the id field (col 1) of a snapshot text on stdin.
ids_of() {
  awk -F '	' 'NF { print $1 }'
}

# id_in_list: read an id on stdin; print it if it exactly matches a
# line in the file named by $1 (exact first-field, tab-aware).
id_in_list() {
  id="$1"; file="$2"
  while IFS='	' read -r cand dir; do
    [ -n "$cand" ] || continue
    if [ "$cand" = "$id" ]; then
      printf '%s\n' "$id"
      return 0
    fi
  done < "$file"
  return 1
}

# report_and_stop_sessions: compare before/after snapshots.
# Stops only ids in (after_live - before_live) whose dir is under
# $RUN_HISN_RUNTIME — a session in the shared fallback root that
# appears during the run is pre-existing, never stopped. A failed
# listing/parse is a hard failure. Returns non-zero when a run-
# started session is still live after its exact-id stop.
report_and_stop_sessions() {
  before_snap="$1"
  after_snap="$2"
  before_live="$(printf '%s\n' "$before_snap" | run_live_ids)"
  after_live="$(printf '%s\n' "$after_snap" | run_live_ids)"
  # new_live = after_live ids not exactly in before_live (exact first-
  # field match, not substring; a substring id or path must not hide
  # a leak).
  before_ids_file="$(mktemp "${TMPDIR:-/tmp}/.rt-before.XXXXXX")"
  printf '%s' "$before_live" | ids_of > "$before_ids_file"
  new_live="$(printf '%s\n' "$after_live" | while IFS='	' read -r id dir; do
    [ -n "$id" ] || continue
    if grep -Fxq "$id" "$before_ids_file"; then
      : # pre-existing
    else
      printf '%s\t%s\n' "$id" "$dir"
    fi
  done)"
  rm -f "$before_ids_file"
  pre_existing="$(printf '%s\n' "$before_live" | ids_of | sort -u | tr '\n' ' ')"
  red "pre-existing live sessions (left alone): ${pre_existing:-none}"
  new_ids="$(printf '%s\n' "$new_live" | ids_of | sort -u | tr '\n' ' ')"
  red "sessions started by this run (new vs before): ${new_ids:-none}"
  stop_attempted=0
  # Build a stop list (ids in-runtime) first, then stop them in the
  # parent shell (a while-pipeline runs in a subshell in dash).
  stop_list="$(printf '%s\n' "$new_live" | while IFS='	' read -r id dir; do
    [ -n "$id" ] || continue
    case "$dir" in
      "$RUN_HISN_RUNTIME"/*) printf '%s\n' "$id" ;;
      *)
        red "new session $id is outside the run runtime ($dir) — reported, not stopped"
        ;;
    esac
  done)"
  stop_ids_file="$(mktemp "${TMPDIR:-/tmp}/.rt-stop.XXXXXX")"
  printf '%s' "$stop_list" > "$stop_ids_file"
  for id in $(printf '%s\n' "$stop_list"); do
    [ -n "$id" ] || continue
    stop_attempted=1
    $SSH "$RUN_ENV $WAKIL_BIN stop --session $id" || true
  done
  # Re-list with a bounded grace poll: up to 5 polls 1s apart; a
  # survivor still not-ended after the poll fails the run. The re-list
  # is checked against the stopped ids only (not new_live), so an
  # outside-runtime new session reported-not-stopped does not fail
  # the run once its in-runtime siblings are stopped.
  if [ "$stop_attempted" -ne 1 ]; then
    red "no run-started sessions left live"
    rm -f "$stop_ids_file"
    return 0
  fi
  still_new=""
  poll_n=0
  while [ "$poll_n" -lt 5 ]; do
    poll_n=$((poll_n + 1))
    after_re="$(list_sessions_snapshot)"
    still_live="$(printf '%s\n' "$after_re" | run_not_ended_ids)"
    still_new="$(printf '%s\n' "$still_live" | while IFS='	' read -r id dir; do
      [ -n "$id" ] || continue
      if grep -Fxq "$id" "$stop_ids_file"; then
        printf '%s\n' "$id"
      fi
    done | sort -u | tr '\n' ' ')"
    [ -z "$still_new" ] && break
    sleep 1
  done
  rm -f "$stop_ids_file"
  if [ -n "$still_new" ]; then
    red "ERROR: run-started sessions still live after exact-id stop: $still_new"
    return 1
  fi
  red "no run-started sessions left live"
  return 0
}

# report_sessions: the script's call surface (before snapshot as text).
report_sessions() {
  before_snap="$1"
  after_snap="$(list_sessions_snapshot)" || {
    red "report_sessions: could not list sessions (hard failure)"
    return 1
  }
  if ! report_and_stop_sessions "$before_snap" "$after_snap"; then
    red "report_sessions: run-started sessions still live"
    return 1
  fi
  return 0
}

# report_sessions_on_exit: run report_sessions once from the EXIT
# trap, after the step's own verdict is known. Preserves the
# step's exit status: a session failure overrides a test pass, and
# a test failure stays a failure. Runs only when sessions_before
# was captured (a partial run that died before the snapshot never
# started any session this way). It also removes the per-run TMPDIR
# (cleanup_run_tmp): a second `trap ... EXIT` would REPLACE this one,
# so the two cleanups share this handler (verified: two successive
# `trap … EXIT` in sh fire only the last one).
report_sessions_on_exit() {
  rc=$?
  cleanup_run_tmp
  if [ -n "${sessions_before+x}" ] && [ -n "$sessions_before" ]; then
    if ! report_sessions "$sessions_before"; then
      if [ "$rc" -eq 0 ]; then rc=1; fi
    fi
  fi
  exit "$rc"
}

do_inventory() {
  # Inventory is read-only and never touches ~/hisn-ci (the hisn dev tree).
  $SSH 'uname -a; nproc; free -m 2>/dev/null | head -2; df -h /home/valon/wakil 2>/dev/null | grep -v Filesystem; df -i /home/valon/wakil 2>/dev/null | grep -v Filesystem; unshare -U true && echo unshare-ok; go version 2>&1; git --version 2>&1; ls /home/valon/wakil/bin/hisn-0.6.7 2>&1; ls ~/.local/go/bin/go 2>&1'
}

GO_REMOTE_PREFIX="/home/valon/.local/go/bin/go"
GO_REMOTE_FALLBACK="$(command -v go 2>/dev/null || true)"

resolve_go() {
  # resolve_go echoes the remote go binary path or exits 2 with a distinct
  # "no toolchain" message (checked FIRST, so a missing toolchain is never
  # mistaken for a failing test). ~/.local/go/bin wins so the user-local
  # toolchain is used ahead of anything else on PATH; GOTOOLCHAIN=auto then
  # fetches go.mod's toolchain into the module cache (0.8.15).
  path="$($SSH 'if [ -x "$HOME/.local/go/bin/go" ]; then echo "/home/valon/.local/go/bin/go"; elif command -v go >/dev/null 2>&1; then command -v go; fi')"
  [ -n "$path" ] || die "no toolchain: no go on $HOST (install a user-local Go, e.g. \$HOME/.local/go, or put go on PATH); expected failure is distinct from a test failure"
  printf '%s' "$path"
}

ensure_layout() {
  # TMPDIR base (0.8.21): $WAKIL_HOME/tmp/wakwa-<6-char id> — the per-run
  # private base on the root filesystem (the /tmp tmpfs carries a per-user
  # quota exhausted by other projects' trees; see the header note). The
  # per-run dir is created here and removed by the local cleanup trap.
  # There is NO remote-side trap: an ssh command that exits immediately
  # cannot leave a trap for later SSH sessions, and the disclosed ssh-drop
  # protection does not exist. If the local ssh drops mid-test, the foreign
  # TMPDIR orphans until the next run's prune_stale_t; that is disclosed,
  # not hidden.
  $SSH "mkdir -p $WAKIL_HOME $WAKIL_GIT_REPO $WAKIL_BIN_DIR $WAKIL_CACHE_GOMOD $WAKIL_CACHE_GOBUILD $WAKIL_RUNS_DIR $WAKIL_HOME/tmp $RUN_TMPDIR_PER_RUN $RUN_TMPDIR && chmod 700 $WAKIL_HOME $WAKIL_HOME/tmp $RUN_TMPDIR_PER_RUN $RUN_TMPDIR 2>/dev/null || true"
}

cleanup_run_tmp() {
  # Remove this run's per-run TMPDIR — BUT ONLY if it matches the
  # private pattern. NEVER remove anything outside
  # $WAKIL_HOME/tmp/wakwa-<6-alnum>. The remote trap set in ensure_layout
  # covers the case where the local trap does not run (ssh dropped
  # locally); this guard is the same check on the local side.
  case "$RUN_TMPDIR" in
    "$WAKIL_HOME"/tmp/wakwa-[A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9][A-Za-z0-9])
      $SSH "chmod -R u+w $RUN_TMPDIR 2>/dev/null; rm -rf $RUN_TMPDIR" || true
      ;;
    *)
      red "cleanup_run_tmp: refusing to remove non-private TMPDIR $RUN_TMPDIR (pattern mismatch; a TMPDIR/wakwa dir created earlier may orphan — disclosed)"
      ;;
  esac
}

prune_stale_tmp() {
  # Prune stale $WAKIL_HOME/tmp/wakwa-* dirs whose run dir
  # (runs/<full-run-id>) no longer exists — same trailing-id rule as
  # prune_stale_t. Never touches anything outside $WAKIL_HOME/tmp/wakwa-*.
  $SSH "for d in $WAKIL_HOME/tmp/wakwa-*; do [ -e \"\$d\" ] || continue; id=\$(basename \"\$d\" | sed 's/^wakwa-//'); live=0; for r in $WAKIL_RUNS_DIR/*/; do [ -e \"\$r\" ] || continue; rid=\$(basename \"\$r\"); case \"\$rid\" in *\"\$id\") live=1; break;; esac; done; if [ \"\$live\" -ne 1 ]; then chmod -R u+w \"\$d\" 2>/dev/null; rm -rf \"\$d\"; echo \"pruned stale tmp: \$d\"; fi; done"
}

prune_stale_t() {
  # Keep-last-5 cleanup also removes stale /home/valon/wakil/t/*
  # entries whose run dir (runs/<full-run-id>) no longer exists. The
  # per-run TID is now the last 6 chars of the run id (not YYYYMM),
  # so the "live run" check compares the trailing id — but a robust
  # liveness check is trailing-match, not exact: a t/<id> is kept if
  # any runs/<run-id> ENDS WITH <id>. A t/<id> with no live run dir
  # whose id ends with it is pruned. This matches the genuine case
  # where TID uniqueness makes stale dirs otherwise indetectable.
  $SSH "for d in $WAKIL_HOME/t/*; do [ -e \"\$d\" ] || continue; id=\$(basename \"\$d\"); live=0; for r in $WAKIL_RUNS_DIR/*/; do [ -e \"\$r\" ] || continue; rid=\$(basename \"\$r\"); case \"\$rid\" in *\"\$id\") live=1; break;; esac; done; if [ \"\$live\" -ne 1 ]; then chmod -R u+w \"\$d\" 2>/dev/null; rm -rf \"\$d\"; echo \"pruned stale t: \$d\"; fi; done"
}

cache_trim() {
  # Harness disk hygiene (0.8.17 session A): before the quota check, trim
  # ONLY the harness's own Go build cache ($WAKIL_CACHE_GOBUILD,
  # /home/valon/wakil/cache/gobuild) when it exceeds 4 GB, and report the
  # freed bytes. Uses `go clean -cache` with GOCACHE pointing at that dir.
  # Never touches anything else: no /home/valon/zdb, no other tree, no
  # path outside /home/valon/wakil. If the trim cannot free, the quota
  # check below still applies and fails the gate.
  thresh=4294967296  # 4 GB
  size="$($SSH "du -sb $WAKIL_CACHE_GOBUILD 2>/dev/null | awk '{print \$1}'" || true)"
  case "$size" in ''|*[!0-9]*) return 0 ;; esac
  [ "$size" -le "$thresh" ] && return 0
  go="$(resolve_go)"
  before="$($SSH "df --output=avail -B1 $WAKIL_HOME | tail -1" 2>/dev/null || true)"
  $SSH "GOCACHE=$WAKIL_CACHE_GOBUILD $go clean -cache" || true
  after="$($SSH "df --output=avail -B1 $WAKIL_HOME | tail -1" 2>/dev/null || true)"
  case "$before$after" in *[!0-9]*) red "cache-trim: could not measure freed bytes (cache was ${size} bytes)" ;; esac
  freed=$((after - before))
  red "cache-trim: trimmed $WAKIL_CACHE_GOBUILD (was ${size} bytes, freed ${freed} bytes, now $after bytes free on the filesystem)"
}

quota_gate() {
  # Stop with a clear message below 10 GB free on /home/valon/wakil
  # AND on /tmp (they are different filesystems on the testbed: root
  # 98G and a tmpfs with a per-user quota). Both checks use df's
  # filesystem availability; a per-user /tmp quota is not measured
  # by df — that gap is disclosed in §11 (open point), and the gate
  # is the filesystem-availability evidence available.
  #
  # The /tmp sub-check is a 512 MB safety floor, not the 10 GB gate:
  # /tmp is shared with other testbed users (and carries a per-user
  # quota). Since 0.8.21 the harness's per-run temp dir lives under
  # $WAKIL_HOME/tmp, so /tmp is no longer where the tests write; the
  # floor only guards the host condition. The 10 GB gate stays on
  # /home/valon/wakil (the run tree, caches and checkouts).
  # The gate is NOT lowered: WAKIL_QUOTA_MIN_BYTES (explicit manual
  # override, reported) exists for the operator only; gate runs never
  # set it. Instead cache_trim above trims the harness's own build
  # cache when it exceeds 4 GB, and reports the freed bytes. If the
  # floor still fails after trimming, stop and report.
  cache_trim
  limit="${WAKIL_QUOTA_MIN_BYTES:-10737418240}"
  if [ -n "${WAKIL_QUOTA_MIN_BYTES:-}" ]; then
    red "quota: WAKIL_QUOTA_MIN_BYTES override set to $limit (explicit manual use, reported — not a gate default)"
  fi
  avail="$($SSH "df --output=avail -B1 $WAKIL_HOME | tail -1" 2>/dev/null || true)"
  case "$avail" in ''|*[!0-9]*) die "quota check: could not read free space on $WAKIL_HOME" ;; esac
  if [ "$avail" -lt "$limit" ]; then
    die "quota: only ${avail} bytes free on $WAKIL_HOME (below the 10 GB gate); free space and re-run"
  fi
  tmp_limit=536870912
  avail_tmp="$($SSH "df --output=avail -B1 /tmp | tail -1" 2>/dev/null || true)"
  case "$avail_tmp" in ''|*[!0-9]*) die "quota check: could not read free space on /tmp" ;; esac
  if [ "$avail_tmp" -lt "$tmp_limit" ]; then
    die "quota: only ${avail_tmp} bytes free on /tmp (below the 512 MB safety floor); free /tmp and re-run"
  fi
}

prune_runs() {
  # Keep the last 5 run dirs; delete older ones. Only paths under runs/.
  # Go's module cache is read-only, so chmod first.
  $SSH "ls -1t $WAKIL_RUNS_DIR 2>/dev/null | tail -n +6" | while read -r d; do
    [ -n "$d" ] || continue
    path="$WAKIL_RUNS_DIR/$d"
    case "$path" in "$WAKIL_RUNS_DIR"/*) ;; *) die "refusing to delete outside runs/: $path" ;; esac
    $SSH "chmod -R u+w $path 2>/dev/null; rm -rf $path"
    red "pruned old run dir: $path"
  done
  prune_stale_t
  prune_stale_tmp
}

remote_env() {
  # All remote go invocations get PATH with the verified toolchain first,
  # plus caches under the shared cache dirs and the per-run hisn env.
  # No quotes: the string is expanded unquoted on the remote shell, and
  # quoted segments would break at the spaces.
  printf 'PATH=/home/valon/.local/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin '
  # GOTOOLCHAIN=auto (0.8.15): go.mod's `go` directive selects the toolchain
  # (go1.27.4); the toolchain is fetched into the module cache
  # (/home/valon/wakil/cache/gomod), never installed system-wide. The old
  # value was GOTOOLCHAIN=local pinning the user's 1.26.11 toolchain.
  printf 'GOCACHE=%s GOMODCACHE=%s GOTOOLCHAIN=auto CGO_ENABLED=1 ' "$WAKIL_CACHE_GOBUILD" "$WAKIL_CACHE_GOMOD"
  printf '%s ' "$RUN_ENV"
  printf 'WAKIL_HISN_BIN=%s ' "$WAKIL_BIN"
  # TMPDIR: $WAKIL_HOME/tmp/wakwa-<6-char> per-run dir (0.8.21) + the
  # shared GOMODCACHE/GOCACHE. t.TempDir()-allocated unix-socket tests
  # (kvr_test.go) bind under the runtime dir since 0.8.15 (kvr socket
  # headroom under <runtime>/wakil-kvr/), so TMPDIR shape is no longer
  # the socket-length bottleneck: the 26-byte base only ever made the
  # OLD <TMPDIR>/<test>/<sub>/ws/.wakil/kvr-*.sock layout exceed 108.
  printf 'WAKIL_HISN_REQUIRE=1 TMPDIR=%s ' "$RUN_TMPDIR"
  # WAKIL_BROWSER_LIVE is NOT set here: remote_env feeds hisn-it and
  # host-verify as well as go-test, so an ambient opt-in would start a
  # real Chromium for any package reaching localLauncher.launch and
  # add load to the race gate (uniformity across environments). Set it
  # only on the browser invocation (see §11.3 Block 4).
}

sync_tree() {
  # Sync the exact local HEAD as a tracked-only tar manifest:
  # `git ls-files` lists only tracked files, so untracked assets
  # (assets/wakil-braille-big.jpg) never reach the testbed.
  # Precondition: the tracked tree must be clean — `git ls-files | tar`
  # ships the WORKING tree, so an uncommitted edit to a tracked file
  # would silently test something other than HEAD. A dirty tree is
  # refused here so "all gates at one HEAD" is mechanically true.
  if ! git diff --quiet HEAD 2>/dev/null; then
    die "sync_tree: tracked tree has uncommitted changes (refusing to test non-HEAD content)"
  fi
  local_head="$(git rev-parse HEAD)"
  $SSH "mkdir -p $RUN_DIR $RUN_HISN_RUNTIME $RUN_STATE $RUN_TMP $WAKIL_CACHE_GOMOD $WAKIL_CACHE_GOBUILD $WAKIL_BIN_DIR 2>/dev/null; chmod 700 $RUN_DIR $RUN_HISN_RUNTIME $RUN_STATE"
  git ls-files -z | tar --null -T - -cf - | $SSH "tar -xf - -C $RUN_DIR"
  $SSH "chmod -R u+w $RUN_DIR"
  red "synced HEAD $local_head -> $RUN_DIR (tracked files only)"
}

copy_hisn_binary() {
  # Copy the released binary into the testbed bin/ dir and verify sha256
  # both sides (local copy and the copy on disk there).
  bin_src=".tmp/hisn-0.6.7/hisn-x86_64-linux-gnu"
  bin_sum=".tmp/hisn-0.6.7/SHA256SUMS"
  [ -f "$bin_src" ] || die "local binary missing: $bin_src"
  [ -f "$bin_sum" ] || die "local SHA256SUMS missing: $bin_sum"
  local_hash="$(sha256sum "$bin_src" | awk '{print $1}')"
  red "local sha256($bin_src) = $local_hash"
  # The testbed's SFTP server rejects an open() of an existing 755 file
  # (verified: dest open ".../bin/hisn-0.6.7": Failure; the /tmp copy
  # and a fresh name work). Upload to a temp name, then mv into place.
  scp -q -o BatchMode=yes -o ConnectTimeout=10 "$bin_src" "$HOST:$WAKIL_BIN.tmp.$$"
  $SSH "mv -f $WAKIL_BIN.tmp.$$ $WAKIL_BIN && chmod 755 $WAKIL_BIN"
  remote_hash="$($SSH "sha256sum $WAKIL_BIN | awk '{print \$1}'")"
  red "remote sha256($WAKIL_BIN) = $remote_hash"
  [ "$local_hash" = "$remote_hash" ] || die "hisn binary checksum mismatch (local $local_hash, remote $remote_hash)"
  red "hisn binary verified (sha256 $local_hash)"
}

check_socket_path() {
  # hisn refuses socket paths >= 108 chars (src/session.rs:401). Two
  # families to measure before tests start (Block 1):
  #  - the hisn control.sock under this run's XDG_RUNTIME_DIR
  #  - the kvr default socket under the runtime dir (<runtime>/wakil-kvr/)
  # Both must be < 108 (107 usable incl. NUL; stop at >= 108).
  #
  # Since 0.8.15 the default kvr socket is <runtime>/wakil-kvr/<16hex>.sock
  # (= len(runtime) + 26), so the TMPDIR tree no longer reaches it. The
  # probe therefore measures the runtime socket for the per-run runtime dir.

  # 1) control.sock under XDG_RUNTIME_DIR (NOT under TMPDIR).
  probe="$RUN_HISN_RUNTIME/hisn/wakil-it-000000000000000000/control.sock"
  len="$(printf '%s' "$probe" | wc -c)"
  if [ "$len" -ge 108 ]; then
    die "socket path too long: $probe is $len chars (>= 108; hisn refuses it, src/session.rs:401)"
  fi
  red "control.sock path: $probe ($len/107 chars)"

  # 2) kvr default socket under the runtime dir. The per-run runtime dir is
  # RUN_HISN_RUNTIME, so the worst case is
  # $RUN_HISN_RUNTIME/wakil-kvr/kvr-<16hex>.sock (16 hex + "kvr-" + ".sock" =
  # 26 bytes after the dir).
  probe2="$RUN_HISN_RUNTIME/wakil-kvr/kvr-0123456789abcdef.sock"
  len2="$(printf '%s' "$probe2" | wc -c)"
  if [ "$len2" -ge 108 ]; then
    die "socket path too long: $probe2 is $len2 chars (>= 108; kvr bind would fail, src/session.rs:401) — runtime dir $RUN_HISN_RUNTIME does not fit"
  fi
  red "kvr socket path (default): $probe2 ($len2/107 chars)"

  red "socket path headroom ok (control.sock $len/107, kvr $len2/107)"
  $SSH "mkdir -p $RUN_TMPDIR"
}

list_sessions_now() {
  list_sessions_snapshot
}

do_go_test() {
  # The whole test line must arrive as ONE quoted argument: only $1
  # reaches the remote command, so unquoted multi-word invocations
  # silently drop flags (e.g. `go-test ./... -p 2` loses -p 2).
  pkgs="${1:-./...}"
  go="$(resolve_go)"
  ensure_layout
  quota_gate
  prune_runs
  copy_hisn_binary
  sync_tree
  check_socket_path
  sessions_before="$(list_sessions_now)"
  # The race detector needs a C compiler; report its absence as a
  # distinct environment error, never as a failing test.
  if printf '%s' "$pkgs" | grep -q -- '-race'; then
    if ! $SSH 'command -v gcc >/dev/null 2>&1 || command -v cc >/dev/null 2>&1'; then
      die "race gate needs a C toolchain on $HOST (gcc/cc not found in PATH); skipping the -race gate as an environment limitation, not a failure"
    fi
  fi
  # TestCapturedShapes reads ../../../.tmp/hisn-shapes from the package
  # dir — gitignored fixtures, shipped as with hisn-it.
  if [ -d .tmp/hisn-shapes ]; then
    $SSH "mkdir -p $RUN_CHECKOUT/.tmp/hisn-shapes"
    tar -c -C .tmp/hisn-shapes . | $SSH "tar -xf - -C $RUN_CHECKOUT/.tmp/hisn-shapes"
    red "shipped .tmp/hisn-shapes -> run checkout"
  fi
  env_str="$(remote_env)"
  # WAKIL_BROWSER_LIVE is scoped to the browser invocation only: it is
  # forwarded when the CALLER set it (never ambient in remote_env, so
  # hisn-it/host-verify and the race gate never start a browser).
  if [ "${WAKIL_BROWSER_LIVE:-}" = "1" ]; then
    env_str="$env_str WAKIL_BROWSER_LIVE=1"
    red "go-test: WAKIL_BROWSER_LIVE=1 forwarded (browser invocation)"
  fi
  # Status-preserving gate: the remote command writes its exit code to
  # a file and its output to a log; the caller reads the rc SEPARATELY
  # from the log (a combined cat|tail window loses the rc when the log
  # exceeds the tail count). A non-zero — or empty — rc fails the
  # gate: die with a distinct message, never a bare FAIL log line.
  # Outer/inner timeouts are caller-controlled (WAKIL_RT_OUTER_TIMEOUT /
  # WAKIL_RT_GO_TIMEOUT) so a long gate (e.g. -race -count=50 on the tui
  # package, whose single pass is ~80 s) cannot die with rc 124 against
  # the hardcoded 900 s / 10 m defaults.
  outer_to="${WAKIL_RT_OUTER_TIMEOUT:-900}"
  go_to="${WAKIL_RT_GO_TIMEOUT:-10m}"
  $SSH "cd $RUN_CHECKOUT && env $env_str timeout $outer_to $go test -count=1 -timeout $go_to -buildvcs=false $pkgs >$RUN_CHECKOUT/.rt-out.log 2>&1; echo \$? >$RUN_CHECKOUT/.rt-rc" || true
  out_status="$($SSH "cat $RUN_CHECKOUT/.rt-rc 2>/dev/null" 2>&1 | tail -1)"
  body="$($SSH "cat $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1 | tail -n 200)"
  printf '%s\n' "$body"
  red "go-test: remote rc=$out_status (test line: $pkgs)"
  if [ "$out_status" != "0" ]; then
    # One-rerun rule (0.8.17): fetch the FULL log and ask the lib
    # whether the failure is a listed known-flaky test. Only a listed
    # failure is rerun (once, reported); anything else fails the gate.
    full_log="$($SSH "cat $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1)"
    full_log_file="$(mktemp "${TMPDIR:-/tmp}/.rt-gotest-log.XXXXXX")"
    printf '%s\n' "$full_log" > "$full_log_file"
    rerun_test() {
      test_name="$1"
      $SSH "cd $RUN_CHECKOUT && env $env_str timeout $outer_to $go test -count=1 -timeout $go_to -buildvcs=false -run \"^${test_name}$\" -count=1 $pkgs >$RUN_CHECKOUT/.rt-rerun.log 2>&1; echo \$? >$RUN_CHECKOUT/.rt-rerun-rc" || true
      cat "$RUN_CHECKOUT/.rt-rerun.log" 2>/dev/null | tail -n 30
      echo "$($SSH "cat $RUN_CHECKOUT/.rt-rerun-rc 2>/dev/null" 2>&1 | tail -1)"
    }
    if rerun_gate "$full_log_file" "$out_status" "go-test" rerun_test; then
      red "go-test: gate green after the reported rerun"
    else
      rm -f "$full_log_file"
      fails="$($SSH "grep -c '^FAIL\\|^--- FAIL' $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1 | tail -1)"
      red "go-test: FAIL lines in log = $fails (remote rc=$out_status)"
      die "go-test FAILED on the testbed (remote rc=$out_status; see log above)"
    fi
    rm -f "$full_log_file"
  fi
  report_sessions "$sessions_before"
  $SSH "cd $RUN_CHECKOUT && env $env_str timeout 600 $go vet ./..." 2>&1 | tail -n 50
}

do_host_verify() {
  base="$1"
  [ -n "$base" ] || die "usage: $0 host-verify <base-ref>"
  go="$(resolve_go)"
  ensure_layout
  quota_gate
  prune_runs
  copy_hisn_binary
  check_socket_path
  sessions_before="$(list_sessions_now)"
  # The WHOLE scripts/host_verify.sh runs on the testbed, in a real git
  # clone (not sync_tree's .git-less tar — host_verify.sh calls
  # `git rev-parse`, `git log base..HEAD`, `git show "$base_ref":…` and
  # `git status` from line 23 on, so a checkout without .git fails at the
  # header). The local HEAD and the base tag are pushed to the testbed's
  # bare repo (plain pushes, no force), the clone is checked out at that
  # HEAD, and clone HEAD == local HEAD is asserted before anything runs.
  local_head="$(git rev-parse HEAD)"
  # Precondition: the tracked tree must be clean — we push HEAD, not the
  # working tree, so an uncommitted edit to a tracked file would silently
  # verify something other than what is being run.
  if ! git diff --quiet HEAD 2>/dev/null; then
    die "do_host_verify: tracked tree has uncommitted changes (refusing to verify non-HEAD content)"
  fi
  # Only public signing material travels: the allowed_signers file (one
  # public ssh-ed25519 line) built from the public keys that already verify
  # the repo's commits here. Never a private key, ~/.ssh, ~/.gnupg, or an
  # agent. The file is read from the current git config (a PUBLIC key file),
  # shipped to a fixed path under /home/valon/wakil/, and pointed at via
  # GIT_CONFIG_COUNT/KEY/VALUE env so the testbed user's real git config is
  # never touched. If the check needs anything else from here, stop and
  # report — do not improvising it.
  signers="$(git config --get gpg.ssh.allowedSignersFile 2>/dev/null || true)"
  [ -n "$signers" ] && [ -r "$signers" ] || die "do_host_verify: gpg.ssh.allowedSignersFile not readable here (public key file)"
  signers_file="$WAKIL_HOME/allowed_signers"
  $SSH "cat > $signers_file" < "$signers" || die "do_host_verify: shipping allowed_signers failed"
  $SSH "chmod 644 $signers_file"
  red "shipped public allowed_signers ($signers) -> $signers_file"
  # Push HEAD + the base tag to the testbed bare repo (plain push, no
  # force), then clone into the fresh run dir and assert the HEAD. The
  # run dir is created by this step (clone into a non-empty dir fails),
  # and the clone is removed at the end with the run dir.
  # Per-head verify branch: a signed replay has the same tree but new
  # SHAs, so a fixed work-verify ref would reject the non-fast-forward
  # push (and force-push is forbidden). Each head gets its own ref;
  # stale refs in the testbed bare repo are harmless.
  verify_ref="work-verify-$(printf '%s' "$local_head" | cut -c1-12)"
  git push "$HOST:$WAKIL_GIT_REPO" "$local_head:refs/heads/$verify_ref" "$base:refs/tags/$base" >/dev/null 2>&1 \
    || die "do_host_verify: pushing $local_head + tag $base to $WAKIL_GIT_REPO failed"
  $SSH "mkdir -p $WAKIL_RUNS_DIR; git clone --quiet --branch $verify_ref $WAKIL_GIT_REPO $RUN_CHECKOUT"
  $SSH "chmod -R u+w $RUN_CHECKOUT 2>/dev/null; true"
  remote_head="$($SSH "git -C $RUN_CHECKOUT rev-parse HEAD" 2>/dev/null || true)"
  [ "$remote_head" = "$local_head" ] || die "do_host_verify: clone HEAD $remote_head != local HEAD $local_head (refusing to verify the wrong tree)"
  red "clone HEAD == local HEAD ($local_head)"
  # TestCapturedShapes reads ../../../.tmp/hisn-shapes from the package
  # dir — gitignored fixtures, shipped as with hisn-it/go-test.
  if [ -d .tmp/hisn-shapes ]; then
    $SSH "mkdir -p $RUN_CHECKOUT/.tmp/hisn-shapes"
    tar -c -C .tmp/hisn-shapes . | $SSH "tar -xf - -C $RUN_CHECKOUT/.tmp/hisn-shapes"
    red "shipped .tmp/hisn-shapes -> run checkout"
  fi
  # `hisn` must resolve to the sha256-verified bin/hisn-0.6.7: a file
  # literally named `hisn` is needed (bin/hisn-0.6.7 alone is not found by
  # `command -v hisn`), so symlink bin/hisn -> bin/hisn-0.6.7 and put bin/
  # FIRST on PATH for this step. WAKIL_HISN_BIN points at the same binary,
  # so real-hisn's overwrite (WAKIL_HISN_BIN="$(command -v hisn)") is a
  # no-op and no installed hisn is ever picked up.
  $SSH "ln -sf hisn-0.6.7 $WAKIL_BIN_DIR/hisn"
  # Signing config for the pre-HOME git calls: GIT_CONFIG_COUNT/KEY/VALUE
  # env (the script calls plain `git log`, so only env config works).
  # gpg.format=ssh must come from the same throwaway config.
  hv_env="GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_0=gpg.ssh.allowedSignersFile GIT_CONFIG_VALUE_0=$signers_file GIT_CONFIG_KEY_1=gpg.format GIT_CONFIG_VALUE_1=ssh"
  # PATH has bin first (hisn symlink) and the user-local Go toolchain;
  # golangci-lint is the pinned release installed + verified by ensure_lint
  # (scripts/golangci_pin.txt; a version mismatch fails the step, never a
  # fallback to a different binary — the old hand-made symlink is replaced
  # by a real file with the committed digest).
  ensure_lint
  hv_env_str="PATH=$WAKIL_BIN_DIR:/home/valon/.local/go/bin:/usr/local/bin:/usr/bin:/bin GOCACHE=$WAKIL_CACHE_GOBUILD GOMODCACHE=$WAKIL_CACHE_GOMOD GOTOOLCHAIN=auto $hv_env $RUN_ENV WAKIL_HISN_BIN=$WAKIL_BIN TMPDIR=$RUN_TMPDIR WAKIL_HISN_REQUIRE=1"
  # The whole script runs: full suite + race suite + real-hisn. The rc-file
  # pattern keeps the exit status (a `| tail` would lose it), the timeout
  # is 1800 s (the old `timeout 120` killed a full run), and the log is
  # fetched whole so the summary block is captured verbatim.
  $SSH "cd $RUN_CHECKOUT && $hv_env_str timeout 1800 sh scripts/host_verify.sh $base >$RUN_CHECKOUT/.rt-out.log-verify 2>&1; echo \$? >$RUN_CHECKOUT/.rt-rc-verify" || true
  hv_rc="$($SSH "cat $RUN_CHECKOUT/.rt-rc-verify 2>/dev/null" 2>&1 | tail -1)"
  hv_body="$($SSH "cat $RUN_CHECKOUT/.rt-out.log-verify 2>/dev/null" 2>&1)"
  printf '%s\n' "$hv_body"
  red "host-verify: remote rc=$hv_rc (base: $base, HEAD: $local_head)"
  if [ "$hv_rc" != "0" ]; then
    die "host-verify FAILED on the testbed (remote rc=$hv_rc; see log above)"
  fi
  # Acceptance: Block 6 requires FAIL 0 and SKIP 0 — the summary line
  # `PASS: N  FAIL: 0  SKIP: 0` must appear, and no FAIL/SKIP line may
  # appear elsewhere. The old must-pass list (signed-commits, hisn-floor,
  # real-hisn) is subsumed by SKIP 0.
  if ! printf '%s\n' "$hv_body" | grep -q "^PASS: [0-9][0-9]*  FAIL: 0  SKIP: 0"; then
    die "host-verify: summary is not FAIL 0 / SKIP 0 (Block 6 acceptance)"
  fi
  if printf '%s\n' "$hv_body" | grep -q "^FAIL "; then
    die "host-verify: FAIL lines in the log (remote rc=$hv_rc)"
  fi
  if printf '%s\n' "$hv_body" | grep -q "^SKIP "; then
    die "host-verify: SKIP lines in the log (Block 6 requires SKIP 0)"
  fi
  report_sessions "$sessions_before"
  red "host-verify base: $base (whole scripts/host_verify.sh in a real clone, HEAD $local_head)"
}

do_hisn_it() {
  # "All" means TestIntegration* in ./internal/sandbox/hisn/. The
  # default TestIntegrationDetached omits TestCapturedShapes and
  # TestTwoBackends — an explicit regex is required for the full gate
  # (§11.3 Block 4). -count is NOT hardcoded here: pass it in the
  # quoted test line (e.g. hisn-it '-count=5 -v ...'), otherwise the
  # default -count=1 from the caller applies.
  regex="${1:-TestIntegration}"
  go="$(resolve_go)"
  ensure_layout
  quota_gate
  prune_runs
  copy_hisn_binary
  sync_tree
  check_socket_path
  sessions_before="$(list_sessions_now)"
  env_str="$(remote_env)"
  # TestCapturedShapes reads ../../../.tmp/hisn-shapes from the package
  # dir — ship the locally-captured fixtures there first (they are
  # gitignored, so the tracked-only sync omits them).
  if [ -d .tmp/hisn-shapes ]; then
    $SSH "mkdir -p $RUN_CHECKOUT/.tmp/hisn-shapes"
    tar -c -C .tmp/hisn-shapes . | $SSH "tar -xf - -C $RUN_CHECKOUT/.tmp/hisn-shapes"
    red "shipped .tmp/hisn-shapes -> run checkout"
  fi
  # Quote the -run regex so the remote shell does not split on |.
  # Status-preserving: the remote test writes to a log and its rc to a
  # file; the caller reads both back (the old | tail masked failures —
  # see §11.5). A gate is green only when the remote rc is 0, the ok
  # count matches, and there is zero FAIL in the log.
  regex_quoted="$(printf '%s' "$regex" | sed 's/\\/\\\\/g; s/\"/\\\"/g')"
  outer_to="${WAKIL_RT_OUTER_TIMEOUT:-900}"
  go_to="${WAKIL_RT_GO_TIMEOUT:-10m}"
  $SSH "cd $RUN_CHECKOUT && env $env_str timeout $outer_to $go test -count=1 -v -timeout $go_to -buildvcs=false -run \"$regex_quoted\" ./internal/sandbox/hisn/ >$RUN_CHECKOUT/.rt-out.log 2>&1; echo \$? >$RUN_CHECKOUT/.rt-rc" || true
  remote_rc="$($SSH "cat $RUN_CHECKOUT/.rt-rc 2>/dev/null" 2>&1 | tail -1)"
  out_body="$($SSH "cat $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1 | tail -n 200)"
  printf '%s\n' "$out_body"
  red "hisn-it: remote rc=$remote_rc (regex: $regex)"
  if [ "$remote_rc" != "0" ]; then
    # One-rerun rule (0.8.17): same as do_go_test, on the full log.
    full_log="$($SSH "cat $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1)"
    full_log_file="$(mktemp "${TMPDIR:-/tmp}/.rt-hisnit-log.XXXXXX")"
    printf '%s\n' "$full_log" > "$full_log_file"
    rerun_test() {
      test_name="$1"
      $SSH "cd $RUN_CHECKOUT && env $env_str timeout $outer_to $go test -count=1 -v -timeout $go_to -buildvcs=false -run \"^${test_name}$\" ./internal/sandbox/hisn/ >$RUN_CHECKOUT/.rt-rerun.log 2>&1; echo \$? >$RUN_CHECKOUT/.rt-rerun-rc" || true
      cat "$RUN_CHECKOUT/.rt-rerun.log" 2>/dev/null | tail -n 30
      echo "$($SSH "cat $RUN_CHECKOUT/.rt-rerun-rc 2>/dev/null" 2>&1 | tail -1)"
    }
    if rerun_gate "$full_log_file" "$remote_rc" "hisn-it" rerun_test; then
      red "hisn-it: gate green after the reported rerun"
    else
      rm -f "$full_log_file"
      fails="$($SSH "grep -c '^--- FAIL:' $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1 | tail -1)"
      red "hisn-it: FAIL lines in log = $fails"
      die "hisn-it FAILED on the testbed (remote rc=$remote_rc; see log above)"
    fi
    rm -f "$full_log_file"
  fi
  fails="$($SSH "grep -c '^--- FAIL:' $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1 | tail -1)"
  red "hisn-it: FAIL lines in log = $fails"
  if [ "$fails" != "0" ]; then
    die "hisn-it FAILED on the testbed (FAIL lines: $fails)"
  fi
  report_sessions "$sessions_before"
}

do_capture() {
  go="$(resolve_go)"
  ensure_layout
  quota_gate
  prune_runs
  copy_hisn_binary
  sync_tree
  check_socket_path
  sessions_before="$(list_sessions_now)"
  # Status-preserving: the remote capture's rc decides the gate, the
  # fetch-back is not masked by || true, the fixtures dir is cleared
  # first so a failed capture cannot leave stale fixtures, and $PATH
  # is the remote PATH (escaped), not rubin's local one.
  env_str="$(remote_env)"
  $SSH "cd $RUN_CHECKOUT && env $env_str timeout 120 bash scripts/capture_hisn_detached_shapes.sh >$RUN_CHECKOUT/.rt-out.log 2>&1; echo \$? >$RUN_CHECKOUT/.rt-rc" || true
  cap_rc="$($SSH "cat $RUN_CHECKOUT/.rt-rc 2>/dev/null" 2>&1 | tail -1)"
  cap_body="$($SSH "cat $RUN_CHECKOUT/.rt-out.log 2>/dev/null" 2>&1 | tail -n 50)"
  printf '%s\n' "$cap_body"
  red "capture: remote rc=$cap_rc"
  if [ "$cap_rc" != "0" ]; then
    die "capture FAILED on the testbed (remote rc=$cap_rc; see log above)"
  fi
  # Fetch the shapes back (capture bench-local fixtures).
  rm -rf .tmp/hisn-shapes
  mkdir -p .tmp/hisn-shapes
  $SSH "tar -c -C $RUN_CHECKOUT/.tmp/hisn-shapes ." | tar -x -C .tmp/hisn-shapes 2>/dev/null || die "capture fixture fetch-back failed"
  report_sessions "$sessions_before"
}

case "${1:-}" in
  inventory) do_inventory ;;
  # trap cleanup_run_tmp EXIT; trap report_sessions_on_exit EXIT would
  # LEAK the per-run TMPDIR: in POSIX sh the second `trap ... EXIT`
  # replaces the first, so cleanup_run_tmp never runs. report_sessions_on_exit
  # therefore cleans up itself (cleanup_run_tmp then exit), preserving the
  # step's exit status.
  hisn-it) trap report_sessions_on_exit EXIT; shift; do_hisn_it "$@" ;;
  capture) trap report_sessions_on_exit EXIT; do_capture ;;
  go-test) trap report_sessions_on_exit EXIT; shift; do_go_test "$@" ;;
  host-verify) trap report_sessions_on_exit EXIT; shift; do_host_verify "$@" ;;
  ensure-lint) ensure_lint ;;
  *) die "usage: $0 {inventory|hisn-it [regex]|capture|go-test [pkgs]|host-verify <base-ref>|ensure-lint}" ;;
esac
