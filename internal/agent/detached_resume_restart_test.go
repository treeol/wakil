package agent

// Block 5 (0.8.19, session resume): detached execs recorded by the previous
// process are reported lost ONCE on resume, each with its exec id, and the
// report never prevents the next shell command from working (the session
// is ensured on first use, Block 1).

import (
	"context"
	"strings"
	"testing"
)

func TestResumeDetached_AfterRestartReportsLostOnceAndShellWorks(t *testing.T) {
	app, rc := newResumedApp(t)
	// Records as the previous process left them (running, never terminal).
	app.bgMu.Lock()
	if app.detachedRecs == nil {
		app.detachedRecs = map[string]*DetachedExecRecord{}
	}
	app.detachedRecs["bg1"] = &DetachedExecRecord{ID: "bg1", ExecID: "ex-1", Incarnation: "1", State: "running", SessionID: "old-session"}
	app.detachedRecs["bg2"] = &DetachedExecRecord{ID: "bg2", ExecID: "ex-2", Incarnation: "1", State: "running", SessionID: "old-session"}
	app.bgMu.Unlock()
	app.ResumeDetached()
	app.ResumeDetached() // a second pass must not report again
	app.convMu.RLock()
	reported := ""
	for _, m := range app.Conv {
		if m.Content != nil {
			reported += *m.Content + "\n"
		}
	}
	app.convMu.RUnlock()
	for _, id := range []string{"bg1", "bg2"} {
		if !strings.Contains(reported, "detached exec "+id+" ") {
			t.Errorf("lost report lacks record id %s:\n%s", id, reported)
		}
	}
	if got := strings.Count(reported, "detached exec bg1 "); got != 1 {
		t.Errorf("record bg1 reported %d times, want once", got)
	}
	// A shell command afterwards works: the session is ensured first.
	res := app.handleToolCall(context.Background(), detachedTC("run_shell", `{"command":"echo after-resume"}`))
	if strings.Contains(res.text, "ERROR") {
		t.Fatalf("shell after resume failed: %s", res.text)
	}
	if rc.ensureCalls == 0 {
		t.Error("the session was never ensured before the detached call")
	}
}
