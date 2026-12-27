package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

// Helpers for TestStruggleScanDefects. Hand-built trace entries mirror what
// MakeTraceEntry produces: Abbrev/Command identity plus, for edits, the
// StartLine/EndLine span (IsFullWrite=false).

func sdEdit(path string, startLine, endLine int) ToolTraceEntry {
	return ToolTraceEntry{
		Abbrev:    "edit",
		Command:   path,
		StartLine: startLine,
		EndLine:   endLine,
	}
}

func sdShell(command string, exitErr bool, firstLine string) ToolTraceEntry {
	return ToolTraceEntry{
		Abbrev:    "shell",
		Command:   command,
		ExitErr:   exitErr,
		FirstLine: firstLine,
	}
}

func sdAssertDetected(t *testing.T, traces []ToolTraceEntry, want bool, wantRule, wantKey string) {
	t.Helper()
	symptom, detected, rule, key := detectStruggleScan(traces)
	if detected != want {
		t.Fatalf("detectStruggleScan: detected=%v rule=%q symptom=%q key=%q, want detected=%v (rule %q)",
			detected, rule, symptom, key, want, wantRule)
	}
	if !want {
		return
	}
	if rule != wantRule {
		t.Errorf("rule = %q, want %q (symptom %q)", rule, wantRule, symptom)
	}
	if key != wantKey {
		t.Errorf("key = %q, want %q (symptom %q)", key, wantKey, symptom)
	}
}

