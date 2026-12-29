package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	agent "github.com/treeol/wakil/internal/agent"
	"github.com/treeol/wakil/internal/core/sessionclient"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// limitsServer serves /v1/ilm/limits and/or /props with caller-supplied bodies.
// An empty body for a path makes it 404, so a test can exercise the /props
// fallback by leaving limits empty.
func limitsServer(t *testing.T, limitsBody, propsBody string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/ilm/limits":
			if limitsBody == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, limitsBody)
		case "/props":
			if propsBody == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, propsBody)
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestResolveContextLimitBackend: the backend reports n_ctx=196608 via the
// dedicated /v1/ilm/limits route → Wakil's limit reads ~196k (tokens), not 512k.
func TestResolveContextLimitBackend(t *testing.T) {
	srv := limitsServer(t, `{"n_ctx":196608,"n_ctx_train":262144}`, "")
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.BaseURL = srv.URL
	var out bytes.Buffer
	lim := agent.ResolveContextLimit(context.Background(), http.DefaultClient, cfg, &out)

	if !lim.FromBackend() {
		t.Fatalf("expected backend source, got %q", lim.Source)
	}
	if lim.NCtx != 196608 {
		t.Errorf("NCtx = %d, want 196608", lim.NCtx)
	}
	if lim.NCtxTrain != 262144 {
		t.Errorf("NCtxTrain = %d, want 262144", lim.NCtxTrain)
	}
	if lim.NCtx/1000 != 196 {
		t.Errorf("sidebar would show %dk, want 196k", lim.NCtx/1000)
	}
	if strings.Contains(out.String(), "fallback") {
		t.Errorf("backend success must not print a fallback note: %q", out.String())
	}
}

// TestResolveContextLimitProps: when only llama-server's /props passthrough is
// available, the per-slot n_ctx is read from default_generation_settings.
func TestResolveContextLimitProps(t *testing.T) {
	props := `{"default_generation_settings":{"n_ctx":196608},"total_slots":4,"n_ctx_train":262144}`
	srv := limitsServer(t, "", props)
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.BaseURL = srv.URL
	var out bytes.Buffer
	lim := agent.ResolveContextLimit(context.Background(), http.DefaultClient, cfg, &out)

	if !lim.FromBackend() || lim.NCtx != 196608 {
		t.Fatalf("props path: source=%q NCtx=%d, want backend/196608", lim.Source, lim.NCtx)
	}
	if lim.NCtxTrain != 262144 {
		t.Errorf("NCtxTrain = %d, want 262144", lim.NCtxTrain)
	}
}

// TestResolveContextLimitFallback: an unreachable / erroring backend falls back
// to the configured ceiling and emits a loud note so it can't pass as truth.
func TestResolveContextLimitFallback(t *testing.T) {
	srv := limitsServer(t, "", "") // both endpoints 404
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.BaseURL = srv.URL
	cfg.ContextTokensFallback = 128000
	var out bytes.Buffer
	lim := agent.ResolveContextLimit(context.Background(), http.DefaultClient, cfg, &out)

	if lim.FromBackend() {
		t.Fatalf("expected fallback source, got %q", lim.Source)
	}
	if lim.NCtx != 128000 {
		t.Errorf("fallback NCtx = %d, want 128000", lim.NCtx)
	}
	if !strings.Contains(out.String(), "⚠ using fallback context limit") {
		t.Errorf("missing loud fallback note; got: %q", out.String())
	}
}

