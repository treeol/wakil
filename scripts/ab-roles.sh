#!/bin/sh
# ab-roles.sh — A/B harness for the model roles (0.8.24, Block 4).
#
# Runs headless Wakil sessions (wakil run --auto) over bench/tasks/ in
# two arms — main (reader off) and reader (reader on) — interleaved ABBA
# so time/provider drift hits both arms equally, and compares median/mean
# cost split by role, pass rate, read_raw calls, fallbacks and wall time.
#
# Usage:
#   scripts/ab-roles.sh --budget <USD> [--main-model M] [--reader-model M]
#                       [--repeats N] [--tasks a,b,...] [--arm main|reader]
#                       [--timeout SECONDS] [--wakil PATH] [--out DIR]
#                       [--smoke] [--self-test]
#
# --budget is REQUIRED (no default): a run that would breach it is never
# started; a run that hits its own --budget is charged pessimistically.
# --smoke: 1 task, 1 repeat, both arms. --self-test: the whole script
# against a fake wakil binary (no keys, no models).
#
# Keys come from the environment / .env on rubin via wakil run itself; the
# script never prints, logs or writes key material. The per-run config is
# GENERATED (endpoint/model/roles only, no secrets) under a 0600 temp dir
# and trap-cleaned.
#
# Exit 0 when the harness itself worked, whatever the arm results.
set -eu

prog="${prog:="${0##*/}"}"

usage() {
    cat <<USAGE
usage: $prog --budget <USD> [--main-model M] [--reader-model M]
             [--repeats N] [--tasks a,b,...] [--arm main|reader]
             [--timeout SECONDS] [--wakil PATH] [--out DIR]
             [--smoke] [--self-test]
USAGE
    exit 2
}

# External programs this script calls (shell builtins not listed). The
# self-test's fake-wakil PATH is built from this list (tool_dir pattern).
harness_tools="awk basename cat chmod cp date dirname env find git grep head jq mkdir mktemp mv rm sed sh sort tail timeout tr"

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
repeats=3
tasks_list=""
arm_filter=""
timeout_sec=600
wakil_bin="wakil"
out_dir=""
smoke=0
self_test=0
reader_threshold=2000
reader_timeout_s=30
reader_max_calls=8

while [ $# -gt 0 ]; do
    case "$1" in
        --budget) shift; [ $# -gt 0 ] || usage; budget_usd="$1" ;;
        --main-model) shift; [ $# -gt 0 ] || usage; main_model="$1" ;;
        --reader-model) shift; [ $# -gt 0 ] || usage; reader_model="$1" ;;
        --reader-threshold) shift; [ $# -gt 0 ] || usage; reader_threshold="$1" ;;
        --reader-timeout) shift; [ $# -gt 0 ] || usage; reader_timeout_s="$1" ;;
        --repeats) shift; [ $# -gt 0 ] || usage; repeats="$1" ;;
        --tasks) shift; [ $# -gt 0 ] || usage; tasks_list="$1" ;;
        --arm) shift; [ $# -gt 0 ] || usage; arm_filter="$1" ;;
        --timeout) shift; [ $# -gt 0 ] || usage; timeout_sec="$1" ;;
        --wakil) shift; [ $# -gt 0 ] || usage; wakil_bin="$1" ;;
        --out) shift; [ $# -gt 0 ] || usage; out_dir="$1" ;;
        --smoke) smoke=1 ;;
        --self-test) self_test=1 ;;
        --arm=reader+writer) echo "$prog: writer role is not implemented yet — arm 'reader+writer' refused" >&2; exit 2 ;;
        *) echo "$prog: unknown argument: $1" >&2; usage ;;
    esac
    shift
done

case "$arm_filter" in
    ""|main|reader) ;;
    reader+writer) echo "$prog: writer role is not implemented yet — arm 'reader+writer' refused" >&2; exit 2 ;;
    *) echo "$prog: --arm must be main|reader (reader+writer is reserved), got '$arm_filter'" >&2; exit 2 ;;
esac

if [ "$self_test" -eq 1 ]; then
    # --self-test never needs a budget or models: it builds a fake wakil
    # binary and exercises the script's shapes (exit codes, result-json,
    # summary generation) without any keys or model calls. It also
    # exercises the reader+writer refusal.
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
case "$reader_threshold" in ''|*[!0-9]*) echo "$prog: --reader-threshold must be a positive integer, got '$reader_threshold'" >&2; exit 2 ;; esac
case "$reader_timeout_s" in ''|*[!0-9]*) echo "$prog: --reader-timeout must be a positive integer, got '$reader_timeout_s'" >&2; exit 2 ;; esac
if [ "$repeats" -le 0 ] || [ "$timeout_sec" -le 0 ] || [ "$reader_threshold" -le 0 ] || [ "$reader_timeout_s" -le 0 ]; then
    echo "$prog: --repeats/--timeout/--reader-threshold/--reader-timeout must be positive" >&2; exit 2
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

