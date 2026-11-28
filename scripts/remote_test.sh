#!/bin/sh
# remote_test.sh — drive the hisn integration tests (and the shape capture)
# on the 192.168.1.213 testbed via plain ssh, with a private XDG_STATE_HOME
# so nothing touches the host's 9378 CI-litter workspace dirs, and the live
# hisn binary is never altered.
#
# Usage:
#   scripts/remote_test.sh inventory
#   scripts/remote_test.sh hisn-it [go test -run regex]
#   scripts/remote_test.sh capture
#
# Nothing here installs anything system-wide or uses sudo. Remote work lives
# under /tmp/wakil-test-wd-<pid>/ (0700, on the 7.2 GiB-free tmpfs; / has
# only ~1.3 GiB free, so nothing writes to /). The hisn binary is never
# replaced, upgraded, or run from the repo's .tmp/ copy.
#
# Host identity: the script uses the plain
# `ssh -o BatchMode=yes -o ConnectTimeout=10 <host>` form; the host key must
# already be in the user's known_hosts. If it is not, ssh fails with
# "Host key verification failed" and the user can trust it explicitly first:
#   ssh -o StrictHostKeyChecking=accept-new 192.168.1.213 true
# (after comparing the fingerprint; the script itself never changes host-key
# policy or trust).
set -eu

HOST="${WAKIL_TESTBED_HOST:-192.168.1.213}"
REMOTE_DIR="/tmp/wakil-test-wd-$$"
REMOTE_STATE="$REMOTE_DIR/state"
REMOTE_RUNTIME="$REMOTE_DIR/runtime"
REMOTE_BIN=~/hisn-ci/target/release/hisn
# Never read the user's ssh config; the plain BatchMode form is the contract.
SSH="ssh -o BatchMode=yes -o ConnectTimeout=10 $HOST"

red() { echo "remote_test: $*" >&2; }

die() { red "error: $*"; exit 1; }

do_inventory() {
  $SSH 'uname -a; nproc; free -m 2>/dev/null | head -2; df -h / /tmp 2>/dev/null | grep -v Filesystem; unshare -U true && echo unshare-ok; go version 2>&1; git --version 2>&1; ls ~/hisn-ci/target/release/hisn 2>&1'
}

GO_REMOTE_PREFIX="$HOME/.local/go/bin/go"
GO_REMOTE_FALLBACK="$(command -v go 2>/dev/null || true)"

resolve_go() {
  # resolve_go echoes the remote go binary path or exits 2 with a distinct
  # "no toolchain" message (checked FIRST, so a missing toolchain is never
  # mistaken for a failing test).
  path="$($SSH 'if [ -x "$HOME/.local/go/bin/go" ]; then echo "$HOME/.local/go/bin/go"; elif command -v go >/dev/null 2>&1; then command -v go; fi')"
  [ -n "$path" ] || die "no toolchain: no go on $HOST (install a user-local Go, e.g. \$HOME/.local/go, or put go on PATH); expected failure is distinct from a test failure"
  printf '%s' "$path"
}

sync_tree() {
  $SSH "mkdir -p $REMOTE_DIR/tree $REMOTE_STATE $REMOTE_RUNTIME; chmod 700 $REMOTE_DIR"
  tar -c --exclude=.git --exclude=.tmp --exclude='*.test' \
    --exclude='config*.json' --exclude='.env' \
    --exclude='*key*' --exclude='*secret*' . \
    | $SSH "tar -x -C $REMOTE_DIR/tree"
}

do_hisn_it() {
  regex="${1:-TestIntegrationDetached}"
  go="$(resolve_go)"
  sync_tree
  $SSH "cd $REMOTE_DIR/tree && timeout 900 $go test -count=1 -v -timeout 10m \
    -buildvcs=false -run '$regex' ./internal/sandbox/hisn/ 2>&1 | tail -n 200"
}

do_capture() {
  sync_tree
  $SSH "cd $REMOTE_DIR/tree && WAKIL_HISN_BIN=$REMOTE_BIN timeout 120 bash scripts/capture_hisn_detached_shapes.sh 2>&1 | tail -n 50"
  $SSH "tar -c -C $REMOTE_DIR/tree/.tmp/hisn-shapes ." | tar -x -C .tmp/hisn-shapes 2>/dev/null || true
}

case "${1:-}" in
  inventory) do_inventory ;;
  hisn-it) shift; do_hisn_it "$@" ;;
  capture) do_capture ;;
  *) die "usage: $0 {inventory|hisn-it [regex]|capture}" ;;
esac