// TestResolveContextLimitUnresolvedModel: when the proxy flags the model as
// unresolved (resolved:false — the limits belong to a fallback model), the
// client marks the limit and emits a loud warning naming both models.
func TestResolveContextLimitUnresolvedModel(t *testing.T) {
	body := `{"n_ctx":131072,"usable_ctx":124928,"context_source":"model_meta",` +
		`"model":"aion-labs/aion-3.0-mini","resolved":false,` +
		`"requested_model":"does/not-exist","fallback_model":"aion-labs/aion-3.0-mini","backend":"openrouter"}`
	srv := limitsServer(t, body, "")
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.BaseURL = srv.URL
	var out bytes.Buffer
	lim := agent.ResolveContextLimitForBackendModel(context.Background(), http.DefaultClient, cfg,
		"openrouter", "does/not-exist", &out)

	if !lim.FromBackend() {
		t.Fatalf("expected backend source, got %q", lim.Source)
	}
	if !lim.ModelUnresolved {
		t.Error("ModelUnresolved = false, want true (proxy said resolved:false)")
	}
	if !strings.Contains(out.String(), "did not recognise model") {
		t.Errorf("missing unresolved-model warning; got: %q", out.String())
	}
	if !strings.Contains(out.String(), "aion-labs/aion-3.0-mini") {
		t.Errorf("warning should name the fallback model; got: %q", out.String())
	}
}

// TestResolveContextLimitResolvedFieldAbsent: proxies without the P41 fix don't
// emit "resolved" at all — absence must NOT mark the limit unresolved.
func TestResolveContextLimitResolvedFieldAbsent(t *testing.T) {
	srv := limitsServer(t, `{"n_ctx":262144,"usable_ctx":256000,"context_source":"props"}`, "")
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.BaseURL = srv.URL
	var out bytes.Buffer
	lim := agent.ResolveContextLimit(context.Background(), http.DefaultClient, cfg, &out)

	if lim.ModelUnresolved {
		t.Error("ModelUnresolved = true, want false when the proxy omits the field")
	}
	if strings.Contains(out.String(), "did not recognise") {
		t.Errorf("no warning expected; got: %q", out.String())
	}
}

// TestHeaderCtxAmberOnUnresolvedModel: the ctx key in the status gauge segment
// uses the amber style when the proxy flagged the model as unresolved,
// matching the fallback-source cue.
func TestHeaderCtxAmberOnUnresolvedModel(t *testing.T) {
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123", info: sessionclient.InfoSnapshot{
		ContextLimit: sessionclient.ContextLimit{NCtx: 131072, Source: "backend", ModelUnresolved: true, ReasoningBudget: 4096, AnswerMargin: 4096},
		ContextUsed:  0, ContextExact: false, ConvLen: 0, TranscriptSize: 0,
	}}
	strip := ctxSegmentFromInfo(f.info, 120)
	if !strings.Contains(plain(strip), "ctx") {
		t.Fatalf("ctx strip missing key; got %q", plain(strip))
	}
	// The amber style is color 214 — assert on the escape sequence the same way
	// a fallback-source strip renders it.
	fbf := &fakeFacade{sid: "sess_tui_test", chatID: "chat123", info: sessionclient.InfoSnapshot{
		ContextLimit: sessionclient.ContextLimit{NCtx: 131072, Source: "fallback", ModelUnresolved: false, ReasoningBudget: 4096, AnswerMargin: 4096},
		ContextUsed:  0, ContextExact: false, ConvLen: 0, TranscriptSize: 0,
	}}
	fbStrip := ctxSegmentFromInfo(fbf.info, 120)
	// Compare only the region containing the styled key: both must carry
	// identical styling bytes for "ctx".
	if keyStyling(strip) != keyStyling(fbStrip) {
		t.Errorf("unresolved-model ctx key styling %q != fallback styling %q", keyStyling(strip), keyStyling(fbStrip))
	}
}

// keyStyling extracts the strip up to the end of the "ctx" key so styling
// bytes can be compared between two rendered strips.
func keyStyling(strip string) string {
	i := strings.Index(strip, "ctx")
	if i < 0 {
		return strip
	}
	return strip[:i+3]
}

