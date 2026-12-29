package sessionhistory

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// newTestStore opens a Store in a temp dir.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sessionhistory", "test.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func input(chatID, ws string, turns []Turn) IndexInput {
	now := time.Unix(1700000000, 0)
	return IndexInput{
		ChatID:    chatID,
		Workspace: ws,
		Created:   now,
		Updated:   now,
		Turns:     turns,
		Tainted:   true,
	}
}

func TestIndexAndSearch(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	err := s.Index(ctx, input("abc", "/ws/a", []Turn{
		{Ordinal: 0, Role: "user", Text: "how do I fix the io_uring sandbox"},
		{Ordinal: 0, Role: "assistant", Text: "set the syscall allowlist and remount"},
	}))
	if err != nil {
		t.Fatalf("index: %v", err)
	}

	res, err := s.Search(ctx, "io_uring sandbox", "/ws/a", "", 8)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("expected 1 result, got %d", len(res))
	}
	if res[0].ChatID != "abc" {
		t.Errorf("wrong chat_id: %s", res[0].ChatID)
	}
	if len(res[0].Turns) == 0 {
		t.Fatal("expected matched turns")
	}
	if res[0].Turns[0].Role != "user" {
		t.Errorf("expected first turn to be user role, got %s", res[0].Turns[0].Role)
	}
}

