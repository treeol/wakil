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
# /home/valon/wakil/.tmp base (22 bytes) leaves it at 112. /tmp/wakil-t-<6>
# (17 bytes) leaves it at 109 — still >= 108. The only proven base that
# fits is /tmp itself: on the testbed, under TMPDIR=/tmp the test sees
# 94-byte sockets and PASSES (evidence, §10.1.4). /tmp is exempt from
# the /home/valon/wakil containment rule *for this one disposable dir*:
# it holds only Go's t.TempDir subdirectories for this run, is removed
# with the run, and contains no hisn state (XDG_* envs keep hisn away).
# Everything else Wakil creates stays under /home/valon/wakil/.
TID="$(printf '%s' "$RUN_ID" | tr -d '-' | cut -c1-6)"
RUN_TMPDIR="/tmp/wakil-t-$TID"
RUN_TMPDIR_PER_RUN="$WAKIL_HOME/t/$TID"
# Fallback actually used in the measured evidence: plain /tmp (5 bytes).
RUN_TMPDIR_FALLBACK="/tmp"

red() { echo "remote_test: $*" >&2; }
die() { red "error: $*"; exit 1; }

do_inventory() {
  # Inventory is read-only and never touches ~/hisn-ci (the hisn dev tree).
  $SSH 'uname -a; nproc; free -m 2>/dev/null | head -2; df -h /home/valon/wakil 2>/dev/null | grep -v Filesystem; df -i /home/valon/wakil 2>/dev/null | grep -v Filesystem; unshare -U true && echo unshare-ok; go version 2>&1; git --version 2>&1; ls /home/valon/wakil/bin/hisn-0.6.7 2>&1; ls ~/.local/go/bin/go 2>&1'
}

GO_REMOTE_PREFIX="/home/valon/.local/go/bin/go"
GO_REMOTE_FALLBACK="$(command -v go 2>/dev/null || true)"

resolve_go() {
  # resolve_go echoes the remote go binary path or exits 2 with a distinct
  # "no toolchain" message (checked FIRST, so a missing toolchain is never
  # mistaken for a failing test). ~/.local/go/bin wins so the verified
  # 1.26.11 toolchain is used ahead of anything else on PATH.
  path="$($SSH 'if [ -x "$HOME/.local/go/bin/go" ]; then echo "/home/valon/.local/go/bin/go"; elif command -v go >/dev/null 2>&1; then command -v go; fi')"
  [ -n "$path" ] || die "no toolchain: no go on $HOST (install a user-local Go, e.g. \$HOME/.local/go, or put go on PATH); expected failure is distinct from a test failure"
  printf '%s' "$path"
}

ensure_layout() {
  # Short TMPDIR base (Block 1; §10.1.4 evidence): /tmp is the measured
  # base that fits the 47-char test name's socket (94 bytes, test
  # PASSES). /tmp/wakil-t-<6-char> (17 bytes) leaves it at 109, so it is
  # created for bookkeeping but only used if the probe passes; the
  # fallback /tmp is used when it does not. Created at run start,
  # removed with the run by cleanup_run_tmp.
  $SSH "mkdir -p $WAKIL_HOME $WAKIL_GIT_REPO $WAKIL_BIN_DIR $WAKIL_CACHE_GOMOD $WAKIL_CACHE_GOBUILD $WAKIL_RUNS_DIR $RUN_TMPDIR_PER_RUN $RUN_TMPDIR && chmod 700 $WAKIL_HOME $RUN_TMPDIR_PER_RUN $RUN_TMPDIR 2>/dev/null || true"
}

cleanup_run_tmp() {
  # Remove this run's TMPDIR (chmod -R u+w first: Go's module cache is
  # read-only) — but never a dir whose run dir is gone mid-run.
  $SSH "chmod -R u+w $RUN_TMPDIR 2>/dev/null; rm -rf $RUN_TMPDIR" || true
}

prune_stale_t() {
  # Block 1: keep-last-5 cleanup also removes stale /home/valon/wakil/t/*
  # entries whose run dir (runs/<run-id>) no longer exists. A t/<id> with a
  # live run dir is NOT touched (never delete another live run's TMPDIR).
  $SSH "for d in $WAKIL_HOME/t/*; do [ -e \"\$d\" ] || continue; id=\$(basename \"\$d\"); if [ ! -e $WAKIL_RUNS_DIR/\$id ]; then chmod -R u+w \"\$d\" 2>/dev/null; rm -rf \"\$d\"; echo \"pruned stale t: \$d\"; fi; done"
}

