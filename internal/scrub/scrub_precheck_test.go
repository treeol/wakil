package scrub

import (
	"strings"
	"testing"
)

// scrubUnconditional applies every pattern in ps unconditionally, ignoring
// p.precheck. It is the reference implementation for precheck parity tests:
// Scrub must produce byte-for-byte identical output, proving each precheck
// is a necessary condition for its pattern to match.
func scrubUnconditional(ps *PatternScrubber, text string) string {
	if ps == nil {
		return text
	}
	for _, p := range ps.patterns {
		text = p.re.ReplaceAllString(text, p.replace)
	}
	return text
}

// precheckParityCorpus returns inputs exercising every scrub pattern, its
// precheck boundary, and common near-misses. Synthetic secrets are built at
// runtime via strings.Repeat so no literal credential-shaped string sits in
// source.
func precheckParityCorpus() []struct{ name, input string } {
	// repeatTo builds a token of exactly n bytes by repeating unit.
	repeatTo := func(unit string, n int) string {
		if n == 0 {
			return ""
		}
		reps := n/len(unit) + 1
		return strings.Repeat(unit, reps)[:n]
	}

	// Synthetic secrets, each at (or just below) its pattern's threshold.
	openAIKey := "sk-" + repeatTo("hI8jK2lm", 48)
	openAIProjKey := "sk-proj-" + repeatTo("aB3dEf7-", 32)
	anthropicKey := "sk-ant-" + repeatTo("cD4efG7h", 48)
	githubPAT := "ghp_" + repeatTo("Ab1C", 36)
	githubPATOAuth := "gho_" + repeatTo("xY9z", 40)
	githubFinePAT := "github_pat_" + repeatTo("Ab1_", 82)
	googleAPIKey := "AIza" + repeatTo("aB1-_", 35)
	awsAccessKey := "AKIA" + repeatTo("AB12", 16)
	awsSecretValue := repeatTo("aB3+/xY9", 40)
	awsSecret := "aws_secret_access_key=" + awsSecretValue
	slackToken := "xoxb-" + repeatTo("a1-B2", 24)
	stripeKey := "sk_live_" + repeatTo("aB12", 24)
	jwt := "eyJ" + repeatTo("aB1iOiJI", 32) + ".eyJ" + repeatTo("cD2sInV", 32) + "." + repeatTo("eF3kPq", 32)
	connString := "postgres://user:" + repeatTo("pA9sW0rd", 8) + "@host/db"
	bearer := "Bearer " + repeatTo("aB3-_xY9", 32)
	genericSecret := "secret=" + repeatTo("aB3+/xY9-_", 50)
	genericPassword := "password=" + repeatTo("Qw7Er9Ty", 48)
	genericToken := "token: " + repeatTo("Zx4Cv8Bn", 45)
	pemBody := repeatTo("MIIEowIBAAKCAQEA0Z3FSq0123456789abcd\n", 128)
	pemFull := "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "-----END RSA PRIVATE KEY-----"
	pemTruncated := "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody
	pemPKCS8 := "-----BEGIN PRIVATE KEY-----\n" + pemBody + "-----END PRIVATE KEY-----"

	cleanGo := "package main\n\n" +
		"import \"fmt\"\n\n" +
		"func main() {\n" +
		"\tfmt.Println(\"hello, world\")\n" +
		"\tfor i := 0; i < 10; i++ {\n" +
		"\t\tfmt.Printf(\"%d\\n\", i)\n" +
		"\t}\n" +
		"}\n"

	multiSecret := "Authorization: " + bearer + "\n" +
		"openai=" + openAIKey + " anthropic=" + anthropicKey + "\n" +
		"github=" + githubPAT + " fine=" + githubFinePAT + "\n" +
		"google=" + googleAPIKey + " aws=" + awsAccessKey + " aws_secret=" + awsSecret + "\n" +
		"jwt=" + jwt + " slack=" + slackToken + " stripe=" + stripeKey + "\n" +
		"db=" + connString + "\n" + pemFull + "\n" +
		"generic " + genericSecret + " " + genericPassword

	return []struct{ name, input string }{
		// Empty and short strings.
		{name: "empty", input: ""},
		{name: "single_char", input: "a"},
		{name: "two_chars", input: "ab"},
		{name: "short_word", input: "hello"},
		{name: "short_with_newline", input: "hi\n"},
		{name: "short_with_space", input: "a b"},

		// Clean text that must pass through untouched either way.
		{name: "clean_go_code", input: cleanGo},
		{name: "clean_go_one_liner", input: `func add(a, b int) int { return a + b }`},
		{name: "clean_prose", input: "The quick brown fox jumps over the lazy dog."},
		{name: "clean_url_no_password", input: "https://example.com:8443/users/alice@corp.com"},
		{name: "clean_email_like", input: "user:pass@example.com"},
		{name: "clean_public_key_pem", input: "-----BEGIN PUBLIC KEY-----\nMIIBIjANB\n-----END PUBLIC KEY-----"},
		{name: "clean_certificate_pem", input: "-----BEGIN CERTIFICATE-----\nMIIDxyz\n-----END CERTIFICATE-----"},
		{name: "clean_words_ending_sk", input: "task-foo_bar_baz_qux_1234567890 disk-01234567890123456789"},

		// Partial tokens: precheck fragments without a full match.
		{name: "partial_sk_dash", input: "sk-"},
		{name: "partial_aiza", input: "AIza"},
		{name: "partial_akia", input: "AKIA"},
		{name: "partial_bearer", input: "Bearer"},
		{name: "partial_bearer_lower", input: "bearer"},
		{name: "partial_begin", input: "-----BEGIN "},
		{name: "partial_gh", input: "gh"},
		{name: "partial_eyj", input: "eyJ"},
		{name: "partial_xox", input: "xox"},
		{name: "partial_sk_live", input: "sk_live_"},
		{name: "partial_github_pat", input: "github_pat_"},
		{name: "partial_sk_ant", input: "sk-ant-"},
		{name: "partial_scheme", input: "://"},
		{name: "partial_aws_secret_name", input: "aws_secret_access_key"},
		{name: "partial_aws_secret_short_value", input: "aws_secret_access_key=" + repeatTo("aB3", 39)},

		// Just-below-threshold versions of the full secrets.
		{name: "openai_below_threshold", input: "sk-" + repeatTo("aB1", 19)},
		{name: "anthropic_below_threshold", input: "sk-ant-" + repeatTo("aB1", 19)},
		{name: "github_pat_below_threshold", input: "ghp_" + repeatTo("A", 35)},
		{name: "github_fine_pat_below_threshold", input: "github_pat_" + repeatTo("A", 21)},
		{name: "google_below_threshold", input: "AIza" + repeatTo("A", 34)},
		{name: "aws_access_below_threshold", input: "AKIA" + repeatTo("A", 15)},
		{name: "stripe_below_threshold", input: "sk_live_" + repeatTo("aB1", 23)},
		{name: "slack_below_threshold", input: "xoxb-" + repeatTo("a1", 9)},
		{name: "jwt_missing_signature", input: "eyJ" + repeatTo("aB1", 16) + ".eyJ" + repeatTo("cD2", 16)},
		{name: "generic_below_threshold", input: "secret=" + repeatTo("aB3", 39)},
		{name: "connstring_no_password", input: "postgres://user@host/db"},
		{name: "connstring_no_userinfo", input: "postgres://host/db"},

		// Mixed case.
		{name: "mixed_case_bearer", input: "BeArEr token12345"},
		{name: "upper_case_bearer", input: "BEARER " + repeatTo("aB3", 16)},
		{name: "lower_case_bearer", input: "bearer " + repeatTo("aB3", 16)},
		{name: "aws_secret_upper_name", input: "AWS_SECRET_ACCESS_KEY=" + awsSecretValue},
		{name: "aws_secret_mixed_name", input: "Aws_Secret_Access_Key: " + awsSecretValue},
		{name: "generic_upper_keyword", input: "PASSWORD=" + repeatTo("Qw7E", 48)},
		{name: "generic_mixed_keyword", input: "SeCrEt=" + repeatTo("aB3", 48)},

		// Unicode case-folding edge cases. RE2 (?i) folds 's' with U+017F
		// (ſ) and 'k' with U+212A (K); the ASCII-fold prechecks must not
		// gate those matches out (aws_secret uses the "_acce" substring,
		// generic_token relies on the byte-length floor).
		{name: "unicode_aws_secret", input: "aws_ſecret_acceſs_Key=" + repeatTo("aB3+/xY9", 40)},
		{name: "unicode_generic_secret", input: "ſecret=" + repeatTo("aB3+/xY9", 40)},
		{name: "unicode_generic_key", input: "Key=" + repeatTo("aB3+/xY9", 40)},
		{name: "unicode_generic_token_folded", input: "TOKEN=" + repeatTo("aB3", 48)},

		// JSON escapes.
		{name: "json_escape_newline_openai_proj", input: `\n` + openAIProjKey},
		{name: "json_escape_unicode_space_openai", input: `\u0020` + openAIKey},
		{name: "json_escape_tab_openai", input: `\t` + openAIKey},
		{name: "json_escaped_multi", input: `{"key":"` + openAIKey + `","n":"\n` + openAIProjKey + `"}`},
		{name: "json_escaped_pem", input: `{"key":"-----BEGIN RSA PRIVATE KEY-----\n` + pemBody + `\n-----END RSA PRIVATE KEY-----"}`},

		// PEM blocks, full and truncated.
		{name: "pem_full_rsa", input: pemFull},
		{name: "pem_full_pkcs8", input: pemPKCS8},
		{name: "pem_truncated_header_only", input: "-----BEGIN RSA PRIVATE KEY-----"},
		{name: "pem_truncated_no_end", input: pemTruncated},
		{name: "pem_truncated_partial_end", input: pemTruncated + "-----END RSA PRIVATE KEY----"},

		// Full secrets, one per pattern.
		{name: "bearer_token", input: "Authorization: " + bearer},
		{name: "openai_key", input: "api_key=" + openAIKey},
		{name: "openai_proj_key", input: "api_key=" + openAIProjKey},
		{name: "anthropic_key", input: "key: " + anthropicKey},
		{name: "github_pat_classic", input: "token: " + githubPAT},
		{name: "github_pat_oauth", input: "token: " + githubPATOAuth},
		{name: "github_pat_fine_grained", input: "token: " + githubFinePAT},
		{name: "google_api_key", input: "key=" + googleAPIKey},
		{name: "aws_access_key", input: "aws_access_key_id=" + awsAccessKey},
		{name: "aws_secret_key", input: awsSecret},
		{name: "jwt", input: "Authorization: " + jwt},
		{name: "connstring_password", input: connString},
		{name: "connstring_other_scheme", input: "mysql://admin:" + repeatTo("s3cRet99", 8) + "@db.internal:3306/app"},
		{name: "slack_token", input: "token: " + slackToken},
		{name: "stripe_key", input: "key: " + stripeKey},
		{name: "generic_secret", input: genericSecret},
		{name: "generic_password", input: genericPassword},
		{name: "generic_token", input: genericToken},
		{name: "generic_urlsafe", input: "secret=" + repeatTo("A-B_C", 10)},

		// Several secrets in one payload: earlier redactions must not
		// change later patterns' precheck outcomes vs unconditional runs.
		{name: "multi_secret_payload", input: multiSecret},
		{name: "multi_secret_same_line", input: openAIKey + " " + awsAccessKey + " " + googleAPIKey + " " + stripeKey},
		{name: "secret_adjacent_to_clean_code", input: cleanGo + "\n// config\nvar apiKey = \"" + openAIKey + "\"\n" + cleanGo},
	}
}

