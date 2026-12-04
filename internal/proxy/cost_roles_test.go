package proxy

// Per-role cost attribution tests (0.8.24, Block 1). The reader category
// must land in CatUSD["reader"] with tokens in the per-category token
// maps, totals unchanged, and no reader record must disturb the summary
// format when roles are unused.

import (
	"strings"
	"testing"

	"github.com/treeol/wakil/internal/config"
)

func TestCostCatReader_Recorded(t *testing.T) {
	ct := &CostTracker{}
	ct.RecordCategorized("inference·openai/gpt-4o", CostCatMain, 1000, 500, 0.10, true, ConfExact, config.TokenDetail{})
	ct.RecordCategorized("inference·openai/gpt-4o-mini", CostCatReader, 2000, 300, 0.02, true, ConfExact, config.TokenDetail{})

	total, rows := ct.Snapshot()
	if len(rows) == 0 {
		t.Fatal("no rows")
	}
	// Total must be the sum regardless of category.
	if total < 0.119 || total > 0.121 {
		t.Errorf("total = %f, want ~0.12 (category split must not change totals)", total)
	}
	var readerRow *CostRow
	for i, r := range rows {
		if r.CatUSD["reader"] > 0 {
			readerRow = &rows[i]
		}
	}
	if readerRow == nil {
		t.Fatal("no row carries CatUSD[reader]")
	}
	if readerRow.Category != CostCatReader {
		t.Errorf("reader row category = %q, want %q", readerRow.Category, CostCatReader)
	}

	// Per-category token maps.
	detail, _ := ct.SnapshotDetail()
	_ = detail
	// CatInTok/CatOutTok surface on the row.
	if readerRow.CatInTok["reader"] != 2000 {
		t.Errorf("CatInTok[reader] = %d, want 2000", readerRow.CatInTok["reader"])
	}
	if readerRow.CatOutTok["reader"] != 300 {
		t.Errorf("CatOutTok[reader] = %d, want 300", readerRow.CatOutTok["reader"])
	}
	// SnapshotDetail category totals carry the reader bucket.
	ct2, _ := ct.SnapshotDetail()
	if ct2.Reader < 0.019 || ct2.Reader > 0.021 {
		t.Errorf("CategoryTotals.Reader = %f, want ~0.02", ct2.Reader)
	}
	if ct2.Main < 0.099 || ct2.Main > 0.101 {
		t.Errorf("CategoryTotals.Main = %f, want ~0.10", ct2.Main)
	}
}

func TestCostRow_TokenMapsRoundTrip(t *testing.T) {
	// RecordRow (fold/restore path) must preserve the per-category token
	// maps like it does CatUSD, otherwise /resume and fold would lose
	// per-role token attribution.
	src := &CostTracker{}
	src.RecordCategorized("inference·openai/m", CostCatReader, 400, 100, 0.01, true, ConfExact, config.TokenDetail{})
	rows := src.ExportRows()
	dst := &CostTracker{}
	for _, r := range rows {
		dst.RecordRow(r, "")
	}
	_, got := dst.Snapshot()
	for _, r := range got {
		if r.CatInTok["reader"] != 400 || r.CatOutTok["reader"] != 100 {
			t.Errorf("restored token maps = in %v out %v, want reader 400/100", r.CatInTok, r.CatOutTok)
		}
	}
	_ = strings.Contains
}