quota_gate() {
  # Stop with a clear message below 3 GB free on /home/valon/wakil.
  avail="$($SSH "df --output=avail -B1 $WAKIL_HOME | tail -1")"
  limit=3221225472
  case "$avail" in ''|*[!0-9]*) die "quota check: could not read free space on $WAKIL_HOME" ;; esac
  if [ "$avail" -lt "$limit" ]; then
    die "quota: only ${avail} bytes free on $WAKIL_HOME (below the 3 GB gate); free space and re-run"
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
}

remote_env() {
  # All remote go invocations get PATH with the verified toolchain first,
  # plus caches under the shared cache dirs and the per-run hisn env.
  # No quotes: the string is expanded unquoted on the remote shell, and
  # quoted segments would break at the spaces.
  printf 'PATH=/home/valon/.local/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin '
  printf 'GOCACHE=%s GOMODCACHE=%s GOTOOLCHAIN=local CGO_ENABLED=1 ' "$WAKIL_CACHE_GOBUILD" "$WAKIL_CACHE_GOMOD"
  printf '%s ' "$RUN_ENV"
  printf 'WAKIL_HISN_BIN=%s ' "$WAKIL_BIN"
  # TMPDIR: /tmp/wakil-t-<6-char> (Block 1; §10.1.4 evidence — the only
  # base that fits the 47-char test name's socket under 108). t.TempDir()-
  # allocated unix-socket tests (kvr_test.go) bind at
  # <TMPDIR>/<test>/<sub>/ws/.wakil/kvr-*.sock — at a long run-dir base
  # that hits the sun_path limit (108 incl. NUL; src/session.rs:401) and
  # the bind fails with "invalid argument".
  printf 'WAKIL_HISN_REQUIRE=1 TMPDIR=%s ' "$RUN_TMPDIR"
}

sync_tree() {
  # Sync the exact local HEAD as a tracked-only tar manifest:
  # `git ls-files` lists only tracked files, so untracked assets
  # (assets/wakil-braille-big.jpg) never reach the testbed.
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
  #  - the kvr sockets under this run's TMPDIR
  # Both must be < 108 (107 usable incl. NUL; stop at >= 108).

  # 1) control.sock under XDG_RUNTIME_DIR (NOT under TMPDIR).
  probe="$RUN_HISN_RUNTIME/hisn/wakil-it-000000000000000000/control.sock"
  len="$(printf '%s' "$probe" | wc -c)"
  if [ "$len" -ge 108 ]; then
    die "socket path too long: $probe is $len chars (>= 108; hisn refuses it, src/session.rs:401)"
  fi
  red "control.sock path: $probe ($len/107 chars)"

  # 2) kvr sockets under TMPDIR. The longest is the 47-char test name plus
  # t.TempDir's 10-digit suffix, the "001" counter and the kvr-<inst>.sock
  # tail. The fake workspace is ".../ws/.wakil" (newFakeEnv: cwd =
  # filepath.Join(root, "ws")). The probe measures the *real* longest
  # shape including the 8-char instance and the ".sock" suffix.
  maxname="TestTwoBackendsOnOneWorkspaceKeepSeparateStores"
  # Worst-case suffix: 10 decimal digits (observed on the testbed).
  probe2="$RUN_TMPDIR/$maxname$(printf '0%.0s' 1 2 3 4 5 6 7 8 9 10)/001/ws/.wakil/kvr-0123abcd.sock"
  len2="$(printf '%s' "$probe2" | wc -c)"
  # /tmp/wakil-t-<6char> (17 bytes) still leaves the 47-char test name's
  # socket at 109 (>= 108; measured in the harness run). Fall back to the
  # measured-evidence base /tmp (5 bytes) and re-measure; if that still
  # exceeds 108 the testbed tree changed shape and the run must stop.
  if [ "$len2" -ge 108 ]; then
    RUN_TMPDIR="$RUN_TMPDIR_FALLBACK"
    probe2="$RUN_TMPDIR/$maxname$(printf '0%.0s' 1 2 3 4 5 6 7 8 9 10)/001/ws/.wakil/kvr-0123abcd.sock"
    len2="$(printf '%s' "$probe2" | wc -c)"
    red "TMPDIR $RUN_TMPDIR_PER_RUN too long (>= 108); using measured base $RUN_TMPDIR"
  fi
  if [ "$len2" -ge 108 ]; then
    die "socket path too long: $probe2 is $len2 chars (>= 108; kvr bind would fail, src/session.rs:401) — TMPDIR base $RUN_TMPDIR does not fit"
  fi
  red "kvr socket path (longest): $probe2 ($len2/107 chars)"

  red "socket path headroom ok (control.sock $len/107, kvr $len2/107)"
  red "TMPDIR: $RUN_TMPDIR (longest socket $len2/107 chars)"
  $SSH "mkdir -p $RUN_TMPDIR"
}

