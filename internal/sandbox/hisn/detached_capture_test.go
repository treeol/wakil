package hisn

// TestCapturedShapes: when .tmp/hisn-shapes/ exists (produced by
// scripts/capture_hisn_detached_shapes.sh on a host with hisn), every
// captured reply is checked against Wakil's parsers. Skips cleanly
// without the directory; under WAKIL_HISN_REQUIRE=1 absence fails.

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type capturedReply struct {
	Exit   int    `json:"exit"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

func loadCapture(t *testing.T, name string) capturedReply {
	t.Helper()
	dir := filepath.Join("..", "..", "..", ".tmp", "hisn-shapes")
	if _, err := os.Stat(dir); err != nil {
		if os.Getenv("WAKIL_HISN_REQUIRE") == "1" {
			t.Fatalf("WAKIL_HISN_REQUIRE=1 but capture dir %s is missing; run scripts/capture_hisn_detached_shapes.sh on the host first", dir)
		}
		t.Skip("no capture dir (.tmp/hisn-shapes) — run scripts/capture_hisn_detached_shapes.sh on the host")
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var c capturedReply
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("unmarshal %s: %v", name, err)
	}
	return c
}

func TestCapturedShapes(t *testing.T) {
	// exec-start: hisn-exec-start/v1, string incarnation.
	start := loadCapture(t, "exec-start.json")
	var st struct {
		Schema      string `json:"schema"`
		ExecID      string `json:"exec_id"`
		Incarnation string `json:"incarnation"`
		Pid         int    `json:"pid"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(start.Stdout)), &st); err != nil || st.Schema != "hisn-exec-start/v1" || st.ExecID == "" || st.Incarnation == "" {
		t.Fatalf("exec-start capture does not parse: %v (stdout: %s)", err, start.Stdout)
	}
	// exec-output --json: data_b64 must decode.
	out := loadCapture(t, "exec-output-json.json")
	var ow struct {
		DataB64 string `json:"data_b64"`
		EOF     bool   `json:"eof"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.Stdout)), &ow); err != nil {
		t.Fatalf("exec-output capture does not parse: %v", err)
	}
	if ow.DataB64 != "" {
		if _, err := base64.StdEncoding.DecodeString(ow.DataB64); err != nil {
			t.Fatalf("data_b64 does not decode: %v", err)
		}
	}
	// journal-info: hisn-journal-info/v1.
	info := loadCapture(t, "journal-info.json")
	var ji struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(info.Stdout)), &ji); err != nil || ji.Schema != "hisn-journal-info/v1" {
		t.Fatalf("journal-info capture does not parse: %v", err)
	}
	// signalled status must carry signal, never exit 0.
	sig := loadCapture(t, "exec-status-signalled.json")
	var ss struct {
		State  string `json:"state"`
		Signal *int   `json:"signal"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(sig.Stdout)), &ss); err == nil && ss.State == "signalled" && ss.Signal == nil {
		t.Error("signalled capture without signal")
	}
	// session/stop must be in the journal after stop.
	after := loadCapture(t, "journal-after-stop.json")
	if !strings.Contains(after.Stdout, "session/stop") {
		t.Errorf("journal-after-stop lacks session/stop: stdout %q stderr %q", after.Stdout, after.Stderr)
	}
}