// TestStruggleScanDefects pins the S1-S8 struggle-detector bugfixes against
// detectStruggleScan (and, for S4/S5/S7/S8, the auto-counsel gate in
// maybeSuggestDebug that consumes it).
func TestStruggleScanDefects(t *testing.T) {
	// S1 & S2: four consecutive successful edits to disjoint ranges of the
	// same file are ordinary sequential work, not thrashing. The "repeat"
	// rule must skip successful edits, and the overlap cluster must not
	// reach 3 because no spans overlap (even within the ±5 margin).
	t.Run("S1_S2_disjoint_successful_edits_do_not_trigger", func(t *testing.T) {
		traces := []ToolTraceEntry{
			sdEdit("server.go", 10, 20),
			sdEdit("server.go", 80, 95),
			sdEdit("server.go", 150, 170),
			sdEdit("server.go", 300, 320),
		}
		sdAssertDetected(t, traces, false, "", "")
		// The detector is consulted after every call, so every prefix of a
		// legitimate disjoint editing sequence must stay quiet too.
		for i := 2; i <= len(traces); i++ {
			if symptom, detected, rule, _ := detectStruggleScan(traces[:i]); detected {
				t.Errorf("prefix of %d disjoint edits fired %q (%q), want no detection", i, rule, symptom)
			}
		}
	})

	// S2 (positive): three overlapping successful edits to the same span
	// with no passing verification in between are rewrites.
	t.Run("S2_overlapping_edits_trigger_rewrites", func(t *testing.T) {
		traces := []ToolTraceEntry{
			sdEdit("server.go", 45, 60),
			sdEdit("server.go", 45, 60),
			sdEdit("server.go", 48, 58),
		}
		sdAssertDetected(t, traces, true, "rewrites", "rewrite:server.go")
	})

	// S2 (reset): a passing verification command clears the churn window,
	// so two overlapping edits, a green `go test ./...`, and one more edit
	// to the same span are only one post-verification edit.
	t.Run("S2_passing_verification_resets_churn", func(t *testing.T) {
		traces := []ToolTraceEntry{
			sdEdit("server.go", 45, 60),
			sdEdit("server.go", 45, 60),
			sdShell("go test ./...", false, "ok"),
			sdEdit("server.go", 45, 60),
		}
		sdAssertDetected(t, traces, false, "", "")
	})

	// S2 (no reset on trivial commands): `ls` / `git status` are not
	// verification, so the third overlapping edit still completes the
	// cluster of three and fires.
	t.Run("S2_trivial_shell_does_not_reset_churn", func(t *testing.T) {
		for _, trivial := range []string{"ls", "ls -la", "git status", "pwd", "echo done"} {
			traces := []ToolTraceEntry{
				sdEdit("server.go", 45, 60),
				sdEdit("server.go", 45, 60),
				sdShell(trivial, false, ""),
				sdEdit("server.go", 45, 60),
			}
			if isVerificationShellCommand(trivial) {
				t.Errorf("%q must not classify as a verification command", trivial)
			}
			symptom, detected, rule, key := detectStruggleScan(traces)
			if !detected || rule != "rewrites" || key != "rewrite:server.go" {
				t.Errorf("trivial %q between edits: got detected=%v rule=%q key=%q symptom=%q, want rewrites/rewrite:server.go",
					trivial, detected, rule, key, symptom)
			}
		}
		if !isVerificationShellCommand("go test ./...") {
			t.Error(`"go test ./..." must classify as a verification command`)
		}
	})

	// S3: a read-only miss (read_file ExitErr) followed by a single shell
	// failure is not a "repeated failures" streak — the streak needs two
	// consecutive non-read-only failures.
	t.Run("S3_read_miss_then_shell_failure_no_streak", func(t *testing.T) {
		traces := []ToolTraceEntry{
			{Abbrev: "read", Command: "missing.go", ExitErr: true, ReadOnly: true, FirstLine: "open missing.go: no such file"},
			sdShell("go test ./...", true, "FAIL"),
		}
		symptom, detected, rule, _ := detectStruggleScan(traces)
		if detected {
			t.Errorf("read miss + one shell failure fired %q (%q), want no detection", rule, symptom)
		}
		// Order swapped is likewise a single non-read-only failure.
		swapped := []ToolTraceEntry{traces[1], traces[0]}
		if symptom, detected, rule, _ := detectStruggleScan(swapped); detected {
			t.Errorf("shell failure + read miss fired %q (%q), want no detection", rule, symptom)
		}
	})

	// S4 & S5: an already-counseled identity must not mask a different
	// thrashing file, the rewrite/thrashing/repeat rules must share one
	// identity key per path, and the post-counsel cooldown must withhold a
	// premature re-trigger on the counseled target.
	t.Run("S4_S5_counseled_file_does_not_mask_other_file_and_cooldown", func(t *testing.T) {
		// Unified key: every rewrite-family rule for one path is one identity.
		editA := sdEdit("a.go", 10, 20)
		for rule, path := range map[string]string{
			"rewrites":       "a.go",
			"edit_thrashing": "a.go",
		} {
			if got := struggleKey(rule, editA, path); got != "rewrite:a.go" {
				t.Errorf("struggleKey(%q) = %q, want rewrite:a.go", rule, got)
			}
		}
		if got := struggleKey("repeat", editA, ""); got != "rewrite:a.go" {
			t.Errorf("struggleKey(repeat, edit a.go) = %q, want rewrite:a.go", got)
		}
		if got := struggleKey("repeated failures", editA, ""); got != "rewrite:a.go" {
			t.Errorf("struggleKey(repeated failures, edit a.go) = %q, want rewrite:a.go", got)
		}

		aThrash := []ToolTraceEntry{
			sdEdit("a.go", 45, 60),
			sdEdit("a.go", 45, 60),
			sdEdit("a.go", 45, 60),
		}
		bThrash := []ToolTraceEntry{
			sdEdit("b.go", 10, 20),
			sdEdit("b.go", 12, 22),
			sdEdit("b.go", 10, 20),
		}
		both := append(append([]ToolTraceEntry{}, aThrash...), bThrash...)

		// Detector level: with a.go's identity already shown/counseled, the
		// scan must skip it and surface b.go instead of returning nothing.
		alreadyA := func(_, k string) bool { return k == "rewrite:a.go" }
		symptom, detected, rule, key := detectStruggleScan(both, alreadyA)
		if !detected || rule != "rewrites" || key != "rewrite:b.go" {
			t.Fatalf("a.go counseled: got detected=%v rule=%q key=%q symptom=%q, want rewrites/rewrite:b.go",
				detected, rule, key, symptom)
		}
		if !strings.Contains(symptom, `"b.go"`) {
			t.Errorf("symptom %q must name b.go, not the counseled a.go", symptom)
		}

		// App level: the snapshot predicate (struggleSuggested symptom or
		// autoCounselDone key) sees the same skip.
		app := &App{
			Cfg:             config.Config{},
			Out:             &strings.Builder{},
			autoCounselDone: map[string]string{"rewrite:a.go": "rewrites"},
		}
		app.recentTraces = both
		eval := app.struggleEvaluationSnapshot()
		if eval.RuleMatched != "rewrites" || eval.SymptomKey != "rewrite:b.go" {
			t.Fatalf("snapshot with a.go counseled: rule=%q key=%q symptom=%q, want rewrites/rewrite:b.go",
				eval.RuleMatched, eval.SymptomKey, eval.Symptom)
		}

		// S5 cooldown: while the post-counsel grace cooldown for b.go is
		// active, maybeSuggestDebug withholds even a fresh detection on
		// that key — no hint, no round, no output.
		app.autoCounselDone = nil
		app.recentTraces = bThrash
		app.counselCooldownTraces = 4
		app.counselCooldownKey = "rewrite:b.go"
		app.maybeSuggestDebug(context.Background())
		if got := app.lastStruggleEval.ActionTaken; !strings.Contains(got, "cooldown") {
			t.Errorf("cooldown ActionTaken = %q, want a cooldown withholding reason", got)
		}
		if strings.Contains(app.Out.(*strings.Builder).String(), "struggle detected") {
			t.Errorf("cooldown must stay silent, got output %q", app.Out.(*strings.Builder).String())
		}
		// A cooldown keyed on a different file does not withhold b.go.
		app.counselCooldownKey = "rewrite:a.go"
		app.struggleSuggested = nil
		app.maybeSuggestDebug(context.Background())
		if got := app.lastStruggleEval.ActionTaken; strings.Contains(got, "cooldown") {
			t.Errorf("cooldown for a.go must not withhold b.go, ActionTaken = %q", got)
		}
	})

	// S6: alternating edits across two files, each followed by a failing
	// verification, form an edit-and-fail cycle even though no single file
	// reaches three overlapping rewrites.
	t.Run("S6_cross_file_edit_fail_cycle", func(t *testing.T) {
		fail := sdShell("go test ./...", true, "FAIL")
		traces := []ToolTraceEntry{
			sdEdit("foo.go", 10, 20),
			fail,
			sdEdit("foo_test.go", 10, 20),
			fail,
			sdEdit("foo.go", 30, 40),
			fail,
		}
		// Precondition: neither file alone trips the rewrites rule.
		sdAssertDetected(t, traces, true, "cycle", "cycle:edit_fail")
	})

	// S7: a symptom carrying ANSI escapes and quotes must serialize as
	// strict JSON when Wakil builds the automatic mashura__debug call, and
	// the round must still fire (the panel parses the arguments back).
	t.Run("S7_ansi_and_quotes_symptom_serializes_to_valid_json", func(t *testing.T) {
		t.Setenv("SD_DEFECT_OR_KEY", "x")
		t.Setenv("SD_DEFECT_KEY", "x")
		_, count := counselServer(t)

		const firstLine = "\x1b[31mFAIL \"quoted\" \x1b[0m"
		traces := []ToolTraceEntry{
			sdShell("go test ./...", true, firstLine),
			sdShell("go test ./...", true, firstLine),
		}
		symptom, detected, rule, _ := detectStruggleScan(traces)
		if !detected || rule != "repeated failures" {
			t.Fatalf("setup: got detected=%v rule=%q symptom=%q, want repeated failures", detected, rule, symptom)
		}
		if !strings.Contains(symptom, "\x1b[31m") {
			t.Fatalf("setup: symptom %q must carry the ANSI escape from FirstLine", symptom)
		}

		// The exact marshaling maybeSuggestDebug performs for the
		// auto-counsel call (S7: json.Marshal, not %q formatting).
		raw, err := json.Marshal(struct {
			Symptom string `json:"symptom"`
		}{Symptom: "auto-counsel: " + symptom})
		if err != nil {
			t.Fatalf("marshal symptom: %v", err)
		}
		if !json.Valid(raw) {
			t.Fatalf("serialized symptom is not valid JSON: %q", raw)
		}
		if strings.ContainsRune(string(raw), '\x1b') {
			t.Errorf("serialized JSON contains a raw ESC byte: %q", raw)
		}
		if !strings.Contains(string(raw), `\u001b[31m`) {
			t.Errorf("serialized JSON must escape ESC as \\u001b, got %q", raw)
		}
		var decoded struct {
			Symptom string `json:"symptom"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal serialized symptom: %v", err)
		}
		if decoded.Symptom != "auto-counsel: "+symptom {
			t.Errorf("round-tripped symptom = %q, want %q", decoded.Symptom, "auto-counsel: "+symptom)
		}

		// End to end: the auto-counsel path fires the panel with those
		// arguments instead of failing to build the call.
		out := &strings.Builder{}
		app := &App{
			Cfg: config.Config{
				OracleAPIKeyEnv:      "SD_DEFECT_KEY",
				OpenRouterAPIKeyEnv:  "SD_DEFECT_OR_KEY",
				OracleModel:          "anthropic:test-model",
				OracleMaxTokens:      4096,
				OracleEnabled:        true,
				OracleTimeoutSeconds: 5,
			},
			Client:      &proxy.Client{},
			Exec:        newFakeExecutor(),
			Out:         out,
			Confirm:     func(_, _, _ string, _ bool) bool { return true },
			AutoCounsel: true,
			MaxCounsel:  2,
		}
		app.recentTraces = traces
		app.maybeSuggestDebug(context.Background())
		if *count < 1 {
			t.Fatalf("ANSI/quote symptom: panel fired %d HTTP calls, want >= 1; out=%q", *count, out.String())
		}
		if !strings.Contains(out.String(), "starting mashura debug") {
			t.Errorf("ANSI/quote symptom: want the auto-counsel announcement, got out=%q", out.String())
		}
		injected := false
		for _, m := range app.Conv {
			if strings.Contains(DerefStr(m.Content), "fix the loop exit condition") {
				injected = true
			}
		}
		if !injected {
			t.Error("ANSI/quote symptom: diagnosis was not injected after the auto-counsel round")
		}
	})

	// S8: when counselCalls has reached the cap, maybeSuggestDebug stops
	// with the cap reason BEFORE any egress-consent prompt — the user is
	// never asked to consent to a send that will not happen.
	t.Run("S8_cap_reached_stops_before_egress_consent", func(t *testing.T) {
		t.Setenv("SD_DEFECT8_OR_KEY", "x")
		_, count := counselServer(t)

		asks := 0
		out := &strings.Builder{}
		app := &App{
			Cfg: config.Config{
				OpenRouterAPIKeyEnv:  "SD_DEFECT8_OR_KEY",
				OracleAPIKeyEnv:      "SD_DEFECT8_OR_KEY",
				OracleModel:          "anthropic:test-model",
				OracleMaxTokens:      4096,
				OracleEnabled:        true,
				OracleTimeoutSeconds: 5,
				Mashura:              &config.MashuraConfig{Level: "high", Members: []string{"openrouter:test-model"}},
			},
			Client:          &proxy.Client{},
			Exec:            newFakeExecutor(),
			Out:             out,
			SelectedBackend: "local", // external panel requires consent unless the cap stops first
			CounselMode:     "auto",
			CounselMaxSet:   true,
			MaxCounsel:      1,
			Confirm: func(toolName, _, _ string, _ bool) bool {
				asks++
				if toolName == "external_backend" {
					t.Errorf("egress consent was prompted even though the counsel cap was already reached")
				}
				return false
			},
		}
		app.SetAutoApprove(true)
		app.counselCalls = 1 // == capMax
		if got := app.autoCounselCap(); got != 1 {
			t.Fatalf("setup: autoCounselCap() = %d, want 1", got)
		}
		app.recentTraces = buildStruggleTraces()
		app.maybeSuggestDebug(context.Background())

		if asks != 0 {
			t.Errorf("cap reached: %d consent prompts, want 0 (must stop before egress consent)", asks)
		}
		if *count != 0 {
			t.Errorf("cap reached: %d requests reached the Mashūra host, want 0", *count)
		}
		if !strings.Contains(out.String(), "cap 1/1 reached") {
			t.Errorf("cap reached: want the suggest note naming the cap, got out=%q", out.String())
		}
		if got := app.lastStruggleEval.ActionTaken; !strings.Contains(got, "cap 1/1 reached") {
			t.Errorf("cap reached: ActionTaken = %q, want it to name the cap", got)
		}
	})

	// Mashūra review regressions: compound/env verification commands, S1 single-failure
	// edit after success, and S6 multi-file batch cycle.
	t.Run("isVerificationShellCommand_compound_and_env", func(t *testing.T) {
		wantTrue := []string{
			"go test ./...",
			"cd foo && go test ./...",
			"ENV=1 go test ./...",
			"WAKIL_TEST_ALLOW_REAL_DIR_CHANGES=1 go test -count=1 -race ./...",
			"env GOOS=linux go build ./...",
			"echo running && go test ./internal/agent",
		}
		for _, cmd := range wantTrue {
			if !isVerificationShellCommand(cmd) {
				t.Errorf("isVerificationShellCommand(%q) = false, want true", cmd)
			}
		}
		wantFalse := []string{
			"go test ./... || true",
			"go test ./...; echo done",
			"go test ./... | tail -n 20",
			"grep foo scripts/check_config_docs.sh",
			"printf '%s' scripts/check_config_docs.sh",
		}
		for _, cmd := range wantFalse {
			if isVerificationShellCommand(cmd) {
				t.Errorf("isVerificationShellCommand(%q) = true, want false", cmd)
			}
		}
	})

	t.Run("S1_single_failed_edit_after_success_no_repeat", func(t *testing.T) {
		failedEdit := sdEdit("a.go", 10, 12)
		failedEdit.ExitErr = true
		traces := []ToolTraceEntry{
			sdEdit("a.go", 10, 12),
			failedEdit,
		}
		if _, ok, rule, _ := detectStruggleScan(traces); ok {
			t.Errorf("single failed edit after successful edit should not trigger %q", rule)
		}
	})

	t.Run("S6_multi_file_batch_cycle", func(t *testing.T) {
		var traces []ToolTraceEntry
		for i := range 3 {
			base := 10 + i*100
			traces = append(traces,
				sdEdit("a.go", base, base+2),
				sdEdit("b.go", base+20, base+22),
				sdShell("go test ./...", true, "FAIL"),
			)
		}
		_, ok, rule, key := detectStruggleScan(traces)
		if !ok || rule != "cycle" || key != "cycle:edit_fail" {
			t.Errorf("multi-file batch cycle: got ok=%v rule=%q key=%q, want ok=true rule=cycle key=cycle:edit_fail", ok, rule, key)
		}
	})
}
