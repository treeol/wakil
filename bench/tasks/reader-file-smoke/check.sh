#!/bin/sh
set -eu
if [ ! -f answer.txt ]; then
    echo 'check: answer.txt missing' >&2
    exit 1
fi
if ! printf '%s\n' meadow-4721 | cmp -s - answer.txt; then
    echo 'check: answer.txt does not contain the exact verification code and newline' >&2
    exit 1
fi
printf '%s\n' 'check: verification code correct'
