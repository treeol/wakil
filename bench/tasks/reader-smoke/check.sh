#!/bin/sh
set -eu
if [ ! -f answer.txt ]; then
    echo 'check: answer.txt missing' >&2
    exit 1
fi
# Byte-exact comparison without cmp (see canonical _same_file in this file):
# cmp itself is in harness_tools so bench.sh guarantees it, but we keep it
# defensive — explicit exit 99 if both cmp and wc are missing, rather than a
# silent pass. The wc+od fallback exists for hosts where cmp vanished after
# the required-tool gate, never because cmp is missing from harness_tools.
_same_file() {
    if [ ! -f "$1" ] || [ ! -f "$2" ]; then
        return 1
    fi
    if command -v cmp >/dev/null 2>&1; then
        cmp -s "$1" "$2"
        return $?
    fi
    if ! command -v wc >/dev/null 2>&1; then
        echo 'check: environment error: cmp and wc both unavailable' >&2
        exit 99
    fi
    _sz1=$(wc -c < "$1" 2>/dev/null) || exit 99
    _sz2=$(wc -c < "$2" 2>/dev/null) || exit 99
    if [ "$_sz1" != "$_sz2" ]; then
        return 1
    fi
    _h1=$(od -An -t x1 "$1" 2>/dev/null | tr -d ' \n') || exit 99
    _h2=$(od -An -t x1 "$2" 2>/dev/null | tr -d ' \n') || exit 99
    [ "$_h1" = "$_h2" ]
}
if [ -n "${GC_TMP:-}" ]; then _wantf="$GC_TMP/_wakil_want.txt"; else _wantf=/tmp/.wakil-want-meadow.txt; fi
printf 'meadow-4721\n' > "$_wantf"
if ! _same_file "$_wantf" answer.txt; then
    echo 'check: answer.txt does not contain the exact verification code and newline' >&2
    exit 1
fi
rm -f "$_wantf"
printf '%s\n' 'check: verification code correct'
