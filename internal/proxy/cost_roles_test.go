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

func TestCostCatWriter_RecordedAndRoundTrip(t *testing.T) {
	ct := &CostTracker{}
	ct.RecordCategorized("inference·openai/main-m", CostCatMain, 1000, 500, 0.10, true, ConfExact, config.TokenDetail{CachedTok: 200})
	ct.RecordCategorized("inference·openai/writer-m", CostCatWriter, 3000, 800, 0.05, true, ConfExact, config.TokenDetail{CachedTok: 600})

	total, rows := ct.Snapshot()
	if total < 0.149 || total > 0.151 {
		t.Errorf("total = %f, want ~0.15", total)
	}
	var writerRow *CostRow
	for i := range rows {
		if rows[i].CatUSD[CostCatWriter] > 0 {
			writerRow = &rows[i]
		}
	}
	if writerRow == nil {
		t.Fatal("no row carries CatUSD[writer]")
	}
	if writerRow.Category != CostCatWriter {
		t.Errorf("writer row category = %q, want %q", writerRow.Category, CostCatWriter)
	}
	if writerRow.CatInTok[CostCatWriter] != 3000 || writerRow.CatOutTok[CostCatWriter] != 800 || writerRow.CatCachedTok[CostCatWriter] != 600 {
		t.Errorf("writer token maps = in:%v out:%v cached:%v", writerRow.CatInTok, writerRow.CatOutTok, writerRow.CatCachedTok)
	}
	detail, _ := ct.SnapshotDetail()
	if detail.Writer < 0.049 || detail.Writer > 0.051 {
		t.Errorf("CategoryTotals.Writer = %f, want ~0.05", detail.Writer)
	}

	// Fold/restore round-trip preserves writer bucket.
	dst := &CostTracker{}
	for _, r := range ct.ExportRows() {
		dst.RecordRow(r, "")
	}
	detail2, rows2 := dst.SnapshotDetail()
	if detail2.Writer < 0.049 || detail2.Writer > 0.051 {
		t.Errorf("restored CategoryTotals.Writer = %f, want ~0.05", detail2.Writer)
	}
	found := false
	for _, r := range rows2 {
		if r.CatInTok[CostCatWriter] == 3000 && r.CatOutTok[CostCatWriter] == 800 && r.CatCachedTok[CostCatWriter] == 600 {
			found = true
		}
	}
	if !found {
		t.Errorf("restored rows lost writer token maps: %+v", rows2)
	}
}
