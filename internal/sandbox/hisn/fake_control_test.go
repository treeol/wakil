package hisn

// fake_control_test.go: the fake hisn supervisor's §7 control-socket server.
// One JSON object per line, one response line per request, in order, max 64
// KiB. Execs get exec_id "e-<n>" (monotonic); signal takes exec_id; fds come
// only on the first line of a connection, only for exec (SCM_RIGHTS).
// Stale-exec semantics: E_NOT_FOUND for an unknown exec_id or a recycled pid.

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type fakeCtl struct {
	dir   string // session directory (the clients.jsonl record lives here)
	mu    sync.Mutex
	next  int64                   // exec counter
	execs map[string]*fakeExecRec // exec_id → exec (finished ones kept: signal → E_NOT_FOUND)
	// sessioninfoErr, when set, makes every sessioninfo request fail with
	// this error code (the unknown-probe hook). It is set by fakeCtlServe
	// from the fake state dir's run_mode file before serving starts.
	sessioninfoErr string
}

// fakeClientField is the "client" object of a request, as hisn 0.4.0 parses it
// (deny_unknown_fields: `uid` or any other key is E_BAD_REQUEST).
type fakeClientField struct {
	Label  *string `json:"label"`
	Source *string `json:"label_source"`
	ReqID  *string `json:"req_id"`
}

