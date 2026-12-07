package proxy

import (
	"testing"

	"github.com/treeol/wakil/internal/config"
)

// TestReplaceRestoreRows_PreservesTokenMaps tests F3: ReplaceRows and
// RestoreRows must restore the per-role token maps (CatInTok, CatOutTok,
// CatCachedTok, CatCacheWriteTok), not just CatUSD. Tests cover the
// new-entry path, the merge (existing != nil) path, legacy nil maps,
// unpriced rows, and the new CatCacheWriteTok map (F11).
func TestReplaceRestoreRows_PreservesTokenMaps(t *testing.T) {
	// --- Setup: record rows with reader and writer tokens ---
	src := &CostTracker{}
	src.RecordCategorized("inference·m", CostCatMain, 1000, 500, 0.10, true, ConfExact,
		config.TokenDetail{CachedTok: 200, CacheWriteTok: 100})
	src.RecordCategorized("inference·reader-m", CostCatReader, 2000, 300, 0.02, true, ConfExact,
		config.TokenDetail{CachedTok: 400, CacheWriteTok: 50})

	// --- Case 1: Export → ReplaceRows preserves token maps ---
	rows := src.ExportRows()
	dst := &CostTracker{}
	dst.ReplaceRows(rows)
	_, got := dst.Snapshot()
	var readerRow *CostRow
	for i := range got {
		if got[i].Source == "inference·reader-m" {
			readerRow = &got[i]
		}
	}
	if readerRow == nil {
		t.Fatal("Case 1: reader row not found after ReplaceRows")
	}
	if readerRow.CatInTok[CostCatReader] != 2000 {
		t.Errorf("Case 1: CatInTok[reader] = %d, want 2000", readerRow.CatInTok[CostCatReader])
	}
	if readerRow.CatOutTok[CostCatReader] != 300 {
		t.Errorf("Case 1: CatOutTok[reader] = %d, want 300", readerRow.CatOutTok[CostCatReader])
	}
	if readerRow.CatCachedTok[CostCatReader] != 400 {
		t.Errorf("Case 1: CatCachedTok[reader] = %d, want 400", readerRow.CatCachedTok[CostCatReader])
	}
	if readerRow.CatCacheWriteTok[CostCatReader] != 50 {
		t.Errorf("Case 1: CatCacheWriteTok[reader] = %d, want 50", readerRow.CatCacheWriteTok[CostCatReader])
	}

	// --- Case 2: Duplicate-source rows hit the merge (existing != nil) branch ---
	dupRows := []CostRow{
		{Source: "inference·m", Category: CostCatMain, Calls: 1, InputTok: 100, OutputTok: 50,
			CostUSD: 0.10, Priced: true, Confidence: ConfExact,
			CatInTok:         map[string]int64{CostCatMain: 100},
			CatOutTok:        map[string]int64{CostCatMain: 50},
			CatCachedTok:     map[string]int64{CostCatMain: 20},
			CatCacheWriteTok: map[string]int64{CostCatMain: 10}},
		{Source: "inference·m", Category: CostCatSubagent, Calls: 1, InputTok: 200, OutputTok: 60,
			CostUSD: 0.05, Priced: true, Confidence: ConfExact,
			CatInTok:         map[string]int64{CostCatSubagent: 200},
			CatOutTok:        map[string]int64{CostCatSubagent: 60},
			CatCachedTok:     map[string]int64{CostCatSubagent: 30},
			CatCacheWriteTok: map[string]int64{CostCatSubagent: 15}},
	}
	dst2 := &CostTracker{}
	dst2.ReplaceRows(dupRows)
	_, got2 := dst2.Snapshot()
	var mergedRow *CostRow
	for i := range got2 {
		if got2[i].Source == "inference·m" {
			mergedRow = &got2[i]
		}
	}
	if mergedRow == nil {
		t.Fatal("Case 2: merged row not found")
	}
	if mergedRow.CatInTok[CostCatMain] != 100 {
		t.Errorf("Case 2: CatInTok[main] = %d, want 100", mergedRow.CatInTok[CostCatMain])
	}
	if mergedRow.CatInTok[CostCatSubagent] != 200 {
		t.Errorf("Case 2: CatInTok[subagent] = %d, want 200", mergedRow.CatInTok[CostCatSubagent])
	}
	if mergedRow.CatOutTok[CostCatMain] != 50 {
		t.Errorf("Case 2: CatOutTok[main] = %d, want 50", mergedRow.CatOutTok[CostCatMain])
	}
	if mergedRow.CatOutTok[CostCatSubagent] != 60 {
		t.Errorf("Case 2: CatOutTok[subagent] = %d, want 60", mergedRow.CatOutTok[CostCatSubagent])
	}
	if mergedRow.CatCachedTok[CostCatMain] != 20 {
		t.Errorf("Case 2: CatCachedTok[main] = %d, want 20", mergedRow.CatCachedTok[CostCatMain])
	}
	if mergedRow.CatCachedTok[CostCatSubagent] != 30 {
		t.Errorf("Case 2: CatCachedTok[subagent] = %d, want 30", mergedRow.CatCachedTok[CostCatSubagent])
	}
	if mergedRow.CatCacheWriteTok[CostCatMain] != 10 {
		t.Errorf("Case 2: CatCacheWriteTok[main] = %d, want 10", mergedRow.CatCacheWriteTok[CostCatMain])
	}
	if mergedRow.CatCacheWriteTok[CostCatSubagent] != 15 {
		t.Errorf("Case 2: CatCacheWriteTok[subagent] = %d, want 15", mergedRow.CatCacheWriteTok[CostCatSubagent])
	}

	// --- Case 3: RestoreRows into a tracker that already has maps for the same source ---
	pre := &CostTracker{}
	pre.RecordCategorized("inference·m", CostCatMain, 50, 20, 0.01, true, ConfExact,
		config.TokenDetail{CachedTok: 5, CacheWriteTok: 3})
	restoreRows := []CostRow{
		{Source: "inference·m", Category: CostCatMain, Calls: 1, InputTok: 100, OutputTok: 50,
			CostUSD: 0.10, Priced: true, Confidence: ConfExact,
			CatInTok:         map[string]int64{CostCatMain: 100},
			CatOutTok:        map[string]int64{CostCatMain: 50},
			CatCachedTok:     map[string]int64{CostCatMain: 20},
			CatCacheWriteTok: map[string]int64{CostCatMain: 10}},
	}
	pre.RestoreRows(restoreRows)
	_, got3 := pre.Snapshot()
	var restRow *CostRow
	for i := range got3 {
		if got3[i].Source == "inference·m" {
			restRow = &got3[i]
		}
	}
	if restRow == nil {
		t.Fatal("Case 3: restored row not found")
	}
	if restRow.CatInTok[CostCatMain] != 150 {
		t.Errorf("Case 3: CatInTok[main] = %d, want 150 (50+100)", restRow.CatInTok[CostCatMain])
	}
	if restRow.CatOutTok[CostCatMain] != 70 {
		t.Errorf("Case 3: CatOutTok[main] = %d, want 70 (20+50)", restRow.CatOutTok[CostCatMain])
	}
	if restRow.CatCachedTok[CostCatMain] != 25 {
		t.Errorf("Case 3: CatCachedTok[main] = %d, want 25 (5+20)", restRow.CatCachedTok[CostCatMain])
	}
	if restRow.CatCacheWriteTok[CostCatMain] != 13 {
		t.Errorf("Case 3: CatCacheWriteTok[main] = %d, want 13 (3+10)", restRow.CatCacheWriteTok[CostCatMain])
	}

	// --- Case 4: Legacy row with nil maps → fallback to category ---
	legacyRows := []CostRow{
		{Source: "legacy·m", Category: CostCatMain, Calls: 1, InputTok: 300, OutputTok: 100,
			CachedTok: 50, CacheWriteTok: 25, CostUSD: 0.20, Priced: true, Confidence: ConfExact},
	}
	dst4 := &CostTracker{}
	dst4.ReplaceRows(legacyRows)
	_, got4 := dst4.Snapshot()
	var legRow *CostRow
	for i := range got4 {
		if got4[i].Source == "legacy·m" {
			legRow = &got4[i]
		}
	}
	if legRow == nil {
		t.Fatal("Case 4: legacy row not found")
	}
	if legRow.CatInTok[CostCatMain] != 300 {
		t.Errorf("Case 4: CatInTok[main] = %d, want 300 (fallback)", legRow.CatInTok[CostCatMain])
	}
	if legRow.CatOutTok[CostCatMain] != 100 {
		t.Errorf("Case 4: CatOutTok[main] = %d, want 100 (fallback)", legRow.CatOutTok[CostCatMain])
	}
	if legRow.CatCachedTok[CostCatMain] != 50 {
		t.Errorf("Case 4: CatCachedTok[main] = %d, want 50 (fallback)", legRow.CatCachedTok[CostCatMain])
	}
	if legRow.CatCacheWriteTok[CostCatMain] != 25 {
		t.Errorf("Case 4: CatCacheWriteTok[main] = %d, want 25 (fallback)", legRow.CatCacheWriteTok[CostCatMain])
	}

	// --- Case 5: Unpriced row with tokens survives ReplaceRows ---
	unpricedRows := []CostRow{
		{Source: "unpriced·m", Category: CostCatReader, Calls: 1, InputTok: 500, OutputTok: 200,
			CachedTok: 100, CacheWriteTok: 50, Priced: false, Confidence: ConfApprox,
			CatInTok:         map[string]int64{CostCatReader: 500},
			CatOutTok:        map[string]int64{CostCatReader: 200},
			CatCachedTok:     map[string]int64{CostCatReader: 100},
			CatCacheWriteTok: map[string]int64{CostCatReader: 50}},
	}
	dst5 := &CostTracker{}
	dst5.ReplaceRows(unpricedRows)
	_, got5 := dst5.Snapshot()
	var unpRow *CostRow
	for i := range got5 {
		if got5[i].Source == "unpriced·m" {
			unpRow = &got5[i]
		}
	}
	if unpRow == nil {
		t.Fatal("Case 5: unpriced row not found")
	}
	if unpRow.CatInTok[CostCatReader] != 500 {
		t.Errorf("Case 5: CatInTok[reader] = %d, want 500", unpRow.CatInTok[CostCatReader])
	}
	if unpRow.CatOutTok[CostCatReader] != 200 {
		t.Errorf("Case 5: CatOutTok[reader] = %d, want 200", unpRow.CatOutTok[CostCatReader])
	}
	if unpRow.CatCachedTok[CostCatReader] != 100 {
		t.Errorf("Case 5: CatCachedTok[reader] = %d, want 100", unpRow.CatCachedTok[CostCatReader])
	}
	if unpRow.CatCacheWriteTok[CostCatReader] != 50 {
		t.Errorf("Case 5: CatCacheWriteTok[reader] = %d, want 50", unpRow.CatCacheWriteTok[CostCatReader])
	}

	// --- Case 6: Legacy partial-map (CatInTok present, CatCacheWriteTok nil) ---
	// A row saved by v0.8.24–26 has CatInTok but no CatCacheWriteTok.
	// CacheWriteTok must be attributed to the fallback category, not dropped.
	partialRows := []CostRow{
		{Source: "partial·m", Category: CostCatWriter, Calls: 1, InputTok: 800, OutputTok: 300,
			CachedTok: 200, CacheWriteTok: 150, CostUSD: 0.15, Priced: true, Confidence: ConfExact,
			CatInTok:     map[string]int64{CostCatWriter: 800},
			CatOutTok:    map[string]int64{CostCatWriter: 300},
			CatCachedTok: map[string]int64{CostCatWriter: 200},
			// CatCacheWriteTok is nil — legacy row
		},
	}
	dst6 := &CostTracker{}
	dst6.ReplaceRows(partialRows)
	_, got6 := dst6.Snapshot()
	var partRow *CostRow
	for i := range got6 {
		if got6[i].Source == "partial·m" {
			partRow = &got6[i]
		}
	}
	if partRow == nil {
		t.Fatal("Case 6: partial row not found")
	}
	if partRow.CatCacheWriteTok[CostCatWriter] != 150 {
		t.Errorf("Case 6: CatCacheWriteTok[writer] = %d, want 150 (fallback from scalar)", partRow.CatCacheWriteTok[CostCatWriter])
	}
	if partRow.CatInTok[CostCatWriter] != 800 {
		t.Errorf("Case 6: CatInTok[writer] = %d, want 800", partRow.CatInTok[CostCatWriter])
	}
}

