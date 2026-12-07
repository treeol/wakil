#!/bin/sh
# ab-roles.sh — A/B harness for the model roles (0.8.24, Block 4).
#
# Runs headless Wakil sessions (wakil run --auto) over bench/tasks/ in
# four arms — main, reader, writer, reader+writer — reversing the order
# on alternate repeats. Compares per-role cost, pass rate, and tool metrics.
#
# Usage:
#   scripts/ab-roles.sh --budget <USD> [--main-model M] [--reader-model M] [--writer-model M]
#                       [--reader-endpoint NAME] [--writer-endpoint NAME]
#                       [--repeats N] [--tasks a,b,...] [--arm main|reader|writer|reader+writer]
#                       [--timeout SECONDS] [--wakil PATH] [--out DIR]
#                       [--allow-external] [--smoke] [--self-test]
#
# --budget is REQUIRED (no default): a run that would breach it is never
# started. Spent is the sum of REAL recorded costs only (a run with no
# cost data adds 0, never the remaining budget). --smoke: both reader
# fixtures and the writer fixture, one repeat across all four arms.
# --allow-external: explicit opt-in to forwarding --allow-external to
# `wakil run` (named non-default role endpoints require it; see the
# preflight gate below). Never forwarded without it.
# --self-test: the whole script against
# a fake wakil binary (no keys, no models).
#
# The per-run config preserves endpoint configuration and pricing, and
# pins stock hisn and signing off. Child processes start with a clean
# environment plus credential variables for the endpoints used by that arm.
# See docs/roles-reader.md for credential sources and precedence.
# The harness never acknowledges a risk or writes an approval store.
#
# Exit 0 when the harness itself worked, whatever the arm results.
set -eu

prog="${prog:="${0##*/}"}"

usage() {
    cat <<USAGE
usage: $prog --budget <USD> [--main-model M] [--reader-model M] [--writer-model M]
             [--reader-endpoint NAME] [--writer-endpoint NAME]
             [--repeats N] [--tasks a,b,...] [--arm main|reader|writer|reader+writer]
             [--timeout SECONDS] [--wakil PATH] [--out DIR]
             [--allow-external] [--smoke] [--self-test]
USAGE
    exit 2
}

# External programs this script calls (shell builtins not listed). The
# self-test's fake-wakil PATH is built from this list (tool_dir pattern).
harness_tools="awk basename cat chmod cp date dirname env find git grep head jq ls mkdir mktemp mv python3 rm sed sh sort tail timeout tr wc"

# Checked before anything else, with shell builtins only (command -v).
missing_tools=""
for _t in $harness_tools; do
    command -v "$_t" >/dev/null 2>&1 || missing_tools="$missing_tools $_t"
done
if [ -n "$missing_tools" ]; then
    echo "$prog: required tool(s) not found:$missing_tools" >&2
    exit 1
fi
unset _t

# --- argument parsing -------------------------------------------------
budget_usd=""
main_model=""
reader_model=""
writer_model=""
reader_endpoint=""
writer_endpoint=""
ARM_ORDER="main reader writer reader+writer"
repeats=3
tasks_list=""
arm_filter=""
timeout_sec=600
wakil_bin="wakil"
out_dir=""
allow_external=0
smoke=0
self_test=0
reader_threshold=0
reader_timeout_s=30
reader_max_calls=8

while [ $# -gt 0 ]; do
    case "$1" in
        --budget) shift; [ $# -gt 0 ] || usage; budget_usd="$1" ;;
        --main-model) shift; [ $# -gt 0 ] || usage; main_model="$1" ;;
        --reader-model) shift; [ $# -gt 0 ] || usage; reader_model="$1" ;;
        --writer-model) shift; [ $# -gt 0 ] || usage; writer_model="$1" ;;
        --reader-endpoint) shift; [ $# -gt 0 ] || usage; reader_endpoint="$1" ;;
        --writer-endpoint) shift; [ $# -gt 0 ] || usage; writer_endpoint="$1" ;;
        --reader-threshold) shift; [ $# -gt 0 ] || usage; reader_threshold="$1" ;;
        --reader-timeout) shift; [ $# -gt 0 ] || usage; reader_timeout_s="$1" ;;
        --repeats) shift; [ $# -gt 0 ] || usage; repeats="$1" ;;
        --tasks) shift; [ $# -gt 0 ] || usage; tasks_list="$1" ;;
        --arm) shift; [ $# -gt 0 ] || usage; arm_filter="$1" ;;
        --timeout) shift; [ $# -gt 0 ] || usage; timeout_sec="$1" ;;
        --wakil) shift; [ $# -gt 0 ] || usage; wakil_bin="$1" ;;
        --out) shift; [ $# -gt 0 ] || usage; out_dir="$1" ;;
        --allow-external) allow_external=1 ;;
        --smoke) smoke=1 ;;
        --self-test) self_test=1 ;;
        --arm=*) arm_filter=${1#--arm=} ;;
        *) echo "$prog: unknown argument: $1" >&2; usage ;;
    esac
    shift
done

case "$arm_filter" in
    ""|main|reader|writer|reader+writer) ;;
    *) echo "$prog: --arm must be main|reader|writer|reader+writer" >&2; exit 2 ;;
esac

if [ "$self_test" -eq 1 ]; then
    # --self-test never needs a budget or models: it builds a fake wakil
    # binary and exercises the script's shapes (exit codes, result-json,
    # summary generation) without real credentials or model calls.
    if [ -n "$budget_usd" ]; then
        echo "$prog: --self-test does not need --budget (fake wakil: no spend)" >&2
        budget_usd=""
    fi
else
    if [ -z "$budget_usd" ]; then
        echo "$prog: --budget <USD> is required (no default; a runaway run must not blow the A/B budget)" >&2
        usage
    fi
fi

# Numeric validation (POSIX-safe integer checks via case patterns).
case "$repeats" in ''|*[!0-9]*) echo "$prog: --repeats must be a positive integer, got '$repeats'" >&2; exit 2 ;; esac
case "$timeout_sec" in ''|*[!0-9]*) echo "$prog: --timeout must be a positive integer, got '$timeout_sec'" >&2; exit 2 ;; esac
case "$reader_threshold" in ''|*[!0-9]*) echo "$prog: --reader-threshold must be a nonnegative integer (0 = product default), got '$reader_threshold'" >&2; exit 2 ;; esac
case "$reader_timeout_s" in ''|*[!0-9]*) echo "$prog: --reader-timeout must be a positive integer, got '$reader_timeout_s'" >&2; exit 2 ;; esac
if [ "$repeats" -le 0 ] || [ "$timeout_sec" -le 0 ] || [ "$reader_threshold" -lt 0 ] || [ "$reader_timeout_s" -le 0 ]; then
    echo "$prog: --repeats/--timeout/--reader-timeout must be positive" >&2; exit 2
fi
if [ "$self_test" -eq 0 ]; then
    case "$budget_usd" in ''|*[!0-9.]*|.|..*.*) echo "$prog: --budget must be a positive number, got '$budget_usd'" >&2; exit 2 ;; esac
fi

# Repo root: the dir containing bench/tasks/ (this script lives in scripts/).
AB_REPO_ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
AB_TASKS_DIR="$AB_REPO_ROOT/bench/tasks"
if [ ! -d "$AB_TASKS_DIR" ]; then
    echo "$prog: cannot find bench/tasks/ under $AB_REPO_ROOT" >&2
    exit 1
fi

# Tasks: explicit --tasks list, or every dir in bench/tasks/ (sorted).
if [ -n "$tasks_list" ]; then
    # Comma-separated → newline-separated, validated against the dir.
    AB_TASKS=$(printf '%s' "$tasks_list" | tr ',' '\n')
else
    AB_TASKS=$(cd "$AB_TASKS_DIR" && find . -mindepth 1 -maxdepth 1 -type d | sed 's|^\./||' | sort)
fi
if [ -z "$AB_TASKS" ]; then
    echo "$prog: no tasks selected" >&2; exit 2
fi
for _t in $AB_TASKS; do
    if [ ! -f "$AB_TASKS_DIR/$_t/task.txt" ] || [ ! -f "$AB_TASKS_DIR/$_t/check.sh" ]; then
        echo "$prog: task '$_t' missing task.txt or check.sh in $AB_TASKS_DIR/$_t" >&2
        exit 2
    fi
done
unset _t

SMOKE_TASKS="reader-smoke reader-file-smoke"
if [ "$smoke" -eq 1 ]; then
    AB_TASKS="$SMOKE_TASKS writer-smoke"
    repeats=1
fi

# Use the same pinned toolchain and hook limits as bench.sh.
repo_root=$AB_REPO_ROOT
tasks_dir=$AB_TASKS_DIR
tasks=$AB_TASKS
skip_preflight=0
check_timeout=${BENCH_CHECK_TIMEOUT:-900}
kill_grace=${BENCH_KILL_GRACE:-10}
for _limit in "$check_timeout" "$kill_grace"; do
    case "$_limit" in ''|*[!0-9]*) echo "$prog: invalid bench hook timeout" >&2; exit 2 ;; esac
    [ "$_limit" -gt 0 ] || { echo "$prog: bench hook timeout must be positive" >&2; exit 2; }
done
if [ "$self_test" -eq 1 ]; then tasks="add-flag $SMOKE_TASKS writer-smoke"; fi
# shellcheck source=bench/lib/task-hooks.sh
. "$repo_root/bench/lib/task-hooks.sh"
resolve_go || exit 1

if [ -z "$out_dir" ]; then
    out_dir="results/ab-$(date +%Y%m%d-%H%M%S)"
fi
mkdir -p "$out_dir" || { echo "$prog: cannot create output dir $out_dir" >&2; exit 1; }
AB_RUNS_JSONL="$out_dir/runs.jsonl"
: > "$AB_RUNS_JSONL"

# --- budget accounting (awk, never float in shell) --------------------
# Spent is accumulated from each run's REAL recorded cost only. A run
# with no cost data adds 0 — never the remaining budget. awk does the
# arithmetic.
spent_file=$(mktemp "${TMPDIR:-/tmp}/wakil-ab-spent.XXXXXX") || exit 1
printf '0\n' > "$spent_file"
# Consecutive launch-failure counter (abort after 2).
launch_fail_file="$spent_file.launchfails"
printf '0\n' > "$launch_fail_file"
trap 'rm -f "$spent_file" "$launch_fail_file"' EXIT

spent_now() { cat "$spent_file"; }

add_spent() {
    # add_spent <usd> — sum of REAL recorded costs only. A run with no
    # cost data never charges the remaining budget.
    _usd="$1"; _spent=$(cat "$spent_file")
    printf '%s\n' "$(awk -v a="$_spent" -v b="$_usd" 'BEGIN { printf "%.6f", a + b }')" > "$spent_file"
}
budget_left() {
    awk -v b="$budget_usd" -v s="$(spent_now)" 'BEGIN { left = b - s; if (left < 0) left = 0; printf "%.6f", left }'
}
budget_spent_enough() {
    # True when spent >= budget: stop STARTING new runs.
    awk -v b="$budget_usd" -v s="$(spent_now)" 'BEGIN { exit !(s >= b) }'
}
# launch_fail_count / bump_launch_fail / reset_launch_fail manage the
# two-consecutive-launch-failure abort.
launch_fail_count() { cat "$launch_fail_file"; }
bump_launch_fail() {
    _n=$(cat "$launch_fail_file")
    printf '%s\n' "$((_n + 1))" > "$launch_fail_file"
}
reset_launch_fail() { printf '0\n' > "$launch_fail_file"; }
# abort_after_launch_fails: true when the counter reached 2.
abort_after_launch_fails() {
    _n=$(cat "$launch_fail_file")
    [ "$_n" -ge 2 ]
}

# --- per-run config generation ---------------------------------------
# The per-run config is GENERATED off base_config (whitelist jq),
# written 0600 into a private temp dir, injected via WAKIL_CONFIG.
# launch_wakil resolves only the selected endpoint's credential variables.
AB_CFG_TMP=$(mktemp -d "${TMPDIR:-/tmp}/wakil-ab-cfg.XXXXXX") || exit 1
chmod 700 "$AB_CFG_TMP" 2>/dev/null || true

