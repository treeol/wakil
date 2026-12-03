package hisn

// Fake-hisn support for the detached-exec verbs (0.6.7 shapes), driven by
// state files under the fake state dir (<state>/detached/...):
//
//   - state/detached/available      — capabilities verbs all available (default)
//   - state/detached/exec-<id>.state   — running|exited|missing (default running)
//   - state/detached/exec-<id>.exit    — numeric exit code (default 0)
//   - state/detached/exec-<id>.out     — output bytes (default "done\n")
//   - state/detached/exec-<id>.inc     — incarnation (default 1)
//   - state/detached/last_wseq         — journal cursor (default 100)
//   - state/detached/wait_mode         — cont — bind immediate exit;
//     closed — exit 7; gap — exit 4; timeout — exit 6; mixed — see below
//   - state/detached/journal_entries   — NDJSON journal records served by
//     `journal --wait` (used by the Block 2 tests)
//   - state/detached/cap_mode          — "old" makes capabilities --json report
//     detached-exec/journal-wait/journal-cursor unavailable (hisn < 0.6.7)
//   - state/detached/session_mode      — "gone" makes exec-status report the
//     session missing (Block 3 lost case)
//   - state/detached/signal_count-<id> — incremented by exec-signal
//
// The fake records every detached verb call in state/detached/calls.log so
// tests can assert the exact argv that reached hisn.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func detachedDir(state string) string {
	d := filepath.Join(state, "detached")
	_ = os.MkdirAll(d, 0o700)
	return d
}

func detRead(state, name, def string) string {
	if b, err := os.ReadFile(filepath.Join(detachedDir(state), name)); err == nil {
		return strings.TrimSpace(string(b))
	}
	return def
}

func detLog(state, line string) {
	f, err := os.OpenFile(filepath.Join(detachedDir(state), "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
}

func detArg(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, name+"=") {
			return strings.TrimPrefix(a, name+"=")
		}
	}
	return ""
}

