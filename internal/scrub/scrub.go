// Package scrub provides pattern-based secret detection and redaction for
// text that may contain sensitive data (API keys, tokens, passwords, private
// keys, JWTs). It is designed to run at the SQLite store write path before
// event payloads are persisted, ensuring trace data crossing tenant
// boundaries does not leak credentials.
//
// The scrubber is intentionally conservative: it prefers false negatives
// (missing a secret) over false positives (redacting legitimate code). A
// false positive in a trace destroys debugging value; a false negative is
// caught by the downstream consumer's own scrubbing if needed.
package scrub

import (
	"regexp"
	"strings"
)

// Level controls scrubbing aggressiveness.
type Level int

const (
	// LevelOff disables scrubbing entirely.
	LevelOff Level = iota
	// LevelStandard covers common high-confidence secret patterns.
	LevelStandard
	// LevelAggressive adds generic high-entropy string detection (more
	// false positives, use for high-security environments).
	LevelAggressive
)

// Pattern represents a single scrubbing rule.
type pattern struct {
	name     string
	re       *regexp.Regexp
	replace  string
	precheck func(string) bool
}

// Scrubber redacts secrets from text. Implementations must be safe for
// concurrent use.
type Scrubber interface {
	Scrub(text string) string
}

// noOpScrubber returns text unchanged.
type noOpScrubber struct{}

func (noOpScrubber) Scrub(text string) string { return text }

// NoOp returns a Scrubber that does nothing (for --scrub-level=off).
func NoOp() Scrubber { return noOpScrubber{} }

// PatternScrubber redacts known secret patterns from text.
type PatternScrubber struct {
	patterns []pattern
}

