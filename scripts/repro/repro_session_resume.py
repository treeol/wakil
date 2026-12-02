#!/usr/bin/env python3
"""repro_session_resume.py — reproduce the sandbox loss after a Wakil restart.

Drives the REAL wakil binary over a pty against a fake SSE model (no real
model call), with isolated HOME/XDG dirs, then restarts it and resumes the
same chat, and runs a shell command. Prints the exact errors.

Testbed-only. Writes only under the given root (a /tmp/wakwa-<id> dir).

Usage:
  repro_session_resume.py <wakil-bin> <hisn-bin> <root> <case>

  case a: /exit, restart, resume, shell command
  case b: kill -9 while a detached exec runs, restart, resume, shell command
  case c: kill -9 while idle, restart, resume, shell command
"""
import fcntl
import glob
import json
import os
import pty
import re
import select
import shutil
import signal
import socket
import sqlite3
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BIN = HISN = ""


def log(*a):
    print(*a, flush=True)


class FakeModel(BaseHTTPRequestHandler):
    turns = {}
    calls = {}

    def log_message(self, *a):
        pass

    def _json(self, body):
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path.endswith("/props"):
            self._json(b'{"n_ctx":32768,"n_ctx_total":32768,'
                       b'"default_generation_settings":{"n_ctx":32768}}')
        elif self.path.endswith("/v1/models"):
            self._json(b'{"data":[{"id":"ilm"}]}')
        else:
            self.send_error(404)

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        text = last_user_text(json.loads(self.rfile.read(n)))
        best = ""
        for k in FakeModel.turns:
            if k in text and len(k) > len(best):
                best = k
        frames = [{"choices": [{"delta": {"content": "done"}, "finish_reason": None}]}]
        if best:
            i = FakeModel.calls.get(best, 0)
            FakeModel.calls[best] = i + 1
            rs = FakeModel.turns[best]
            if i < len(rs):
                frames = json.loads(rs[i])
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for fr in frames:
            self.wfile.write(b"data: " + json.dumps(fr).encode() + b"\n\n")
            self.wfile.flush()
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()


def last_user_text(body):
    for m in reversed(body.get("messages", [])):
        if m.get("role") == "user":
            c = m.get("content")
            if isinstance(c, list):
                return " ".join(p.get("text", "") for p in c)
            return c if isinstance(c, str) else ""
    return ""


def tool_call(cid, name, args):
    return json.dumps([
        {"choices": [{"delta": {"tool_calls": [{"index": 0, "id": cid, "type": "function",
                                               "function": {"name": name, "arguments": ""}}]},
                      "finish_reason": None}]},
        {"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"arguments": args}}]},
                      "finish_reason": None}]},
        {"choices": [{"delta": {}, "finish_reason": "tool_calls"}]},
    ])