func detHas(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

// execInc returns the incarnation the fake reports for exec <id>.
func detExecInc(state, id string) int {
	n, _ := strconv.Atoi(detRead(state, "exec-"+id+".inc", "1"))
	return n
}

// detExecIncStr is the table-shape incarnation string (always a string).
func detExecIncStr(state, id string) string {
	return "20261127T000000Z-" + fmt.Sprintf("%04x", detExecInc(state, id))
}

// execState returns running|exited|missing for exec <id>.
func detExecState(state, id string) string {
	switch detRead(state, "exec-"+id+".state", "running") {
	case "missing":
		return "missing"
	case "exited":
		return "exited"
	default:
		return "running"
	}
}

func detExecExit(state, id string) int {
	n, _ := strconv.Atoi(detRead(state, "exec-"+id+".exit", "0"))
	return n
}

func detExecOut(state, id string) string {
	if b, err := os.ReadFile(filepath.Join(detachedDir(state), "exec-"+id+".out")); err == nil {
		return string(b)
	}
	return "done\n"
}

// fakeCapabilities handles `hisn capabilities --json`.
func fakeCapabilities(state string, args []string) int {
	_ = args
	detLog(state, "capabilities")
	mode := detRead(state, "cap_mode", "new")
	feat := func(avail bool) map[string]any {
		m := map[string]any{"available": avail}
		if !avail {
			m["reason"] = "not in this version"
		}
		return m
	}
	features := map[string]any{
		"detached-exec":    feat(mode == "new"),
		"journal-cursor":   feat(mode == "new"),
		"journal-wait":     feat(mode == "new"),
		"journal-unread":   feat(mode == "new"),
		"detach041":        feat(mode == "new"),
		"seat-token-stdin": feat(true),
		"exec_no_tty":      feat(mode == "new"),
		"stdin_limit":      feat(mode == "new"),
		"profile_validate": feat(mode == "new"),
		"run_json":         feat(true),
		"stop_json":        feat(true),
	}
	// hisn 0.7.x capabilities (session-limits 0.7.0, gpu-rocm 0.7.1): present
	// only when the fake reports a 0.7.x version (cap_ver state file).
	ver := detRead(state, "cap_ver", "0.6.7")
	if ver >= "0.7.0" {
		feat70 := feat(mode == "new" || mode == "limits")
		features["session-limits"] = feat70
	}
	if ver >= "0.7.1" {
		features["gpu-rocm"] = feat(mode != "gpu-missing")
	}
	// hisn-capabilities/v1 (check.rs:677-717): features is a list of
	// {name, available, reason?}, not a map.
	featList := make([]any, 0, len(features))
	for name, f := range features {
		featList = append(featList, map[string]any{"name": name, "available": f.(map[string]any)["available"]})
	}
	doc := map[string]any{"schema": "hisn-capabilities/v1", "version": ver,
		"protocol_revision": 4, "declared_protocol_version": 4, "features": featList}
	b, _ := json.Marshal(doc)
	fmt.Println(string(b))
	return 0
}

// fakeExecDetach handles `hisn exec --session S --detach --client L --cwd C
// --incarnation I [--env K=V]... -- argv...`.
func fakeExecDetach(state string, args []string) int {
	detLog(state, "exec --detach "+strings.Join(args, " "))
	// 0.6.7 parity: --json is not an `exec` flag (the real parser
	// rejects it, exit 2). The fake does the same.
	if hasFlag(args, "--json") {
		fmt.Fprintln(os.Stderr, "error: unexpected argument '--json' found")
		return 2
	}
	if hasFlag(args, "--no-tty") {
		fmt.Fprintln(os.Stderr, "hisn error E_BAD_REQUEST exec --detach refuses --no-tty")
		return 125
	}
	session := detArg(args, "--session")
	if session == "" {
		fmt.Fprintln(os.Stderr, "hisn: no such session (empty)")
		return 125
	}
	// Accept any session reference the fake was started with: a directory
	// under sessRoot (the `run --session-id` directory) or a name the fake
	// resolves. The detached verbs in the real hisn require the session to
	// exist; the fake models that by the directory check.
	resolved := fakeResolve(state, session)
	if resolved == "" {
		if _, err := os.Stat(filepath.Join(sessRoot(state), session)); err == nil {
			resolved = session
		}
	}
	if resolved == "" {
		ents, _ := os.ReadDir(sessRoot(state))
		if len(ents) == 1 {
			resolved = ents[0].Name()
		}
	}
	if resolved == "" {
		fmt.Fprintln(os.Stderr, "hisn: no such session "+session)
		return 125
	}
	idx := -1
	for i, a := range args {
		if a == "--" {
			idx = i
			break
		}
	}
	var argv []string
	if idx >= 0 {
		argv = args[idx+1:]
	}
	n := len(detExistingIDs(state)) + 1
	id := fmt.Sprintf("ex-%d", n)
	outFile := filepath.Join(detachedDir(state), "exec-"+id+".out")
	_ = os.WriteFile(filepath.Join(detachedDir(state), "exec-"+id+".state"), []byte("running"), 0o600)
	_ = os.WriteFile(outFile, []byte{}, 0o600)
	if len(argv) > 0 {
		// Detached in the real hisn: the client returns at once and the
		// supervisor owns the child. Here, spawn the child detached from
		// this client (the test binary re-execs itself as the child) so
		// exec-signal/exec-status behave against a real process.
		child := childCmd(state, argv, outFile)
		if child != nil {
			_ = child.Start()
		}
	}
	// A `start_reply` state file overrides the reply verbatim (Block 2
	// fixture hook: the real §8.3 line, wrong-schema and missing-field
	// refusals).
	if raw := detRead(state, "start_reply", ""); raw != "" {
		fmt.Println(raw)
		return 0
	}
	// hisn-exec-start/v1 (table §8.2): string incarnation, pid int,
	// no `started` field.
	doc := map[string]any{
		"schema": "hisn-exec-start/v1", "exec_id": id,
		"incarnation": detExecIncStr(state, id), "pid": 4,
	}
	b, _ := json.Marshal(doc)
	fmt.Println(string(b))
	return 0
}

func detAtoi(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func detExistingIDs(state string) []string {
	ents, _ := os.ReadDir(detachedDir(state))
	var ids []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "exec-") && strings.HasSuffix(e.Name(), ".state") {
			id := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "exec-"), ".state")
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// fakeExecStatus handles `hisn exec-status --session S --exec ID
// [--incarnation I] --json`.
func fakeExecStatus(state string, args []string) int {
	detLog(state, "exec-status "+strings.Join(args, " "))
	id := detArg(args, "--exec")
	session := detArg(args, "--session")
	if detRead(state, "session_mode", "") == "gone" || session == "" {
		fmt.Fprintf(os.Stderr, "hisn error E_NO_SESSION session %q not found\n", session)
		return 125
	}
	st := detExecState(state, id)
	if st == "missing" {
		fmt.Fprintf(os.Stderr, "hisn error E_NO_EXEC exec %q not found\n", id)
		return 125
	}
	wantInc := detAtoi(detArg(args, "--incarnation"), detExecInc(state, id))
	if wantInc != detExecInc(state, id) {
		fmt.Fprintf(os.Stderr, "hisn error E_BAD_INCARNATION exec %q incarnation mismatch\n", id)
		return 125
	}
	// hisn-exec-state/v1 (table §8.2): string incarnation, state ∈
	// {running,exited,signalled,lost}, pid only while running,
	// exit_code *int, output_open always present, stdout/stderr
	// {total,base}.
	out := detExecOut(state, id)
	doc := map[string]any{
		"schema": "hisn-exec-state/v1", "exec_id": id,
		"incarnation": detExecIncStr(state, id),
		"state":       st,
		"argv0":       "sh",
		"started":     "2026-11-27T00:00:00Z",
		"output_open": st == "running",
		"stdout":      map[string]any{"total": len(out), "base": 0},
		"stderr":      map[string]any{"total": 0, "base": 0},
		"seat":        nil,
	}
	if st == "running" {
		doc["pid"] = 4
	}
	switch st {
	case "exited":
		doc["exit_code"] = detExecExit(state, id)
		doc["cause"] = "exit"
	case "signalled":
		doc["signal"] = 15
		doc["signal_name"] = "TERM"
		doc["cause"] = "exec-signal"
	case "lost":
		doc["cause"] = "lost"
	}
	b, _ := json.Marshal(doc)
	fmt.Println(string(b))
	return 0
}

// fakeExecOutput handles `hisn exec-output --session S --exec ID
// [--incarnation I] [--offset N] [--json]`.
func fakeExecOutput(state string, args []string) int {
	detLog(state, "exec-output "+strings.Join(args, " "))
	id := detArg(args, "--exec")
	session := detArg(args, "--session")
	if detRead(state, "session_mode", "") == "gone" || session == "" {
		fmt.Fprintf(os.Stderr, "hisn error E_NO_SESSION session %q not found\n", session)
		return 125
	}
	st := detExecState(state, id)
	if st == "missing" {
		fmt.Fprintf(os.Stderr, "hisn error E_NO_EXEC exec %q not found\n", id)
		return 125
	}
	wantInc := detAtoi(detArg(args, "--incarnation"), detExecInc(state, id))
	if wantInc != detExecInc(state, id) {
		fmt.Fprintf(os.Stderr, "hisn error E_BAD_INCARNATION exec %q incarnation mismatch\n", id)
		return 125
	}
	offset := int64(0)
	if v := detArg(args, "--offset"); v != "" {
		offset, _ = strconv.ParseInt(v, 10, 64)
	}
	out := detExecOut(state, id)
	total := int64(len(out))
	start := offset
	if start > total {
		start = total
	}
	body := out[start:]
	eof := detExecState(state, id) == "exited"
	if detHas(args, "--json") {
		// Bare reply object, no schema (supervisor.rs:2242-2251):
		// data_b64 + offset/next/total/oldest/rotated_away/eof/state.
		doc := map[string]any{
			"data_b64":     base64.StdEncoding.EncodeToString([]byte(body)),
			"offset":       offset,
			"next":         offset + int64(len(body)),
			"total":        total,
			"oldest":       int64(0),
			"rotated_away": false,
			"eof":          eof,
			"state":        detExecState(state, id),
		}
		b, _ := json.Marshal(doc)
		fmt.Println(string(b))
		return 0
	}
	fmt.Print(body)
	return 0
}

// fakeExecSignal handles `hisn exec-signal --session S --exec ID
// --signal TERM|INT|KILL|HUP`.
func fakeExecSignal(state string, args []string) int {
	detLog(state, "exec-signal "+strings.Join(args, " "))
	id := detArg(args, "--exec")
	session := detArg(args, "--session")
	if detRead(state, "session_mode", "") == "gone" || session == "" {
		fmt.Fprintf(os.Stderr, "hisn error E_NO_SESSION session %q not found\n", session)
		return 125
	}
	st := detExecState(state, id)
	if st == "missing" {
		fmt.Fprintf(os.Stderr, "hisn error E_NO_EXEC exec %q not found\n", id)
		return 125
	}
	sig := detArg(args, "--signal")
	countFile := filepath.Join(detachedDir(state), "signal_count-"+id)
	n := 0
	if b, err := os.ReadFile(countFile); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	_ = os.WriteFile(countFile, []byte(strconv.Itoa(n+1)), 0o600)
	// The fake treats TERM/KILL as ending the exec.
	if sig == "TERM" || sig == "KILL" || sig == "HUP" || sig == "INT" {
		if code := detExecExit(state, id); code == 0 {
			_ = os.WriteFile(filepath.Join(detachedDir(state), "exec-"+id+".exit"), []byte("143"), 0o600)
		}
		_ = os.WriteFile(filepath.Join(detachedDir(state), "exec-"+id+".state"), []byte("exited"), 0o600)
	}
	// exec-signal success prints nothing (source: run_exec_signal
	// discards the reply body on Ok(_)).
	return 0
}

// fakeJournalInfo handles `hisn journal --info [--session S] --json`.
//
// 0.6.7 parity: `--info` cannot be combined with `--session` — the real
// parser rejects it with exit 2 and "error: the argument '--session
// <SESSION>' cannot be used with '--info'" (verified against the 0.6.7
// binary). The fake does the same so the mistake cannot hide again.
// With state/detached/journal_empty set, the reply carries null wseqs
// (an empty journal), matching the real 0.6.7 shape.
func fakeJournalInfo(state string, args []string) int {
	detLog(state, "journal --info "+strings.Join(args, " "))
	if detRead(state, "session_mode", "") == "gone" {
		fmt.Fprintln(os.Stderr, "hisn error E_NO_SESSION session not found")
		return 125
	}
	if hasFlag(args, "--session") {
		fmt.Fprintln(os.Stderr, "error: the argument '--session <SESSION>' cannot be used with '--info'")
		return 2
	}
	if detRead(state, "journal_empty", "") == "1" {
		fmt.Println(`{"bytes":0,"files":1,"first_wseq":null,"last_wseq":null,"schema":"hisn-journal-info/v1","unreadable":0}`)
		return 0
	}
	first := int64(1)
	last := int64(100)
	if v := detRead(state, "journal_first", ""); v != "" {
		first, _ = strconv.ParseInt(v, 10, 64)
	}
	if v := detRead(state, "journal_last", ""); v != "" {
		last, _ = strconv.ParseInt(v, 10, 64)
	}
	doc := map[string]any{
		"schema":     "hisn-journal-info/v1",
		"first_wseq": first, "last_wseq": last,
		"files": 1, "bytes": 12345, "unreadable": 0,
	}
	b, _ := json.Marshal(doc)
	fmt.Println(string(b))
	return 0
}

// detachedRecordForTest is a sentinel used by detached_test.go to prove the
// record shape round-trips through JSON with the sandbox-level field names.
func detachedRecordForTest() map[string]string {
	return map[string]string{"exec_id": "ex-1", "session_id": "s1"}
}

// fakeJournalWait handles `hisn journal --after-wseq N --wait [SECS]
// [--session S] [--kind K] [--json]`. Modes via state/detached/wait_mode:
//
//	cont (default)   — serve journal_entries if present, else exit 6
//	closed           — exit 7 (session ended)
//	gap              — exit 4 (cursor gap)
//	timeout          — exit 6 (E_WAIT_TIMEOUT)
//	rotate           — move last_wseq below the cursor and exit 3
//
// 0.6.7 parity: --kind filters the served records (journal.rs:1484
// r.kind == k), and the wait exits 0 ONLY when at least one record
// matches; otherwise it times out (exit 6). The fake applies the same
// rule so a missing --kind cannot hide again.
func fakeJournalWait(state string, args []string) int {
	detLog(state, "journal --wait "+strings.Join(args, " "))
	cursor := detArg(args, "--after-wseq")
	if cursor == "" {
		// 0.6.7 parity: --wait requires --after-wseq; the real parser
		// rejects it with exit 2 ("the following required arguments
		// were not provided: --after-wseq <N>"). The fake does the
		// same (the shape differs in wording but the exit and class
		// match the real CLI).
		fmt.Fprintln(os.Stderr, "error: the following required arguments were not provided:\n  --after-wseq <N>")
		return 2
	}
	if detRead(state, "session_mode", "") == "gone" {
		fmt.Fprintln(os.Stderr, "hisn error E_NO_SESSION session not found")
		return 125
	}
	mode := detRead(state, "wait_mode", "cont")
	switch mode {
	case "closed":
		fmt.Fprintln(os.Stderr, `{"code":"E_WAIT_SESSION_ENDED","message":"session ended while waiting"}`)
		return 7
	case "gap":
		fmt.Fprintf(os.Stderr, `{"code":"E_WAIT_GAP","message":"cursor %s is before the oldest available record"}`+"\n", cursor)
		return 4
	case "timeout":
		fmt.Fprintln(os.Stderr, `{"code":"E_WAIT_TIMEOUT","message":"no record within wait"}`)
		return 6
	case "rotate":
		fmt.Fprintln(os.Stderr, `{"code":"E_WAIT_RESET","message":"cursor is ahead of the newest record; journal rotated"}`)
		return 3
	default:
		// cont: serve entries if any, otherwise exit 6 (we cannot block
		// forever in a test). Apply --kind + --session filters the
		// way the real hisn does — only matching records constitute
		// a wait hit.
		b, err := os.ReadFile(filepath.Join(detachedDir(state), "journal_entries.ndjson"))
		if err != nil || len(b) == 0 {
			fmt.Fprintln(os.Stderr, `{"code":"E_WAIT_TIMEOUT","message":"no record within wait"}`)
			return 6
		}
		wantKind := detArg(args, "--kind")
		wantSession := detArg(args, "--session")
		curWseq, _ := strconv.ParseInt(cursor, 10, 64)
		var matched []string
		sawStop := false
		for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var rec struct {
				Kind    string `json:"kind"`
				Session string `json:"session"`
				Wseq    int64  `json:"wseq"`
			}
			_ = json.Unmarshal([]byte(line), &rec)
			// Real hisn serves only records past the cursor
			// (--after-wseq N prints wseq > N, main.rs:1027-1029).
			// The old fake ignored this, re-serving the same batch
			// forever and hiding a caller that never advances.
			if rec.Wseq <= curWseq {
				continue
			}
			// Server-side session-end detection runs on the UNFILTERED
			// run (journal/wait.rs session_stopped), so a session/stop
			// still ends the wait even when --kind filters it out of
			// the printed records.
			if rec.Kind == "session/stop" && (wantSession == "" || rec.Session == "" || rec.Session == wantSession) {
				sawStop = true
			}
			if wantKind != "" && rec.Kind != wantKind {
				continue
			}
			if wantSession != "" && rec.Session != "" && rec.Session != wantSession {
				continue
			}
			matched = append(matched, line)
		}
		if len(matched) > 0 {
			fmt.Println(strings.Join(matched, "\n"))
			return 0
		}
		if sawStop {
			fmt.Fprintln(os.Stderr, `{"code":"E_WAIT_SESSION_ENDED","message":"session ended while waiting"}`)
			return 7
		}
		fmt.Fprintln(os.Stderr, `{"code":"E_WAIT_TIMEOUT","message":"no record within wait"}`)
		return 6
	}
}