func TestIndexManyEqualsIndex(t *testing.T) {
	ctx := context.Background()
	one := newTestStore(t)
	many := newTestStore(t)

	inputs := []IndexInput{
		input("a", "/ws/a", []Turn{
			{Ordinal: 0, Role: "user", Text: "how do I fix the io_uring sandbox"},
			{Ordinal: 0, Role: "assistant", Text: "set the syscall allowlist"},
		}),
		input("b", "/ws/a", []Turn{
			{Ordinal: 0, Role: "user", Text: "cgroup v2 memory pressure tuning"},
			{Ordinal: 1, Role: "user", Text: "second question about cgroups"},
		}),
		input("c", "/ws/b", []Turn{
			{Ordinal: 0, Role: "user", Text: "completely different workspace topic"},
		}),
	}
	for _, in := range inputs {
		if err := one.Index(ctx, in); err != nil {
			t.Fatalf("Index: %v", err)
		}
	}
	if err := many.IndexMany(ctx, inputs); err != nil {
		t.Fatalf("IndexMany: %v", err)
	}

	// A turn-text match, a summary-independent match, and a workspace-miss
	// must all agree with the per-session path.
	for _, q := range []struct {
		query, ws string
		want      []string
	}{
		{"io_uring sandbox", "/ws/a", []string{"a"}},
		{"cgroup", "/ws/a", []string{"b"}},
		{"cgroup", "/ws/b", nil},
		{"different workspace", "/ws/b", []string{"c"}},
		{"different workspace", "/ws/a", nil},
		{"io_uring", "/ws/b", nil},
	} {
		want, err := one.Search(ctx, q.query, q.ws, "", 8)
		if err != nil {
			t.Fatalf("Search (one) %q: %v", q.query, err)
		}
		got, err := many.Search(ctx, q.query, q.ws, "", 8)
		if err != nil {
			t.Fatalf("Search (many) %q: %v", q.query, err)
		}
		if len(want) != len(got) {
			t.Fatalf("Search %q %s: one=%d results, many=%d", q.query, q.ws, len(want), len(got))
		}
		for i := range want {
			if want[i].ChatID != got[i].ChatID {
				t.Fatalf("Search %q %s rank %d: one=%s many=%s", q.query, q.ws, i, want[i].ChatID, got[i].ChatID)
			}
		}
		if len(got) != len(q.want) {
			t.Fatalf("Search %q %s: got %d results, want %v", q.query, q.ws, len(got), q.want)
		}
	}

	// The summary FTS table: a distinctive summary-only term must match on
	// both paths, and the per-session (trigger) and batched (rebuild)
	// paths must agree on it.
	sumIn := input("d", "/ws/a", []Turn{
		{Ordinal: 0, Role: "user", Text: "fp8 quantization recalibration notes"},
	})
	sumIn.Summary = "distilled summary about zmq realtime transport skew"
	sumIn.SummaryGenerated = true
	if err := one.Index(ctx, sumIn); err != nil {
		t.Fatalf("Index summary: %v", err)
	}
	if err := many.IndexMany(ctx, []IndexInput{sumIn}); err != nil {
		t.Fatalf("IndexMany summary: %v", err)
	}
	for _, q := range []string{"zmq realtime transport", "fp8 quantization"} {
		want, err := one.Search(ctx, q, "/ws/a", "", 8)
		if err != nil {
			t.Fatal(err)
		}
		got, err := many.Search(ctx, q, "/ws/a", "", 8)
		if err != nil {
			t.Fatal(err)
		}
		if len(want) != len(got) || len(got) == 0 {
			t.Fatalf("summary Search %q: one=%d many=%d (want >= 1)", q, len(want), len(got))
		}
	}

	// A second IndexMany replacing a session must behave like a re-Index,
	// including removing the stale terms (a stale-term hit in BOTH paths
	// would hide a rebuild leak, so the old term must return exactly 0).
	repl := input("a", "/ws/a", []Turn{
		{Ordinal: 0, Role: "user", Text: "replaced with entirely new inquiry terms"},
	})
	if err := one.Index(ctx, repl); err != nil {
		t.Fatalf("re-Index: %v", err)
	}
	if err := many.IndexMany(ctx, []IndexInput{repl}); err != nil {
		t.Fatalf("re-IndexMany: %v", err)
	}
	for _, q := range []string{"io_uring sandbox", "replaced inquiry"} {
		want, err := one.Search(ctx, q, "/ws/a", "", 8)
		if err != nil {
			t.Fatal(err)
		}
		got, err := many.Search(ctx, q, "/ws/a", "", 8)
		if err != nil {
			t.Fatal(err)
		}
		if len(want) != len(got) {
			t.Fatalf("re-Search %q: one=%d many=%d", q, len(want), len(got))
		}
	}
	if got, err := many.Search(ctx, "io_uring sandbox", "/ws/a", "", 8); err != nil {
		t.Fatal(err)
	} else if len(got) != 0 {
		t.Fatalf("replaced session still matches its stale term (rebuild leak): %+v", got)
	}

	// Post-IndexMany trigger recreation: a plain Index after the batch
	// must still fire its triggers and be searchable.
	after := input("e", "/ws/a", []Turn{
		{Ordinal: 0, Role: "user", Text: "post batch trigger proof term"},
	})
	if err := many.Index(ctx, after); err != nil {
		t.Fatalf("Index after IndexMany: %v", err)
	}
	got, err := many.Search(ctx, "trigger proof", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ChatID != "e" {
		t.Fatalf("Index after IndexMany not searchable (triggers not recreated?): %+v", got)
	}

	// A failed batch (one invalid input) must roll back whole, restore
	// the triggers, and leave prior FTS content searchable.
	bad := input("bad", "", []Turn{{Ordinal: 0, Role: "user", Text: "never indexed"}}) // empty workspace
	good := input("f", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "siblingproofterm only here"}})
	if err := many.IndexMany(ctx, []IndexInput{good, bad}); err == nil {
		t.Fatal("IndexMany with an invalid input must fail")
	}
	got, err = many.Search(ctx, "siblingproofterm", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("failed batch left its good sibling indexed (not rolled back): %+v", got)
	}
	// Triggers restored: a subsequent Index is searchable.
	afterBad := input("g", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "postfailuretriggerproof unique"}})
	if err := many.Index(ctx, afterBad); err != nil {
		t.Fatalf("Index after failed IndexMany: %v", err)
	}
	got, err = many.Search(ctx, "postfailuretriggerproof", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range got {
		if r.ChatID == "g" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Index after a failed IndexMany not searchable (triggers not restored?): %+v", got)
	}
}

func TestSearchWorkspaceIsolation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "io_uring setup details"}})); err != nil {
		t.Fatal(err)
	}
	if err := s.Index(ctx, input("s2", "/ws/b", []Turn{{Ordinal: 0, Role: "user", Text: "io_uring setup details"}})); err != nil {
		t.Fatal(err)
	}

	// Workspace A must not see workspace B's session.
	res, err := s.Search(ctx, "io_uring setup", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ChatID != "s1" {
		t.Fatalf("workspace isolation violated: %+v", res)
	}
}

func TestSearchEmptyWorkspaceFailClosed(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "some content"}})); err != nil {
		t.Fatal(err)
	}

	// Empty workspace must return nothing, never a global search.
	res, err := s.Search(ctx, "some content", "", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 0 {
		t.Fatalf("empty workspace must be fail-closed, got %d results", len(res))
	}
}

func TestIndexEmptyWorkspaceRejected(t *testing.T) {
	s := newTestStore(t)
	err := s.Index(context.Background(), input("s1", "", []Turn{{Ordinal: 0, Role: "user", Text: "x"}}))
	if err == nil {
		t.Fatal("expected error indexing with empty workspace")
	}
}