// TestContextLimitUsable: the usable prompt budget subtracts the reasoning and
// answer headroom from n_ctx — a turn that thinks and answers can't also fill
// the window to the brim.
func TestContextLimitUsable(t *testing.T) {
	lim := agent.ContextLimit{NCtx: 196608, ReasoningBudget: 4096, AnswerMargin: 4096}
	if got, want := lim.Usable(), 196608-8192; got != want {
		t.Errorf("Usable() = %d, want %d", got, want)
	}
	// Reservations exceeding n_ctx clamp to a positive floor (no div-by-zero).
	tiny := agent.ContextLimit{NCtx: 1000, ReasoningBudget: 4096, AnswerMargin: 4096}
	if got := tiny.Usable(); got < 1 {
		t.Errorf("Usable() = %d, want >= 1 (clamped)", got)
	}
}

// TestParseContextLimitJSON covers both wire shapes and the integer/float
// tolerance of the number parser.
func TestParseContextLimitJSON(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantCtx   int
		wantTrain int
	}{
		{"flat", `{"n_ctx":196608,"n_ctx_train":262144}`, 196608, 262144},
		{"nested", `{"default_generation_settings":{"n_ctx":4096,"n_ctx_train":8192}}`, 4096, 8192},
		{"float", `{"n_ctx":196608.0}`, 196608, 0},
		{"empty", `{}`, 0, 0},
		{"garbage", `not json`, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			nc, nt := agent.ParseContextLimitJSONForTest([]byte(c.body))
			if nc != c.wantCtx || nt != c.wantTrain {
				t.Errorf("parse(%s) = (%d,%d), want (%d,%d)", c.body, nc, nt, c.wantCtx, c.wantTrain)
			}
		})
	}
}

// TestHeaderCtxReadsBackendNCtx: the status gauge segment's denominator reflects
// the fetched n_ctx (~196k), not the old hardcoded 512k.
func TestHeaderCtxReadsBackendNCtx(t *testing.T) {
	f := &fakeFacade{sid: "sess_tui_test", chatID: "chat123", info: sessionclient.InfoSnapshot{
		ContextLimit: sessionclient.ContextLimit{NCtx: 196608, Source: "backend", ModelUnresolved: false, ReasoningBudget: 4096, AnswerMargin: 4096},
		ContextUsed:  48000, ContextExact: true, ConvLen: 1, TranscriptSize: 2,
	}}
	strip := plain(ctxSegmentFromInfo(f.info, 120))
	if !strings.Contains(strip, "196k") {
		t.Errorf("ctx strip must show 196k denominator; got: %q", strip)
	}
	if strings.Contains(strip, "512k") {
		t.Errorf("ctx strip must not show the old 512k ceiling; got: %q", strip)
	}
	if !strings.Contains(strip, "48k") {
		t.Errorf("ctx strip should show 48k used (from prompt_tokens); got: %q", strip)
	}
	if !strings.Contains(strip, "hist 1") {
		t.Errorf("ctx strip should show the hist counters; got: %q", strip)
	}
}

// TestHeaderCtxTildeOnEstimate: an estimated occupancy (provisional pre-send
// estimate or transcript fallback) renders with a "~" prefix on the used-count,
// while an authoritative backend value does not — so a later correction reads
// as an estimate being refined, not a leak.
func TestHeaderCtxTildeOnEstimate(t *testing.T) {
	// Estimated (Exact=false) → "~48k".
	est := &fakeFacade{sid: "sess_tui_test", chatID: "chat123", info: sessionclient.InfoSnapshot{
		ContextLimit: sessionclient.ContextLimit{NCtx: 196608, Source: "backend", ModelUnresolved: false, ReasoningBudget: 4096, AnswerMargin: 4096},
		ContextUsed:  48000, ContextExact: false, ConvLen: 1, TranscriptSize: 2,
	}}
	strip := plain(ctxSegmentFromInfo(est.info, 120))
	if !strings.Contains(strip, "~48k") {
		t.Errorf("estimated usage must render '~48k'; got: %q", strip)
	}

	// Authoritative (Exact=true) → "48k" with no tilde.
	ex := &fakeFacade{sid: "sess_tui_test", chatID: "chat123", info: sessionclient.InfoSnapshot{
		ContextLimit: sessionclient.ContextLimit{NCtx: 196608, Source: "backend", ModelUnresolved: false, ReasoningBudget: 4096, AnswerMargin: 4096},
		ContextUsed:  48000, ContextExact: true, ConvLen: 1, TranscriptSize: 2,
	}}
	strip = plain(ctxSegmentFromInfo(ex.info, 120))
	if !strings.Contains(strip, "48k") {
		t.Errorf("exact usage must render '48k'; got: %q", strip)
	}
	if strings.Contains(strip, "~48k") {
		t.Errorf("exact usage must not carry a tilde; got: %q", strip)
	}
}

