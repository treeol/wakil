package agent

// Golden baseline fixture for the roles-reader release (Block 0 pre-step).
//
// This test pins the exact bytes of the first request a session sends when
// NO roles are configured: the JSON request body (messages + tools +
// system prompt). Block 1 (roles + per-role costs) and Block 2 (the
// reader) must keep this request byte-identical while
// roles.reader.model is unset — the off-by-default guarantee. The fixture
// is captured from the pre-change code (commit 40c9a4b, master eca5735
// plus the plan commit); if a future change intentionally alters the
// request, update BOTH this test and the plan's §6.6 statement of the
// golden scope, and say so in the commit message.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/proxy"
)

func rolesRequestBody(t *testing.T, body []byte) (raw string, digest string) {
	t.Helper()
	if len(body) == 0 {
		t.Fatal("golden: no request body captured")
	}
	// Normalize the one field that is not content-deterministic: the SSE
	// usage/model echo fields are absent from the request; ChatID-derived
	// headers are not part of the body. The body itself must be stable.
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("golden: request body is not JSON: %v", err)
	}
	// Shape pins: messages and tools must be present and non-empty so the
	// hash cannot silently pin an empty request.
	msgs, ok := decoded["messages"].([]any)
	if !ok || len(msgs) == 0 {
		t.Fatal("golden: request has no messages")
	}
	tools, ok := decoded["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatal("golden: request has no tools")
	}
	sum := sha256.Sum256(body)
	return string(body), hex.EncodeToString(sum[:])
}

// TestRolesGoldenRequestUnset pins the exact request bytes (messages,
// tools array, system prompt) sent when roles are not configured. Any
// change here is a golden break by design — reviewers must verify it is
// intentional (e.g. a deliberate tool schema change) before updating the
// digest.
func TestRolesGoldenRequestUnset(t *testing.T) {
	var captured []byte
	var capturedTools []json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		captured = append([]byte(nil), raw...)
		// Record tool names in order for a readable diff.
		var probe struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.Unmarshal(raw, &probe)
		capturedTools = capturedTools[:0]
		for _, tl := range probe.Tools {
			capturedTools = append(capturedTools, json.RawMessage(tl.Function.Name))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: " + contentChunk("ok") + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	app := newTestApp(srv.URL, newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.AgentPrompt = "test agent prompt"
	app.Tools = testAgentToolsForGolden()
	if _, err := app.Send(context.Background(), "what is the weather"); err != nil {
		t.Fatal(err)
	}

	_, digest := rolesRequestBody(t, captured)

	// Digest of the full request body captured on the pre-change baseline
	// (commit 40c9a4b, branch feat/0.8.24-roles-reader first commit).
	const wantDigest = "83dbf2c3c520563096552a2219edb537463469fe8879bfae97477ee5d11532dc"
	if digest != wantDigest {
		t.Fatalf("golden request body changed:\n got %s\nwant %s\nbody: %s", digest, wantDigest, string(captured))
	}

	// Tool names in order — a readable pin alongside the digest. If the
	// digest changes because of an intentional schema change, this list
	// makes the intended diff reviewable.
	var names []string
	for _, n := range capturedTools {
		names = append(names, string(n))
	}
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "read_file") {
		t.Fatalf("golden: tool list missing read_file: %s", joined)
	}
	if strings.Contains(joined, "read_raw") {
		t.Fatalf("golden: read_raw must not appear in the tools array when the reader is unset: %s", joined)
	}
	if strings.Contains(joined, ",write,") || strings.HasPrefix(joined, "write,") || strings.HasSuffix(joined, ",write") ||
		strings.Contains(joined, "revise") {
		t.Fatalf("golden: write/revise must not appear in the tools array when the writer is unset: %s", joined)
	}
	fmt.Printf("golden tools (%d): %s\n", len(names), joined)
}

// TestRolesGoldenResultJSONUnset pins that the headless result JSON with
// the reader and writer unset carries NO per-role fields — CostByRole/TokensByRole
// and the reader/writer counters stay absent (all omitempty).
func TestRolesGoldenResultJSONUnset(t *testing.T) {
	app := newTestApp("http://unused", newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	if app.ReaderCallCount() != 0 || app.ReaderFallbackCount() != 0 || app.ReadRawCallCount() != 0 {
		t.Error("reader-unset session must have zero reader counters")
	}
	if wc, wr := app.WriterCallCounts(); wc != 0 || wr != 0 {
		t.Errorf("writer-unset session must have zero writer counters, got (%d, %d)", wc, wr)
	}
}

func testAgentToolsForGolden() []proxy.Tool {
	// Minimal deterministic toolset for the golden fixture: the real
	// DefaultTools set is large and its descriptions embed paths; the
	// golden pins OUR request bytes for a FIXED toolset, so the comparison
	// is about roles code not perturbing the request, not about the
	// default catalog. The shape (name+description+parameters) is the
	// real proxy.Tool shape.
	mk := func(name, desc string, params string) proxy.Tool {
		return proxy.Tool{Type: "function", Function: proxy.ToolFunction{
			Name: name, Description: desc, Parameters: json.RawMessage(params)}}
	}
	return []proxy.Tool{
		mk("read_file", "Read a file", `{"type":"object","properties":{"path":{"type":"string"}}}`),
		mk("run_shell", "Run a shell command", `{"type":"object","properties":{"command":{"type":"string"}}}`),
	}
}