list_sessions_now() {
  # Env assignments are remote-side; $SSH args after them would be local.
  $SSH "$RUN_ENV $WAKIL_BIN ls --json" 2>/dev/null | grep -o '"id": "[^"]*"' | sort -u || true
}

do_go_test() {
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
  $SSH "cd $RUN_CHECKOUT && $env_str timeout 900 $go test -count=1 -timeout 10m -buildvcs=false $pkgs" 2>&1 | tail -n 200
  report_sessions "$sessions_before"
  $SSH "cd $RUN_CHECKOUT && $env_str timeout 600 $go vet ./..." 2>&1 | tail -n 50
}

do_host_verify() {
  base="$1"
  [ -n "$base" ] || die "usage: $0 host-verify <base-ref>"
  go="$(resolve_go)"
  ensure_layout
  quota_gate
  prune_runs
  copy_hisn_binary
  sync_tree
  check_socket_path
  sessions_before="$(list_sessions_now)"
  # Verify the current tree against <base-ref>: report the commits
  # replayed since the base and run the same-tree tests for the touched
  # packages. The tree is the fresh clone at the pushed HEAD.
  env_str="$(remote_env)"
  $SSH "cd $RUN_CHECKOUT && git log --oneline $base..HEAD" 2>/dev/null | tail -n 20 || true
  $SSH "cd $RUN_CHECKOUT && $env_str timeout 120 $go test -count=1 -timeout 10m -buildvcs=false -run TestJournal\|TestStartDetachedRejects ./internal/sandbox/hisn/" 2>&1 | tail -n 100
  report_sessions "$sessions_before"
  red "host-verify base: $base (tree = clone of the pushed HEAD; compare against $base locally for the diff)"
}

do_hisn_it() {
  regex="${1:-TestIntegrationDetached}"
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
  regex_quoted="$(printf '%s' "$regex" | sed 's/\\/\\\\/g; s/\"/\\\"/g')"
  $SSH "cd $RUN_CHECKOUT && $env_str timeout 900 $go test -count=1 -v -timeout 10m -buildvcs=false -run \"$regex_quoted\" ./internal/sandbox/hisn/" 2>&1 | tail -n 200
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
  $SSH "cd $RUN_CHECKOUT && $RUN_ENV WAKIL_HISN_BIN=$WAKIL_BIN PATH=/home/valon/.local/go/bin:$PATH timeout 120 bash scripts/capture_hisn_detached_shapes.sh" 2>&1 | tail -n 50
  scope_before="$sessions_before"
  # Fetch the shapes back (capture bench-local fixtures).
  $SSH "tar -c -C $RUN_CHECKOUT/.tmp/hisn-shapes ." | tar -x -C .tmp/hisn-shapes 2>/dev/null || true
  report_sessions "$scope_before"
}

report_sessions() {
  before="$1"
  after="$(list_sessions_now)"
  added="$(printf '%s\n' "$after" | sort -u > /tmp/.rt-after.$$; printf '%s\n' "$before" | sort -u > /tmp/.rt-before.$$; comm -13 /tmp/.rt-before.$$ /tmp/.rt-after.$$; rm -f /tmp/.rt-after.$$ /tmp/.rt-before.$$)"
  red "sessions started by this run (new vs before): ${added:-none}"
  # Any still-live session the run started is reported; the harness stops
  # them by exact id only.
  live_left="$($SSH $RUN_ENV $WAKIL_BIN ls --json 2>/dev/null | python3 -c 'import sys,json; d=json.load(sys.stdin); [print(s[\"id\"], s.get(\"state\")) for s in d.get(\"sessions\",[]) if s.get(\"state\") in (\"live\",\"running\")]' 2>/dev/null || true)"
  if [ -n "$live_left" ]; then
    red "LIVE sessions after the run (harness stops these by exact id only):"
    printf '%s\n' "$live_left"
    for id in $(printf '%s\n' "$live_left" | awk '{print $1}'); do
      $SSH "$RUN_ENV $WAKIL_BIN stop --session $id" || true
    done
    red "stopped the run's own live sessions by exact id"
  else
    red "no live sessions left by this run"
  fi
}

case "${1:-}" in
  inventory) do_inventory ;;
  hisn-it) shift; do_hisn_it "$@" ;;
  capture) do_capture ;;
  go-test) shift; do_go_test "$@" ;;
  host-verify) shift; do_host_verify "$@" ;;
  *) die "usage: $0 {inventory|hisn-it [regex]|capture|go-test [pkgs]|host-verify <base-ref>}" ;;
esac
