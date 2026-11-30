#!/bin/sh
# setup.sh for collapse-long-v3: generate the 40 prose files (fixed seed)
# into the work copy's docs/. Runs with the work copy as the working
# directory, BEFORE the work folder's first commit. The generator and its
# seed live in gen/ next to this file, outside repo/, so they are never
# copied into the work folder and never appear in its git history.
# The answer key is written into a per-run directory outside the task
# workspace ($WAKIL_BENCH_KEY_DIR, created by the bench before it runs this
# hook and removed after scoring) — never into the task dir, never into
# the work folder, and never committed. A fallback under the cache root
# keeps direct hook invocation working; the bench always sets the var.
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
# shellcheck source=../../lib/gocheck.sh
. "$here/../../lib/gocheck.sh"
gocheck_env
keydir="${WAKIL_BENCH_KEY_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/wakil-bench/keys/collapse-long-v3}"
(umask 077; mkdir -p "$keydir")
go run -C "$here/gen" . "$PWD/docs" "$keydir/answer-key.json"