// TestHeaderCtxTildeOnFallback: with no usage reported at all, the
// transcript-length fallback is an estimate and renders with "~".
func TestHeaderCtxTildeOnFallback(t *testing.T) {
	fb := &fakeFacade{sid: "sess_tui_test", chatID: "chat123", info: sessionclient.InfoSnapshot{
		ContextLimit: sessionclient.ContextLimit{NCtx: 196608, Source: "backend", ModelUnresolved: false, ReasoningBudget: 4096, AnswerMargin: 4096},
		ContextUsed:  1000, ContextExact: false, ConvLen: 1, TranscriptSize: 4000,
	}}
	strip := plain(ctxSegmentFromInfo(fb.info, 120))
	// 4000 chars / 4 = 1000 tokens → "~1k".
	if !strings.Contains(strip, "~1k") {
		t.Errorf("fallback estimate must render '~1k'; got: %q", strip)
	}
}

// TestNearContextLimitUsesLastExact: the near-limit diagnostic keys off the last
// AUTHORITATIVE prompt count, which survives the provisional-estimate overwrite.
// A provisional estimate alone (no prior exact measurement) must not trip it;
// a prior exact measurement near the limit must — even after a later stream
// clobbers lastUsage with an estimate (the exact mid-turn failure scenario).
func TestNearContextLimitUsesLastExact(t *testing.T) {
	app := &agent.App{
		Cfg:      config.DefaultConfig(),
		Client:   newTestClient(""),
		CtxLimit: agent.ContextLimit{NCtx: 196608, Source: "backend", ReasoningBudget: 4096, AnswerMargin: 4096},
	}
	usable := app.CtxLimit.Usable()  // 188416
	near := int64(usable * 95 / 100) // ~179k, ≥ 90% of usable

	// No exact measurement yet → must not trip.
	app.Client.SetUsage(proxy.UsageStat{InputTok: near, Exact: false})
	if app.NearContextLimit() {
		t.Error("provisional estimate with no prior exact measurement must not trip NearContextLimit")
	}

	// Authoritative measurement near the limit → trips.
	app.Client.SetUsage(proxy.UsageStat{InputTok: near, Exact: true})
	if !app.NearContextLimit() {
		t.Error("authoritative occupancy near the limit must trip NearContextLimit")
	}

	// A later failed stream clobbers lastUsage with an estimate — the retained
	// exact count must keep the diagnostic firing.
	app.Client.SetUsage(proxy.UsageStat{InputTok: 1234, Exact: false})
	if !app.NearContextLimit() {
		t.Error("NearContextLimit must retain the last exact measurement across a provisional overwrite")
	}

	// A new authoritative measurement below the threshold re-arms the false path.
	app.Client.SetUsage(proxy.UsageStat{InputTok: 1000, Exact: true})
	if app.NearContextLimit() {
		t.Error("authoritative occupancy below the limit must not trip NearContextLimit")
	}
}

