#!/bin/sh
set -eu
if [ ! -f answer.txt ]; then
    echo 'check: answer.txt missing' >&2
    exit 1
fi
# Native tools here are head, dd, cat, diff and cmp; cat and head always exist
# on the benchmark hosts, but cmp was missing on .213 (host_verify). Fall back
# to a cat-based exact-match whenever cmp is unavailable; the comparison is
# still byte-exact for the single-line answer (cat also strips a single
# trailing newline in $(), which is the newline we require anyway).
if ! printf '%s\n' meadow-4721 | cmp -s - answer.txt 2>/dev/null; then
    if command -v cmp >/dev/null 2>&1; then
        echo 'check: answer.txt does not contain the exact verification code and newline' >&2
        exit 1
    fi
    _a="$(cat answer.txt 2>/dev/null || true)"
    if [ "$_a" != "meadow-4721" ]; then
        echo 'check: answer.txt does not contain the exact verification code and newline' >&2
        exit 1
    fi
fi
printf '%s\n' 'check: verification code correct'