// fakeClientErr validates a request's client object the way hisn does and
// returns its E_BAD_REQUEST message, or "". It records each valid client
// record in <dir>/clients.jsonl (op, label, req_id) for the tests.
func fakeClientErr(dir, op string, raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var cf fakeClientField
	if err := dec.Decode(&cf); err != nil {
		return "bad client object: " + err.Error()
	}
	rec := map[string]any{"op": op, "label": "", "req_id": ""}
	if cf.Label != nil {
		rec["label"] = *cf.Label
	}
	if cf.ReqID != nil {
		rec["req_id"] = *cf.ReqID
	}
	if f, err := os.OpenFile(filepath.Join(dir, "clients.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		b, _ := json.Marshal(rec)
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	return ""
}

type fakeExecRec struct {
	id  string
	pid int
}

func fakeCtlServe(ln net.Listener, dir string) {
	c := &fakeCtl{execs: map[string]*fakeExecRec{}, dir: dir}
	// run_mode "sessioninfo-E_INTERNAL" (written by the test harness):
	// sessioninfo requests fail with this code — a probe failure, never
	// death — while execs serve normally.
	if state := os.Getenv("HISN_FAKE_STATE"); state != "" {
		if mode, _ := os.ReadFile(filepath.Join(state, "run_mode")); string(mode) == "sessioninfo-E_INTERNAL" {
			c.sessioninfoErr = "E_INTERNAL"
		}
	}
	go func() {
		if exists(filepath.Join(dir, "refuse")) { // test hook: stop accepting (dial still works on a stream socket until the listener closes, so close it outright)
			_ = ln.Close()
			return
		}
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if exists(filepath.Join(dir, "refuse")) { // became refusing mid-flight
				_ = conn.Close()
				_ = ln.Close()
				return
			}
			go c.serve(conn)
		}
	}()
}

func (c *fakeCtl) serve(conn net.Conn) {
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	for {
		// First line may carry fds (exec only).
		line, fds, err := readMsg(uc)
		if err != nil {
			return
		}
		var req struct {
			Op     string            `json:"op"`
			Argv   []string          `json:"argv"`
			Cwd    string            `json:"cwd"`
			Env    map[string]string `json:"env"`
			Signal string            `json:"signal"`
			ExecID string            `json:"exec_id"`
			Path   string            `json:"path"`
			Mode   string            `json:"mode"`
			Client json.RawMessage   `json:"client"`
			Row    json.RawMessage   `json:"-"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			writeLine(uc, map[string]any{"ok": false, "error": "E_BAD_REQUEST", "message": "malformed line"})
			return
		}
		if msg := fakeClientErr(c.dir, req.Op, req.Client); msg != "" {
			writeLine(uc, map[string]any{"ok": false, "error": "E_BAD_REQUEST", "message": msg})
			return
		}
		switch req.Op {
		case "exec":
			c.serveExec(uc, req, fds)
			return // one exec per connection: the conn is its life
		case "signal":
			c.mu.Lock()
			ex, ok := c.execs[req.ExecID]
			c.mu.Unlock()
			if !ok {
				writeLine(uc, map[string]any{"ok": false, "error": "E_NOT_FOUND", "message": "no such exec_id"})
				return
			}
			if err := syscall.Kill(ex.pid, signalFromName(req.Signal)); err != nil {
				writeLine(uc, map[string]any{"ok": false, "error": "E_NOT_FOUND", "message": "exec gone"})
				return
			}
			writeLine(uc, map[string]any{"ok": true})
		case "sessioninfo":
			if c.sessioninfoErr != "" {
				writeLine(uc, map[string]any{"ok": false, "error": c.sessioninfoErr, "message": "sessioninfo failing"})
				return
			}
			c.mu.Lock()
			execs := []map[string]any{}
			for id := range c.execs {
				execs = append(execs, map[string]any{"exec_id": id})
			}
			c.mu.Unlock()
			writeLine(uc, map[string]any{"ok": true, "execs": execs})
		case "grant", "revoke", "list", "inspect", "kill":
			writeLine(uc, map[string]any{"ok": true})
		default:
			writeLine(uc, map[string]any{"ok": false, "error": "E_BAD_REQUEST", "message": "unknown op " + req.Op})
		}
	}
}

func (c *fakeCtl) serveExec(uc *net.UnixConn, req struct {
	Op     string            `json:"op"`
	Argv   []string          `json:"argv"`
	Cwd    string            `json:"cwd"`
	Env    map[string]string `json:"env"`
	Signal string            `json:"signal"`
	ExecID string            `json:"exec_id"`
	Path   string            `json:"path"`
	Mode   string            `json:"mode"`
	Client json.RawMessage   `json:"client"`
	Row    json.RawMessage   `json:"-"`
}, fds []int) {
	if len(fds) != 3 || len(req.Argv) == 0 {
		writeLine(uc, map[string]any{"ok": false, "error": "E_BAD_REQUEST", "message": "exec needs argv and 3 fds"})
		return
	}
	// Pass the received fds as the child's stdio.
	var stdin, stdout, stderr *os.File
	stdin = os.NewFile(uintptr(fds[0]), "stdin")
	stdout = os.NewFile(uintptr(fds[1]), "stdout")
	stderr = os.NewFile(uintptr(fds[2]), "stderr")
	if req.Argv[0] == "__lost" {
		// v0.2.0 semantics: the monitor is gone — no response, no exit line;
		// the connection just drops. The client reports Lost.
		return
	}
	if req.Argv[0] == "__noexit" {
		// Wedge hook (0.8.18): the supervisor accepts the exec (the real
		// program from argv[1:] is started) but never sends the exit
		// line and holds the exec connection open no matter what the
		// program does. With the exit line withheld, the ctl client's
		// Wait can only return if something closes the connection.
		// The exec is removed from the live set at once: the supervisor
		// lost track of it, so sessioninfo no longer lists it as live,
		// and the watchdog's liveness probe sees the absence and gives
		// up the wait. (A supervisor stuck in hisn's drive loop keeps
		// its exec_table entry instead; that shape is the named
		// residual risk, and no liveness query can detect it.)
		if len(req.Argv) < 2 {
			writeLine(uc, map[string]any{"ok": false, "error": "E_BAD_REQUEST", "message": "__noexit needs the program argv"})
			return
		}
		cmd := exec.Command(req.Argv[1], req.Argv[2:]...)
		cmd.Dir = req.Cwd
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		if err := cmd.Start(); err != nil {
			writeLine(uc, map[string]any{"ok": false, "error": "E_EXEC", "message": err.Error()})
			return
		}
		id := fmt.Sprintf("e-%d", atomic.AddInt64(&c.next, 1))
		writeLine(uc, map[string]any{"ok": true, "pid": cmd.Process.Pid, "exec_id": id})
		// Reap the program in the background (its stdio copies close with
		// it, like the normal path) but never write the exit line. Hold
		// the connection: block on reads until the client closes it. On
		// that close, kill the program: in real hisn the close would
		// cancel it (TERM, then KILL), and leaving it running leaks one
		// process per run.
		go func() {
			_ = cmd.Wait()
			_ = stdin.Close()
			_ = stdout.Close()
			_ = stderr.Close()
		}()
		for {
			if _, _, err := readMsg(uc); err != nil {
				_ = cmd.Process.Kill()
				return
			}
		}
	}
	cmd := exec.Command(req.Argv[0], req.Argv[1:]...)
	cmd.Dir = req.Cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Start(); err != nil {
		writeLine(uc, map[string]any{"ok": false, "error": "E_EXEC", "message": err.Error()})
		return
	}
	id := fmt.Sprintf("e-%d", atomic.AddInt64(&c.next, 1))
	c.mu.Lock()
	c.execs[id] = &fakeExecRec{id: id, pid: cmd.Process.Pid}
	c.mu.Unlock()
	writeLine(uc, map[string]any{"ok": true, "pid": cmd.Process.Pid, "exec_id": id})

	// Real hisn (DESIGN §14.7) does NOT read the exec connection after the
	// request line: the exec conn carries only the request, the acceptance
	// response, and the exit line. A signal written there would hang — and in
	// the fake it must hang too (a client that signals on the exec conn is
	// buggy and must be caught by tests). Do NOT read further lines here.
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		// Like real hisn: the supervisor's own copies of the program's stdio
		// are not kept, so the pipes reach EOF when the program (and any
		// children holding them) are gone.
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		close(done)
	}()
	// Closing the connection cancels: TERM then KILL after 5 s (protocol §7);
	// the fake does not need to emulate that — the exit line below ends the
	// exec once the program does, and Wakil's Kill path signals on a fresh
	// connection.
	<-done
	c.mu.Lock()
	delete(c.execs, id)
	c.mu.Unlock()
	writeLine(uc, map[string]any{"exit": exitPayloadOf(cmd)})
}

// exitPayloadOf is the §7 exit object: {"code":N} for a normal exit,
// {"signal":"KILL"} when the program was killed by a signal.
func exitPayloadOf(cmd *exec.Cmd) map[string]any {
	if cmd.ProcessState == nil {
		return map[string]any{"lost": true}
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		name := strings.TrimPrefix(strings.ToUpper(ws.Signal().String()), "SIG")
		switch ws.Signal() {
		case syscall.SIGKILL:
			name = "KILL"
		case syscall.SIGTERM:
			name = "TERM"
		}
		return map[string]any{"signal": name}
	}
	return map[string]any{"code": cmd.ProcessState.ExitCode()}
}

func signalFromName(s string) syscall.Signal {
	switch strings.ToUpper(s) {
	case "TERM", "":
		return syscall.SIGTERM
	case "KILL":
		return syscall.SIGKILL
	case "INT":
		return syscall.SIGINT
	case "HUP":
		return syscall.SIGHUP
	}
	return syscall.SIGTERM
}

// readMsg reads one line and any SCM_RIGHTS fds arriving with it. It reads
// ONLY via ReadMsgUnix on the raw conn — never through a bufio.Reader on the
// same conn (bufio would swallow the line into its buffer and ReadMsgUnix
// would then block forever, wedging the exec handshake). The OOB buffer is
// PER CALL: a shared one would let concurrent execs clobber each other's fds.
func readMsg(uc *net.UnixConn) (line []byte, fds []int, err error) {
	buf := make([]byte, 4096)
	oob := make([]byte, 512)
	for {
		n, oobn, _, _, rerr := uc.ReadMsgUnix(buf, oob)
		if rerr != nil {
			return nil, nil, rerr
		}
		if oobn > 0 {
			fds = append(fds, parseOOB(oob[:oobn])...)
		}
		if idx := indexByte(buf[:n], '\n'); idx >= 0 {
			line = append(line, buf[:idx]...)
			return line, fds, nil
		}
		line = append(line, buf[:n]...)
		if len(line) > 64<<10 {
			return nil, nil, fmt.Errorf("line too long")
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func parseOOB(b []byte) []int {
	msgs, err := syscall.ParseSocketControlMessage(b)
	if err != nil {
		return nil
	}
	var fds []int
	for _, m := range msgs {
		if m.Header.Level == syscall.SOL_SOCKET && m.Header.Type == syscall.SCM_RIGHTS {
			for i := 0; i+4 <= len(m.Data); i += 4 {
				fds = append(fds, int(int32(uint32(m.Data[i])|uint32(m.Data[i+1])<<8|uint32(m.Data[i+2])<<16|uint32(m.Data[i+3])<<24)))
			}
		}
	}
	return fds
}

func writeLine(uc *net.UnixConn, v any) {
	b, _ := json.Marshal(v)
	_, _ = uc.Write(append(b, '\n'))
}

var _ = strconv.Itoa
var _ = filepath.Join
var _ = time.Now