// TestWarnContextPressure: a measured occupancy above the usable budget emits a
// single warning keyed off the usable number (not raw n_ctx), re-arming only
// after occupancy drops back under the budget.
func TestWarnContextPressure(t *testing.T) {
	var out bytes.Buffer
	app := &agent.App{
		Cfg:      config.DefaultConfig(),
		Client:   newTestClient(""),
		Out:      &out,
		CtxLimit: agent.ContextLimit{NCtx: 196608, Source: "backend", ReasoningBudget: 4096, AnswerMargin: 4096},
	}
	usable := app.CtxLimit.Usable() // 188416

	// Below usable → no warning.
	app.Client.SetUsage(proxy.UsageStat{InputTok: int64(usable - 1000), Exact: true})
	app.WarnContextPressure()
	if out.Len() != 0 {
		t.Fatalf("no warning expected under usable budget; got: %q", out.String())
	}

	// Crossing usable → exactly one warning.
	app.Client.SetUsage(proxy.UsageStat{InputTok: int64(usable + 5000), Exact: true})
	app.WarnContextPressure()
	app.WarnContextPressure() // still over → must not repeat
	if got := strings.Count(out.String(), "context pressure"); got != 1 {
		t.Fatalf("want exactly one pressure warning, got %d: %q", got, out.String())
	}
	if !strings.Contains(out.String(), "196k") {
		t.Errorf("warning should reference n_ctx 196k; got: %q", out.String())
	}

	// Estimate-only occupancy (no usage reported) must not warn.
	out.Reset()
	app.CtxPressureWarned = false
	app.Client.SetUsage(proxy.UsageStat{}) // InputTok 0 → estimate path
	app.Conv = []proxy.Message{{Role: "user", Content: strPtr(strings.Repeat("x", 10))}}
	app.WarnContextPressure()
	if out.Len() != 0 {
		t.Errorf("must not warn on estimate-only occupancy; got: %q", out.String())
	}
}