func TestCurrentSessionExcluded(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("current", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "io_uring setup"}})); err != nil {
		t.Fatal(err)
	}

	res, err := s.Search(ctx, "io_uring", "/ws/a", "current", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 0 {
		t.Fatalf("current session must be excluded, got %d results", len(res))
	}
}

func TestWholeSessionReplaceOnChange(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "old text about io_uring"}})); err != nil {
		t.Fatal(err)
	}
	// Replace the whole session; the old turn content must be gone.
	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "new text about networking"}})); err != nil {
		t.Fatal(err)
	}

	res, err := s.Search(ctx, "io_uring", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 0 {
		t.Fatalf("old content must be replaced atomically, got %d results", len(res))
	}

	res, err = s.Search(ctx, "networking", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("replacement content not found, got %d", len(res))
	}
}

func TestDeletePurges(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "io_uring setup"}})); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	res, _ := s.Search(ctx, "io_uring", "/ws/a", "", 8)
	if len(res) != 0 {
		t.Fatalf("deleted session still searchable: %+v", res)
	}
}

func TestDeleteThenReingest(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	in := input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "io_uring setup"}})
	in.Summary = "first summary"
	in.SummaryGenerated = true
	if err := s.Index(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	// Re-ingest after delete — both turn and summary FTS must work again.
	in2 := input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "io_uring setup again"}})
	in2.Summary = "second summary"
	in2.SummaryGenerated = true
	if err := s.Index(ctx, in2); err != nil {
		t.Fatal(err)
	}

	// Matching by turn text.
	res, _ := s.Search(ctx, "io_uring", "/ws/a", "", 8)
	if len(res) != 1 {
		t.Fatalf("expected 1 result after reingest, got %d", len(res))
	}
	// Matching by summary text.
	res, _ = s.Search(ctx, "second", "/ws/a", "", 8)
	if len(res) != 1 {
		t.Fatalf("expected summary match after reingest, got %d", len(res))
	}
}

func TestGetSummary(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	in := input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "hello"}})
	in.Summary = "generated summary text"
	in.SummaryGenerated = true
	if err := s.Index(ctx, in); err != nil {
		t.Fatal(err)
	}

	got, gen, err := s.GetSummary(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !gen || got != "generated summary text" {
		t.Fatalf("unexpected (summary=%q gen=%v)", got, gen)
	}

	// Unknown session returns empty, no error.
	got, gen, err = s.GetSummary(ctx, "nope")
	if err != nil {
		t.Fatalf("unknown session should not error: %v", err)
	}
	if got != "" || gen {
		t.Fatalf("unknown session should return empty: (%q, %v)", got, gen)
	}
}

func TestSearchMatchesSummary(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// Turn text does NOT contain the query; only the summary does.
	in := input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "fixed several things"}})
	in.Summary = "the io_uring sandbox allowlist was reconfigured"
	in.SummaryGenerated = true
	if err := s.Index(ctx, in); err != nil {
		t.Fatal(err)
	}

	res, err := s.Search(ctx, "sandbox allowlist", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("expected summary match, got %d results", len(res))
	}
	foundSummary := false
	for _, t2 := range res[0].Turns {
		if t2.Role == "summary" {
			foundSummary = true
		}
	}
	if !foundSummary {
		t.Fatalf("expected a synthetic summary turn, got: %+v", res[0].Turns)
	}
}

func TestListMeta(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "x"}})); err != nil {
		t.Fatal(err)
	}
	meta, err := s.ListMeta(ctx, "/ws/a")
	if err != nil {
		t.Fatal(err)
	}
	if len(meta) != 1 || meta[0].ChatID != "s1" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
}

func TestListMetaLimited_OrderAndCap(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for i, id := range []string{"oldest", "middle", "newest"} {
		in := input(id, "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: id}})
		in.Updated = base.Add(time.Duration(i) * time.Hour)
		if err := s.Index(ctx, in); err != nil {
			t.Fatalf("Index(%s): %v", id, err)
		}
	}

	// Empty workspace is fail-closed.
	if got, err := s.ListMetaLimited(ctx, "", 10); err != nil || got != nil {
		t.Fatalf("empty workspace: got (%v, %v), want (nil, nil)", got, err)
	}

	// Limit 2 returns newest-first: newest, middle.
	got, err := s.ListMetaLimited(ctx, "/ws/a", 2)
	if err != nil {
		t.Fatalf("ListMetaLimited: %v", err)
	}
	if len(got) != 2 || got[0].ChatID != "newest" || got[1].ChatID != "middle" {
		t.Fatalf("ListMetaLimited(2) = %+v, want [newest, middle]", got)
	}

	// Default ListMeta returns all 3 in newest-first order.
	all, err := s.ListMeta(ctx, "/ws/a")
	if err != nil {
		t.Fatalf("ListMeta: %v", err)
	}
	if len(all) != 3 || all[0].ChatID != "newest" || all[1].ChatID != "middle" || all[2].ChatID != "oldest" {
		t.Fatalf("ListMeta() = %+v, want [newest, middle, oldest]", all)
	}
}

func TestNonASCIIQuery(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "on a configuré le sandbox io_uring en français"}})); err != nil {
		t.Fatal(err)
	}

	res, err := s.Search(ctx, "configuré io_uring", "/ws/a", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("non-ascii search failed, got %d results", len(res))
	}
}