# Per-run log dir (under the out dir): every failed run leaves its
# stdout+stderr here, keys redacted, never the merged config.
AB_LOGS_DIR="$out_dir/logs"
mkdir -p "$AB_LOGS_DIR" || { echo "$prog: cannot create logs dir $AB_LOGS_DIR" >&2; exit 1; }

# redact_log <in> <out> — copy <in> to <out> with credential-shaped
# patterns masked (Bearer <token>, api_key values, Authorization
# headers, sk-… / sk-or-… keys). The log must never carry key material.
redact_log() {
    _in="$1"; _out="$2"
    sed -E \
        -e 's/(Bearer )[A-Za-z0-9._~+\/-]+/\1***/g' \
        -e 's/(Authorization:[[:space:]]*)([^[:space:]]+.*)/\1***/g' \
        -e 's/(api_key[" ]*:[ ]*")[^"]+(")/\1***\2/g' \
        -e 's/sk-[A-Za-z0-9._~+\/-]{8,}/sk-***/g' \
        -e 's/sk-or-[A-Za-z0-9._~+\/-]{8,}/sk-or-***/g' \
        "$_in" > "$_out" 2>/dev/null
}
trap 'rm -f "$spent_file"; rm -rf "$AB_CFG_TMP"' EXIT

# resolve_user_cfg: the user's real config path (WAKIL_CONFIG, else the
# XDG default, else the legacy default). The path is READ once at boot
# (never copied, never written); every run's config is a whitelist jq
# projection of it (base_config).
resolve_user_cfg() {
    if [ -n "${WAKIL_CONFIG:-}" ]; then printf '%s' "$WAKIL_CONFIG"; return 0; fi
    if [ -n "${XDG_CONFIG_HOME:-}" ]; then printf '%s' "$XDG_CONFIG_HOME/wakil/config.json"; return 0; fi
    printf '%s' "$HOME/.config/wakil/config.json"
}

