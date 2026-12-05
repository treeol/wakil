package proxy

// cost_cached_role_test.go — per-role cached token attribution.
// The A/B harness needs cached vs uncached input tokens PER ROLE so
// it can show the reader's real money saving, not just token counts.
// CostTracker tracks CatInTok/CatOutTok per category; cached must
// mirror them (CatCachedTok), through Record, RecordRow, and the
// snapshot row.

import (
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestCostTracker_CatCached_SplitByCategory(t *testing.T) {
	ct := NewCostTracker()
	// Main-shape records (default category for the inference source).
	ct.Record(CostSourceInference, 1000, 100, 0.01, true, ConfModeled, config.TokenDetail{CachedTok: 600, CacheWriteTok: 400})
	ct.Record(CostSourceInference, 2000, 200, 0.02, true, ConfModeled, config.TokenDetail{CachedTok: 1500})
	_, rows := ct.Snapshot()
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	r := rows[0]
	if r.CatCachedTok[CostCatMain] != 2100 {
		t.Errorf("CatCachedTok[main] = %d, want 2100 (600+1500)", r.CatCachedTok[CostCatMain])
	}
	if r.CachedTok != 2100 {
		t.Errorf("CachedTok = %d, want 2100", r.CachedTok)
	}
	if r.CacheWriteTok != 400 {
		t.Errorf("CacheWriteTok = %d, want 400", r.CacheWriteTok)
	}
}

func TestCostTracker_CatCached_RecordRowRoundTrip(t *testing.T) {
	ct := NewCostTracker()
	ct.Record(CostSourceInference, 1000, 100, 0.01, true, ConfModeled, config.TokenDetail{CachedTok: 600})
	_, rows := ct.Snapshot()

	ct2 := NewCostTracker()
	ct2.RecordRow(rows[0], "")
	_, rows2 := ct2.Snapshot()
	if len(rows2) != 1 {
		t.Fatalf("rows2 = %d, want 1", len(rows2))
	}
	if rows2[0].CatCachedTok[CostCatMain] != 600 {
		t.Errorf("round-trip CatCachedTok[main] = %d, want 600", rows2[0].CatCachedTok[CostCatMain])
	}
}