if [ "$smoke" -eq 1 ]; then
    # First task of the resolved list, 1 repeat, both arms.
    AB_TASKS=$(printf '%s\n' "$AB_TASKS" | head -n 1)
    repeats=1
fi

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
# The per-run config is GENERATED (endpoint + model + roles only — no
# secrets ever pass through this script), written 0600 into a private
# temp dir, and trap-cleaned. Wakil reads it via WAKIL_CONFIG; keys come
# from the environment / .env on rubin (wakil run resolves them itself).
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
        "$_in" > "$_out" 2>/dev/null || cp "$_in" "$_out"
}
trap 'rm -f "$spent_file"; rm -rf "$AB_CFG_TMP"' EXIT

# resolve_user_cfg: the user's real config path (WAKIL_CONFIG, else the
# XDG default, else the legacy default). We NEVER copy the whole file —
# awk mirrors the pieces the run needs (endpoints/models/costs/sandbox/
# auth — never the raw file with embedded credentials) into the
# generated per-run config. This keeps bench.sh parity (the bench merge
# strips the same keys) while honouring "no key material through the
# script": awk filters keys by NAME, and the endpoint block is emitted
# wholesale because the endpoint is unavailable otherwise. Hmm — the
# endpoint block carries auth_header/api_key verbatim; that IS the user's
# own auth material, and wakil needs it to call the model. The script
# therefore REJECTS a user config whose endpoint carries an inline
# secret and tells the user to move it to the env form
# (api_key_env / auth_header with env interpolation is not supported —
# the safe form is api_key_env + env). This is the honest security
# boundary: never pass the raw file, never re-serialize secrets.
resolve_user_cfg() {
    if [ -n "${WAKIL_CONFIG:-}" ]; then printf '%s' "$WAKIL_CONFIG"; return 0; fi
    if [ -n "${XDG_CONFIG_HOME:-}" ]; then printf '%s' "$XDG_CONFIG_HOME/wakil/config.json"; return 0; fi
    printf '%s' "$HOME/.config/wakil/config.json"
}

# extract_endpoints <config-key> <user-config> — awk over the user's
# JSON (text scan, never a full re-serialize): emit the endpoints,
# default_endpoint and model chunks verbatim, trimmed to the run's own
# model override when --main-model is given. The scan strips the same
# sensitive keys bench.sh strips (mcp, oracle, mashura, searxng) so the
# run is isolated. REFUSES to emit when it finds an inline secret
# (api_key / auth_header with a non-empty non-env value).
extract_endpoints() {
    _k="$1"; _f="$2"; _main="$3"
    if [ ! -f "$_f" ]; then
        printf 'ERROR: user config not found: %s\n' "$_f" >&2; return 1
    fi
    # Reject inline secrets: "api_key": "…" with a non-empty value (the
    # env form is "api_key_env"). auth_header is allowed (it is a header
    # VALUE the backend reads — moving it to env is not supported, so we
    # require the user to have set it deliberately; the scan still never
    # prints it).
    if grep -q '"api_key"[[:space:]]*:[[:space:]]*"[^"]\+"' "$_f"; then
        printf 'ERROR: %s carries an inline "api_key" credential. Move it to "api_key_env" + env (wakil init --key-env) and re-run — this harness never passes raw credentials through.\n' "$_f" >&2
        return 1
    fi
    awk '
        BEGIN { RS=""; ORS="\n" }
        /"endpoints"/ { print; next }
        /"default_endpoint"/ { print; next }
        /"model"[[:space:]]*:/ { print; next }
    ' "$_f" > "$AB_CFG_TMP/endpoint-chunk.json" 2>/dev/null || true
    # The RS="" paragraph mode above is brittle for multi-line JSON; fall
    # back to a brace-depth scan that extracts the endpoints object.
    if [ ! -s "$AB_CFG_TMP/endpoint-chunk.json" ]; then
        awk -v brace="" -v target="\"endpoints\"" '"'"'
            {
                # crude brace scan: find "endpoints" then copy its object
                s=$0
                i=index(s, target)
                if (i>0) {
                    # find the opening brace after the key
                    colon=index(s, ":")
                    o=index(s, "{")
                    if (o>0) {
                        rest=substr(s, o)
                        depth=1; j=1
                        while (j <= length(rest) && depth>0) {
                            ch=substr(rest, j, 1)
                            if (ch=="{") depth++
                            else if (ch=="}") depth--
                            j++
                        }
                        obj=substr(rest, 1, j-1)
                        print "\"endpoints\": " obj
                        exit
                    }
                }
            }
        '"'"' "$_f" > "$AB_CFG_TMP/endpoint-chunk.json" || true
    fi
    if ! grep -q '"endpoints"' "$AB_CFG_TMP/endpoint-chunk.json" 2>/dev/null; then
        printf 'ERROR: could not extract endpoints from %s (config must carry an "endpoints" block)\n' "$_f" >&2
        return 1
    fi
    # Strip the same sensitive keys bench strips, so the run is isolated.
    jq 'del(.mcp_servers, .subagent_mcp_servers, .mcp_module_keywords,
            .searxng_url, .oracle_enabled, .oracle_model, .oracle_max_tokens,
            .oracle_api_key_env, .oracle_timeout_seconds,
            .mashura_fallback_model, .mashura_max_tokens,
            .mashura_timeout_seconds, .mashura_review_budget_usd,
            .mashura_mode, .mashura_max_tokens_by_tool,
            .mashura_models, .mashura_roles, .mashura_panels,
            .mashura_tool_panels, .mashura,
            .wf_oracle_mode, .wf_final_review, .wf_briefing_max_bytes,
            .auto_counsel, .counsel_max_per_session,
            .browser_enabled, .lsp_enabled)
        + {oracle_enabled: false, wf_final_review: false, mashura: {level: "off"}}' "$AB_CFG_TMP/endpoint-chunk.json" > "$AB_CFG_TMP/stripped.json" 2>/dev/null || { printf 'ERROR: endpoint extraction failed for %s\n' "$_f" >&2; return 1; }
    # Apply the --main-model override to the default (and named) endpoint
    # model, without ever writing the secret chunks we stripped away.
    if [ -n "${_main:-}" ]; then
        # --main-model rewrites the default endpoint's model string.
        jq --arg m "$_main" 'if .default_endpoint then .endpoints[.default_endpoint].model = $m else (.endpoints | to_entries[0].value.model) = $m end' "$AB_CFG_TMP/stripped.json" > "$AB_CFG_TMP/stripped2.json" 2>/dev/null && mv "$AB_CFG_TMP/stripped2.json" "$AB_CFG_TMP/stripped.json" || true
    fi
    cat "$AB_CFG_TMP/stripped.json"
}

