package auth

import (
	"regexp"
	"testing"
)

// rfc7636Unreserved matches the RFC 7636 Section 4.1 unreserved character
// set: ALPHA / DIGIT / "-" / "." / "_" / "~".
var rfc7636Unreserved = regexp.MustCompile(`^[A-Za-z0-9\-._~]+$`)

// base64URLChars matches the unpadded URL-safe base64 alphabet used by
// base64.RawURLEncoding: ALPHA / DIGIT / "-" / "_".
var base64URLChars = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func TestPKCE_RFC7636AppendixBVector(t *testing.T) {
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	const wantChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"

	if got := CodeChallengeS256(verifier); got != wantChallenge {
		t.Errorf("CodeChallengeS256(%q) = %q, want %q (RFC 7636 Appendix B)", verifier, got, wantChallenge)
	}
}

func TestNewCodeVerifier(t *testing.T) {
	const n = 100
	seen := make(map[string]struct{}, n)
	for i := range n {
		verifier, err := NewCodeVerifier()
		if err != nil {
			t.Fatalf("NewCodeVerifier() #%d: %v", i, err)
		}
		if len(verifier) < 43 || len(verifier) > 128 {
			t.Errorf("verifier #%d = %q: length %d, want between 43 and 128", i, verifier, len(verifier))
		}
		if !rfc7636Unreserved.MatchString(verifier) {
			t.Errorf("verifier #%d = %q: contains character outside RFC 7636 unreserved set", i, verifier)
		}
		if _, dup := seen[verifier]; dup {
			t.Errorf("verifier #%d = %q: duplicate verifier", i, verifier)
		}
		seen[verifier] = struct{}{}
	}
}

func TestNewState(t *testing.T) {
	const n = 100
	seen := make(map[string]struct{}, n)
	for i := range n {
		state, err := NewState()
		if err != nil {
			t.Fatalf("NewState() #%d: %v", i, err)
		}
		if len(state) != 43 {
			t.Errorf("state #%d = %q: length %d, want 43", i, state, len(state))
		}
		if !base64URLChars.MatchString(state) {
			t.Errorf("state #%d = %q: contains character outside URL-safe base64 alphabet", i, state)
		}
		if _, dup := seen[state]; dup {
			t.Errorf("state #%d = %q: duplicate state", i, state)
		}
		seen[state] = struct{}{}
	}
}