// New creates a PatternScrubber at the given level.
func New(level Level) *PatternScrubber {
	if level == LevelOff {
		return &PatternScrubber{}
	}

	ps := &PatternScrubber{}

	// Private-key patterns run first because they are the most distinctive
	// markers and least likely to be damaged by other patterns (e.g., bearer's
	// char class includes '-' which could eat PEM header delimiters).
	// Full PEM private-key blocks: header → body → footer. The (?s) flag
	// makes . match newlines so the non-greedy .*? captures the entire block.
	// [A-Z ]* (not +) matches both "RSA PRIVATE KEY" and bare "PRIVATE KEY"
	// (PKCS#8). Go's regexp (RE2) does not support backreferences, so we
	// cannot enforce BEGIN/END label matching — the non-greedy .*? stops at
	// the first END marker, which is correct for well-formed PEM.
	ps.addWithPrecheck("private_key", `(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`, "[REDACTED:private_key]", func(s string) bool { return strings.Contains(s, "-----BEGIN ") })
	// Fallback for truncated blocks (header without a matching END marker).
	// Only the header is redacted; the body may remain. This is an accepted
	// limitation consistent with the package's "prefer false negatives" policy.
	ps.addWithPrecheck("private_key_trunc", `-----BEGIN [A-Z ]*PRIVATE KEY-----`, "[REDACTED:private_key]", func(s string) bool { return strings.Contains(s, "-----BEGIN ") })

	// Standard patterns — high confidence.
	// None of b, e, a, r have non-ASCII Unicode case-fold equivalents in RE2.
	ps.addWithPrecheck("bearer", `(?i)Bearer\s+[A-Za-z0-9\-._~+/]+=*`, "[REDACTED:bearer]", func(s string) bool { return containsASCIIFold(s, "bearer") })
	// Anthropic key MUST come before openai_key — the openai pattern sk-[A-Za-z0-9-]{20,}
	// would match sk-ant-... keys first if ordered after.
	ps.addWithPrecheck("anthropic_key", `sk-ant-[A-Za-z0-9\-_]{20,}`, "[REDACTED:anthropic_key]", func(s string) bool { return strings.Contains(s, "sk-ant-") })
	ps.addWithPrecheck("openai_key", `(^|[^A-Za-z0-9_]|\\[nrtbf]|\\u[0-9a-fA-F]{4})sk-[A-Za-z0-9\-_]{20,}`, "${1}[REDACTED:openai_key]", func(s string) bool { return strings.Contains(s, "sk-") })
	ps.addWithPrecheck("github_pat", `gh[pousr]_[A-Za-z0-9]{36,}`, "[REDACTED:github_token]", func(s string) bool { return strings.Contains(s, "gh") })
	ps.addWithPrecheck("google_api", `AIza[A-Za-z0-9\-_]{35}`, "[REDACTED:google_api_key]", func(s string) bool { return strings.Contains(s, "AIza") })
	ps.addWithPrecheck("aws_access", `AKIA[A-Z0-9]{16}`, "[REDACTED:aws_access_key]", func(s string) bool { return strings.Contains(s, "AKIA") })
	// "_acce" is a pure-ASCII-fold substring of "aws_secret_access_key"
	// (omits 's' and 'k' which fold to U+017F and U+212A under RE2 (?i)).
	ps.addWithPrecheck("aws_secret", `(?i)aws_secret_access_key["'\s:=]+[A-Za-z0-9/+=]{40}`, "[REDACTED:aws_secret_key]", func(s string) bool { return containsASCIIFold(s, "_acce") })
	ps.addWithPrecheck("jwt", `eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`, "[REDACTED:jwt]", func(s string) bool { return strings.Contains(s, "eyJ") })
	ps.addWithPrecheck("connstring_pwd", `([a-z][a-z0-9+]*)://([^:\s/?#"'\\\x00-\x1f]+):([^\s@/?#"'\\\x00-\x1f]+)@`, "${1}://${2}:[REDACTED:password]@", func(s string) bool { return strings.Contains(s, "://") })
	// Common SaaS secret formats.
	ps.addWithPrecheck("slack_token", `xox[abp]-[A-Za-z0-9\-]{10,}`, "[REDACTED:slack_token]", func(s string) bool { return strings.Contains(s, "xox") })
	ps.addWithPrecheck("stripe_key", `sk_live_[A-Za-z0-9]{24,}`, "[REDACTED:stripe_key]", func(s string) bool { return strings.Contains(s, "sk_live_") })
	ps.addWithPrecheck("github_fine_pat", `github_pat_[A-Za-z0-9_]{22,}`, "[REDACTED:github_token]", func(s string) bool { return strings.Contains(s, "github_pat_") })

	if level >= LevelAggressive {
		// Generic high-entropy tokens — only when preceded by a secret-like keyword.
		// Minimum possible match length is 3 ("key") + 1 (sep) + 40 (token) = 44 bytes.
		ps.addWithPrecheck("generic_token", `(?i)(token|secret|key|password|passwd|auth|credential)["'\s:=]+[A-Za-z0-9\-_+/]{40,}={0,2}`, "[REDACTED:secret]", func(s string) bool { return len(s) >= 44 })
	}

	return ps
}

func (ps *PatternScrubber) addWithPrecheck(name, pat, replace string, precheck func(string) bool) {
	ps.patterns = append(ps.patterns, pattern{
		name:     name,
		re:       regexp.MustCompile(pat),
		replace:  replace,
		precheck: precheck,
	})
}

// containsASCIIFold reports whether s contains lowerNeedle using ASCII
// case-insensitive comparison. lowerNeedle must contain only lowercase ASCII
// letters ('a'..'z') and non-letter ASCII bytes. Callers must only use this
// when none of the letters in lowerNeedle have non-ASCII Unicode case-fold
// equivalents (such as 's' -> U+017F or 'k' -> U+212A).
func containsASCIIFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	c0 := lowerNeedle[0]
	c0Upper := c0
	if c0 >= 'a' && c0 <= 'z' {
		c0Upper = c0 - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		b := s[i]
		if b != c0 && b != c0Upper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			sb := s[i+j]
			nb := lowerNeedle[j]
			if sb == nb {
				continue
			}
			if nb >= 'a' && nb <= 'z' && sb == nb-('a'-'A') {
				continue
			}
			match = false
			break
		}
		if match {
			return true
		}
	}
	return false
}

// Scrub redacts all matching patterns from text. Patterns are applied
// sequentially; later patterns see the output of earlier ones.
func (ps *PatternScrubber) Scrub(text string) string {
	if ps == nil || len(ps.patterns) == 0 {
		return text
	}
	for _, p := range ps.patterns {
		if p.precheck != nil && !p.precheck(text) {
			continue
		}
		text = p.re.ReplaceAllString(text, p.replace)
	}
	return text
}