// streamResetServer drops the connection mid-SSE on the first call (simulating a
// backend stream reset / truncated body) and returns okFrames on later calls.
func streamResetServer(t *testing.T, okFrames []string) *httptest.Server {
	t.Helper()
	call := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := call
		call++
		if n == 0 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("ResponseWriter is not a Hijacker")
			}
			conn, bufrw, err := hj.Hijack()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Announce a 256-byte chunk but write only a few bytes, then close —
			// the client transport sees an unexpected EOF mid-chunk.
			bufrw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			bufrw.WriteString("100\r\n")
			bufrw.WriteString("data: partial")
			bufrw.Flush()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range okFrames {
			fmt.Fprintf(w, "data: %s\n\n", f)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// TestStreamResetClassified: a mid-stream connection drop surfaces as
// errBackendStream, not a raw read error.
func TestStreamResetClassified(t *testing.T) {
	srv := streamResetServer(t, []string{contentChunk("ok")})
	defer srv.Close()

	_, err := newTestClient(srv.URL).Stream(context.Background(), nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected a stream error, got nil")
	}
	if !errors.Is(err, proxy.ErrBackendStream) {
		t.Errorf("error not classified as backend stream error: %v", err)
	}
}

// TestHandleStreamErrorRetriesInAutoMode: in unattended (auto-approve) mode a
// stream error is retried regardless of workflow phase; a successful retry
// clears the error.
func TestHandleStreamErrorRetriesInAutoMode(t *testing.T) {
	srv := streamResetServer(t, []string{contentChunk("recovered")})
	defer srv.Close()

	app := newTestApp(srv.URL, newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	app.SetAutoApprove(true)
	app.RetryDelay = func(_ int) time.Duration { return 0 } // no backoff in tests

	_, err := app.Send(context.Background(), "go")
	if !errors.Is(err, proxy.ErrBackendStream) {
		t.Fatalf("first send should report a stream error, got: %v", err)
	}
	err = agent.HandleStreamError(context.Background(), app, err)
	if err != nil {
		t.Errorf("retry should have recovered, got: %v", err)
	}
}

// TestHandleStreamErrorNoRetryInteractive: in interactive non-auto mode
// the stream error enters the retry loop (Group 4 changed the rule from
// "surface immediately"); the streamResetServer answers with recovered
// frames on the retry, so the recovery returns nil. See the agent package's
// TestHandleStreamError_InteractiveNoRetry for the retry-count pin.
func TestHandleStreamErrorNoRetryInteractive(t *testing.T) {
	srv := streamResetServer(t, []string{contentChunk("recovered")})
	defer srv.Close()

	app := newTestApp(srv.URL, newFakeExecutor(), func(_, _, _ string, _ bool) bool { return true })
	_, err := app.Send(context.Background(), "go")
	if !errors.Is(err, proxy.ErrBackendStream) {
		t.Fatalf("send should report a stream error, got: %v", err)
	}
	got := agent.HandleStreamError(context.Background(), app, err)
	if got != nil {
		t.Errorf("interactive retry should recover from the reset and return nil, got: %v", got)
	}
}

func TestMaxCtxDisplayReadout(t *testing.T) {
	baseInfo := sessionclient.InfoSnapshot{
		EffectiveModel: "test-model",
		ContextLimit: sessionclient.ContextLimit{
			NCtx:   200000,
			Source: "backend",
		},
		ContextUsed:    50000,
		ContextExact:   true,
		ConvLen:        10,
		TranscriptSize: 40000,
	}

	var m tuiModel

	t.Run("default_no_maxctx", func(t *testing.T) {
		info := baseInfo
		info.CtxMaxChars = 0

		drawer := strings.Join(m.infoDrawerLines(info, 120), "\n")
		if strings.Contains(drawer, "maxctx") {
			t.Errorf("infoDrawerLines with CtxMaxChars=0 should not show maxctx, got:\n%s", drawer)
		}
		if !strings.Contains(drawer, "25%") {
			t.Errorf("infoDrawerLines should show token pct 25%%, got:\n%s", drawer)
		}
		if seg := ctxSegmentFromInfo(info, 120); !strings.Contains(seg, "25%") || strings.Contains(seg, "maxctx") {
			t.Errorf("ctxSegmentFromInfo = %q, want 25%% without maxctx", seg)
		}
		if seg := ctxSegmentSimple(info); !strings.Contains(seg, "25%") || strings.Contains(seg, "maxctx") {
			t.Errorf("ctxSegmentSimple = %q, want 25%% without maxctx", seg)
		}
	})

	t.Run("active_maxctx_override", func(t *testing.T) {
		info := baseInfo
		info.CtxMaxChars = 150000

		drawer := strings.Join(m.infoDrawerLines(info, 120), "\n")
		if !strings.Contains(drawer, "maxctx") || !strings.Contains(drawer, "150k chars") {
			t.Errorf("infoDrawerLines with CtxMaxChars=150000 should show maxctx 150k chars, got:\n%s", drawer)
		}
		// Token percentage must still be computed strictly against NCtx (50k/200k = 25%).
		if !strings.Contains(drawer, "25%") {
			t.Errorf("infoDrawerLines token pct corrupted by CtxMaxChars, got:\n%s", drawer)
		}
		// Collapsed status bar segments stay uncluttered and token-only.
		if seg := ctxSegmentFromInfo(info, 120); !strings.Contains(seg, "25%") || strings.Contains(seg, "maxctx") {
			t.Errorf("ctxSegmentFromInfo = %q, want 25%% without maxctx", seg)
		}
		if seg := ctxSegmentSimple(info); !strings.Contains(seg, "25%") || strings.Contains(seg, "maxctx") {
			t.Errorf("ctxSegmentSimple = %q, want 25%% without maxctx", seg)
		}
	})

	t.Run("narrow_terminals_clamped", func(t *testing.T) {
		info := baseInfo
		info.CtxMaxChars = 150000
		for _, w := range []int{40, 60, 80, 120} {
			for i, line := range m.infoDrawerLines(info, w) {
				if gotW := lipgloss.Width(line); gotW > w {
					t.Errorf("width=%d row %d exceeded width: got %d > %d (%q)", w, i, gotW, w, line)
				}
			}
		}
	})
}
