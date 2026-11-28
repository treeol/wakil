#!/bin/sh
# Capture one real reply of every detached-path hisn call (0.6.7) into
# .tmp/hisn-shapes/<call>.json. Run on a host where hisn runs:
#
#   WAKIL_HISN_BIN=$PWD/.tmp/hisn-0.6.7/hisn-x86_64-linux-gnu bash scripts/capture_hisn_detached_shapes.sh
#
# It starts a throwaway session in a temp workspace, runs each call once,
# saves raw stdout/stderr/exit, and stops the session via trap (a failed
# run never leaves a session). No secrets, no real keys, no network.
set -eu

: "${WAKIL_HISN_BIN:?set WAKIL_HISN_BIN to the hisn 0.6.7 binary}"
[ -x "$WAKIL_HISN_BIN" ] || { echo "WAKIL_HISN_BIN not executable: $WAKIL_HISN_BIN" >&2; exit 1; }

OUT_DIR="${HISN_SHAPES_DIR:-.tmp/hisn-shapes}"
mkdir -p "$OUT_DIR"

SESSION="wakil-capture-$$"
WS=$(mktemp -d "${TMPDIR:-/tmp}/wakil-capture-ws.XXXXXX")

cleanup() {
  "$WAKIL_HISN_BIN" stop --session "$SESSION" >/dev/null 2>&1 || true
  rm -rf "$WS"
}
trap cleanup EXIT INT TERM

save() {
  # save <name> <exit-code> — reads stdout/stderr files from $WS/…
  name="$1"; code="$2"
  python3 - "$OUT_DIR/$name.json" "$code" "$WS/stdout" "$WS/stderr" <<'PY'
import json, sys
out_path, code, stdout_path, stderr_path = sys.argv[1:5]
stdout = open(stdout_path).read() if stdout_path else ""
stderr = open(stderr_path).read() if stderr_path else ""
json.dump({"exit": int(code), "stdout": stdout, "stderr": stderr}, open(out_path, "w"), indent=2)
PY
}

run_capture() {
  # run_capture <name> <hisn args...>
  name="$1"; shift
  set +e
  "$WAKIL_HISN_BIN" "$@" >"$WS/stdout" 2>"$WS/stderr"
  code=$?
  set -e
  save "$name" "$code"
}

echo "workspace: $WS"
echo "session: $SESSION"
echo "out dir: $OUT_DIR"

# Throwaway session in the temp workspace.
run_capture "session-start" run --detach --session-id "$SESSION" --cwd "$WS"
sleep 1

# 1. exec --detach a quick echo (the §8.3 fixture capture).
run_capture "exec-start" exec --session "$SESSION" --detach --client wakil --cwd "$WS" -- sh -c 'echo hi; sleep 2'
EXEC_ID=$(python3 -c "import json;print(json.load(open('$OUT_DIR/exec-start.json'))['stdout'].strip() and json.loads(json.load(open('$OUT_DIR/exec-start.json'))['stdout'].strip())['exec_id'])")

# 2. exec-status while running.
run_capture "exec-status-running" exec-status --session "$SESSION" --exec "$EXEC_ID" --json

# 3. exec-output plain and --json.
run_capture "exec-output-plain" exec-output --session "$SESSION" --exec "$EXEC_ID"
run_capture "exec-output-json" exec-output --session "$SESSION" --exec "$EXEC_ID" --json

# 4. Wait for exit (sleep 2) then exec-status / exec-output after exit.
sleep 3
run_capture "exec-status-exited" exec-status --session "$SESSION" --exec "$EXEC_ID" --json
run_capture "exec-output-exited" exec-output --session "$SESSION" --exec "$EXEC_ID" --json

# 5. A second sleep-30 exec, then exec-signal, then signalled status.
run_capture "exec-start-2" exec --session "$SESSION" --detach --client wakil --cwd "$WS" -- sh -c 'sleep 30'
EXEC_ID2=$(python3 -c "import json;print(json.loads(json.load(open('$OUT_DIR/exec-start-2.json'))['stdout'].strip())['exec_id'])")
run_capture "exec-signal" exec-signal --session "$SESSION" --exec "$EXEC_ID2" --signal TERM
sleep 1
run_capture "exec-status-signalled" exec-status --session "$SESSION" --exec "$EXEC_ID2" --json

# 6. Bogus exec + wrong incarnation (the three cheap Blocker captures).
run_capture "exec-status-bogus" exec-status --session "$SESSION" --exec e-999 --json
run_capture "exec-status-wrong-incarnation" exec-status --session "$SESSION" --exec "$EXEC_ID" --incarnation 20990101T000000Z-0000 --json

# 7. journal --info --workspace.
run_capture "journal-info" journal --info --workspace "$WS"

# 8. One journal wait (5s) with --workspace + --session.
run_capture "journal-wait" journal --after-wseq 0 --wait 5 --workspace "$WS" --session "$SESSION" --json

# 9. Stop the session, then a final journal read (session/stop) + status.
run_capture "session-stop" stop --session "$SESSION"
run_capture "journal-after-stop" journal --after-wseq 0 --workspace "$WS" --json
run_capture "exec-status-after-stop" exec-status --session "$SESSION" --exec "$EXEC_ID" --json

echo "captured:"
ls "$OUT_DIR"