// levelName names a Level for subtest titles.
func levelName(level Level) string {
	switch level {
	case LevelStandard:
		return "LevelStandard"
	case LevelAggressive:
		return "LevelAggressive"
	default:
		return "LevelOff"
	}
}

// TestPatternScrubberPrecheckParity asserts that PatternScrubber.Scrub
// (precheck-gated) is byte-for-byte identical to applying every pattern
// unconditionally, at both LevelStandard and LevelAggressive. Any mismatch
// means a precheck incorrectly suppressed (or enabled) a real regex match.
func TestPatternScrubberPrecheckParity(t *testing.T) {
	corpus := precheckParityCorpus()
	for _, level := range []Level{LevelStandard, LevelAggressive} {
		ps := New(level)
		for _, tc := range corpus {
			t.Run(levelName(level)+"/"+tc.name, func(t *testing.T) {
				got := ps.Scrub(tc.input)
				want := scrubUnconditional(ps, tc.input)
				if got != want {
					t.Fatalf("precheck parity mismatch at %s for input %q:\nScrub:             %q\nunconditional:     %q", levelName(level), tc.input, got, want)
				}
			})
		}
	}
}

// FuzzPatternScrubberPrecheckParity seeds the fuzzer with the parity corpus
// and asserts Scrub == scrubUnconditional for seeds and generated inputs at
// both levels. Run with `go test -fuzz` for deeper exploration; the corpus
// also runs as part of the ordinary test suite via seed execution.
func FuzzPatternScrubberPrecheckParity(f *testing.F) {
	for _, tc := range precheckParityCorpus() {
		f.Add(tc.input)
	}
	standard := New(LevelStandard)
	aggressive := New(LevelAggressive)
	f.Fuzz(func(t *testing.T, in string) {
		for _, ps := range []*PatternScrubber{standard, aggressive} {
			got := ps.Scrub(in)
			want := scrubUnconditional(ps, in)
			if got != want {
				t.Fatalf("precheck parity mismatch for input %q (%d patterns):\nScrub:             %q\nunconditional:     %q", in, len(ps.patterns), got, want)
			}
		}
	})
}