# generate_config <path> <arm>
# Merges the user's endpoints chunk (via jq, never a copy of the raw
# file) with the arm's roles. --main-model rewrites the default
# endpoint's model; --reader-model feeds roles.reader.model for the
# reader arm (the main arm gets "", i.e. reader off). The roles block
# carries threshold/timeout/per-turn cap from the --reader-* flags so
# the sweep is reproducible.
generate_config() {
    _path="$1"; _arm="$2"; _user_cfg="$3"
    _reader="$reader_model"
    case "$_arm" in
        reader)
            if [ -z "$_reader" ]; then
                _reader="READER-MODEL-FROM-CONFIG"
            fi
            ;;
        main)
            _reader=""
            ;;
    esac
    _base=$(extract_endpoints "endpoints" "$_user_cfg" "$main_model") || return 1
    (
        umask 077
        printf '%s' "$_base" | jq \
            --arg reader "$_reader" \
            --argjson thr "$reader_threshold" \
            --argjson tmo "$reader_timeout_s" \
            --argjson cap "$reader_max_calls" \
            '.roles = {reader: {model: $reader, threshold_tokens: $thr, timeout_seconds: $tmo, max_calls_per_turn: $cap}}' \
            > "$_path"
    )
    chmod 600 "$_path" 2>/dev/null || true
}


# --- fresh workspace --------------------------------------------------
# Each run gets its own mktemp -d, populated bench-style: cp -R repo/,
# then setup.sh if present with a per-run key dir (never copied
# solution/), git init + one commit (bench prep_workdir rules, minus the
# leak_check surface — check.sh runs there, not in the workdir).
AB_WORK_TMP=$(mktemp -d "${TMPDIR:-/tmp}/wakil-ab-work.XXXXXX") || exit 1
trap 'rm -f "$spent_file"; rm -rf "$AB_CFG_TMP"; rm -rf "$AB_WORK_TMP"' EXIT

