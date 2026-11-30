#!/bin/sh
# check_go_version_pins.sh — verify the Go toolchain and golangci-lint pins.
#
# Two pin families, all four sources must agree:
#   1. Go: every `golang:<version>` image reference in every Dockerfile
#      must equal the `go` directive in go.mod.
#   2. golangci-lint (v2.15.0): Dockerfile, .github/workflows/ci.yml,
#      scripts/golangci_pin.txt and AGENTS.md must all carry the same
#      version. The Dockerfile pin is the `golangci/golangci-lint:<version>@sha256:…`
#      stage; the CI pin is the golangci-lint-action step's `version:`
#      input; the harness pin is the `version:` line in
#      scripts/golangci_pin.txt; AGENTS.md documents it in prose as
#      "golangci-lint run (v<version>)".
#
# Pins stay literal in the files (they are image tags / action inputs).
# This check makes drift fail CI instead of silently building or linting
# with a different toolchain.
#
# Usage:
#   scripts/check_go_version_pins.sh
#   (run from repo root)
set -eu

gomod="go.mod"
dockerfiles="Dockerfile"
ci_yml=".github/workflows/ci.yml"
lint_pin="scripts/golangci_pin.txt"

if [ ! -f "$gomod" ]; then
	echo "check_go_version_pins: $gomod not found (run from repo root)"
	exit 1
fi

want=$(sed -n 's/^go[[:space:]]\{1,\}\([0-9][0-9.]*\)[[:space:]]*$/\1/p' "$gomod")
if [ -z "$want" ]; then
	echo "check_go_version_pins: no 'go' directive found in $gomod"
	exit 1
fi

status=0
for df in $dockerfiles; do
	if [ ! -f "$df" ]; then
		echo "check_go_version_pins: $df not found"
		status=1
		continue
	fi
	# Every golang:<version>[-variant] image reference in the file must carry
	# the go.mod version.
	pins=$(sed -n 's/^[^#]*FROM[[:space:]]\{1,\}golang:\([0-9][0-9.]*\)-.*$/\1/p' "$df")
	if [ -z "$pins" ]; then
		echo "check_go_version_pins: no 'FROM golang:<version>' line in $df"
		status=1
		continue
	fi
	for pin in $pins; do
		if [ "$pin" != "$want" ]; then
			echo "check_go_version_pins: $df pins golang:$pin but $gomod says go $want"
			status=1
		fi
	done
done

if [ "$status" -ne 0 ]; then
	exit 1
fi
echo "check_go_version_pins: Dockerfiles pin golang $want, matching $gomod"

# --- golangci-lint: Dockerfile == ci.yml == golangci_pin.txt == AGENTS.md --
if [ ! -f "$lint_pin" ]; then
	echo "check_go_version_pins: $lint_pin not found"
	exit 1
fi
if [ ! -f "$ci_yml" ]; then
	echo "check_go_version_pins: $ci_yml not found"
	exit 1
fi
if [ ! -f "AGENTS.md" ]; then
	echo "check_go_version_pins: AGENTS.md not found"
	exit 1
fi
# The harness pin (single source; remote_test_lib.sh's rt_parse_pin reads
# the same line).
pin_ver=$(awk '$1 == "version:" {print $2}' "$lint_pin" | head -1)
if [ -z "$pin_ver" ]; then
	echo "check_go_version_pins: no 'version:' line in $lint_pin"
	exit 1
fi
# The Dockerfile stage pin (golangci/golangci-lint:<ver>@sha256:<digest>).
docker_ver=""
for df in $dockerfiles; do
	v=$(sed -n 's/.*golangci\/golangci-lint:\(v[0-9][0-9.]*\)@sha256:.*/\1/p' "$df" | grep -v '^#' | head -1)
	if [ -n "$v" ]; then docker_ver="$v"; fi
done
# The CI pin: the golangci-lint-action step's `version:` input (the
# action input cannot read the pin file, so this step must compare).
ci_ver=$(grep -E '^          version: v?[0-9]+\.[0-9]+\.[0-9]+' "$ci_yml" | head -1 | sed 's/.*version: //')
# AGENTS.md documents it in prose as "golangci-lint run` (v<version>)".
agents_ver=$(grep -o 'golangci-lint run` (v[0-9][0-9.]*)' AGENTS.md | head -1 | sed 's/.*(//; s/)//')
for cand in docker_ver ci_ver agents_ver; do
	eval "got=\$$cand"
	if [ -z "$got" ]; then
		echo "check_go_version_pins: no golangci-lint version found ($cand)"
		exit 1
	fi
	if [ "$got" != "$pin_ver" ]; then
		echo "check_go_version_pins: $cand pins golangci-lint $got but $lint_pin says $pin_ver"
		exit 1
	fi
done
echo "check_go_version_pins: golangci-lint $pin_ver matches across $dockerfiles, $ci_yml, $lint_pin and AGENTS.md"
