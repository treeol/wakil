package scrub

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScrubOpenAIKeyWithEarlyUnderscore(t *testing.T) {
	s := New(LevelStandard)
	got := s.Scrub("sk-proj-abc_def123456789012345")
	if got != "[REDACTED:openai_key]" {
		t.Fatalf("Scrub(sk-proj-abc_def...) = %q, want %q", got, "[REDACTED:openai_key]")
	}
}

func TestScrubOpenAIKeyAfterJSONEscape(t *testing.T) {
	s := New(LevelStandard)
	in := `\nsk-proj-abc_def123456789012345`
	want := `\n[REDACTED:openai_key]`
	if got := s.Scrub(in); got != want {
		t.Fatalf("Scrub(%q) = %q, want %q", in, got, want)
	}
}

func TestScrubOpenAIKeyDoesNotMatchWordsEndingInSk(t *testing.T) {
	s := New(LevelStandard)
	for _, in := range []string{
		"task-foo_bar_baz_qux_1234567890",
		"disk-01234567890123456789",
		"my_sk-01234567890123456789",
	} {
		if got := s.Scrub(in); got != in {
			t.Errorf("Scrub(%q) = %q, want unchanged %q", in, got, in)
		}
	}
}

func TestScrubConnStringPreservesValidJSON(t *testing.T) {
	in := map[string]string{
		"dsn":     "postgres://dbuser:s3cr3t!@db.internal:5432/app",
		"url":     "http://example.com",
		"email":   "user:pass@example.com",
		"escaped": `http://a\"b:c\"d@host`,
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	s := New(LevelStandard)
	got := s.Scrub(string(data))
	if !json.Valid([]byte(got)) {
		t.Fatalf("scrubbed output is not valid JSON: %s", got)
	}
	if want := "[REDACTED:password]"; !strings.Contains(got, want) {
		t.Fatalf("scrubbed output missing %q: %s", want, got)
	}
	if strings.Contains(got, "s3cr3t!") {
		t.Fatalf("scrubbed output still contains secret: %s", got)
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("unmarshal scrubbed JSON: %v: %s", err, got)
	}
	if out["url"] != "http://example.com" {
		t.Errorf("url = %q, want %q", out["url"], "http://example.com")
	}
	if out["email"] != "user:pass@example.com" {
		t.Errorf("email = %q, want %q", out["email"], "user:pass@example.com")
	}

	// Raw JSON (not marshalled map, whose key order is sorted): url before
	// email must not cause the email to be misread as a URL password.
	raw := `{"url":"http://example.com","email":"user:pass@example.com"}`
	if gotRaw := s.Scrub(raw); gotRaw != raw {
		t.Errorf("Scrub(%q) = %q, want unchanged %q", raw, gotRaw, raw)
	}

	// A port plus an @ in the path is not a password.
	notScrubbed := "https://example.com:8443/users/alice@corp.com"
	if got := s.Scrub(notScrubbed); got != notScrubbed {
		t.Errorf("Scrub(%q) = %q, want unchanged %q", notScrubbed, got, notScrubbed)
	}
}