func TestSanitizeQueryBasic(t *testing.T) {
	cases := []struct {
		in   string
		want []string // tokens that must be present (OR-joined), any single quoted token
	}{
		{"io_uring sandbox setup", []string{"io_uring", "sandbox", "setup"}},
	}
	for _, c := range cases {
		got := sanitizeQuery(c.in)
		if got == "" {
			t.Fatalf("sanitizeQuery(%q) = empty", c.in)
		}
		for _, tok := range c.want {
			if !contains(got, "\""+tok+"\"") {
				t.Errorf("sanitizeQuery(%q) missing token %q: %s", c.in, tok, got)
			}
		}
	}
}

func TestSanitizeQuerySingleChar(t *testing.T) {
	// Single-char tokens are dropped (noise), so a query of only "a b" is empty.
	if got := sanitizeQuery("a b"); got != "" {
		t.Errorf("expected empty for single-char tokens, got %q", got)
	}
}

func TestGetTurnsRange(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	err := s.Index(ctx, input("abc", "/ws/a", []Turn{
		{Ordinal: 0, Role: "user", Text: "request 0"},
		{Ordinal: 0, Role: "assistant", Text: "answer 0"},
		{Ordinal: 1, Role: "user", Text: "request 1"},
		{Ordinal: 1, Role: "assistant", Text: "answer 1"},
		{Ordinal: 2, Role: "user", Text: "request 2"},
		{Ordinal: 2, Role: "assistant", Text: "answer 2"},
	}))
	if err != nil {
		t.Fatalf("index: %v", err)
	}

	// Single ordinal.
	turns, err := s.GetTurns(ctx, "abc", "/ws/a", 1, 1)
	if err != nil {
		t.Fatalf("get turns: %v", err)
	}
	if len(turns) != 2 || turns[0].Ordinal != 1 {
		t.Errorf("single range 1..1 should return both turns of ordinal 1; got %+v", turns)
	}

	// Open-ended (whole session).
	turns, err = s.GetTurns(ctx, "abc", "/ws/a", -1, -1)
	if err != nil {
		t.Fatalf("whole session: %v", err)
	}
	if len(turns) != 6 {
		t.Errorf("whole session should return 6 turns; got %d", len(turns))
	}
	if turns[0].Ordinal != 0 || turns[len(turns)-1].Ordinal != 2 {
		t.Errorf("deterministic order expected; got first=%d last=%d", turns[0].Ordinal, turns[len(turns)-1].Ordinal)
	}
}

func TestGetTurnsWorkspaceScoped(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "a-request"}})); err != nil {
		t.Fatal(err)
	}
	// Different workspace must not see it (indistinguishable from missing).
	turns, err := s.GetTurns(ctx, "s1", "/ws/b", -1, -1)
	if err != nil {
		t.Fatalf("wrong-workspace get: %v", err)
	}
	if len(turns) != 0 {
		t.Errorf("wrong workspace must return no turns; got %d", len(turns))
	}
	// Empty workspace is fail-closed.
	turns, err = s.GetTurns(ctx, "s1", "", -1, -1)
	if err != nil || len(turns) != 0 {
		t.Errorf("empty workspace should return nil, no error; got err=%v n=%d", err, len(turns))
	}
}

func TestGetTurnsInvalidRange(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{{Ordinal: 0, Role: "user", Text: "r"}})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetTurns(ctx, "s1", "/ws/a", 2, 1); err == nil {
		t.Error("reversed range should return an error (invalid input)")
	} else if !errors.Is(err, ErrInvalidRange) {
		t.Errorf("expected ErrInvalidRange, got %v", err)
	}
}