# base_config <user-config> — a jq WHITELIST over the user's JSON.
# Whitelisted (reads, never a copy of the file):
#   endpoints, default_endpoint — the endpoint is unavailable otherwise;
#       models on it come from --main-model, keys from the env via
#       api_key_env (the script refuses to emit any inline api_key).
#   costs, external_backends — the pricing table, so per-role costs price.
# Hermetic pins (never inherited, never whatever the user has):
#   ssh_signing: "off" — A/B runs never sign commits; both backends
#       (hisn shell-out and docker) then carry no signing setup and no
#       "signing"-risk surface for hisn to demand an ack for.
#   sandbox.backend: "hisn" — stock generated profile, no overrides.
# Nothing else crosses: no sandbox.* (backend/hostworkdir/rootfs/env),
# no exec_mode, no image/docker_*, no hisn.* (ssh_agent, git_identity_*,
# kvr_*), no mashura/oracle/mcp/searxng/browser/lsp blocks. bench.sh
# strips the same isolation keys from its merged config (del(.mcp_servers,
# ...) at scripts/bench.sh:1020-1035) but keeps the user's sandbox — fine
# there: its work folders are fixed and the user's one approved
# .wakil/sandbox.json is preserved across refills (scripts/bench.sh:
# 688-746). Here every run gets a fresh workspace with no approval.
# Emit the base config only to the caller's private command substitution.
base_config() {
    _f="$1"
    if [ ! -f "$_f" ]; then
        printf 'ERROR: user config not found: %s\n' "$_f" >&2; return 1
    fi
    if grep -q '"api_key"[[:space:]]*:[[:space:]]*"[^"]\+"' "$_f"; then
        printf 'ERROR: %s carries an inline "api_key" credential. Move it to "api_key_env" + env (wakil init --key-env) and re-run — this harness never passes raw credentials through.\n' "$_f" >&2
        return 1
    fi
    jq '{endpoints: (.endpoints // {}), default_endpoint: (.default_endpoint // ""),
         costs: (.costs // {}), external_backends: (.external_backends // []),
         roles: {reader: (.roles.reader // {} | {model, endpoint, tools}),
                 writer: (.roles.writer // {} | {model, endpoint})},
         ssh_signing: "off", sandbox: {backend: "hisn"}}' "$_f" || return 1
}

require_hisn() {
    if ! jq -e '.sandbox == {backend: "hisn"} and .ssh_signing == "off"' "$1" >/dev/null 2>&1; then
        echo "$prog: refusing to run: generated config must use default hisn with signing off" >&2
        return 1
    fi
}

# Like env -i, launch with a new environment, not a filtered copy. Build it
# in-process so credential values never appear in the command arguments.
launch_wakil() {
    _launch_cfg=$1 _launch_work=$2 _launch_home=$3
    shift 3
    python3 -I - "$_launch_cfg" "$_launch_work" "$_launch_home" "$USER_CFG" "$PWD" "$@" <<'PY'
import json
import os
from pathlib import Path
import re
import subprocess
import sys

cfg, work, home, source, cwd, *command = sys.argv[1:]
with open(cfg, encoding="utf-8") as f:
    config = json.load(f)
endpoints = config["endpoints"]
active = config["default_endpoint"]
selected = {active}
selected.update(role["endpoint"] for role in config["roles"].values() if role.get("endpoint"))
selected_endpoints = [endpoints[name] for name in sorted(selected)]
names = set()
for endpoint in selected_endpoints:
    if endpoint.get("auth_header"):
        continue
    requested = endpoint.get("api_key_env") or ""
    if not requested:
        if endpoint is endpoints[active]:
            names.update({"ILM_API_KEY", "WAKIL_API_KEY"})
        continue
    # A configurable name must not double as a process, sandbox, or tool setting.
    if (requested not in {"WAKIL_API_KEY", "ILM_API_KEY"}
            and (not re.fullmatch(r"[A-Za-z][A-Za-z0-9_]*_(?:API_KEY|KEY|TOKEN|SECRET)", requested)
                 or requested.startswith(("WAKIL_", "ILM_", "LD_", "DYLD_", "PYTHON", "GIT_", "HISN_", "BASH_")))):
        sys.exit("unsupported endpoint api_key_env name; use a credential-specific variable")
    names.add(requested)

# Wakil itself reads the process environment, not .env. Parse assignments
# without sourcing or expansion. Earlier sources win, including an empty
# value explicitly exported by the caller.
credentials = {name: os.environ[name] for name in names if name in os.environ}
for path in dict.fromkeys((Path(source).resolve().parent / ".env", Path(cwd) / ".env")):
    if names <= credentials.keys():
        break
    try:
        with path.open(encoding="utf-8") as f:
            for line in f:
                match = re.fullmatch(r"\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*", line)
                if not match or match[1] not in names or match[1] in credentials:
                    continue
                value = match[2]
                quoted = re.fullmatch(r"(['\"])(.*?)\1(?:\s+#.*)?", value)
                if quoted:
                    value = quoted[2]
                elif value.startswith(("'", '"')):
                    sys.exit("invalid quoting in a required dotenv assignment")
                else:
                    value = re.split(r"\s+#", value, maxsplit=1)[0]
                credentials[match[1]] = value
    except FileNotFoundError:
        pass
    except (OSError, UnicodeError):
        sys.exit("could not read a dotenv credential source")

# Named role routes otherwise fall back to Config.APIKey when their own
# credential is missing. Do not send a global main credential to them.
if any(credentials.get(name, "").strip() for name in ("WAKIL_API_KEY", "ILM_API_KEY")):
    for name in selected - {active}:
        endpoint = endpoints[name]
        if not endpoint.get("auth_header") and not credentials.get(endpoint.get("api_key_env"), "").strip():
            sys.exit("distinct role endpoint cannot inherit the main credential; configure its own credential")

child_env = {
    "PATH": os.environ["PATH"], "HOME": home, "WAKIL_CONFIG": cfg,
    "WAKIL_HOST_WORKDIR": work, "WAKIL_SANDBOX_BACKEND": "hisn",
    "WAKIL_SKILLS_DB": home + "/skills.db", "WAKIL_SESSIONS_DIR": home + "/sessions",
    "WAKIL_REPO_STATE_DIR": home + "/repo-state",
}
# hisn needs its runtime dir and state home to START a session; stripping
# them (the old env -i shape) made every tool-using run fail with
# "sandbox session could not be started".
for _xdg in ("XDG_RUNTIME_DIR", "XDG_STATE_HOME"):
    if os.environ.get(_xdg):
        child_env[_xdg] = os.environ[_xdg]
child_env.update(credentials)
# Buffer only partial lines; redact literal known values before stdout or
# stderr reaches the shell's log file. Keep credential bytes out of argv.
secrets = {value.encode() for value in credentials.values() if value}
for endpoint in selected_endpoints:
    header = endpoint.get("auth_header") or ""
    if header:
        secrets.add(header.encode())
        parts = header.split(None, 1)
        if len(parts) == 2:
            secrets.add(parts[1].encode())
redact = re.compile(b"|".join(re.escape(s) for s in sorted(secrets, key=len, reverse=True))) if secrets else None
with subprocess.Popen(command, env=child_env, stdin=subprocess.DEVNULL,
                      stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as child:
    for line in child.stdout:
        sys.stdout.buffer.write(redact.sub(b"***", line) if redact else line)
    rc = child.wait()
sys.exit(rc if rc >= 0 else 128 - rc)
PY
}

# Generate a private config from the whitelist; role overrides apply only
# to arms that enable the role. Reject missing models or endpoint names.
generate_config() (
    umask 077
    _path="$1"; _arm="$2"; _base_json="$3"
    printf '%s' "$_base_json" | jq \
        --arg arm "$_arm" --arg main "$main_model" \
        --arg reader "$reader_model" --arg reader_ep "$reader_endpoint" \
        --arg writer "$writer_model" --arg writer_ep "$writer_endpoint" \
        --argjson thr "$reader_threshold" --argjson tmo "$reader_timeout_s" --argjson cap "$reader_max_calls" '
        def override($v): if $v != "" then $v else . // "" end;
        def role($name; $model; $endpoint):
            if $arm | contains($name) then
                .model |= override($model)
                | .endpoint |= (override($endpoint) | if . == "inherit" then "" else . end)
                | if (.model | test("\\S")) then . else error($name + " arm needs a model") end
            else .model = "" | del(.endpoint) end;
        if .default_endpoint == "" and (.endpoints | length) == 1 then
            .default_endpoint = (.endpoints | keys[0])
        else . end
        | if .endpoints[.default_endpoint] == null then error("configure a named default endpoint") else . end
        | if $main != "" then .endpoints[.default_endpoint].model = $main else . end
        | .roles.reader |= (role("reader"; $reader; $reader_ep)
            + {threshold_tokens:$thr, timeout_seconds:$tmo, max_calls_per_turn:$cap}
            | if .tools == null then del(.tools) else . end)
        | .roles.writer |= role("writer"; $writer; $writer_ep)
        | . as $cfg
        | ([.default_endpoint, .roles.reader.endpoint, .roles.writer.endpoint] | map(select(. != null and . != "")) | unique) as $used
        | if any($used[]; $cfg.endpoints[.] == null) then error("unknown role endpoint") else . end
        | .endpoints |= with_entries(select(.key as $name | $used | index($name)))
    ' > "$_path"
)


resolve_reader_threshold() {
    [ "$reader_threshold" = 0 ] || return 0
    reader_threshold=$("$wakil_bin" config reader-threshold 2>/dev/null) || reader_threshold=""
    case "$reader_threshold" in
        ''|*[!0-9]*|0) echo "$prog: cannot read product reader threshold; build this branch and pass --wakil" >&2; return 1 ;;
    esac
}

# --- named-endpoint external opt-in ------------------------------------
# A named role endpoint other than the default endpoint requires egress
# consent in the product (headless: --allow-external). The harness refuses
# to start any selected arm whose effective roles use such an endpoint
# unless the user opted in with --allow-external. "Effective" mirrors the
# product: a role endpoint that is empty or equal to the default is the
# main target (no consent); any other name is external, even when it
# happens to alias the same URL as the default.
#
# named_external_roles <generated-config> — lists reader/writer (one per
# line) whose effective endpoint is a distinct named endpoint. Reads only
# the generated (whitelist) config, never the user config or credentials.
named_external_roles() {
    jq -r '
        .default_endpoint as $default
        | [ ["reader", (.roles.reader.endpoint // "")],
            ["writer", (.roles.writer.endpoint // "")] ]
        | .[] | select(.[1] != "" and .[1] != $default) | .[0]
    ' "$1"
}

# preflight_external <generated-config> <arm> — fail the run (no model
# work) when the arm's effective roles use a distinct named endpoint
# without --allow-external. Returns 1 with a clear diagnostic.
preflight_external() {
    [ "$allow_external" -eq 1 ] && return 0
    _ext_roles=$(named_external_roles "$1") || return 1
    if [ -n "$_ext_roles" ]; then
        echo "$prog: preflight: arm $2 uses named non-default role endpoint(s) ($(printf '%s' "$_ext_roles" | tr '\n' ' ')) which require --allow-external; re-run with --allow-external to opt in (no model work was started)" >&2
        return 1
    fi
}

# --- fresh workspace --------------------------------------------------
# Each run gets its own mktemp -d, populated bench-style: cp -R repo/,
# then setup.sh if present with a per-run key dir (never copy solution/).
# Initialize a repo for git tools without signing or creating a commit.
AB_WORK_TMP=$(mktemp -d "${TMPDIR:-/tmp}/wakil-ab-work.XXXXXX") || exit 1
trap 'rm -f "$spent_file"; rm -rf "$AB_CFG_TMP"; rm -rf "$AB_WORK_TMP"' EXIT

prep_workspace() (
    mkdir -p "$2" || return 1
    _ab_keys=""
    if [ -x "$AB_TASKS_DIR/$1/setup.sh" ]; then
        _ab_keys=$(mktemp -d "$AB_WORK_TMP/hook.XXXXXX") || return 1
        trap 'rm -rf "$_ab_keys"' EXIT
    fi
    bench_prepare_fixture "$AB_TASKS_DIR/$1" "$2" "$_ab_keys" "$2/.ab-setup.log" || return 1
    (cd "$2" && env -i PATH="$PATH" HOME="$AB_CFG_TMP" git init -q --template=) 2>/dev/null
)

# --- run one (task, arm, repeat) ---------------------------------------
# The runner is awake on the user's config: resolve once at script start
# (after --self-test) and project it through base_config once into
# AB_BASE_JSON; run_one never reads the user config itself.
USER_CFG=""
AB_BASE_JSON=""

run_one() {
    _task="$1"; _arm="$2"; _repeat="$3"
    if budget_spent_enough; then
        return 0 # no new runs once spent >= budget
    fi
    # After 2 consecutive launch failures: abort instead of burning arms.
    if abort_after_launch_fails; then
        echo "$prog: aborting — 2 consecutive launch failures (see $AB_LOGS_DIR/)" >&2
        return 1
    fi
    _work="$AB_WORK_TMP/${_task}-${_arm}-${_repeat}"
    rm -rf "$_work"
    if ! prep_workspace "$_task" "$_work"; then
        echo "$prog: prep failed for $_task ($_arm, repeat $_repeat) — recording harness error" >&2
        # Recorded as a harness error line (never a fake pass/fail).
        printf '{"task":"%s","arm":"%s","repeat":%s,"models":{"main":"%s","reader":"%s"},"pass":false,"cost_by_role":{},"tokens_by_role":{},"reader_calls":0,"reader_fallbacks":0,"read_raw_calls":0,"wall_seconds":0,"exit":"prep_failed"}\n' \
            "$_task" "$_arm" "$_repeat" "$main_model" "$reader_model" >> "$AB_RUNS_JSONL"
        return 1
    fi
    _cfg="$AB_CFG_TMP/${_task}-${_arm}-${_repeat}.json"
    generate_config "$_cfg" "$_arm" "$AB_BASE_JSON" || return 1
    require_hisn "$_cfg" || return 1
    # Named non-default role endpoints need --allow-external; refuse the
    # run before any model work when the user did not opt in.
    preflight_external "$_cfg" "$_arm" || return 1
    # Keep only the non-secret role settings actually passed to this run.
    _main=$(jq -er '.endpoints[.default_endpoint].model // "ilm"' "$_cfg") || return 1
    _roles=$(jq -ce '.roles | {reader: (.reader | {model, endpoint, threshold_tokens, timeout_seconds, max_calls_per_turn, tools}), writer: (.writer | {model, endpoint})}' "$_cfg") || return 1
    _smoke_bytes=0
    case "$_task" in
    reader-smoke|reader-file-smoke)
        _smoke_bytes=$(wc -c < "$_work/evidence.txt") || return 1
        _smoke_bytes=$((_smoke_bytes + 0))
        _threshold=$(printf '%s\n' "$_roles" | jq -r '.reader.threshold_tokens') || return 1
        if [ "$(((_smoke_bytes + 3) / 4))" -le "$_threshold" ] || [ "$_smoke_bytes" -gt 131072 ]; then
            echo "$prog: smoke payload ($_smoke_bytes bytes) is not above the reader threshold ($_threshold tokens) within the 128 KiB input limit" >&2
            return 1
        fi
    ;;
    esac
    _task_text=$(cat "$AB_TASKS_DIR/$_task/task.txt")
    _result_json="$_work/.ab-result.json"
    _start=$(date +%s)
    _remaining=$(budget_left)
    # Per-run budget: the run gets --budget <remaining> so one runaway
    # run cannot blow the A/B budget. --model is NOT passed to
    # `wakil run`: RunHeadless's parseRunArgs has no --model case
    # (cmd/wakil/run.go:73-217); unknown flags are rejected with
    # ExitError (3). The main model is already in the generated config
    # (generate_config rewrites the default endpoint's model from
    # --main-model into the base projection) and the per-arm reader
    # and writer models ride in roles.reader.model and roles.writer.model. stdin /dev/null,
    # timeout-capped. Task text is the FINAL ARG, never stdin.
    # The child gets a clean environment and only this arm's endpoint
    # credential variables. Its config and environment both pin hisn.
    # --allow-external is forwarded only with the user's --allow-external
    # opt-in (preflight_external already proved the effective named
    # endpoints need it; otherwise it is never passed). The flag is a
    # single quoted argv element, never word-split from a variable.
    # Per-run private HOME under AB_CFG_TMP (not inside the workspace, so
    # it does not show up in git status, the repo map, or the judge's
    # file listing). Each run gets its own sessions, repo-state, and
    # skills DB (F5). Before v0.8.27 runs shared a single HOME.
    _run_home="$AB_CFG_TMP/home-${_task}-${_arm}-${_repeat}"
    mkdir -p "$_run_home" || return 1
    _run_rc=0
    if [ "$allow_external" -eq 1 ]; then
        launch_wakil "$_cfg" "$_work" "$_run_home" \
            timeout -k 10 "$timeout_sec" "$wakil_bin" run --auto --allow-destructive --allow-external --no-memory --no-oracle \
            --result-json "$_result_json" --budget "$_remaining" \
            "$_task_text" >"$_work/.ab-run.out" 2>&1 || _run_rc=$?
    else
        launch_wakil "$_cfg" "$_work" "$_run_home" \
            timeout -k 10 "$timeout_sec" "$wakil_bin" run --auto --allow-destructive --no-memory --no-oracle \
            --result-json "$_result_json" --budget "$_remaining" \
            "$_task_text" >"$_work/.ab-run.out" 2>&1 || _run_rc=$?
    fi
    _wall=$(($(date +%s) - _start))

    # --- classify the run -------------------------------------------
    # wakil run ALWAYS writes the --result-json summary, including on the
    # bootstrap-failure path (RunHeadlessApp writes it at dispatch return,
    # internal/wiring/headless.go:409-417 — a bootstrap error still
    # leaves a result file). So a missing result file means the binary
    # never even reached dispatch (bad flags, bad config, wrong binary)
    # or the write itself failed: a failure, never ok. A NONZERO exit is
    # a failure whatever the result file says (a run that wrote a
    # result-json and exited 3 still FAILED); exit 0 without a result
    # file is no_result (failed). A timeout-killed run (exit 124, long
    # wall) is timeout_no_result. The two-line abort counts
    # launch_failed (a run that died before the conversation started).
    # Failed runs leave their stdout+stderr under
    # logs/<task>-<arm>-<repeat>.log (keys redacted); the terminal
    # reports the run FAILED with its executor error line, never the
    # startup notices.
    #
    # This script NEVER acknowledges a sandbox risk, never runs
    # `wakil sandbox trust`, never writes an approval store: a run that
    # hits an unacknowledged risk arrives here as a nonzero exit (the
    # child executor error) and is classified launch_failed with its
    # reason, and two in a row abort the harness. The generated config
    # carries no risk-bearing keys in the first place (see base_config),
    # so the refusal should be unreachable — if it fires, the generated
    # config is not hermetic and the run must fail loudly, not be
    # papered over with an ack.
    _class="ok"
    _failed=0
    if [ "$_run_rc" -eq 124 ] || [ "$_run_rc" -eq 137 ]; then
        _class="timeout_no_result"
    elif [ "$_run_rc" -ne 0 ]; then
        if [ ! -f "$_result_json" ] || grep -q 'executor error:' "$_work/.ab-run.out"; then
            _class="launch_failed"
        else
            _class="run_failed"
        fi
    elif [ ! -f "$_result_json" ]; then
        _class="no_result"
    fi
    _have_result=0
    if [ -f "$_result_json" ]; then
        _have_result=1
    fi
    # A budget stop is the most specific diagnosis: the result JSON's
    # budget_exhausted (RunHeadless writes it from --budget) overrides
    # run_failed (the exit code for a budget stop is 5). A run far below
    # its cap never sets it, so it can never be misclassified.
    if [ "$_have_result" -eq 1 ] && [ "$_class" != timeout_no_result ]; then
        if [ "$(jq -r '.budget_exhausted // false' "$_result_json" 2>/dev/null)" = "true" ]; then
            _class="budget_stopped"
        fi
    fi
    if [ "$_class" != ok ]; then _failed=1; fi
    # Cost: sum of REAL recorded costs only. A run with no result file,
    # or a result-json without .cost_usd, adds 0 — never the remaining
    # budget.
    _cost=0
    if [ "$_have_result" -eq 1 ]; then
        _c=$(jq -r '.cost_usd // empty' "$_result_json" 2>/dev/null) || _c=""
        if [ -n "$_c" ]; then
            _cost="$_c"
        fi
    fi
    add_spent "$_cost"

    # Every run leaves its (redacted) stdout+stderr under logs/ for
    # diagnosis — not only failures: a silent pass with reader_calls 0
    # (the 2026-12-05 live run) is undiagnosable without it.
    _logdest="$AB_LOGS_DIR/${_task}-${_arm}-${_repeat}.log"
    redact_log "$_work/.ab-run.out" "$_logdest" || return 1
    printf 'exit=%s wall=%ss class=%s\n' "$_run_rc" "$_wall" "$_class" >> "$_logdest"

    # Failed runs: print FAILED + the executor error line (never the startup notices).
    if [ "$_failed" -eq 1 ]; then
        _errline=$(grep -m1 'executor error:' "$_logdest" || true)
        echo "$prog: run ${_task}/${_arm}/$_repeat FAILED (exit $_run_rc, ${_wall}s, class=$_class) — log: $_logdest" >&2
        if [ -n "$_errline" ]; then
            echo "  $_errline" >&2
        else
            head -n 3 "$_logdest" >&2
        fi
    fi

    # Launch-failure bookkeeping: bump on launch_failed, reset otherwise.
    if [ "$_class" = "launch_failed" ]; then
        bump_launch_fail
    else
        reset_launch_fail
    fi

    # Pass/fail: check.sh in the fresh workspace (exit 0 = pass), but
    # only for a run that actually completed (exit 0 + result file).
    _pass=0
    _judge_error=0
    _reason="$_class"
    _check_log="$AB_LOGS_DIR/${_task}-${_arm}-${_repeat}.check.log"
    if [ "$_have_result" -eq 1 ] && [ "$_run_rc" -eq 0 ]; then
        _check_rc=0
        bench_check_fixture "$AB_TASKS_DIR/$_task" "$_work" >"$_work/.ab-check.log" 2>&1 || _check_rc=$?
        redact_log "$_work/.ab-check.log" "$_check_log" || return 1
        case $(check_result_for_rc "$_check_rc") in
            pass) _pass=1; _reason="" ;;
            *)
                _reason=$(awk '/^check: / { print substr($0, 8, 240); exit }' "$_check_log")
                _reason=${_reason:-check exited $_check_rc}
                if [ "$_check_rc" -ne 1 ]; then _judge_error=1; fi ;;
        esac
    else
        printf 'check not run: %s (exit %s)\n' "$_class" "$_run_rc" > "$_check_log" || return 1
    fi
    # A tool denial during the run is recorded in the run row
    # (declined_calls) and folded into fail_reason, so a silent headless
    # denial can never hide: the latch sets fail_reason from the
    # result-JSON count, then surfaces on the terminal below.
    _declined=0
    if [ "$_have_result" -eq 1 ]; then
        _declined=$(jq -r '.declined_calls // 0' "$_result_json" 2>/dev/null) || _declined=0
    fi
    if [ "$_declined" != "0" ] && [ -n "$_declined" ]; then
        if [ -n "$_reason" ]; then _reason="$_reason; declined_calls=$_declined"; else _reason="declined_calls=$_declined"; fi
    fi
    # A missing result still gets a row with diagnostic evidence.
    _result_input=$_result_json
    if [ "$_have_result" -eq 0 ]; then
        _result_input="$_work/.ab-empty.json"
        printf '{}\n' > "$_result_input" || return 1
    fi
    jq -c \
        --arg task "$_task" --arg arm "$_arm" --argjson repeat "$_repeat" \
        --arg main "$_main" \
        --argjson pass "$_pass" --argjson wall "$_wall" --argjson exit "$_run_rc" \
        --arg note "$_class" --arg reason "$_reason" --argjson roles "$_roles" \
        --argjson bytes "$_smoke_bytes" \
        '{task:$task, arm:$arm, repeat:$repeat,
          models:{main:$main, reader:$roles.reader.model, writer:$roles.writer.model},
          pass:($pass==1),
          cost_by_role:(.cost_by_role // {}),
          tokens_by_role:(.tokens_by_role // {}),
          reader_calls:(.reader_calls // 0),
          writer_calls:(.writer_calls // 0),
          writer_revisions:(.writer_revisions // 0),
          direct_edits:(.direct_edits // 0),
          background_writer_jobs:(.background_writer_jobs // 0),
          reader_fallbacks:(.reader_fallbacks // 0),
          read_raw_calls:(.read_raw_calls // 0),
          declined_calls:(.declined_calls // 0),
          wall_seconds:$wall, exit:$exit, roles:$roles}
          + (if .reader_tools_resolved == null then {} else {reader_tools_resolved:.reader_tools_resolved} end)
          + {reader_last_decision:(.reader_last_decision // "no_gate_check")}
          + (if .budget_exhausted == null then {} else {budget_exhausted:.budget_exhausted} end)
          + (if $note == "ok" then {} else {note:$note} end)
          + (if $reason == "" then {} else {fail_reason:$reason} end)
          + (if $bytes == 0 then {} else {smoke_payload_bytes:$bytes} end)' \
        "$_result_input" >> "$AB_RUNS_JSONL" || return 1
    if [ "$_declined" != "0" ] && [ -n "$_declined" ]; then
        echo "$prog: run ${_task}/${_arm}/$_repeat had ${_declined} denied tool call(s) — recorded as declined_calls=$_declined in the run row" >&2
    fi
    if [ "$_judge_error" -eq 1 ]; then
        echo "$prog: check could not judge $_task ($_arm, exit $_check_rc) — see $_check_log" >&2
        return 1
    fi
    _risk_refused=0
    if grep -Eq 'sandbox risk is not acknowledged|E_RISK_ACK_' "$_work/.ab-run.out"; then
        _risk_refused=1
    fi
    rm -rf "$_work"
    if [ "$_class" = launch_failed ] && [ "$_risk_refused" -eq 1 ]; then
        echo "$prog: aborting — hisn refused an unacknowledged risk; no approval was attempted" >&2
        return 1
    fi
    if abort_after_launch_fails; then
        echo "$prog: aborting — 2 consecutive launch failures (see $AB_LOGS_DIR/)" >&2
        return 1
    fi
}

# --- summary -----------------------------------------------------------

# align_table: re-emit a markdown pipe table read on stdin with each
# cell padded to its column's widest cell (pure awk, buffered two-pass;
# a separator row's cells become dashes filling the column width).
# Hand-rolled because `column -t` is not everywhere. Numbers and cell
# contents are unchanged — only padding changes. Input is the whole
# table (header + separator + rows); non-table input passes through a
# per-column framing only if it is pipe-shaped, so callers pipe tables
# and nothing else.
align_table() {
    LC_ALL=C awk -F'|' '
        function trim(s) {
            sub(/^[ \t]+/, "", s)
            sub(/[ \t]+$/, "", s)
            return s
        }
        {
            nrows++
            ncols = NF - 2
            if (ncols > maxcols) maxcols = ncols
            is_sep = 1
            for (i = 1; i <= ncols; i++) {
                cell = trim($(i + 1))
                cellarr[nrows SUBSEP i] = cell
                if (cell !~ /^-+$/) is_sep = 0
            }
            if (ncols < 1) is_sep = 0
            sep[nrows] = is_sep
            if (!is_sep) {
                for (i = 1; i <= ncols; i++) {
                    len = length(cellarr[nrows SUBSEP i])
                    if (len > width[i]) width[i] = len
                }
            }
        }
        END {
            for (i = 1; i <= maxcols; i++) {
                if (width[i] < 3) width[i] = 3
            }
            for (r = 1; r <= nrows; r++) {
                printf "|"
                for (i = 1; i <= maxcols; i++) {
                    if (sep[r]) {
                        dashes = ""
                        for (k = 0; k < width[i]; k++) dashes = dashes "-"
                        printf " %s |", dashes
                    } else {
                        printf " %-*s |", width[i], cellarr[r SUBSEP i]
                    }
                }
                printf "\n"
            }
        }
    '
}

write_summary() {
    _summary="$out_dir/summary.md"
    _runs="$AB_RUNS_JSONL"
    {
        printf '# A/B roles summary\n\n'
        printf 'Budget: %.4f USD (spent: %.4f)\n\n' "$budget_usd" "$(spent_now)"
        if [ ! -s "$_runs" ]; then
            printf 'No runs completed.\n'
            exit 0
        fi
        # Per-arm aggregates via jq+awk: median/mean cost split by role,
        # pass rate, read_raw calls, fallbacks, wall time.
        jq -s '
            group_by(.arm) | map({
                arm: .[0].arm,
                n: length,
                pass: (map(select(.pass)) | length),
                cost_main: ([.[] | .cost_by_role.main // 0] | sort),
                cost_reader: ([.[] | .cost_by_role.reader // 0] | sort),
                cost_subagent: ([.[] | .cost_by_role.subagent // 0] | sort),
                cost_writer: ([.[] | .cost_by_role.writer // 0] | sort),
                writer_calls: (map(.writer_calls // 0) | add),
                writer_revisions: (map(.writer_revisions // 0) | add),
                direct_edits: (map(.direct_edits // 0) | add),
                background_writer_jobs: (map(.background_writer_jobs // 0) | add),
                cost_total: ([.[] | ((.cost_by_role // {}) | to_entries | map(.value) | add // 0)] | sort),
                read_raw: ([.[] | .read_raw_calls // 0] | sort),
                fallbacks: ([.[] | .reader_fallbacks // 0] | sort),
                wall: ([.[] | .wall_seconds // 0] | sort),
                reader_calls: ([.[] | .reader_calls // 0] | add // 0)
            })' "$_runs" > "$out_dir/.ab-groups.json" || exit 1

        printf '## Per arm\n\n'
        {
            printf '| arm | runs | pass rate | median cost (main / reader / total) | mean cost (main / reader / total) | subagent (median / mean) | mean read_raw calls | mean fallbacks | mean wall (s) |\n'
            printf '|---|---|---|---|---|---|---|---|---|\n'
            jq -r '
                def med: if length == 0 then 0 elif length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end;
                def mean: if length == 0 then 0 else (add // 0) / length end;
                .[] | [.arm, .n, (100 * .pass / .n), (.cost_main|med), (.cost_reader|med), (.cost_total|med),
                        (.cost_main|mean), (.cost_reader|mean), (.cost_total|mean), (.cost_subagent|med), (.cost_subagent|mean),
                        (.read_raw|mean), (.fallbacks|mean), (.wall|mean)] | @tsv
            ' "$out_dir/.ab-groups.json" | LC_ALL=C awk -F '\t' '{
                printf "| %s | %s | %.1f%% | %.4f / %.4f / %.4f | %.4f / %.4f / %.4f | %.4f / %.4f | %s | %s | %.1f |\n", $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14
            }'
        } | align_table

        printf '\n## Failed runs\n\n'
        _failed=$(jq -r 'select(.note != "ok" or .fail_reason) | select(.note != null or .fail_reason != null) | [(.arm // ""), (.task // ""), (.repeat // "" | tostring), (.note // ""), (.fail_reason // "")] | @tsv' "$_runs" || true)
        if [ -z "$_failed" ]; then
            printf 'None — every run completed.\n'
        else
            {
                printf '| arm | task | repeat | class | fail reason |\n'
                printf '|---|---|---|---|---|\n'
                printf '%s\n' "$_failed" | LC_ALL=C awk -F '\t' '{ printf "| %s | %s | %s | %s | %s |\n", $1,$2,$3,$4,$5 }'
            } | align_table
        fi

        printf '\n## Writer activity\n\n'
        {
            jq -r '
                def med: if length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end;
                .[] | [.arm, (.cost_writer|med), (.cost_writer|add / length), .writer_calls,
                       .writer_revisions, .direct_edits, .background_writer_jobs] | @tsv
            ' "$out_dir/.ab-groups.json" | LC_ALL=C awk -F '\t' '
                BEGIN { print "| arm | writer cost (median / mean) | writes | revisions | direct edits | background jobs |\n|---|---|---|---|---|---|" }
                { printf "| %s | %.4f / %.4f | %s | %s | %s | %s |\n", $1,$2,$3,$4,$5,$6,$7 }
            '
        } | align_table

        printf '\n## Per task\n\n'
        jq -s '
            group_by([.task, .arm]) | map({
                task: .[0].task, arm: .[0].arm, n: length,
                pass: (map(select(.pass)) | length),
                cost: ([.[] | ((.cost_by_role // {}) | to_entries | map(.value) | add // 0)] | sort),
                cost_sub: ([.[] | .cost_by_role.subagent // 0] | sort),
                reader_calls: ([.[] | .reader_calls // 0] | add // 0)
            })' "$_runs" | jq -r '
            def med: if length == 0 then 0 elif length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end;
            def mean: if length == 0 then 0 else (add // 0) / length end;
            .[] | [.task, .arm, .n, .pass, (.cost|med), (.cost|mean), (.cost_sub|med), .reader_calls] | @tsv
        ' | LC_ALL=C awk -F '\t' '
            BEGIN { print "| task | arm | runs | pass | median cost | mean cost | median subagent | reader_calls |\n|---|---|---|---|---|---|---|---|" }
            { printf "| %s | %s | %s | %s/%s | %.4f | %.4f | %.4f | %s |\n", $1,$2,$3,$4,$3,$5,$6,$7,$8 }
        ' | align_table

        # Per-role cached vs uncached input tokens (money truth: cached
        # input is priced below fresh; the reader's saving shows here).
        printf '\n## Tokens by role (in / cached / uncached)\n\n'
        jq -s '
            group_by(.arm) | map({
                arm: .[0].arm,
                main_in: ([.[] | .tokens_by_role.main.in // 0] | add // 0),
                main_cached: ([.[] | .tokens_by_role.main.cached // 0] | add // 0),
                reader_in: ([.[] | .tokens_by_role.reader.in // 0] | add // 0),
                reader_cached: ([.[] | .tokens_by_role.reader.cached // 0] | add // 0)
            })' "$_runs" | jq -r '
            .[] | [.arm, .main_in, .main_cached, (.main_in - .main_cached), .reader_in, .reader_cached, (.reader_in - .reader_cached)] | @tsv
        ' | LC_ALL=C awk -F '\t' '
            BEGIN { print "```text\narm | main in | main cached | main uncached | reader in | reader cached | reader uncached" }
            { printf "%s | %s | %s | %s | %s | %s | %s\n", $1,$2,$3,$4,$5,$6,$7 }
            END { print "```" }
        '

        # Cost ratio and pass-rate difference per arm vs main: median
        # total cost and median main cost are from .ab-groups.json
        # (cost_main) — already computed into the .ab-groups.json; the
        # writer rows need one-decimal pass rates. Division by zero
        # (main median 0) prints "undefined" for that arm.
        printf '\n## Ratio\n\n'
        _main_present=$(jq -r 'if any(.[]; .arm=="main") then "yes" else "no" end' "$out_dir/.ab-groups.json")
        _main_med=$(jq -r 'def med: if length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end; (map(select(.arm=="main"))[0] // {}) | if .cost_total == null then 0 else (.cost_total|med) end' "$out_dir/.ab-groups.json")
        _main_pass=$(jq -r '(map(select(.arm=="main"))[0] // {}) | if .n == null or .n == 0 then 0 else (.pass / .n * 100) end' "$out_dir/.ab-groups.json")
        _ratio_reader="undefined"; _ratio_writer="undefined"; _ratio_reader_writer="undefined"
        _diff_reader="undefined"; _diff_writer="undefined"; _diff_reader_writer="undefined"
        for _arm in reader writer reader+writer; do
            _arm_med=$(jq -r --arg arm "$_arm" 'def med: if length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end; (map(select(.arm==$arm))[0] // {}) | if .cost_total == null then 0 else (.cost_total|med) end' "$out_dir/.ab-groups.json")
            _arm_present=$(jq -r --arg arm "$_arm" 'if any(.[]; .arm==$arm) then "yes" else "no" end' "$out_dir/.ab-groups.json")
            _arm_pass=$(jq -r --arg arm "$_arm" 'map(select(.arm==$arm)) | if length==0 then 0 else (.[0].pass / .[0].n * 100) end' "$out_dir/.ab-groups.json")
            # Ratio is median total cost arm / median total cost main.
            # An arm not run in this invocation prints "undefined", never a
            # fake 0.000 ratio or a misleading pass-rate difference. The
            # pass-rate diff is computed whenever the arm is present, even
            # when cost data is missing (zero-cost or local models).
            if [ "$_arm_present" != "yes" ] || [ "$_main_present" != "yes" ]; then
                _r="undefined"
                _d="undefined"
            else
                _d=$(awk -v a="$_arm_pass" -v b="$_main_pass" 'BEGIN { printf "%+.1f", a - b }')
                if awk -v m="$_main_med" 'BEGIN { exit !(m > 0) }'; then
                    _r=$(awk -v m="$_main_med" -v a="$_arm_med" 'BEGIN { printf "%.3f", a / m }')
                else
                    _r="undefined"
                fi
            fi
            case "$_arm" in
                reader) _ratio_reader="$_r"; _diff_reader="$_d" ;;
                writer) _ratio_writer="$_r"; _diff_writer="$_d" ;;
                reader+writer) _ratio_reader_writer="$_r"; _diff_reader_writer="$_d" ;;
            esac
        done
        printf -- '- Cost ratio (arm / main, median total cost): reader %s · writer %s · reader+writer %s\n' "$_ratio_reader" "$_ratio_writer" "$_ratio_reader_writer"
        printf -- '- Pass-rate difference (arm − main, pp): reader %s · writer %s · reader+writer %s\n' "$_diff_reader" "$_diff_writer" "$_diff_reader_writer"

        # Underpowered + never-fired flags.
        _nmain=$(jq -s '[.[] | select(.arm=="main")] | length' "$_runs")
        _nreader=$(jq -s '[.[] | select(.arm=="reader")] | length' "$_runs")
        if [ "$_nmain" -lt 3 ] || [ "$_nreader" -lt 3 ]; then
            printf -- '- **Underpowered**: fewer than 3 runs in an arm (main=%s, reader=%s). Treat comparisons as directional only.\n' "$_nmain" "$_nreader"
        fi
        _never=$(jq -s -r '
            group_by(.task) | .[] | map(select(.arm | contains("reader")))
            | select(length > 0 and all(.[]; (.reader_calls // 0) == 0)) | .[0].task
        ' "$_runs")
        if [ -n "$_never" ]; then
            printf -- '- **Reader never fired** (no reader calls recorded): %s\n' "$(printf '%s' "$_never" | tr '\n' ' ')"
        fi
    } > "$_summary"
    rm -f "$out_dir/.ab-groups.json"
}

require_smoke_reader() {
    for _required_task in $SMOKE_TASKS; do
        if ! jq -es --arg task "$_required_task" 'any(.[]; .task == $task and .arm == "reader" and (.reader_calls // 0) > 0)' "$AB_RUNS_JSONL" >/dev/null; then
            echo "$prog: reader never fired for $_required_task — see $out_dir/summary.md" >&2
            return 1
        fi
    done
}

require_smoke_writer() {
    for _required_arm in writer reader+writer; do
        if ! jq -es --arg arm "$_required_arm" 'any(.[]; .task == "writer-smoke" and .arm == $arm and .pass and .writer_calls > 0)' "$AB_RUNS_JSONL" >/dev/null; then
            echo "$prog: writer smoke did not pass with a write call in $_required_arm — see $out_dir/summary.md" >&2
            return 1
        fi
    done
}

# --- self-test ---------------------------------------------------------
if [ "$self_test" -eq 1 ]; then
    # Build a fake wakil binary: exits with a canned exit code, writes a
    # canned result-json (or none, for the timeout case), and records its
    # argv so the self-test can assert on the invocation shape. FAKE_ERR
    # prints the given string to stderr before exiting (the executor
    # error shape). FAKE_READER_CALLS sets reader_calls on the fixture.
    FAKE_BIN_DIR=$(mktemp -d "${TMPDIR:-/tmp}/wakil-ab-fake.XXXXXX") || exit 1
    trap 'rm -f "$spent_file"; rm -rf "$AB_CFG_TMP"; rm -rf "$AB_WORK_TMP"; rm -rf "$FAKE_BIN_DIR"' EXIT
    cat > "$FAKE_BIN_DIR/wakil" <<'FAKEEOF'
#!/bin/sh
# Fake wakil for ab-roles.sh --self-test: records argv, writes a canned
# result-json (path taken from --result-json), exits with a canned code.
# Behavior is driven by a shell file next to this binary, NOT by env
# vars: run_one launches the binary under `env -i`, which strips the
# whole environment. Keys: exit, no_result, cost_main, cost_reader,
# reader_calls, err. Arm shape comes from the REAL generated config
# ($WAKIL_CONFIG, set by launch_wakil): a non-empty roles.reader.model
# means the reader arm — the fake then emits reader_calls/read_raw and
# a reader cost split, exactly like a real run would.
if [ "${1:-}" = config ] && [ "${2:-}" = reader-threshold ]; then
    echo 8123
    exit 0
fi
_behavior_file="$FAKE_BEHAVIOR_FILE_PLACEHOLDER"
_behavior=$(cat "$_behavior_file" 2>/dev/null)
[ "$WAKIL_SANDBOX_BACKEND" = hisn ] || exit 99
[ -n "$XDG_RUNTIME_DIR" ] || exit 99
[ -n "$XDG_STATE_HOME" ] || exit 99
[ -z "${AB_SELFTEST_UNRELATED:-}" ] || exit 99
[ "${AB_SELFTEST_API_KEY:-}" = fixture-dotenv ] || exit 99
# Arm shape from the actual generated config (the same file the real
# binary would load): reader.model non-empty = reader arm.
_writer_model=$(jq -r '.roles.writer.model // empty' "$WAKIL_CONFIG" 2>/dev/null)
if [ -n "$_writer_model" ]; then
    [ "${AB_WRITER_API_KEY:-}" = writer-fixture-dotenv ] || exit 99
else
    [ -z "${AB_WRITER_API_KEY:-}" ] || exit 99
fi
_reader_model=$(jq -r '.roles.reader.model // empty' "$WAKIL_CONFIG" 2>/dev/null)
_exit=0; _noread=0; _cm="0.01"; _cr="0"; _rc="0"; _rr="0"; _err=""; _absent=""
if [ -n "$_reader_model" ]; then _rc="1"; _rr="1"; fi
while IFS='=' read -r _key _value; do
    case "$_key" in
        exit)          _exit="$_value" ;;
        no_result)     _noread="$_value" ;;
        cost_main)     _cm="$_value" ;;
        cost_reader)   _cr="$_value" ;;
        reader_calls)  _rc="$_value" ;;
        decision_absent) _absent="$_value" ;;
        err)           _err="$_value" ;;
    esac
done <<EOF_BEHAVIOR
$_behavior
EOF_BEHAVIOR
# The main arm never fires the reader even if behavior asks for it: the
# generated config assigns no reader model, so reader arms differ by
# config, not by test fiat.
if [ -z "$_reader_model" ]; then _rc="0"; _rr="0"; _cr="0"; fi
result=""
prev=""
for a in "$@"; do
    if [ "$prev" = "--result-json" ]; then result="$a"; fi
    prev="$a"
done
# Perform the smoke task the way the prompt asks: read the fixture
# (run_shell cat for reader-smoke, read_file for reader-file-smoke —
# both reduce to reading evidence.txt in the work folder), extract the
# record-160 code, write answer.txt. Repeat 12 leaves it missing. If
# setup.sh's fixture is unreadable, exit 99: the gate fails loudly
# instead of copying an answer key that proves nothing.
case "$result" in
    */reader-smoke-*-10/.ab-result.json|*/reader-file-smoke-*-10/.ab-result.json)
        _workdir="${result%/*}"
        [ -s "$_workdir/evidence.txt" ] || exit 99
        _code=$(sed -n '160p' "$_workdir/evidence.txt" | sed 's/.*verification code: //')
        [ -n "$_code" ] || exit 99
        printf '%s\n' "$_code" > "$_workdir/answer.txt" || exit 99 ;;
    */writer-smoke-*-13/.ab-result.json)
        _workdir="${result%/*}"
        printf 'package stats\nfunc Sum(xs []int) int { n:=0; for _, x:=range xs { n+=x }; return n }\n' > "$_workdir/sum.go"
        printf 'package stats\nfunc Mean(xs []int) float64 { if len(xs)==0 { return 0 }; return float64(Sum(xs))/float64(len(xs)) }\n' > "$_workdir/mean.go"
        printf 'package stats\nimport "testing"\nfunc TestMean(t *testing.T) { if Mean([]int{1,2})!=1.5 || Mean(nil)!=0 { t.Fatal("bad mean") } }\n' > "$_workdir/stats_test.go" ;;
esac
# argv record path is also compiled in (env -i strips FAKE_ARGV_FILE).
printf '%s\n' "$*" > "$FAKE_ARGV_FILE_PLACEHOLDER" 2>/dev/null || true
printf '%s\n' "$HOME" >> "$FAKE_HOME_FILE_PLACEHOLDER" 2>/dev/null || true
if [ -n "$_err" ]; then printf '%s\n' "$_err" >&2; fi
if [ "$_noread" != "1" ] && [ -n "$result" ]; then
    if [ -n "$_reader_model" ]; then _decision="fired"; else _decision="no_model"; fi
    _tools=$(jq -r '.roles.reader.tools // empty' "$WAKIL_CONFIG" 2>/dev/null)
    if [ -z "$_tools" ]; then _tools='["run_shell","read_file","search_files"]'; fi
    _total=$(awk -v a="$_cm" -v b="$_cr" 'BEGIN { printf "%.6f", a + b }')
    # decision_absent=1 omits reader_last_decision, as a real binary
    # does when no gate check ran (omitempty on the empty value).
    if [ "$_absent" = "1" ]; then _decision_json="null"; else _decision_json="\"$_decision\""; fi
    printf '{"wakil_version":"fake","model":"fake","exit_reason":"pass","seconds":0.1,"tokens_in":100,"tokens_out":20,"cost_usd":%s,"tool_calls":1,"cost_by_role":{"main":%s,"reader":%s},"tokens_by_role":{"main":{"in":100,"out":20,"cached":80},"reader":{"in":0,"out":0}},"reader_calls":%s,"reader_fallbacks":0,"read_raw_calls":%s,"reader_last_decision":%s,"reader_tools_resolved":%s}\n' \
        "$_total" "$_cm" "$_cr" "$_rc" "$_rr" "$_decision_json" "$_tools" |
        jq --arg writer "$_writer_model" 'if $writer == "" then . else
            . + {writer_calls:2, writer_revisions:1, direct_edits:1, background_writer_jobs:2}
            | .cost_by_role += {writer:0.003, subagent:0.002} | .cost_usd += 0.005 end' > "$result"
fi
exit "$_exit"
FAKEEOF
    chmod +x "$FAKE_BIN_DIR/wakil"
    # The behavior file the fake reads (env -i strips everything else).
    FAKE_BEHAVIOR="$FAKE_BIN_DIR/behavior.txt"
    FAKE_ARGV_FILE="$FAKE_BIN_DIR/argv.txt"
    : > "$FAKE_ARGV_FILE"
    FAKE_HOME_FILE="$FAKE_BIN_DIR/home.txt"
    : > "$FAKE_HOME_FILE"
    printf 'exit=0\nno_result=0\ncost_main=0.01\ncost_reader=0\n' > "$FAKE_BEHAVIOR"
    # Compile the two paths into the generated fake (env -i strips env).
    _expanded=$(sed "s|\$FAKE_BEHAVIOR_FILE_PLACEHOLDER|$FAKE_BEHAVIOR|g; s|\$FAKE_ARGV_FILE_PLACEHOLDER|$FAKE_ARGV_FILE|g; s|\$FAKE_HOME_FILE_PLACEHOLDER|$FAKE_HOME_FILE|g; s|\$TASKS_DIR_PLACEHOLDER|$AB_TASKS_DIR|g" "$FAKE_BIN_DIR/wakil")
    printf '%s' "$_expanded" > "$FAKE_BIN_DIR/wakil"
    # set_fake <exit> <no_result> <cost_main> <cost_reader> [err]
    set_fake() {
        printf 'exit=%s\nno_result=%s\ncost_main=%s\ncost_reader=%s\n' "$1" "$2" "$3" "$4" > "$FAKE_BEHAVIOR"
        if [ -n "${5:-}" ]; then printf 'err=%s\n' "$5" >> "$FAKE_BEHAVIOR"; fi
    }

    # set -u budget: the fake spends a known amount per run.
    budget_usd="1"
    reader_model=""
    # The fixture writer endpoint is a distinct named endpoint, so the
    # bulk runs below opt in explicitly (as a user would); the
    # --allow-external cases at the end toggle it off/on themselves.
    allow_external=1
    wakil_bin="$FAKE_BIN_DIR/wakil"
    (reader_threshold=0; resolve_reader_threshold && [ "$reader_threshold" = 8123 ]) || exit 1
    resolve_reader_threshold || exit 1
    # The run_one path needs a user config to merge; use a fixture that
    # carries no secrets. It deliberately requests signing and SSH agent
    # forwarding; the generated config must instead use stock hisn.
    USER_CFG="$FAKE_BIN_DIR/user-cfg.json"
    cat > "$USER_CFG" <<'CFGJSON'
{"endpoints":{"llama":{"kind":"openai","base_url":"http://localhost:11400","model":"qwen-test","api_key_env":"AB_SELFTEST_API_KEY"},"other":{"kind":"openai","base_url":"http://localhost:11401","model":"qwen-test","api_key_env":"AB_WRITER_API_KEY"}},"default_endpoint":"llama","roles":{"reader":{"model":"fixture-reader"},"writer":{"model":"fixture-writer","endpoint":"other"}},"ssh_signing":"auto","sandbox":{"backend":"hisn","hisn":{"ssh_agent":true,"ssh_keys":["SHA256:abc"]},"git_identity_name":"Some One"}}
CFGJSON
    unset AB_SELFTEST_API_KEY AB_WRITER_API_KEY
    export AB_SELFTEST_UNRELATED=must-not-cross
    # hisn's runtime dir + state home must reach the child: launch_wakil
    # passes them through, so the sandbox can start the same way it does
    # interactively (the fake binary asserts both are set).
    export XDG_RUNTIME_DIR="$FAKE_BIN_DIR/xdg-runtime"
    export XDG_STATE_HOME="$FAKE_BIN_DIR/xdg-state"
    mkdir -p "$XDG_RUNTIME_DIR" "$XDG_STATE_HOME" || exit 1
    printf '%s\n' 'export AB_SELFTEST_API_KEY="fixture-dotenv"' 'AB_WRITER_API_KEY="writer-fixture-dotenv"' 'AB_SELFTEST_UNRELATED=must-not-cross' > "$FAKE_BIN_DIR/.env"
    FAKE_ARGV_FILE="$FAKE_BIN_DIR/argv.txt"
    export FAKE_ARGV_FILE
    # Project the base config once (the boot path does this too).
    AB_BASE_JSON=$(base_config "$USER_CFG") || { echo "$prog --self-test: FAIL: base_config" >&2; exit 1; }
    # Exercise every arm's config before testing launch and reporting.
    (
        reader_model=reader-test writer_model=writer-test
        reader_endpoint=llama writer_endpoint=other
        for _test_arm in main reader writer reader+writer; do
            _test_cfg="$AB_CFG_TMP/test-$_test_arm.json"
            generate_config "$_test_cfg" "$_test_arm" "$AB_BASE_JSON" &&
                jq -e --arg arm "$_test_arm" '
                    (.roles.reader.model == (if $arm | contains("reader") then "reader-test" else "" end))
                    and (.roles.writer.model == (if $arm | contains("writer") then "writer-test" else "" end))
                    and ((.roles.reader.endpoint // "") == (if $arm | contains("reader") then "llama" else "" end))
                    and ((.roles.writer.endpoint // "") == (if $arm | contains("writer") then "other" else "" end))
                ' "$_test_cfg" >/dev/null || {
                    echo "$prog --self-test: FAIL: role projection for $_test_arm" >&2
                    exit 1
                }
        done
    ) || exit 1
    # A distinct role endpoint must not inherit a global main credential.
    (
        export WAKIL_API_KEY=fixture-main-only
        writer_endpoint=other
        _guard_base=$(printf '%s' "$AB_BASE_JSON" | jq 'del(.endpoints.other.api_key_env, .endpoints.llama.api_key_env)')
        _guard_cfg="$AB_CFG_TMP/credential-guard.json"
        generate_config "$_guard_cfg" writer "$_guard_base" || exit 1
        if launch_wakil "$_guard_cfg" "$AB_WORK_TMP" "$AB_CFG_TMP" sh -c 'exit 0' 2>"$FAKE_BIN_DIR/credential-guard.txt" ||
            ! grep -q 'cannot inherit the main credential' "$FAKE_BIN_DIR/credential-guard.txt"; then
            echo "$prog --self-test: FAIL: distinct role endpoint can inherit main credential" >&2
            exit 1
        fi
    ) || exit 1
    # The projection must pin stock hisn, with no signing or extra surface.
    if printf '%s' "$AB_BASE_JSON" | grep -q '"ssh_signing": "auto"'; then
        echo "$prog --self-test: FAIL: base_config leaked ssh_signing=auto" >&2
        exit 1
    fi
    _bad_cfg="$AB_CFG_TMP/non-hisn.json"
    printf '%s\n' '{"sandbox":{"backend":"direct"}}' > "$_bad_cfg"
    if ! command -v require_hisn >/dev/null || require_hisn "$_bad_cfg" 2>/dev/null; then
        echo "$prog --self-test: FAIL: generated non-hisn config was not rejected" >&2
        exit 1
    fi
    if printf '%s' "$AB_BASE_JSON" | grep -q 'ssh_agent'; then
        echo "$prog --self-test: FAIL: base_config leaked sandbox.hisn.ssh_agent" >&2
        exit 1
    fi
    if ! printf '%s' "$AB_BASE_JSON" | jq -e '.ssh_signing == "off" and .sandbox == {backend:"hisn"}' >/dev/null; then
        echo "$prog --self-test: FAIL: base_config not hermetic" >&2
        exit 1
    fi
    # Exercise the real launch guard, not just its predicate.
    _good_base=$AB_BASE_JSON
    AB_BASE_JSON=$(printf '%s' "$AB_BASE_JSON" | jq '.sandbox.backend = "direct"')
    if run_one add-flag main 9 2>"$FAKE_BIN_DIR/backend.txt" ||
        ! grep -q 'generated config must use default hisn' "$FAKE_BIN_DIR/backend.txt" ||
        [ -s "$FAKE_ARGV_FILE" ]; then
        echo "$prog --self-test: FAIL: non-hisn config reached launch" >&2
        exit 1
    fi
    AB_BASE_JSON=$_good_base
    # check.sh of add-flag builds Go code — the fake run replaces it with
    # a trivial workspace prep (repo/ is a real Go tree; prep_workspace
    # copies it — that is fine, nothing runs it in --self-test mode).
    # Run one task, 1 repeat, both arms through the real run_one path.
    run_one "add-flag" main 1 || true
    run_one "add-flag" reader 1 || true
    rm -f "$AB_CFG_TMP/add-flag-main-1.json"
    # Assertions on the artifacts.
    [ -f "$AB_RUNS_JSONL" ] || { echo "$prog --self-test: FAIL: runs.jsonl missing" >&2; exit 1; }
    lines=$(wc -l < "$AB_RUNS_JSONL" | tr -d ' ')
    if [ "$lines" -ne 2 ]; then
        echo "$prog --self-test: FAIL: runs.jsonl has $lines lines, want 2" >&2
        exit 1
    fi
    if ! grep -q '"arm":"main"' "$AB_RUNS_JSONL" || ! grep -q '"arm":"reader"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: runs.jsonl missing arms" >&2
        exit 1
    fi
    # Budget accounting: 2 runs x 0.01 = 0.02 spent.
    spent=$(spent_now)
    if ! awk -v s="$spent" 'BEGIN { exit !(s > 0.019 && s < 0.021) }'; then
        echo "$prog --self-test: FAIL: spent $spent, want ~0.02" >&2
        exit 1
    fi
    # Summary generation.
    write_summary || { echo "$prog --self-test: FAIL: summary generation" >&2; exit 1; }
    [ -f "$out_dir/summary.md" ] || { echo "$prog --self-test: FAIL: summary.md missing" >&2; exit 1; }
    grep -q "Cost ratio" "$out_dir/summary.md" || { echo "$prog --self-test: FAIL: summary.md missing cost ratio" >&2; exit 1; }
    grep -q "Tokens by role (in / cached / uncached)" "$out_dir/summary.md" || { echo "$prog --self-test: FAIL: summary.md missing per-role token section" >&2; exit 1; }
    # A run with no result file charges only its REAL recorded cost —
    # never the remaining budget. The fake with no result writes no
    # cost, so it charges 0. Exit 0 without a result file is no_result
    # (FAILED), not a completed zero-cost run.
    budget_usd="2"
    printf '0\n' > "$spent_file"
    run_one "add-flag" main 2 || true
    set_fake 0 1 0.01 0
    run_one "add-flag" main 2 || true
    # The first run (with result) spent 0.01; the no-result run spent 0.
    spent2=$(spent_now)
    if ! awk -v s="$spent2" 'BEGIN { exit !(s > 0.009 && s < 0.011) }'; then
        echo "$prog --self-test: FAIL: no-result run must charge 0 (spent $spent2, want ~0.01)" >&2
        exit 1
    fi

    # --- Failure-mode cases (added 0.8.24 smoke fix) -----------------
    # A run whose binary exits instantly with an executor error and no
    # result file must be launch_failed (NOT timeout_no_result), must
    # surface the executor error line, must NOT charge the remaining
    # budget, and must leave a log under logs/.
    budget_usd="1"
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    printf '0\n' > "$spent_file"
    set_fake 3 1 0.01 0 'executor error: sandbox: this workspace sandbox risk is not acknowledged (label signing)'
    if run_one "add-flag" main 3 2>"$FAKE_BIN_DIR/term.txt" ||
        ! grep -q 'no approval was attempted' "$FAKE_BIN_DIR/term.txt"; then
        echo "$prog --self-test: FAIL: unacknowledged risk must abort immediately" >&2
        exit 1
    fi
    if ! grep -q '"note":"launch_failed"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: instant exit must be launch_failed" >&2
        grep -E 'launch_failed|timeout_no_result|no_result' "$AB_RUNS_JSONL" | tail -2 >&2
        exit 1
    fi
    if [ ! -f "$out_dir/logs/add-flag-main-3.log" ]; then
        echo "$prog --self-test: FAIL: failed run must leave logs/add-flag-main-3.log" >&2
        exit 1
    fi
    if ! grep -q 'executor error:' "$out_dir/logs/add-flag-main-3.log"; then
        echo "$prog --self-test: FAIL: the log must carry the executor error line" >&2
        exit 1
    fi
    if ! grep -q 'FAILED' "$FAKE_BIN_DIR/term.txt" || ! grep -q 'executor error:' "$FAKE_BIN_DIR/term.txt"; then
        echo "$prog --self-test: FAIL: the terminal must print FAILED + the executor error line, got:" >&2
        cat "$FAKE_BIN_DIR/term.txt" >&2
        exit 1
    fi
    if grep -q 'wakil version:' "$FAKE_BIN_DIR/term.txt"; then
        echo "$prog --self-test: FAIL: the terminal must not print the startup notices for a failed run" >&2
        exit 1
    fi
    spent3=$(spent_now)
    if ! awk -v s="$spent3" 'BEGIN { exit !(s < 0.001) }'; then
        echo "$prog --self-test: FAIL: launch_failed must charge 0 (spent $spent3)" >&2
        exit 1
    fi
    # The abort needs the counter reset between cases: a second
    # consecutive launch failure (this one) must trip the abort on the
    # NEXT run_one — exactly the behaviour asserted two cases below.
    printf '0\n' > "$spent_file"

    # A zero-cost successful run (cost_usd present but 0) must count as
    # have-result and charge 0; a run with no .cost_usd at all also
    # charges 0 (real costs only, never the remaining budget).
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    set_fake 0 0 0 0
    run_one "add-flag" reader 3 || true
    if ! grep -q '"arm":"reader","repeat":3' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: zero-cost run must still record a line" >&2
        exit 1
    fi
    spent4=$(spent_now)
    if ! awk -v s="$spent4" 'BEGIN { exit !(s < 0.001) }'; then
        echo "$prog --self-test: FAIL: zero-cost run must charge 0 (spent $spent4)" >&2
        exit 1
    fi

    # A missing result file after an INSTANT binary exit is launch_failed;
    # the same missing file after a LONG run (timeout killed it) keeps
    # the timeout_no_result note. Both charge 0 (real costs only).
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    set_fake 3 1 0.01 0
    run_one "add-flag" main 4 || true
    if ! grep -q '"repeat":4.*"note":"launch_failed"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: instant-failure missing result must be launch_failed" >&2
        exit 1
    fi

    # Two consecutive launch failures abort the harness (instead of
    # continuing to burn arms). The fake here exits 3 with no result.
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    set_fake 3 0 0 0 'executor error: sandbox startup failed (fixture-dotenv)'
    run_one "add-flag" main 5
    if run_one "add-flag" reader 5 2>"$FAKE_BIN_DIR/abort.txt" ||
        ! grep -q '2 consecutive launch failures' "$FAKE_BIN_DIR/abort.txt" ||
        ! grep -Fq 'executor error: sandbox startup failed (***)' "$FAKE_BIN_DIR/abort.txt" ||
        grep -Fq fixture-dotenv "$out_dir/logs/add-flag-reader-5.log" ||
        ! grep -q '"arm":"reader","repeat":5.*"note":"launch_failed"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: second consecutive launch failure must abort" >&2
        exit 1
    fi
    # A third attempt must not start (abort_after_launch_fails tripped).
    set_fake 0 0 0.01 0
    run_one "add-flag" main 6 2>/dev/null || true
    if grep -q '"repeat":6' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: after 2 consecutive launch failures the harness must abort, not start run 6" >&2
        exit 1
    fi
    _logcount=$(ls "$out_dir/logs/"*.log 2>/dev/null | wc -l | tr -d ' ')
    if [ "$_logcount" -lt 2 ]; then
        echo "$prog --self-test: FAIL: both launch failures must leave logs (found $_logcount)" >&2
        exit 1
    fi
    # F4: exit 137 (SIGKILL after grace) is classified as timeout_no_result,
    # same as exit 124 (timeout's own exit). The timeout -k flag sends SIGKILL
    # after the grace period; the killed process exits 137 (128+9).
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    set_fake 137 1 0.01 0
    run_one "add-flag" main 7 || true
    if ! grep -q '"repeat":7.*"note":"timeout_no_result"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: exit 137 must be classified as timeout_no_result" >&2
        exit 1
    fi
    # F5: each run gets its own private HOME (sessions, repo-state, skills
    # DB) under the run directory, not the shared AB_CFG_TMP.
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    : > "$FAKE_HOME_FILE"
    set_fake 0 0 0.01 0
    run_one "add-flag" main 8 || true
    run_one "add-flag" reader 8 || true
    _home_lines=$(wc -l < "$FAKE_HOME_FILE" | tr -d ' ')
    if [ "$_home_lines" -ne 2 ]; then
        echo "$prog --self-test: FAIL: expected 2 HOME records, got $_home_lines" >&2
        exit 1
    fi
    _home1=$(head -n 1 "$FAKE_HOME_FILE")
    _home2=$(tail -n 1 "$FAKE_HOME_FILE")
    if [ "$_home1" = "$_home2" ] || [ -z "$_home1" ] || [ -z "$_home2" ]; then
        echo "$prog --self-test: FAIL: per-run HOME must differ (got '$_home1' and '$_home2')" >&2
        exit 1
    fi
    # Verify each HOME is under AB_CFG_TMP (not inside the workspace).
    case "$_home1" in "$AB_CFG_TMP"/*) ;; *) echo "$prog --self-test: FAIL: HOME must be under AB_CFG_TMP ($_home1)" >&2; exit 1 ;; esac
    case "$_home2" in "$AB_CFG_TMP"/*) ;; *) echo "$prog --self-test: FAIL: HOME must be under AB_CFG_TMP ($_home2)" >&2; exit 1 ;; esac
    # Run the actual default smoke fixture through setup, fake inference,
    # and the real judge. The fake supplies the known-good answer only.
    reset_launch_fail
    set_fake 0 0 0.01 0.005
    for _smoke_task in $SMOKE_TASKS; do
        for _smoke_arm in main reader; do
            if ! run_one "$_smoke_task" "$_smoke_arm" 10 ||
                ! tail -n 1 "$AB_RUNS_JSONL" | jq -e '.pass == true' >/dev/null ||
                ! grep -qx 'check: verification code correct' "$AB_LOGS_DIR/$_smoke_task-$_smoke_arm-10.check.log"; then
                echo "$prog --self-test: FAIL: real smoke fixture did not pass setup and check" >&2
                exit 1
            fi
            # Block 3 gate: exit 0, real check passed, reader_calls > 0
            # in the reader arm and 0 in the main arm, read_raw >= 1,
            # cost split by role, decision field naming
            # the arm's outcome.
            if [ "$_smoke_arm" = reader ]; then
                tail -n 1 "$AB_RUNS_JSONL" | jq -e '
                    .reader_calls > 0 and .read_raw_calls >= 1
                    and .cost_by_role.reader > 0 and .cost_by_role.main > 0
                    and .reader_last_decision == "fired"
                    and .roles.reader.tools == null
                    and .reader_tools_resolved == ["run_shell","read_file","search_files"]' >/dev/null \
                    || { echo "$prog --self-test: FAIL: reader arm must fire, use read_raw, split cost, tools default" >&2; exit 1; }
            else
                tail -n 1 "$AB_RUNS_JSONL" | jq -e '
                    .reader_calls == 0 and .read_raw_calls == 0
                    and .cost_by_role.reader == 0
                    and .reader_last_decision == "no_model"' >/dev/null \
                    || { echo "$prog --self-test: FAIL: main arm must not fire the reader" >&2; exit 1; }
            fi
        done
    done
    # roles.reader.tools absent from the generated config means the
    # product's default allowlist applies (run_shell/read_file/
    # search_files — ReaderToolEnabled default, no per-run override).
    jq -es --arg task reader-smoke '
        map(select(.task == $task and .arm == "reader")) | last
        | .roles.reader.tools == null and .roles.reader.model != ""
    ' "$AB_RUNS_JSONL" >/dev/null \
        || { echo "$prog --self-test: FAIL: roles.reader.tools must be absent (default list)" >&2; exit 1; }
    # Every run leaves a stashed .ab-run.out log (not only failures).
    for _ls in reader-smoke-main-10 reader-smoke-reader-10 reader-file-smoke-main-10 reader-file-smoke-reader-10; do
        [ -f "$AB_LOGS_DIR/$_ls.log" ] || { echo "$prog --self-test: FAIL: every run must stash its output log ($_ls)" >&2; exit 1; }
    done
    # A run whose gate never evaluated (e.g. sandbox failed before any
    # large tool result) records reader_last_decision "no_gate_check"
    # in the runs row — never silently absent.
    printf '0\n' > "$spent_file"
    printf '0\n' > "$launch_fail_file"
    printf 'exit=0\nno_result=0\ncost_main=0.01\ncost_reader=0\ndecision_absent=1\n' > "$FAKE_BEHAVIOR"
    run_one "reader-smoke" reader 20 || exit 1
    tail -n 1 "$AB_RUNS_JSONL" | jq -e '.reader_last_decision == "no_gate_check"' >/dev/null \
        || { echo "$prog --self-test: FAIL: a run with no gate check must record no_gate_check" >&2; exit 1; }
    # The task prompts must disclose the fixture is synthetic (the live
    # model refused to cat it otherwise — "may be a credential") and
    # must require the answer file, not a chat answer.
    for _t in reader-smoke reader-file-smoke; do
        grep -q 'synthetic benchmark fixture' "$AB_TASKS_DIR/$_t/task.txt" \
            || { echo "$prog --self-test: FAIL: $_t task.txt must disclose the synthetic fixture" >&2; exit 1; }
        grep -q 'answer.txt' "$AB_TASKS_DIR/$_t/task.txt" \
            || { echo "$prog --self-test: FAIL: $_t task.txt must name answer.txt" >&2; exit 1; }
    done
    for _smoke_task in $SMOKE_TASKS; do
        jq -es --arg task "$_smoke_task" --argjson threshold "$reader_threshold" '
            map(select(.task == $task and .arm == "reader")) | last
            | .roles.reader.model != "" and .roles.reader.threshold_tokens == $threshold
              and .smoke_payload_bytes > ($threshold * 4) and .smoke_payload_bytes <= 131072
        ' "$AB_RUNS_JSONL" >/dev/null || { echo "$prog --self-test: FAIL: smoke threshold for $_smoke_task" >&2; exit 1; }
        for _smoke_arm in main reader; do
            run_one "$_smoke_task" "$_smoke_arm" 12 || exit 1
            tail -n 1 "$AB_RUNS_JSONL" | jq -e '.pass == false and .exit == 0 and .fail_reason == "answer.txt missing"' >/dev/null || exit 1
            grep -qx 'check: answer.txt missing' "$AB_LOGS_DIR/$_smoke_task-$_smoke_arm-12.check.log" || exit 1
        done
    done
    # Use the real judge and collect metrics through run_one for every arm.
    for _test_arm in $ARM_ORDER; do
        run_one writer-smoke "$_test_arm" 13 || exit 1
        tail -n 1 "$AB_RUNS_JSONL" | jq -e '
            .pass and (if .arm | contains("writer") then
                .writer_calls == 2 and .writer_revisions == 1 and .direct_edits == 1
                and .background_writer_jobs == 2 and .cost_by_role.subagent == 0.002
                and .roles.writer.endpoint == "other" and .models.writer == "fixture-writer"
            else .writer_calls == 0 and .writer_revisions == 0 and .direct_edits == 0
                and .background_writer_jobs == 0 and .models.writer == "" end)
        ' >/dev/null || { echo "$prog --self-test: FAIL: writer smoke metrics for $_test_arm" >&2; exit 1; }
    done
    require_smoke_writer || exit 1
    write_summary || exit 1
    # Writer activity is column-aligned (align_table), so the writer row
    # is padded to the widest arm name; assert the cost/count sequence
    # with padding-tolerant gaps instead of an exact unpadded row.
    grep -Eq '^\| writer +\| 0\.0030 / 0\.0030 +\| 2 +\| 1 +\| 1 +\| 2 +\|' "$out_dir/summary.md" || exit 1
    # A real setup hook failure must reach the outer run loop as an error,
    # before the fake binary starts. Keep the failure fixture outside the repo.
    (
        AB_TASKS_DIR="$AB_WORK_TMP/broken-tasks"
        mkdir -p "$AB_TASKS_DIR/long-read/repo"
        printf '%s\n' '#!/bin/sh' 'exit 42' > "$AB_TASKS_DIR/long-read/setup.sh"
        chmod +x "$AB_TASKS_DIR/long-read/setup.sh"
        : > "$FAKE_ARGV_FILE"
        if run_one long-read main 11 2>"$FAKE_BIN_DIR/prep.txt" ||
            [ -s "$FAKE_ARGV_FILE" ] ||
            ! grep -q 'prep failed for long-read' "$FAKE_BIN_DIR/prep.txt" ||
            ! tail -n 1 "$AB_RUNS_JSONL" | jq -e '.exit == "prep_failed"' >/dev/null; then
            echo "$prog --self-test: FAIL: prep failure must stop before launch" >&2
            exit 1
        fi
    )
    # Test the smoke gate and summary with isolated, non-zero subagent spend.
    (
        AB_RUNS_JSONL="$out_dir/smoke-gate.jsonl"
        printf '%s\n' '{"task":"reader-smoke","arm":"reader","reader_calls":0,"cost_by_role":{"main":0.012345,"subagent":0.006789}}' > "$AB_RUNS_JSONL"
        write_summary || exit 1
        if require_smoke_reader 2>"$out_dir/smoke-gate.err" ||
            ! grep -q 'reader never fired' "$out_dir/smoke-gate.err" ||
            ! grep -q 'Reader never fired' "$out_dir/summary.md" ||
            ! grep -q 'subagent (median / mean)' "$out_dir/summary.md" ||
            ! grep -q '0.0123 / 0.0000 / 0.0191.*0.0068 / 0.0068' "$out_dir/summary.md"; then
            echo "$prog --self-test: FAIL: smoke gate or cost summary" >&2
            exit 1
        fi
        printf '%s\n' '{"task":"reader-smoke","arm":"reader","reader_calls":1}' >> "$AB_RUNS_JSONL"
        if require_smoke_reader 2>/dev/null; then exit 1; fi
        printf '%s\n' '{"task":"reader-file-smoke","arm":"reader","reader_calls":1}' >> "$AB_RUNS_JSONL"
        require_smoke_reader
    ) || exit 1

    # --- named-endpoint --allow-external opt-in (offline) -------------
    # Uses only the fake binary and fixture configs: no live calls and
    # no real credential/config reads. The fixture user config's writer
    # endpoint ("other" vs default "llama") is the effective named
    # endpoint; the reader endpoint ("llama") equals the default and
    # needs no opt-in, and the main arm has no role endpoint at all.
    # The smoke fixture's arm loop arms the gate and the argv check on
    # real run_one calls (all in subshells, so a global restore cannot
    # silently re-enable the flag for the other cases).
    #   * run_one without the opt-in on a named-endpoint arm fails
    #     before the fake binary runs (argv untouched, no run row).
    #   * preflight_external rejects that arm and names the opt-in.
    #   * a reader arm whose effective endpoint is the default passes
    #     the gate without the opt-in and the flag is not forwarded.
    #   * with the opt-in the flag reaches the fake binary as one
    #     argv element.
    (
        allow_external=0
        reader_endpoint=llama writer_endpoint=other
        reader_model=reader-test writer_model=writer-test
        _ext_cfg="$AB_CFG_TMP/ext-guard.json"
        generate_config "$_ext_cfg" reader+writer "$AB_BASE_JSON" || exit 1
        printf '0\n' > "$spent_file"; printf '0\n' > "$launch_fail_file"
        set_fake 0 0 0.01 0
        : > "$FAKE_ARGV_FILE"
        _runs_before=$(wc -l < "$AB_RUNS_JSONL" | tr -d ' ')
        if run_one "add-flag" reader+writer 21 2>"$FAKE_BIN_DIR/ext-run.txt"; then
            echo "$prog --self-test: FAIL: run with named endpoint must be rejected without --allow-external" >&2
            exit 1
        fi
        grep -q -- '--allow-external' "$FAKE_BIN_DIR/ext-run.txt" \
            || { echo "$prog --self-test: FAIL: run diagnostic must name --allow-external" >&2; exit 1; }
        [ ! -s "$FAKE_ARGV_FILE" ] || { echo "$prog --self-test: FAIL: fake binary ran despite preflight rejection" >&2; exit 1; }
        _runs_after=$(wc -l < "$AB_RUNS_JSONL" | tr -d ' ')
        [ "$_runs_before" = "$_runs_after" ] \
            || { echo "$prog --self-test: FAIL: rejected run must not record a run row" >&2; exit 1; }
        if preflight_external "$_ext_cfg" reader+writer 2>"$FAKE_BIN_DIR/ext-guard.txt"; then
            echo "$prog --self-test: FAIL: preflight must reject named endpoint without --allow-external" >&2
            exit 1
        fi
        grep -q -- '--allow-external' "$FAKE_BIN_DIR/ext-guard.txt" \
            || { echo "$prog --self-test: FAIL: preflight diagnostic must name --allow-external" >&2; exit 1; }
        # The gate is per-arm and configuration-based: an arm with no
        # effective named endpoint must still pass it.
        generate_config "$_ext_cfg" main "$AB_BASE_JSON" || exit 1
        preflight_external "$_ext_cfg" main || { echo "$prog --self-test: FAIL: main arm must not need --allow-external" >&2; exit 1; }
        # A reader arm on the default endpoint passes without the
        # opt-in, and the flag is not forwarded.
        reader_endpoint=llama writer_endpoint=other
        set_fake 0 0 0.01 0
        : > "$FAKE_ARGV_FILE"
        run_one "add-flag" reader 22 || exit 1
        if grep -q -- '--allow-external' "$FAKE_ARGV_FILE"; then
            echo "$prog --self-test: FAIL: --allow-external forwarded without the opt-in" >&2
            exit 1
        fi
        # With the opt-in the flag reaches the fake binary as one
        # argv element (the fake records its argv, so this asserts
        # forwarding, not config alone).
        allow_external=1
        reader_endpoint=llama writer_endpoint=other
        set_fake 0 0 0.01 0
        : > "$FAKE_ARGV_FILE"
        run_one "add-flag" reader+writer 21 || exit 1
        grep -q -- '--allow-external' "$FAKE_ARGV_FILE" \
            || { echo "$prog --self-test: FAIL: --allow-external not forwarded to fake binary" >&2; exit 1; }
    ) || exit 1
    echo "$prog --self-test: ok"
    exit 0
fi


# Alternate forward and reverse arm order to balance order effects.
run_arms() {
    _arm_task="$1" _arm_repeat="$2"
    if [ "$((_arm_repeat % 2))" -eq 0 ]; then
        _order="reader+writer writer reader main"
    else
        _order=$ARM_ORDER
    fi
    for _selected_arm in $_order; do
        if [ "$smoke" -eq 1 ] || [ -z "$arm_filter" ] || [ "$arm_filter" = "$_selected_arm" ]; then
            run_one "$_arm_task" "$_selected_arm" "$_arm_repeat" || return 1
        fi
    done
}

# --- boot: resolve the user config (once) ------------------------------
# The runner is awake on the user's real config: we READ it once here
# (never write, never copy) and project it through base_config once.
if [ "$self_test" -eq 0 ]; then
    USER_CFG=$(resolve_user_cfg)
    if [ ! -f "$USER_CFG" ]; then
        echo "$prog: user config not found at $USER_CFG (run 'wakil init' or pass WAKIL_CONFIG)" >&2
        exit 1
    fi
    AB_BASE_JSON=$(base_config "$USER_CFG") || {
        echo "$prog: could not build the hermetic base config from $USER_CFG" >&2
        exit 1
    }
    # --- preflight: binary, version, models ------------------------
    # Fail fast with a readable error before any run: the wakil binary
    # must exist; its version is printed (the installed binary must be
    # the branch build — the A/B consumes per-role fields a v0.8.23
    # binary does not emit); and the main/reader model ids must resolve
    # in the generated config.
    case "$wakil_bin" in
        */*) [ -x "$wakil_bin" ] || { echo "$prog: preflight: wakil binary not executable: $wakil_bin" >&2; exit 1; } ;;
        *) command -v "$wakil_bin" >/dev/null 2>&1 || { echo "$prog: preflight: wakil binary not found: $wakil_bin (pass --wakil PATH)" >&2; exit 1; } ;;
    esac
    _pf_version=$("$wakil_bin" version 2>/dev/null | head -n 1 | tr -d '\r' || echo 'unknown')
    [ -n "$_pf_version" ] || _pf_version="unknown"
    echo "$prog: preflight: wakil binary: $wakil_bin"
    echo "$prog: preflight: wakil version: $_pf_version"
    echo "$prog: preflight: config: $USER_CFG"
    echo "$prog: preflight: main model: ${main_model:-<from config>}  reader model: ${reader_model:-<from config>}  writer model: ${writer_model:-<from config>}"
    resolve_reader_threshold || exit 1
    # Validate every selected arm before starting a model run. The
    # named-endpoint opt-in check runs per arm on the same generated
    # config, so a selected arm with effective named endpoints fails
    # here — before prepare/resolve model work — without --allow-external.
    _probe_cfg="$AB_CFG_TMP/preflight.json"
    for _probe_arm in $ARM_ORDER; do
        if [ "$smoke" -eq 0 ] && [ -n "$arm_filter" ] && [ "$arm_filter" != "$_probe_arm" ]; then
            continue
        fi
        generate_config "$_probe_cfg" "$_probe_arm" "$AB_BASE_JSON" \
            && require_hisn "$_probe_cfg" \
            && preflight_external "$_probe_cfg" "$_probe_arm" || exit 1
    done
    echo "$prog: preflight: sandbox backend: hisn (default profile; signing off)"
    rm -f "$_probe_cfg"
fi

for _task in $AB_TASKS; do
    _r=1
    while [ "$_r" -le "$repeats" ]; do
        if budget_spent_enough; then
            break
        fi
        run_arms "$_task" "$_r" || exit 1
        _r=$((_r + 1))
    done
done

write_summary
if [ "$smoke" -eq 1 ]; then
    require_smoke_reader && require_smoke_writer || exit 1
fi

printf '%s: done. Spent %s / %s USD. Results: %s\n' "$prog" "$(spent_now)" "$budget_usd" "$out_dir"
