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
  LAST_CODE=$code
  save "$name" "$code"
}

fail_capture() {
  echo "capture_hisn_detached_shapes: $1 failed (exit $LAST_CODE)" >&2
  [ -s "$WS/stderr" ] && { echo "--- stderr ---" >&2; cat "$WS/stderr" >&2; }
  [ -s "$WS/stdout" ] && { echo "--- stdout ---" >&2; cat "$WS/stdout" >&2; }
  exit 1
}

echo "workspace: $WS"
echo "session: $SESSION"
echo "out dir: $OUT_DIR"

# Throwaway session in the temp workspace.
run_capture "session-start" run --detach --session-id "$SESSION" --cwd "$WS"
[ "$LAST_CODE" -eq 0 ] || fail_capture "session-start"
sleep 1

extract_exec_id() {
  local json_file="$1" label="$2" id
  if ! id=$(python3 - "$json_file" <<'PY'
import json, sys
try:
    data = json.loads(json.load(open(sys.argv[1])).get("stdout", "").strip())
    if not isinstance(data, dict) or not isinstance(data.get("exec_id"), str) or not data["exec_id"]:
        sys.exit(1)
    print(data["exec_id"])
except (OSError, ValueError, KeyError, TypeError, AttributeError):
    sys.exit(1)
PY
  ); then
    echo "capture $label: hisn exec --detach stdout was not valid JSON with exec_id" >&2
    return 1
  fi
  printf '%s' "$id"
}

# 1. exec --detach a quick echo (the §8.3 fixture capture).
run_capture "exec-start" exec --session "$SESSION" --detach --client wakil --cwd "$WS" -- sh -c 'echo hi; sleep 2'
[ "$LAST_CODE" -eq 0 ] && [ -s "$WS/stdout" ] || fail_capture "exec-start"
EXEC_ID=$(extract_exec_id "$OUT_DIR/exec-start.json" "exec-start") || fail_capture "exec-start"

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
[ "$LAST_CODE" -eq 0 ] && [ -s "$WS/stdout" ] || fail_capture "exec-start-2"
EXEC_ID2=$(extract_exec_id "$OUT_DIR/exec-start-2.json" "exec-start-2") || fail_capture "exec-start-2"
run_capture "exec-signal" exec-signal --session "$SESSION" --exec "$EXEC_ID2" --signal TERM
sleep 1
run_capture "exec-status-signalled" exec-status --session "$SESSION" --exec "$EXEC_ID2" --json

# 6. Bogus exec + wrong incarnation (the three cheap Blocker captures).
run_capture "exec-status-bogus" exec-status --session "$SESSION" --exec e-999 --json
run_capture "exec-status-wrong-incarnation" exec-status --session "$SESSION" --exec "$EXEC_ID" --incarnation 20990101T000000Z-0000 --json

# 7-9. journal reads via the session (the workspace id is the SHA-256 over
# the canonical cwd; --workspace takes a 16-hex id or a name, never a path:
# hisn hashes a non-id value as a name, main.rs:998-1004, and a path can
# never name the session's workspace). --session alone pins the journal
# through session.json (main.rs:951-952), which is the same form Wakil's
# journalWait uses (detached.go:509-518).
# journal --info cannot be combined with --session (cli.rs:636-639
# conflicts). The workspace id is read from the session's own session.json
# (the runtime roots are the same ones hisn uses: detached.go:442-481), and
# --info runs against that 16-hex id alone. The test runs the capture script
# with XDG_RUNTIME_DIR + XDG_STATE_HOME pointing at the run dir, so the
# lookup below always resolves.
WSID=""
for root in ${XDG_RUNTIME_DIR:+$XDG_RUNTIME_DIR/hisn} /tmp/hisn-"$(id -u)"; do
  if [ -f "$root/$SESSION/session.json" ]; then
    WSID=$(python3 -c "import json;print(json.load(open('$root/$SESSION/session.json'))['workspace']['id'])" 2>/dev/null || true)
    break
  fi
done
if [ -n "$WSID" ]; then
  run_capture "journal-info" journal --info --workspace "$WSID"
else
  # Unresolvable session.json: keep the path shape (hashed as a name).
  run_capture "journal-info" journal --info --workspace "$WS"
fi

# 8. One journal wait (5s) via --session ALONE (proves the env var is
# wired; a timeout is the shape of an empty journal read, not a failure).
run_capture "journal-wait" journal --after-wseq 0 --wait 5 --session "$SESSION" --json

# 9. Stop the session, then a final journal read (session/stop) + status.
run_capture "session-stop" stop --session "$SESSION"
run_capture "journal-after-stop" journal --after-wseq 0 --session "$SESSION" --json
run_capture "exec-status-after-stop" exec-status --session "$SESSION" --exec "$EXEC_ID" --json

echo "captured:"
ls "$OUT_DIR"