// TestCostTracker_CatCacheWriteTok tests F11: per-role cache-write tokens
// are tracked in a CatCacheWriteTok map alongside CatCachedTok.
func TestCostTracker_CatCacheWriteTok(t *testing.T) {
	ct := &CostTracker{}
	ct.RecordCategorized("inference·m", CostCatMain, 1000, 500, 0.10, true, ConfExact,
		config.TokenDetail{CachedTok: 200, CacheWriteTok: 100})
	ct.RecordCategorized("inference·reader-m", CostCatReader, 2000, 300, 0.02, true, ConfExact,
		config.TokenDetail{CachedTok: 400, CacheWriteTok: 50})

	_, rows := ct.Snapshot()
	var mainRow, readerRow *CostRow
	for i := range rows {
		if rows[i].Source == "inference·m" {
			mainRow = &rows[i]
		}
		if rows[i].Source == "inference·reader-m" {
			readerRow = &rows[i]
		}
	}
	if mainRow == nil || readerRow == nil {
		t.Fatal("rows not found")
	}
	if mainRow.CatCacheWriteTok[CostCatMain] != 100 {
		t.Errorf("CatCacheWriteTok[main] = %d, want 100", mainRow.CatCacheWriteTok[CostCatMain])
	}
	if readerRow.CatCacheWriteTok[CostCatReader] != 50 {
		t.Errorf("CatCacheWriteTok[reader] = %d, want 50", readerRow.CatCacheWriteTok[CostCatReader])
	}

	// Round-trip via ExportRows → RecordRow preserves CatCacheWriteTok.
	dst := &CostTracker{}
	for _, r := range ct.ExportRows() {
		dst.RecordRow(r, "")
	}
	_, got := dst.Snapshot()
	for _, r := range got {
		if r.Source == "inference·m" && r.CatCacheWriteTok[CostCatMain] != 100 {
			t.Errorf("RecordRow round-trip: CatCacheWriteTok[main] = %d, want 100", r.CatCacheWriteTok[CostCatMain])
		}
		if r.Source == "inference·reader-m" && r.CatCacheWriteTok[CostCatReader] != 50 {
			t.Errorf("RecordRow round-trip: CatCacheWriteTok[reader] = %d, want 50", r.CatCacheWriteTok[CostCatReader])
		}
	}

	// ReplaceRows preserves CatCacheWriteTok.
	dst2 := &CostTracker{}
	dst2.ReplaceRows(ct.ExportRows())
	_, got2 := dst2.Snapshot()
	for _, r := range got2 {
		if r.Source == "inference·m" && r.CatCacheWriteTok[CostCatMain] != 100 {
			t.Errorf("ReplaceRows round-trip: CatCacheWriteTok[main] = %d, want 100", r.CatCacheWriteTok[CostCatMain])
		}
		if r.Source == "inference·reader-m" && r.CatCacheWriteTok[CostCatReader] != 50 {
			t.Errorf("ReplaceRows round-trip: CatCacheWriteTok[reader] = %d, want 50", r.CatCacheWriteTok[CostCatReader])
		}
	}
}