func TestGetTurnsOrderingMatchesInsertion(t *testing.T) {
	// GetTurns ORDER BY t.id (insertion order). Index inserts turns in the order
	// of the provided slice, so a slice with out-of-ordinal order must still
	// round-trip in insertion order.
	s := newTestStore(t)
	ctx := context.Background()
	// Deliberately non-ascending ordinals to prove the output follows insertion
	// (id) order, not ordinal sort.
	err := s.Index(ctx, input("s1", "/ws/a", []Turn{
		{Ordinal: 2, Role: "user", Text: "third"},
		{Ordinal: 0, Role: "user", Text: "first"},
		{Ordinal: 1, Role: "user", Text: "second"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	turns, err := s.GetTurns(ctx, "s1", "/ws/a", -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 3 {
		t.Fatalf("want 3 turns, got %d", len(turns))
	}
	want := []string{"third", "first", "second"}
	for i, w := range want {
		if turns[i].Text != w {
			t.Errorf("turns[%d] = %q, want %q (insertion order)", i, turns[i].Text, w)
		}
	}
}

func TestGetTurnsPartialOpenRanges(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Index(ctx, input("s1", "/ws/a", []Turn{
		{Ordinal: 0, Role: "user", Text: "req0"},
		{Ordinal: 1, Role: "user", Text: "req1"},
		{Ordinal: 2, Role: "user", Text: "req2"},
	})); err != nil {
		t.Fatal(err)
	}
	// Open upper bound.
	turns, err := s.GetTurns(ctx, "s1", "/ws/a", 1, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].Ordinal != 1 {
		t.Errorf("open upper (1,..) should return ordinals 1+ ; got %+v", turns)
	}
	// Open lower bound.
	turns, err = s.GetTurns(ctx, "s1", "/ws/a", -1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || turns[0].Ordinal != 0 {
		t.Errorf("open lower (..,1) should return ordinals 0-1 ; got %+v", turns)
	}
	// Out-of-range request returns empty (not error).
	turns, err = s.GetTurns(ctx, "s1", "/ws/a", 10, 20)
	if err != nil || len(turns) != 0 {
		t.Errorf("out-of-range ordinals should return empty, no error; got err=%v n=%d", err, len(turns))
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func TestUpdateSummary(t *testing.T) {
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "sessionhistory", "test.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	if got := st.Path(); got != dbPath {
		t.Fatalf("Path() = %q, want %q", got, dbPath)
	}

	const chatID = "chat-1"
	const workspace = "/ws/a"
	in := input(chatID, workspace, []Turn{
		{Ordinal: 0, Role: "user", Text: "initial discussion topic"},
	})
	in.SourceHash = "hash-v1"
	in.Summary = ""
	if err := st.Index(ctx, in); err != nil {
		t.Fatalf("index: %v", err)
	}

	updated, err := st.UpdateSummary(ctx, chatID, "hash-v1", "async generated summary")
	if err != nil {
		t.Fatalf("UpdateSummary: %v", err)
	}
	if !updated {
		t.Fatal("UpdateSummary with matching hash should return true")
	}

	summary, generated, err := st.GetSummary(ctx, chatID)
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if summary != "async generated summary" {
		t.Fatalf("summary = %q, want %q", summary, "async generated summary")
	}
	if !generated {
		t.Fatal("SummaryGenerated should be true after UpdateSummary")
	}

	res, err := st.Search(ctx, "async generated", workspace, "", 8)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(res) != 1 || res[0].ChatID != chatID {
		t.Fatalf("expected new summary to be findable via Search, got %+v", res)
	}

	updated, err = st.UpdateSummary(ctx, chatID, "stale-hash", "should not overwrite")
	if err != nil {
		t.Fatalf("UpdateSummary with stale hash: %v", err)
	}
	if updated {
		t.Fatal("UpdateSummary with stale hash should return false")
	}

	summary, generated, err = st.GetSummary(ctx, chatID)
	if err != nil {
		t.Fatalf("GetSummary after stale update: %v", err)
	}
	if summary != "async generated summary" || !generated {
		t.Fatalf("stale UpdateSummary changed summary: (%q, %v)", summary, generated)
	}

	for _, tc := range []struct {
		name    string
		chatID  string
		hash    string
		summary string
	}{
		{"empty chatID", "", "hash-v1", "some summary"},
		{"empty hash", chatID, "", "some summary"},
		{"empty summary", chatID, "hash-v1", ""},
		{"whitespace summary", chatID, "hash-v1", "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, err := st.UpdateSummary(ctx, tc.chatID, tc.hash, tc.summary)
			if err != nil {
				t.Fatalf("UpdateSummary: %v", err)
			}
			if updated {
				t.Fatalf("UpdateSummary with %s should return false", tc.name)
			}
		})
	}
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