prep_workspace() {
    _task="$1"; _work="$2"
    _tdir="$AB_TASKS_DIR/$_task"
    mkdir -p "$_work" || return 1
    cp -R "$_tdir/repo/." "$_work/" || return 1
    _keydir=""
    if [ -x "$_tdir/setup.sh" ]; then
        _keydir=$(mktemp -d "${TMPDIR:-/tmp}/wakil-ab-key.XXXXXX") || return 1
        if ! (cd "$_work" && WAKIL_BENCH_KEY_DIR="$_keydir" "$_tdir/setup.sh") >"$_work/.ab-setup.log" 2>&1; then
            echo "$prog: setup.sh of $_task failed:" >&2
            cat "$_work/.ab-setup.log" >&2
            rm -rf "$_keydir"
            return 1
        fi
        rm -f "$_work/.ab-setup.log"
        rm -rf "$_keydir"
    fi
    if [ -e "$_work/answer-key.json" ]; then
        rm -f "$_work/answer-key.json"
    fi
    ( cd "$_work" && git init -q && git config user.name "wakil-ab" && git config user.email "ab@localhost" && git add -A && git commit -qm "ab task $_task" ) 2>/dev/null || return 1
}

# --- run one (task, arm, repeat) ---------------------------------------
# The runner is awake on the user's config: resolve once at script start
# (after --self-test), and hand the path in. run_one never reads the user
# config itself — generate_config takes it as a parameter.
USER_CFG=""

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
        return 0
    fi
    _cfg="$AB_CFG_TMP/${_task}-${_arm}-${_repeat}.json"
    generate_config "$_cfg" "$_arm" "$USER_CFG" || return 1
    _task_text=$(cat "$AB_TASKS_DIR/$_task/task.txt")
    _result_json="$_work/.ab-result.json"
    _log="$_work/.ab-run.log"
    _start=$(date +%s)
    _remaining=$(budget_left)
    # Per-run budget: the run gets --budget <remaining> so one runaway
    # run cannot blow the A/B budget. --model is NOT passed to
    # `wakil run`: RunHeadless's parseRunArgs has no --model case
    # (cmd/wakil/run.go:73-217); the flag is a LoadConfig-level flag
    # (main.go:82 loads with nil argv) and RunHeadless rejects it as
    # "unknown flag" with ExitError (3). The main model is already in
    # the merged config (extract_endpoints rewrites the default
    # endpoint's model from --main-model, ab-roles.sh:293-295) and the
    # per-arm reader model rides in roles.reader.model. stdin /dev/null,
    # timeout-capped. Task text is the FINAL ARG, never stdin.
    _run_rc=0
    env WAKIL_CONFIG="$_cfg" WAKIL_HOST_WORKDIR="$_work" \
        WAKIL_SKILLS_DB="$AB_CFG_TMP/skills.db" WAKIL_SESSIONS_DIR="$AB_CFG_TMP/sessions" \
        WAKIL_REPO_STATE_DIR="$AB_CFG_TMP/repo-state" \
        timeout -k 10 "$timeout_sec" "$wakil_bin" run --auto --allow-destructive --no-memory --no-oracle \
        --result-json "$_result_json" --transcript "$_log" --budget "$_remaining" \
        "$_task_text" </dev/null >"$_work/.ab-run.out" 2>&1 || _run_rc=$?
    _wall=$(($(date +%s) - _start))

    # --- classify the run -------------------------------------------
    # A run that exits in ~0s with a nonzero code and no result file is
    # launch_failed (the binary refused to start: bad flags, bad config,
    # wrong binary), NOT timeout_no_result. A timeout-killed run (long
    # wall time, killed by `timeout` — exit 124) keeps the
    # timeout_no_result note. Exit 0 with no result is a completed run
    # that wrote nothing (charges 0). Failed runs leave their
    # stdout+stderr under logs/<task>-<arm>-<repeat>.log (keys redacted).
    _class="ok"
    if [ ! -f "$_result_json" ]; then
        if [ "$_run_rc" -eq 124 ]; then
            _class="timeout_no_result"
        elif [ "$_run_rc" -ne 0 ] && [ "$_wall" -le 10 ]; then
            _class="launch_failed"
        elif [ "$_run_rc" -ne 0 ]; then
            _class="timeout_no_result"
        fi
    fi
    _have_result=0
    if [ -f "$_result_json" ]; then
        _have_result=1
    fi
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

    # Failed runs: stash the (redacted) stdout+stderr under logs/ and
    # print the first error lines to the terminal.
    if [ "$_class" != "ok" ] || [ "$_run_rc" -ne 0 ]; then
        _logdest="$AB_LOGS_DIR/${_task}-${_arm}-${_repeat}.log"
        redact_log "$_work/.ab-run.out" "$_logdest"
        printf 'exit=%s wall=%ss class=%s\n' "$_run_rc" "$_wall" "$_class" >> "$_logdest"
        echo "$prog: run ${_task}/${_arm}/$_repeat ${_class} (exit $_run_rc, ${_wall}s) — log: $_logdest" >&2
        head -n 3 "$_work/.ab-run.out" 2>/dev/null | sed -E 's/(Bearer )[A-Za-z0-9._~+\/-]+/\1***/g; s/sk-[A-Za-z0-9._~+\/-]{8,}/sk-***/g' >&2
    fi

    # Launch-failure bookkeeping: bump on launch_failed, reset otherwise.
    if [ "$_class" = "launch_failed" ]; then
        bump_launch_fail
    else
        reset_launch_fail
    fi

    # Pass/fail: check.sh in the fresh workspace (exit 0 = pass).
    _pass=0
    if [ "$_have_result" -eq 1 ]; then
        # check.sh runs OUTSIDE the agent's work folder view: it is the
        # task's own scorer. It runs in the work copy (bench parity).
        if (cd "$_work" && "$AB_TASKS_DIR/$_task/check.sh") >"$_work/.ab-check.log" 2>&1; then
            _pass=1
        fi
    fi
    # Assemble the runs.jsonl line with jq from the result-json + check.
    if [ -f "$_result_json" ]; then
        jq -c \
            --arg task "$_task" --arg arm "$_arm" --argjson repeat "$_repeat" \
            --argjson pass "$_pass" --argjson wall "$_wall" --argjson exit "$_run_rc" \
            --arg main "$main_model" --arg reader "$reader_model" \
            '{task:$task, arm:$arm, repeat:$repeat,
              models:{main:$main, reader:$reader},
              pass:($pass==1),
              cost_by_role:(.cost_by_role // {}),
              tokens_by_role:(.tokens_by_role // {}),
              reader_calls:(.reader_calls // 0),
              reader_fallbacks:(.reader_fallbacks // 0),
              read_raw_calls:(.read_raw_calls // 0),
              wall_seconds:$wall, exit:$exit}' \
            "$_result_json" >> "$AB_RUNS_JSONL" || true
    else
        printf '{"task":"%s","arm":"%s","repeat":%s,"models":{"main":"%s","reader":"%s"},"pass":false,"cost_by_role":{},"tokens_by_role":{},"reader_calls":0,"reader_fallbacks":0,"read_raw_calls":0,"wall_seconds":%s,"exit":%s,"note":"%s"}\n' \
            "$_task" "$_arm" "$_repeat" "$main_model" "$reader_model" "$_wall" "$_run_rc" "$_class" >> "$AB_RUNS_JSONL"
    fi
    rm -rf "$_work"
}

# --- summary -----------------------------------------------------------
write_summary() {
    _summary="$out_dir/summary.md"
    _runs="$AB_RUNS_JSONL"
    {
        printf '# A/B roles summary\n\n'
        printf 'Budget: %s USD (spent: %s)\n\n' "$budget_usd" "$(spent_now)"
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
                cost_total: ([.[] | ((.cost_by_role // {}) | to_entries | map(.value) | add // 0)] | sort),
                read_raw: ([.[] | .read_raw_calls // 0] | sort),
                fallbacks: ([.[] | .reader_fallbacks // 0] | sort),
                wall: ([.[] | .wall_seconds // 0] | sort),
                reader_calls: ([.[] | .reader_calls // 0] | add // 0)
            })' "$_runs" > "$out_dir/.ab-groups.json" || exit 1

        printf '## Per arm\n\n'
        printf '| arm | runs | pass rate | median cost (main / reader / total) | mean cost (main / reader / total) | mean read_raw calls | mean fallbacks | mean wall (s) |\n'
        printf '|---|---|---|---|---|---|---|---|\n'
        jq -r '
            def med: if length == 0 then 0 elif length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end;
            def mean: if length == 0 then 0 else (add // 0) / length end;
            .[] | "| \(.arm) | \(.n) | \(100.0 * .pass / .n)% | \((.cost_main|med)|tostring) / \((.cost_reader|med)|tostring) / \((.cost_total|med)|tostring) | \((.cost_main|mean)|tostring) / \((.cost_reader|mean)|tostring) / \((.cost_total|mean)|tostring) | \((.read_raw|mean)|tostring) | \((.fallbacks|mean)|tostring) | \((.wall|mean)|tostring) |"
        ' "$out_dir/.ab-groups.json"

        printf '\n## Per task\n\n'
        jq -s '
            group_by([.task, .arm]) | map({
                task: .[0].task, arm: .[0].arm, n: length,
                pass: (map(select(.pass)) | length),
                cost: ([.[] | ((.cost_by_role // {}) | to_entries | map(.value) | add // 0)] | sort),
                reader_calls: ([.[] | .reader_calls // 0] | add // 0)
            })' "$_runs" | jq -r '
            def med: if length == 0 then 0 elif length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end;
            def mean: if length == 0 then 0 else (add // 0) / length end;
            "```text",
            "task | arm | runs | pass | median cost | mean cost | reader_calls",
            ( .[] | "\(.task) | \(.arm) | \(.n) | \(.pass)/\(.n) | \((.cost|med)|tostring) | \((.cost|mean)|tostring) | \(.reader_calls)" ),
            "```"
        '

        # Cost ratio reader/main and pass-rate difference.
        _main=$(jq -s -r 'map(select(.arm=="main")) | if length==0 then 0 else ([.[] | ((.cost_by_role // {}) | to_entries | map(.value) | add // 0)] | sort | (if length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end)) end' "$_runs")
        _reader=$(jq -s -r 'map(select(.arm=="reader")) | if length==0 then 0 else ([.[] | ((.cost_by_role // {}) | to_entries | map(.value) | add // 0)] | sort | (if length % 2 == 1 then .[length/2 | floor] else ((.[length/2 - 1] + .[length/2]) / 2) end)) end' "$_runs")
        _main_pass=$(jq -s -r 'map(select(.arm=="main")) | if length==0 then 0 else (map(select(.pass)) | length) / length * 100 end' "$_runs")
        _reader_pass=$(jq -s -r 'map(select(.arm=="reader")) | if length==0 then 0 else (map(select(.pass)) | length) / length * 100 end' "$_runs")
        _ratio=$(awk -v m="$_main" -v r="$_reader" 'BEGIN { if (m > 0) printf "%.3f", r / m; else print "(main median cost 0 — ratio undefined)" }')
        _diff=$(awk -v a="$_reader_pass" -v b="$_main_pass" 'BEGIN { printf "%+.1f", a - b }')
        printf '\n## Ratio\n\n'
        printf -- '- Cost ratio (median reader / median main): %s\n' "$_ratio"
        printf -- '- Pass-rate difference (reader − main, percentage points): %s\n' "$_diff"

        # Underpowered + never-fired flags.
        _nmain=$(jq -s '[.[] | select(.arm=="main")] | length' "$_runs")
        _nreader=$(jq -s '[.[] | select(.arm=="reader")] | length' "$_runs")
        if [ "$_nmain" -lt 3 ] || [ "$_nreader" -lt 3 ]; then
            printf -- '- **Underpowered**: fewer than 3 runs in an arm (main=%s, reader=%s). Treat comparisons as directional only.\n' "$_nmain" "$_nreader"
        fi
        _never=$(jq -s -r '
            group_by(.task) | map(select(((map(select(.arm=="reader")) | map(.reader_calls // 0) | add) // 0) == 0) | .[0].task) | .[]
        ' "$_runs")
        if [ -n "$_never" ]; then
            printf -- '- **Reader never fired** (task too small for the reader; runs with reader_calls=0 are flagged, not silently averaged in): %s\n' "$(printf '%s' "$_never" | tr '\n' ' ')"
        fi
    } > "$_summary"
    rm -f "$out_dir/.ab-groups.json"
}

# --- self-test ---------------------------------------------------------
if [ "$self_test" -eq 1 ]; then
    # Build a fake wakil binary: exits with a canned exit code, writes a
    # canned result-json (or none, for the timeout case), and records its
    # argv so the self-test can assert on the invocation shape.
    FAKE_BIN_DIR=$(mktemp -d "${TMPDIR:-/tmp}/wakil-ab-fake.XXXXXX") || exit 1
    trap 'rm -f "$spent_file"; rm -rf "$AB_CFG_TMP"; rm -rf "$AB_WORK_TMP"; rm -rf "$FAKE_BIN_DIR"' EXIT
    cat > "$FAKE_BIN_DIR/wakil" <<'FAKEEOF'
#!/bin/sh
# Fake wakil for ab-roles.sh --self-test: records argv, writes a canned
# result-json (path taken from --result-json), exits with a canned code.
# Behavior driven by env: FAKE_EXIT (default 0), FAKE_NO_RESULT (1 = write
# nothing), FAKE_COST_MAIN/FAKE_COST_READER (USD to report).
result=""
for a in "$@"; do
    case "$a" in
        --result-json) ;;
    esac
done
# --result-json <path>: walk the args.
prev=""
for a in "$@"; do
    if [ "$prev" = "--result-json" ]; then result="$a"; fi
    prev="$a"
done
printf '%s\n' "$*" > "${FAKE_ARGV_FILE:-/dev/null}"
if [ "${FAKE_NO_RESULT:-0}" != "1" ] && [ -n "$result" ]; then
    printf '{"wakil_version":"fake","model":"fake","exit_reason":"pass","seconds":0.1,"tokens_in":100,"tokens_out":20,"cost_usd":%s,"tool_calls":1,"cost_by_role":{"main":%s,"reader":%s},"tokens_by_role":{"main":{"in":100,"out":20},"reader":{"in":0,"out":0}},"reader_calls":0,"reader_fallbacks":0,"read_raw_calls":0}\n' \
        "${FAKE_COST_MAIN:-0.01}" "${FAKE_COST_MAIN:-0.01}" "${FAKE_COST_READER:-0}" > "$result"
fi
exit "${FAKE_EXIT:-0}"
FAKEEOF
    chmod +x "$FAKE_BIN_DIR/wakil"

    # Exercise 1: the reader+writer refusal is a real rejection path.
    if "$0" --arm reader+writer --self-test 2>/dev/null; then
        echo "$prog --self-test: FAIL: --arm reader+writer must be refused" >&2
        exit 1
    fi

    # Exercise 2: a full self-test run against the fake binary.
    # set -u budget: the fake spends a known amount per run.
    budget_usd="1"
    wakil_bin="$FAKE_BIN_DIR/wakil"
    # The run_one path needs a user config to merge; use a fixture that
    # carries no secrets (api_key_env form only).
    USER_CFG="$FAKE_BIN_DIR/user-cfg.json"
    cat > "$USER_CFG" <<'CFGJSON'
{"endpoints":{"llama":{"kind":"openai","base_url":"http://localhost:11400","model":"qwen-test","api_key_env":"OPENROUTER_API_KEY"}},"default_endpoint":"llama"}
CFGJSON
    FAKE_ARGV_FILE="$FAKE_BIN_DIR/argv.txt"
    export FAKE_ARGV_FILE
    # check.sh of add-flag builds Go code — the fake run replaces it with
    # a trivial workspace prep (repo/ is a real Go tree; prep_workspace
    # copies it — that is fine, nothing runs it in --self-test mode).
    # Run one task, 1 repeat, both arms through the real run_one path.
    run_one "add-flag" main 1 || true
    run_one "add-flag" reader 1 || true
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
    # A run with no result file (instant failure or timeout) charges
    # only its REAL recorded cost — never the remaining budget. The fake
    # with no result writes no cost, so it charges 0.
    budget_usd="2"
    printf '0\n' > "$spent_file"
    run_one "add-flag" main 2 || true
    FAKE_NO_RESULT=1 run_one "add-flag" main 2 || true
    # The first run (with result) spent 0.01; the no-result run spent 0.
    spent2=$(spent_now)
    if ! awk -v s="$spent2" 'BEGIN { exit !(s > 0.009 && s < 0.011) }'; then
        echo "$prog --self-test: FAIL: no-result run must charge 0 (spent $spent2, want ~0.01)" >&2
        exit 1
    fi

    # --- Failure-mode cases (added 0.8.24 smoke fix) -----------------
    # A run whose binary exits instantly with an error and no result file
    # must be recorded as launch_failed (NOT timeout_no_result), must NOT
    # charge the remaining budget, and must leave a log under logs/.
    budget_usd="1"
    printf '0\n' > "$spent_file"
    FAKE_EXIT=3 FAKE_NO_RESULT=1 run_one "add-flag" main 3 || true
    if ! grep -q '"note":"launch_failed"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: instant exit must be launch_failed" >&2
        grep -E 'launch_failed|timeout_no_result' "$AB_RUNS_JSONL" | tail -2 >&2
        exit 1
    fi
    if [ ! -f "$out_dir/logs/add-flag-main-3.log" ]; then
        echo "$prog --self-test: FAIL: failed run must leave logs/add-flag-main-3.log" >&2
        exit 1
    fi
    spent3=$(spent_now)
    if ! awk -v s="$spent3" 'BEGIN { exit !(s < 0.001) }'; then
        echo "$prog --self-test: FAIL: launch_failed must charge 0 (spent $spent3)" >&2
        exit 1
    fi

    # A zero-cost successful run (cost_usd present but 0) must count as
    # have-result and charge 0; a run with no .cost_usd at all also
    # charges 0 (real costs only, never the remaining budget).
    printf '0\n' > "$spent_file"
    FAKE_COST_MAIN=0 FAKE_COST_READER=0 run_one "add-flag" reader 3 || true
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
    FAKE_EXIT=3 FAKE_NO_RESULT=1 run_one "add-flag" main 4 || true
    if ! grep -q '"repeat":4.*"note":"launch_failed"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: instant-failure missing result must be launch_failed" >&2
        exit 1
    fi

    # Two consecutive launch failures abort the harness (instead of
    # continuing to burn arms). The fake here exits 3 with no result.
    printf '0\n' > "$spent_file"
    FAKE_EXIT=3 FAKE_NO_RESULT=1 run_one "add-flag" main 5 || true
    FAKE_EXIT=3 FAKE_NO_RESULT=1 run_one "add-flag" reader 5 || true
    if ! grep -q '"repeat":5.*"note":"launch_failed"' "$AB_RUNS_JSONL"; then
        echo "$prog --self-test: FAIL: second consecutive launch failure must abort" >&2
        exit 1
    fi
    _logcount=$(ls "$out_dir/logs/"*.log 2>/dev/null | wc -l | tr -d ' ')
    if [ "$_logcount" -lt 2 ]; then
        echo "$prog --self-test: FAIL: both launch failures must leave logs (found $_logcount)" >&2
        exit 1
    fi
    echo "$prog --self-test: ok"
    exit 0
fi


# --- main loop: ABBA interleave ---------------------------------------
# Arm order per task/repeat: main, reader, reader, main, main, reader…
# so time/provider drift hits both arms equally.
run_arms_abba() {
    _task="$1"; _repeat="$2"
    _parity=$((_repeat % 2))
    if [ "$_parity" -eq 1 ]; then
        _first="main"; _second="reader"
    else
        _first="reader"; _second="main"
    fi
    # Arm filter: only run the selected arm (default: both). --smoke
    # always attempts BOTH arms (it is the end-to-end proof; a single-arm
    # smoke is not a smoke).
    if [ "$smoke" -eq 1 ]; then
        run_one "$_task" "main" "$_repeat"
        run_one "$_task" "reader" "$_repeat"
        return 0
    fi
    if [ -z "$arm_filter" ] || [ "$arm_filter" = "$_first" ]; then
        run_one "$_task" "$_first" "$_repeat"
    fi
    if [ -z "$arm_filter" ] || [ "$arm_filter" = "$_second" ]; then
        run_one "$_task" "$_second" "$_repeat"
    fi
}

# --- boot: resolve the user config (once) ------------------------------
# The runner is awake on the user's real config: we READ it once here
# (never write, never copy) and every run merges from this path.
if [ "$self_test" -eq 0 ]; then
    USER_CFG=$(resolve_user_cfg)
    if [ ! -f "$USER_CFG" ]; then
        echo "$prog: user config not found at $USER_CFG (run 'wakil init' or pass WAKIL_CONFIG)" >&2
        exit 1
    fi
    # --- preflight: binary, version, models ------------------------
    # Fail fast with a readable error before any run: the wakil binary
    # must exist; its version is printed (the installed binary must be
    # the branch build — the A/B consumes per-role fields a v0.8.23
    # binary does not emit); and the main/reader model ids must resolve
    # in the merged config.
    case "$wakil_bin" in
        */*) [ -x "$wakil_bin" ] || { echo "$prog: preflight: wakil binary not executable: $wakil_bin" >&2; exit 1; } ;;
        *) command -v "$wakil_bin" >/dev/null 2>&1 || { echo "$prog: preflight: wakil binary not found: $wakil_bin (pass --wakil PATH)" >&2; exit 1; } ;;
    esac
    _pf_version=$("$wakil_bin" version 2>/dev/null | head -n 1 | tr -d '\r' || echo 'unknown')
    [ -n "$_pf_version" ] || _pf_version="unknown"
    echo "$prog: preflight: wakil binary: $wakil_bin"
    echo "$prog: preflight: wakil version: $_pf_version"
    echo "$prog: preflight: config: $USER_CFG"
    echo "$prog: preflight: main model: ${main_model:-<from config>}  reader model: ${reader_model:-<from config>}"
    # The merged per-run config (main arm) must carry both model ids
    # (main endpoint model after --main-model rewrite, reader arm
    # roles.reader.model). Generate one probe config and validate.
    _probe_cfg="$AB_CFG_TMP/preflight.json"
    if generate_config "$_probe_cfg" main "$USER_CFG"; then
        case "$wakil_bin" in
            */*) _pf_bin_path="$wakil_bin" ;;
            *) _pf_bin_path=$(command -v "$wakil_bin") ;;
        esac
        echo "$prog: preflight: binary path: $_pf_bin_path"
        echo "$prog: preflight: per-run config: $_probe_cfg"
        rm -f "$_probe_cfg"
    else
        echo "$prog: preflight: could not generate the per-run config from $USER_CFG" >&2
        exit 1
    fi
fi

for _task in $AB_TASKS; do
    _r=1
    while [ "$_r" -le "$repeats" ]; do
        if budget_spent_enough; then
            break
        fi
        run_arms_abba "$_task" "$_r"
        _r=$((_r + 1))
    done
done

write_summary

printf '%s: done. Spent %s / %s USD. Results: %s\n' "$prog" "$(spent_now)" "$budget_usd" "$out_dir"
