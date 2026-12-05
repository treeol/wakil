# Shared task hooks. Source from either benchmark driver.
# Callers own workspace lifecycle, the private key directory and logging.

# The Go tasks' checks (and long-read's setup.sh) must not depend on what the
# host's own Go happens to be: the host's Go can be older than a task's go.mod
# (then "GOTOOLCHAIN=local" can never build it), and a check must never
# download anything. So the toolchain is resolved once, here, in the repo root
# with the caller's environment (the same way a developer's "go version" in
# the repo resolves it: the already cached toolchain the repo's go.mod
# selects), and every check runs with GOTOOLCHAIN set to that exact version
# and GOPROXY=off (bench/lib/gocheck.sh, gocheck_env).
#
# go_toolchain is empty when no selected task needs Go. The cache locations
# are resolved with the same environment because the checks run with
# GOENV=off, which hides "go env -w" settings.
go_toolchain=""
go_root=""
go_modcache=""
go_cache=""
go_path=""
# shellcheck disable=SC2034
st_go_private=""

# Driver-owned settings read by these hooks (set by scripts/bench.sh and
# scripts/ab-roles.sh before sourcing): declaring them here silences SC2154
# when shellcheck runs this library standalone and makes the contract explicit.
# shellcheck disable=SC2154
check_timeout="${check_timeout:-900}"
# shellcheck disable=SC2154
kill_grace="${kill_grace:-10}"
# shellcheck disable=SC2154
skip_preflight="${skip_preflight:-0}"
# shellcheck disable=SC2154
tasks="${tasks:-}"
# shellcheck disable=SC2154
tasks_dir="${tasks_dir:-}"
# shellcheck disable=SC2154
repo_root="${repo_root:-}"
# shellcheck disable=SC2154
prog="${prog:-}"

# go_required_version: the highest "go" directive of the selected tasks' go.mod
# files (task repos and the long-read generator), e.g. 1.26.
go_required_version() {
    for _gr_t in $tasks; do
        for _gr_f in "$tasks_dir/$_gr_t/repo/go.mod" "$tasks_dir/$_gr_t/gen/go.mod"; do
            [ -f "$_gr_f" ] && awk '$1 == "go" { print $2; exit }' "$_gr_f"
        done
    done | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1
}

# go_found_version: the Go the harness found: the resolved toolchain, else the
# installed Go ("local", no switching), else "none".
go_found_version() {
    if [ -n "$go_toolchain" ] && [ "$go_toolchain" != local ]; then
        echo "$go_toolchain"
    elif command -v go >/dev/null 2>&1; then
        _gf=$(cd "$repo_root" && GOFLAGS='' GOTOOLCHAIN=local GOPROXY=off go env GOVERSION 2>/dev/null | head -n 1)
        echo "${_gf:-unknown}"
    else
        echo "no go in PATH"
    fi
}

# go_fail_line <detail>: the one line printed when the Go checks cannot run.
# It names the Go the tasks need and the Go that was found, then go's own
# words (the cause can be something else than the version, e.g. GOSUMDB=off or
# an uncached toolchain, and go says so).
go_fail_line() {
    echo "$prog: the Go checks cannot run: the tasks need go >= $(go_required_version), found $(go_found_version) — $1" >&2
}

# go_skip_note <why>: under --no-preflight a failed resolve falls back to the
# "go" on PATH. That is a test-only mode, but the cause must not stay hidden.
go_skip_note() {
    echo "$prog: warning: --no-preflight: no Go toolchain was resolved ($1); the checks use the go on PATH" >&2
}