// childCmd builds the detached child command: this test binary re-exec'd as
// the child, which runs argv with stdout+stderr to outFile. The child is
// detached from the client (Stdout/Stderr not inherited); the fakeMain case
// "__run_child__" (TestMain) serves it.
func childCmd(state string, argv []string, outFile string) *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	cmd := exec.Command(self, append([]string{"__run_child__"}, argv...)...)
	out, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil
	}
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Stdin = nil
	// Detach the child from the client's process group so it outlives the
	// client process (that is the whole point of exec --detach).
	cmd.Env = append(os.Environ(), "DETACHED_CHILD_OUT="+outFile)
	return cmd
}

// detachedChildMain runs argv as the fake detached child and records its
// exit code into the state file. Called from TestMain when the first arg is
// "__run_child__".
func detachedChildMain(state string, argv []string) int {
	if len(argv) == 0 {
		return 125
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdin = nil
	if out := os.Getenv("DETACHED_CHILD_OUT"); out != "" {
		f, err := os.OpenFile(out, os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			defer f.Close()
			c.Stdout = f
			c.Stderr = f
		}
	}
	err := c.Run()
	code := 125
	if err == nil {
		code = 0
	} else {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
	}
	// Mark the exec exited in the fake state (first ex-* whose child this is).
	// The out file path encodes the exec id: exec-<id>.out.
	if out := os.Getenv("DETACHED_CHILD_OUT"); out != "" {
		base := filepath.Base(out)
		id := strings.TrimSuffix(strings.TrimPrefix(base, "exec-"), ".out")
		_ = os.WriteFile(filepath.Join(detachedDir(state), "exec-"+id+".exit"), []byte(strconv.Itoa(code)), 0o600)
		_ = os.WriteFile(filepath.Join(detachedDir(state), "exec-"+id+".state"), []byte("exited"), 0o600)
	}
	return code
}

// jsonl is a small helper for journal records in tests.
func jsonl(v map[string]any) string {
	b, _ := json.Marshal(v)
	return string(b) + "\n"
}

var _ = time.Now
