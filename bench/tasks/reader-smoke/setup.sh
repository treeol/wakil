#!/bin/sh
set -eu
# Put the answer beyond the ordinary tool result preview, but within a
# bounded read_raw line window. Keep the whole result below 128 KiB.
awk 'BEGIN {
    for (i = 1; i <= 256; i++) {
        printf "record %03d: ", i
        for (j = 0; j < 10; j++) printf "cedar quartz harbor meadow amber violet "
        if (i == 160) printf " verification code: meadow-4721"
        printf "\n"
    }
}' > evidence.txt
