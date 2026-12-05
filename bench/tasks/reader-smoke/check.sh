#!/bin/sh
set -eu
if [ ! -f answer.txt ]; then
    echo 'check: answer.txt missing' >&2
    exit 1
fi
# Byte-exact file comparison that never needs cmp: when cmp is present we use
# it; when it is not (host_verify on minimal images) we decide by file size +
# content hash. $(...) cannot be used for this — it strips all trailing
# newlines and cannot see NULs, so a trailing-newline-only difference would
# silently pass. od and wc are coreutils present on every benchmark host.
# Usage: _same_file a b && they are byte-identical.
_same_file() {
    if [ ! -f "$1" ] || [ ! -f "$2" ]; then
        return 1
    fi
    if command -v cmp >/dev/null 2>&1; then
        cmp -s "$1" "$2"
        return $?
    fi
    _sz1=$(wc -c < "$1" 2>/dev/null) || return 99
    _sz2=$(wc -c < "$2" 2>/dev/null) || return 99
    if [ "$_sz1" != "$_sz2" ]; then
        return 1
    fi
    _h1=$(od -An -t x1 "$1" 2>/dev/null | tr -d ' \n') || return 99
    _h2=$(od -An -t x1 "$2" 2>/dev/null | tr -d ' \n') || return 99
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