# resolve_go: fill go_toolchain, go_root and the cache locations, or print one
# line and return 1. go_root is where the resolved toolchain lives on disk
# ("go env GOROOT" of the caller's environment): every Go command of a check,
# of a task setup and of the preflight runs that toolchain's own bin/go, so none
# of them looks "go" up again by name or through HOME. --no-preflight (test
# only, read here and in preflight_go) lets a failed resolve fall back to
# "local" so the self-test can drive a check through a broken go.
resolve_go() {
    go_root=""
    _rg_need=0
    for _rg_t in $tasks; do
        if [ -f "$tasks_dir/$_rg_t/repo/go.mod" ] || [ -f "$tasks_dir/$_rg_t/gen/go.mod" ]; then
            _rg_need=1
        fi
    done
    [ "$_rg_need" -eq 1 ] || return 0
    if ! command -v go >/dev/null 2>&1; then
        [ "$skip_preflight" -ne 1 ] || { go_skip_note "go is not installed"; go_toolchain=local; return 0; }
        go_fail_line "go is not installed (see bench/README.md)"
        return 1
    fi
    _rg_err=$(mktemp "${TMPDIR:-/tmp}/bench-resolve.XXXXXX") || return 1
    # GOPROXY=off: resolving must not download either. GOFLAGS= : the caller's
    # flags (-mod=..., -modfile=...) must not steer which toolchain is found.
    if ! _rg_v=$(cd "$repo_root" && GOFLAGS='' GOPROXY=off go env GOVERSION 2>"$_rg_err"); then
        _rg_msg=$(head -n 1 "$_rg_err")
        rm -f "$_rg_err"
        [ "$skip_preflight" -ne 1 ] || { go_skip_note "$_rg_msg"; go_toolchain=local; return 0; }
        go_fail_line "$_rg_msg"
        return 1
    fi
    rm -f "$_rg_err"
    # "go1.26.11" (possibly followed by an experiment list); a development
    # build cannot be pinned by name, so it stays on "local" (no go_root).
    _rg_v=${_rg_v%% *}
    case "$_rg_v" in
        go[0-9]*) go_toolchain="$_rg_v" ;;
        *) go_toolchain="local" ;;
    esac
    if [ "$go_toolchain" != local ]; then
        # The toolchain's own go, run without GOROOT and without switching,
        # must report the version that was just resolved: a caller-exported
        # GOROOT, a wrapper or a shim would otherwise pair this version label
        # with another tree.
        _rg_root=$(cd "$repo_root" && GOFLAGS='' GOPROXY=off go env GOROOT 2>/dev/null) || _rg_root=""
        _rg_rv=""
        if [ -n "$_rg_root" ] && [ -x "$_rg_root/bin/go" ]; then
            _rg_rv=$(cd "$repo_root" && env -u GOROOT GOFLAGS= GOENV=off GOPROXY=off GOTOOLCHAIN=local "$_rg_root/bin/go" env GOVERSION 2>/dev/null | head -n 1) || _rg_rv=""
        fi
        _rg_rv=${_rg_rv%% *}
        if [ "$_rg_rv" != "$go_toolchain" ]; then
            _rg_msg="the toolchain root '${_rg_root:-unknown}' does not hold a go that reports $go_toolchain (it reports '${_rg_rv:-nothing}')"
            [ "$skip_preflight" -ne 1 ] || { go_skip_note "$_rg_msg"; go_toolchain=local; return 0; }
            go_fail_line "$_rg_msg"
            return 1
        fi
        go_root="$_rg_root"
    fi
    go_modcache=$(cd "$repo_root" && GOFLAGS='' GOPROXY=off go env GOMODCACHE 2>/dev/null) || go_modcache=""
    go_cache=$(cd "$repo_root" && GOFLAGS='' GOPROXY=off go env GOCACHE 2>/dev/null) || go_cache=""
    go_path=$(cd "$repo_root" && GOFLAGS='' GOPROXY=off go env GOPATH 2>/dev/null) || go_path=""
}

# with_go_env <command>...: run a check or setup hook with the resolved Go
# settings in its environment (and nowhere else: the agent never sees them),
# under timeout (check_timeout, kill_grace; status 124/137 on a hit). Runs in a
# subshell.
with_go_env() {
    (
        unset BENCH_PREFLIGHT BENCH_GOTOOLCHAIN BENCH_GOROOT BENCH_GOMODCACHE BENCH_GOCACHE BENCH_GOPATH BENCH_GO_TEST_TIMEOUT
        # "go test" gets its own -timeout, below the outer bound, so a hanging
        # test binary ends as a test failure (decided by gocheck_blame) and
        # not as a timed-out check (an error that stops the bench).
        _wg_t=$((check_timeout * 2 / 3))
        [ "$_wg_t" -ge 1 ] || _wg_t=1
        BENCH_GO_TEST_TIMEOUT="$_wg_t"; export BENCH_GO_TEST_TIMEOUT
        # The binary time limit of add-flag follows the harness's kill grace.
        BENCH_KILL_GRACE="$kill_grace"; export BENCH_KILL_GRACE
        if [ -n "$go_toolchain" ]; then
            BENCH_GOTOOLCHAIN="$go_toolchain"; export BENCH_GOTOOLCHAIN
            [ -z "$go_root" ] || { BENCH_GOROOT="$go_root"; export BENCH_GOROOT; }
            [ -z "$go_modcache" ] || { BENCH_GOMODCACHE="$go_modcache"; export BENCH_GOMODCACHE; }
            [ -z "$go_cache" ] || { BENCH_GOCACHE="$go_cache"; export BENCH_GOCACHE; }
            [ -z "$go_path" ] || { BENCH_GOPATH="$go_path"; export BENCH_GOPATH; }
        fi
        timeout -k "$kill_grace" "$check_timeout" "$@"
    )
}

# check_result_for_rc <status>: the result class of a check's exit status:
# 0 pass, 1 fail (the check ran and judged the agent's work), anything else
# error (the check could not judge: bench/lib/gocheck.sh uses 99; 124/137 a
# timeout; 126/127 a missing interpreter; ...).
check_result_for_rc() {
    case "$1" in
        0) echo pass ;;
        1) echo fail ;;
        *) echo error ;;
    esac
}

# bench_prepare_fixture <task dir> <workspace> <private key dir> <setup log>.
bench_prepare_fixture() (
    cp -R "$1/repo/." "$2/" || return 1
    if [ -x "$1/setup.sh" ]; then
        if ! (cd "$2" && WAKIL_BENCH_KEY_DIR="$3" with_go_env "$1/setup.sh") >"$4" 2>&1 9>&-; then
            printf '%s: setup.sh of %s failed:\n' "$prog" "${1##*/}" >&2
            cat "$4" >&2
            return 1
        fi
        rm -f "$4" || return 1
    fi
    # Never leave an answer key in the model's workspace.
    rm -f "$2/answer-key.json"
)

bench_check_fixture() (
    cd "$2" && with_go_env "$1/check.sh"
)