class Wakil:
    def __init__(self, env, cwd, bin=None):
        self.env = env
        self.cwd = cwd
        self.bin = bin  # default: the module BIN (argv[1])
        self.out = b""
        self.proc = None
        self.master = None

    def start(self, extra):
        self.master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 40, 120, 0, 0))
        self.proc = subprocess.Popen([self.bin or BIN] + extra, cwd=self.cwd, env=self.env,
                                     stdin=slave, stdout=slave, stderr=slave,
                                     preexec_fn=os.setsid)
        os.close(slave)
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        while True:
            try:
                r, _, _ = select.select([self.master], [], [], 0.2)
                if r:
                    d = os.read(self.master, 65536)
                    if not d:
                        return
                    self.out += d
            except OSError:
                return

    def text(self):
        return re.sub(r"\x1b\[[0-9;?]*[a-zA-Z]", "", self.out.decode("utf-8", "replace"))

    def wait(self, pat, timeout=40):
        end = time.time() + timeout
        while time.time() < end:
            m = re.search(pat, self.text(), re.S)
            if m:
                return m
            if self.proc.poll() is not None:
                break
            time.sleep(0.1)
        return None

    def send(self, s):
        os.write(self.master, s.encode())

    def submit(self, s):
        self.send(s)
        time.sleep(0.5)
        self.send("\r")

    def wait_exit(self, timeout=30):
        try:
            self.proc.wait(timeout=timeout)
            return True
        except subprocess.TimeoutExpired:
            return False

    def kill9(self):
        try:
            os.killpg(self.proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        self.proc.wait(timeout=10)


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def hisn_ls(env):
    out = subprocess.run([HISN, "ls"], env=env, capture_output=True, text=True).stdout
    return "\n".join(l for l in out.splitlines() if "wakil" in l) or "(no wakil rows)"


def owner_records(root):
    d = os.path.join(root, "data", "wakil", "hisn", "sessions")
    try:
        recs = {}
        for f in os.listdir(d):
            if f.endswith(".json"):
                v = json.load(open(os.path.join(d, f)))
                recs[f] = {x: v.get(x) for x in ("id", "pid", "pid_start", "name", "started", "mode", "inst")}
        return recs
    except FileNotFoundError:
        return {}


def sessions(root):
    d = os.path.join(root, "sessions")
    try:
        return sorted(f for f in os.listdir(d) if f.endswith(".json"))
    except FileNotFoundError:
        return []


def wait_turn_completed(env_root, n=1, timeout=60):
    """Wait for n turn_completed events in the sessionhost event log.

    The log is the source of truth for a finished turn (the same rule as the
    in-process harness's waitTurns). The WAL of a killed process is applied by
    opening a copy, never the live file."""
    end = time.time() + timeout
    while time.time() < end:
        dbs = glob.glob(os.path.join(env_root, "data", "wakil", "sessionhost", "*", "sessionhost.db"))
        total = 0
        for p in dbs:
            try:
                d = tempfile.mkdtemp(prefix="wakwa-ev-", dir=env_root)
                for f in (p, p + "-wal", p + "-shm"):
                    if os.path.exists(f):
                        shutil.copy(f, d)
                c = sqlite3.connect(os.path.join(d, "sessionhost.db"))
                total += c.execute("select count(*) from events where kind='turn_completed'").fetchone()[0]
                c.close()
                shutil.rmtree(d, ignore_errors=True)
            except sqlite3.Error:
                pass
        if total >= n:
            return True
        time.sleep(0.25)
    return False


def tool_results(env_root):
    """Every tool_call_completed event of the chat: (seq, name, status, preview)."""
    out = []
    for p in glob.glob(os.path.join(env_root, "data", "wakil", "sessionhost", "*", "sessionhost.db")):
        d = tempfile.mkdtemp(prefix="wakwa-ev-", dir=env_root)
        for f in (p, p + "-wal", p + "-shm"):
            if os.path.exists(f):
                shutil.copy(f, d)
        try:
            c = sqlite3.connect(os.path.join(d, "sessionhost.db"))
            for seq, payload in c.execute("select seq,payload from events where kind='tool_call_completed' order by seq"):
                try:
                    j = json.loads(payload)
                    out.append({"seq": seq, "name": j.get("Name"), "status": j.get("Status"),
                                "preview": j.get("ResultPreview") or ""})
                except ValueError:
                    pass
            c.close()
        except sqlite3.Error:
            pass
        shutil.rmtree(d, ignore_errors=True)
    return out


def main():
    global BIN, HISN
    BIN, HISN, root, case = sys.argv[1:5]
    case = case.lower()
    port = free_port()
    srv = ThreadingHTTPServer(("127.0.0.1", port), FakeModel)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    work = os.path.join(root, "work")
    os.makedirs(work, exist_ok=True)
    # Isolated HOME and XDG tree. XDG_RUNTIME_DIR moves hisn's session root and
    # XDG_STATE_HOME its journal state away from the shared dirs.
    env = {k: v for k, v in os.environ.items() if not k.startswith(("WAKIL_", "ILM_", "XDG_"))}
    for d in ("home", "cfg", "data", "run", "state"):
        os.makedirs(os.path.join(root, d), exist_ok=True)
    os.chmod(os.path.join(root, "run"), 0o700)
    env.update({
        "HOME": os.path.join(root, "home"),
        "XDG_CONFIG_HOME": os.path.join(root, "cfg"),
        "XDG_DATA_HOME": os.path.join(root, "data"),
        "XDG_RUNTIME_DIR": os.path.join(root, "run"),
        "XDG_STATE_HOME": os.path.join(root, "state"),
        "WAKIL_CONFIG": os.path.join(root, "config.json"),
        "WAKIL_SESSIONS_DIR": os.path.join(root, "sessions"),
        "WAKIL_HISN_BIN": HISN,
        "PATH": os.path.dirname(HISN) + ":" + os.environ.get("PATH", ""),
        "TERM": "xterm-256color",
    })
    cfgp = os.path.join(root, "config.json")
    if not os.path.exists(cfgp):
        with open(cfgp, "w") as f:
            json.dump({
                "endpoints": {"test": {"kind": "openai",
                                       "base_url": f"http://127.0.0.1:{port}", "model": "ilm"}},
                "default_endpoint": "test",
                "approval": "auto",
                "sandbox": {"backend": "hisn", "binary": os.path.basename(HISN)},
            }, f)
    args = ["--config", cfgp, "--sandbox", "hisn", "--workdir", work]
    # A plain echo: no redirect (a redirect is destructive and prompts even
    # under approval auto), so the turn runs unattended to completion.
    sh_cmd = "echo shell-ok-12345"
    sh_cmd2 = "echo shell2-ok-67890"
    sh_cmd3 = "echo shell3-ok-abcde"
    sh_cmd4 = "echo shell4-ok-fghij"
    FakeModel.turns = {
        "run one": [tool_call("c1", "run_shell", json.dumps({"command": sh_cmd}))],
        "run two": [tool_call("c2", "run_shell", json.dumps({"command": sh_cmd2}))],
        "run detached": [tool_call("c3", "run_background",
                                   json.dumps({"command": "sleep 120", "label": "sleepbg"}))],
        "run three": [tool_call("c4", "run_shell", json.dumps({"command": sh_cmd3}))],
        "run four": [tool_call("c6", "run_shell", json.dumps({"command": sh_cmd4}))],
        "run sync": [tool_call("c5", "write_file",
                               json.dumps({"path": "probe.txt", "content": "probe"}))],
    }
    FakeModel.calls = {}

    w = Wakil(env, work)
    log(f"== case {case}: first process ==")
    w.start(args)
    if not w.wait(r"type a task", 60):
        log("FAIL: no prompt in first process\n", w.text()[-2000:])
        return 2
    w.submit("run one")
    if not w.wait(r"shell-ok", 60):
        log("FAIL: first shell command did not produce output\n", w.text()[-3000:])
        return 2
    if not wait_turn_completed(root, 1, 60):
        log("FAIL: first turn never completed (no turn_completed event)\n", w.text()[-3000:])
        return 2
    log("first turn completed (turn_completed event seen)")
    log("hisn ls after first run:\n" + hisn_ls(env))
    recs = owner_records(root)
    log("owner records: ", json.dumps(recs))
    # The chat id is the hisn session id of the owner record (record.ID is
    # the chat id the backend keys on).
    sid = next(iter(recs.values()))["id"] if recs else None
    log("chat id: ", sid)
    if case == "b":
        w.submit("run detached")
        time.sleep(3)
        log("hisn ls during detached exec:\n" + hisn_ls(env))
    # first process ends by /exit (cases a and up) or kill -9 (b, c)
    if case in ("a", "up"):
        w.submit("/exit")
        ended = w.wait_exit(15)
        log("after /exit: process ended =", ended, "code", w.proc.returncode)
        if not ended:
            log("/exit did not end the process in 15s; screen tail:\n", w.text()[-700:])
            # ctrl+c twice quits from idle (internal/tui/tui.go:1347).
            w.send("\x03")
            time.sleep(0.5)
            w.send("\x03")
            if not w.wait_exit(25):
                log("first process did not exit on ctrl+c; killing")
                w.kill9()
        log("first process ended, code", w.proc.returncode)
    else:
        w.kill9()
        log("first process killed -9 (pid", w.proc.pid, ")")
    time.sleep(1)
    log("hisn ls after the first process ended:\n" + hisn_ls(env))
    # Events after this seq belong to the resumed process (the pass criterion).
    first_last_seq = max([r["seq"] for r in tool_results(root)] or [0])
    log("last tool event seq of the first process:", first_last_seq)
    # What does hisn itself say about the stale session, and is its
    # supervisor process alive? (ls classifies by control socket; the name
    # registry is separate.)
    try:
        for s in json.loads(subprocess.run([HISN, "ls", "--json"], env=env, capture_output=True, text=True).stdout).get("sessions", []):
            if s.get("name", "").startswith("wakil"):
                sp = s.get("supervisor_pid")
                alive = bool(sp) and os.path.exists("/proc/%d" % sp)
                log("stale per hisn ls: id", s["id"], "state", s.get("state"), "supervisor_pid", sp,
                    "supervisor alive =", alive, "clients", s.get("clients"))
    except ValueError as e:
        log("stale ls probe error:", e)
    # The same listing with Wakil's SCRUBBED env (PATH, HOME, XDG_RUNTIME_DIR,
    # XDG_STATE_HOME only; internal/sandbox/hisn/cmd.go:31): if this differs
    # from the full-env listing, the resume bug is an env difference.
    scrub = {k: env[k] for k in ("PATH", "HOME", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "LANG", "TZ", "TERM") if k in env}
    scrub_out = subprocess.run([HISN, "ls", "--json"], env=scrub, capture_output=True, text=True)
    log("scrubbed-env ls rc", scrub_out.returncode, "stderr", scrub_out.stderr.strip()[:200])
    try:
        log("scrubbed-env ls:", [(s["id"][:8], s.get("state"), s.get("name")) for s in json.loads(scrub_out.stdout).get("sessions", [])])
    except ValueError as e:
        log("scrubbed ls parse error:", e)
    # Probe the stale session exactly as Wakil's reconcile would: ls --json
    # state, then inspect --json (ok + policy hostname, the instance token).
    stale = subprocess.run([HISN, "ls", "--json"], env=env, capture_output=True, text=True).stdout
    try:
        for s in json.loads(stale).get("sessions", []):
            if s.get("name", "").startswith("wakil") and s.get("state") == "running":
                insp = subprocess.run([HISN, "inspect", "--session", s["id"], "--json"],
                                      env=env, capture_output=True, text=True)
                d = json.loads(insp.stdout or "{}")
                host = [l for l in (d.get("policy") or "").splitlines() if "hostname" in l]
                log("stale session", s["id"], "inspect ok =", d.get("ok"), "| supervisor_pid =", s.get("supervisor_pid"), "|", host)
    except (ValueError, KeyError) as e:
        log("stale-session probe error:", e)
    log("owner records after end: ", json.dumps(owner_records(root)))

    log(f"== case {case}: restart + resume ==")
    # Upgrade case: the first process ran the OLD build (argv[1]); the resumed
    # processes run the new build (REPRO_NEW_BIN).
    newbin = os.environ.get("REPRO_NEW_BIN") if case == "up" else None
    if case == "up" and not newbin:
        log("FAIL: case 'up' needs REPRO_NEW_BIN set")
        return 2
    w2 = Wakil(env, work, bin=newbin)
    FakeModel.calls = {}
    w2.start(args + ["--resume"])
    if not w2.wait(r"type a task", 60):
        log("FAIL: no prompt after resume\n", w2.text()[-3000:])
        return 2
    time.sleep(1)
    w2.submit("run two")
    ok = w2.wait(r"shell2-ok", 60)
    done = wait_turn_completed(root, 2, 60) if ok else False
    log("resumed turn completed:", done)
    # Second probe after the first failure: a sandboxed file tool (the sync
    # path through admit -> lazy Start) and a third shell command.
    w2.submit("run sync")
    w2.wait(r"probe", 30)
    done3 = wait_turn_completed(root, 3, 60)
    w2.submit("run three")
    ok3 = w2.wait(r"shell3-ok", 60)
    done4 = wait_turn_completed(root, 4, 60)
    log("probe write after failure: completed =", done3, "; third shell: seen =", ok3, "completed =", done4)

    # --- third process: a second restart + resume of the same chat ---
    log("== case", case, ": second restart ==")
    if case == "a":
        w2.submit("/exit")
        if not w2.wait_exit(30):
            w2.kill9()
    else:
        w2.kill9()
        log("second process killed -9 (pid", w2.proc.pid, ")")
    time.sleep(1)
    log("hisn ls after the second process ended:\n" + hisn_ls(env))
    w3 = Wakil(env, work, bin=newbin)
    w3.start(args + ["--resume"])
    if not w3.wait(r"type a task", 60):
        log("FAIL: no prompt after the second resume\n", w3.text()[-3000:])
        return 2
    time.sleep(1)
    w3.submit("run four")
    ok4 = w3.wait(r"shell4-ok", 60)
    done5 = wait_turn_completed(root, 5, 60) if ok4 else False
    log("second-resume shell seen =", ok4, "completed =", done5)

    # The pass criterion is the durable event log, never the screen (the
    # resumed screen replays earlier turns, whose text contains the same
    # markers).
    statuses = tool_results(root)
    log("tool_call_completed events:")
    for r in statuses:
        log("  ", r["seq"], r["name"], r["status"], "|", r["preview"][:150])
    # The pass criterion: every tool call across all three processes is ok,
    # and the expected commands are present. seq is per-process (each
    # process restarts), so a seq boundary cannot separate the generations.
    resumed = list(statuses)
    names = [s["name"] for s in resumed]
    expected = ["run_shell", "write_file", "run_shell", "run_shell"] if case != "b" else \
        ["run_shell", "write_file", "run_shell", "run_background", "run_shell"]
    resumed_ok = (len(resumed) >= len(expected)
                  and all(s["status"] == "ok" for s in resumed)
                  and "run_shell" in names)
    log("resumed tool calls:", [(s["seq"], s["name"], s["status"]) for s in resumed])
    with open(os.path.join(root, "screen-resume.txt"), "w") as f:
        f.write(w3.text())
    text = w3.text()
    errs = [l for l in text.splitlines()
            if re.search(r"unavailable|in use|failed|lost|exit status|no active", l, re.I)]
    log("shell command after resume: ", "OK" if ok else "FAILED")
    log("shell command after the second resume: ", "OK" if ok4 else "FAILED")
    log("error-ish lines after resume:\n  " + "\n  ".join(dict.fromkeys(errs[-25:])))
    log("hisn ls after resume:\n" + hisn_ls(env))
    log("owner records after resume: ", json.dumps(owner_records(root)))
    w3.submit("/exit")
    if not w3.wait_exit(30):
        w3.kill9()
        log("third process had to be killed")
    time.sleep(1)
    log("hisn ls at end (live wakil rows here are leaks):\n" + hisn_ls(env))
    return 0 if (ok and ok3 and ok4 and done5 and resumed_ok) else 1


if __name__ == "__main__":
    sys.exit(main())
