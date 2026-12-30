package scrub

import (
	"fmt"
	"strings"
	"testing"
)

// benchSinkString is assigned every scrub result so benchmarked calls
// cannot be elided as dead code.
var benchSinkString string

// cleanBenchChunk is a realistic Go source / diff fragment with no secret
// shaped substrings: no credential schemes, schemes with passwords, key
// prefixes, or token-like prefixes the standard patterns look for.
const cleanBenchChunk = `diff --git a/internal/worker/run.go b/internal/worker/run.go
--- a/internal/worker/run.go
+++ b/internal/worker/run.go
@@ -42,7 +42,7 @@ func runJob(ctx context.Context, job Job) error {
 	logger := log.With("job", job.ID, "attempt", job.Attempts)
-	if err := validate(job); err != nil {
+	if err := validate(job, job.Limits); err != nil {
 		return fmt.Errorf("validate job %s: %w", job.ID, err)
 	}
 	for _, step := range job.Steps {
@@ -58,6 +58,10 @@ func runJob(ctx context.Context, job Job) error {
 		logger.Info("step finished", "step", step.Name, "elapsed", step.Elapsed)
 	}
+	if job.Notify {
+		notifyTeam(job.ID, job.Owner)
+}
 	return nil
 }

package worker

import (
	"context"
	"fmt"
	"time"
)

type Limits struct {
	MaxSteps    int
	StepTimeout time.Duration
}

type Job struct {
	ID       string
	Owner    string
	Attempts int
	Notify   bool
	Limits   Limits
	Steps    []Step
}

type Step struct {
	Name    string
	Elapsed time.Duration
}

func validate(job Job, limits Limits) error {
	if job.ID == "" {
		return fmt.Errorf("job id is required")
	}
	if len(job.Steps) > limits.MaxSteps {
		return fmt.Errorf("job %s has %d steps, limit is %d", job.ID, len(job.Steps), limits.MaxSteps)
	}
	for _, step := range job.Steps {
		if step.Name == "" {
			return fmt.Errorf("job %s has a step without a name", job.ID)
		}
	}
	return nil
}

func notifyTeam(jobID string, owner string) {
	fmt.Printf("job %s finished, owner %s notified at %s\n", jobID, owner, time.Now().Format(time.RFC3339))
}
`

// cleanBenchPayload repeats chunk (prefixed with a varying line-number
// comment so successive copies are not byte identical) up to exactly size
// bytes.
func cleanBenchPayload(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "// section %d\n", i)
		b.WriteString(cleanBenchChunk)
	}
	return b.String()[:size]
}

// mixedBenchPayload is a clean payload of exactly size bytes with synthetic
// secrets spliced in at spread-out offsets. Secrets are built at runtime so
// no literal credential shaped string sits in source.
func mixedBenchPayload(size int) string {
	secrets := []string{
		"Authorization: Bearer " + strings.Repeat("aB3-_xY9", 6) + "\n",
		"anthropicKey := \"" + "sk-ant-" + strings.Repeat("cD4-efG7", 6) + "\"\n",
		"openAIKey := \"" + "sk-" + strings.Repeat("hI8jK2lm", 6) + "\"\n",
		"databaseURL := \"postgres://app:" + strings.Repeat("pA9s", 4) + "@db.internal.example:5432/appdb\"\n",
		"-----BEGIN RSA PRIVATE KEY-----\n" +
			strings.Repeat("MIIEowIBAAKCAQEA0Z3FSqExampleBase64Line0123456789abcd\n", 3) +
			"-----END RSA PRIVATE KEY-----\n",
	}

	payload := []byte(cleanBenchPayload(size))
	// Splice each secret in at an even stride, overwriting clean bytes of
	// the same length so the total size stays exactly size.
	stride := size / (len(secrets) + 1)
	for i, secret := range secrets {
		off := (i + 1) * stride
		if off+len(secret) > len(payload) {
			break
		}
		copy(payload[off:], secret)
	}
	return string(payload)
}

// BenchmarkPatternScrubber_Clean64KiB benchmarks PatternScrubber at
// LevelStandard over a 64 KiB clean Go source / diff payload.
func BenchmarkPatternScrubber_Clean64KiB(b *testing.B) {
	payload := cleanBenchPayload(64 << 10)
	scrubber := New(LevelStandard)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchSinkString = scrubber.Scrub(payload)
	}
}

// BenchmarkPatternScrubber_Clean512KiB benchmarks PatternScrubber at
// LevelStandard over a 512 KiB clean payload.
func BenchmarkPatternScrubber_Clean512KiB(b *testing.B) {
	payload := cleanBenchPayload(512 << 10)
	scrubber := New(LevelStandard)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchSinkString = scrubber.Scrub(payload)
	}
}

// BenchmarkPatternScrubber_MixedSecrets64KiB benchmarks PatternScrubber at
// LevelStandard over a 64 KiB payload mixing clean text with synthetic
// secrets (Bearer token, Anthropic and OpenAI keys, a credentialed database
// URL, and a PEM private key block).
func BenchmarkPatternScrubber_MixedSecrets64KiB(b *testing.B) {
	payload := mixedBenchPayload(64 << 10)
	scrubber := New(LevelStandard)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchSinkString = scrubber.Scrub(payload)
	}
}
