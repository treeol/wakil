package wiring

// resultjson_budget_test.go: the A/B harness classifies runs from the
// result JSON. A run stopped by its budget must say so (budget_exhausted)
// with the cap it ran under (budget_usd), so a run far below its cap is
// never mistaken for a budget stop.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/proxy"
)

func TestResultJSON_BudgetFields(t *testing.T) {
	// Drive a real headless run whose fake backend reports enough usage
	// spend to breach the $1 budget: the sticky flag must be set through
	// the production path (streamTurn → checkBudgetExhausted).
	usage := []string{
		`{"choices":[{"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":1000000,"completion_tokens":1000000}}`,
	}
	frames := append([]string{contentChunk("done")}, usage...)
	srv := sseServer(t, frames)
	defer srv.Close()

	app := fakeApp(srv.URL)
	app.Costs = proxy.NewCostTracker()
	app.BudgetUSD = 1.00                                              // RunHeadless sets this from opts.BudgetUSD before driving
	app.Cfg.Costs.Inference = config.InferenceRate{USDPer1MTokens: 5} // 1M+1M toks = $10 >= $1
	resultPath := filepath.Join(t.TempDir(), "result.json")
	var out strings.Builder
	code := RunHeadlessApp(context.Background(), app, "hi", false,
		HeadlessOptions{Auto: true, BudgetUSD: 1.00, ResultJSON: resultPath}, &out)
	// A budget breach ends the turn as backend_failure with
	// budget_exhausted — that's the production budget-stop signal.
	if code != ExitBackendFailure {
		t.Fatalf("exit = %d, want ExitBackendFailure (budget stop); out:\n%s", code, out.String())
	}
	if !app.BudgetExhausted() {
		t.Fatalf("precondition: budget must be exhausted after the run (cost $10 >= cap $1); out:\n%s", out.String())
	}

	data, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var res ResultJSON
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.BudgetUSD == nil || *res.BudgetUSD != 1.00 {
		t.Errorf("budget_usd = %v, want 1.00", res.BudgetUSD)
	}
	if res.BudgetExhausted == nil || !*res.BudgetExhausted {
		t.Errorf("budget_exhausted = %v, want true (spent $10 >= cap $1)", res.BudgetExhausted)
	}
}

func TestResultJSON_BudgetFields_NoBudget(t *testing.T) {
	app := fakeApp("http://127.0.0.1:1/v1/chat/completions")
	p := filepath.Join(t.TempDir(), "r.json")
	if err := writeResultJSON(p, app, ExitOK, "pass", time.Now(), "", ""); err != nil {
		t.Fatalf("writeResultJSON: %v", err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var res ResultJSON
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.BudgetUSD != nil || res.BudgetExhausted != nil {
		t.Errorf("no-budget run must omit both fields, got usd=%v exhausted=%v", res.BudgetUSD, res.BudgetExhausted)
	}
}
