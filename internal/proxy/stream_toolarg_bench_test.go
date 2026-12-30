package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// benchSSETransport is an in-memory http.RoundTripper that returns a fresh
// copy of a fixed SSE payload on every round trip, so benchmarks exercise
// the real client streaming parser without a network server.
type benchSSETransport struct {
	payload []byte
}

func (t benchSSETransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": {"text/event-stream"}},
		Body:          io.NopCloser(bytes.NewReader(t.payload)),
		ContentLength: int64(len(t.payload)),
	}, nil
}

// benchChatResultSink and benchMessageSink keep benchmark results reachable
// so the compiler cannot elide the calls under measurement.
var (
	benchChatResultSink ChatResult
	benchMessageSink    Message
)

// buildBenchSSEStream constructs the synthetic OpenAI SSE stream used by the
// stream tool-arg benchmarks: a single write_file tool call whose JSON
// arguments total ~96 KiB, split into ~64-byte fragments across ~1500
// data: events, terminated by data: [DONE].
//
// It returns the full SSE payload and the expected total argument length
// (the concatenation of every fragment, which is how the client assembles
// Function.Arguments).
func buildBenchSSEStream() ([]byte, int, error) {
	// Arguments are a JSON object for write_file: a path plus a large content
	// string. The content is realistic Go source repeated to reach ~96 KiB
	// of arguments in total.
	argsBuf := &bytes.Buffer{}
	argsBuf.WriteString(`{"path":"internal/example/generated.go","content":`)
	content := benchArgSource(96 << 10)
	contentJSON, err := json.Marshal(content)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal bench argument content: %w", err)
	}
	argsBuf.Write(contentJSON)
	argsBuf.WriteString(`}`)
	args := argsBuf.String()

	// Split the argument JSON into ~64-byte fragments, one per SSE event.
	const fragmentSize = 64
	var fragments []string
	for i := 0; i < len(args); i += fragmentSize {
		end := min(i+fragmentSize, len(args))
		fragments = append(fragments, args[i:end])
	}

	var buf bytes.Buffer
	for i, frag := range fragments {
		chunk := benchSSEChunk(frag, i == 0)
		raw, err := json.Marshal(chunk)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal bench SSE chunk %d: %w", i, err)
		}
		fmt.Fprintf(&buf, "data: %s\n\n", raw)
	}
	buf.WriteString("data: [DONE]\n\n")
	return buf.Bytes(), len(args), nil
}

// benchSSEToolCallChunk is the wire shape of one synthetic SSE chunk: a
// chat.completion.chunk carrying a single tool-call delta.
type benchSSEToolCallChunk struct {
	ID      string           `json:"id"`
	Object  string           `json:"object"`
	Model   string           `json:"model"`
	Choices []benchSSEChoice `json:"choices"`
}

type benchSSEChoice struct {
	Index int           `json:"index"`
	Delta benchSSEDelta `json:"delta"`
}

type benchSSEDelta struct {
	ToolCalls []benchSSEToolCallDelta `json:"tool_calls"`
}

type benchSSEToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// benchSSEChunk builds one SSE chunk carrying the argument fragment frag.
// When first is true the chunk also carries the tool call id, type, and
// function name, matching how providers stream a tool call: those fields
// travel only in the first chunk per index.
func benchSSEChunk(frag string, first bool) benchSSEToolCallChunk {
	toolCall := benchSSEToolCallDelta{}
	toolCall.Function.Arguments = frag
	if first {
		toolCall.ID = "call_bench_write_file"
		toolCall.Type = "function"
		toolCall.Function.Name = "write_file"
	}
	choice := benchSSEChoice{}
	choice.Delta.ToolCalls = []benchSSEToolCallDelta{toolCall}
	return benchSSEToolCallChunk{
		ID:      "chatcmpl-bench",
		Object:  "chat.completion.chunk",
		Model:   "bench-model",
		Choices: []benchSSEChoice{choice},
	}
}

// verifyBenchToolCalls checks that toolCalls holds exactly one call whose
// assembled arguments have the expected length.
func verifyBenchToolCalls(b *testing.B, what string, toolCalls []ToolCall, expectedLen int) {
	b.Helper()
	if len(toolCalls) != 1 {
		b.Fatalf("%s: len(ToolCalls) = %d, want 1", what, len(toolCalls))
	}
	if got := len(toolCalls[0].Function.Arguments); got != expectedLen {
		b.Fatalf("%s: len(Arguments) = %d, want %d", what, got, expectedLen)
	}
}

// benchArgSource returns Go-source-like text of at least size bytes, used as
// the write_file content argument in the synthetic SSE stream. Its JSON
// escaping (newlines and quotes) is part of what the parser benchmarks pay for.
func benchArgSource(size int) string {
	const chunk = `package example

import (
	"context"
	"fmt"
	"time"
)

// Handle processes one unit of work, retrying transient failures a bounded
// number of times before reporting the final error to the caller.
func Handle(ctx context.Context, id string, attempt int) error {
	start := time.Now()
	for attempt <= 3 {
		if err := step(ctx, id, attempt); err != nil {
			fmt.Printf("attempt %d for %s failed after %s: %v\n", attempt, id, time.Since(start), err)
			attempt++
			continue
		}
		fmt.Printf("job %s finished on attempt %d in %s\n", id, attempt, time.Since(start))
		return nil
	}
	return fmt.Errorf("job %s failed after %d attempts", id, attempt)
}

func step(ctx context.Context, id string, attempt int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return process(ctx, id, attempt)
	}
}

func process(ctx context.Context, id string, attempt int) error {
	_ = ctx
	_ = attempt
	return nil
}

`
	var b strings.Builder
	for b.Len() < size {
		b.WriteString(chunk)
	}
	return b.String()
}

// BenchmarkStreamToolArgs_ParseSSEStream benchmarks the SSE parsing path in
// Client.sendOnce (via Client.Exec) over a ~96 KiB write_file tool call
// streamed as ~1500 small argument fragments. There is no standalone
// parseSSEStream helper in this package; Exec/sendOnce is the production
// SSE parser, so it is the code under measurement.
func BenchmarkStreamToolArgs_ParseSSEStream(b *testing.B) {
	payload, expectedLen, err := buildBenchSSEStream()
	if err != nil {
		b.Fatal(err)
	}
	client := &Client{HTTP: &http.Client{Transport: benchSSETransport{payload: payload}}}
	req := ChatRequest{
		BaseURL: "http://bench.invalid/v1/chat/completions",
		Model:   "bench-model",
		Body:    []byte(`{"model":"bench-model","stream":true}`),
	}
	ctx := context.Background()

	// Verify the assembled result once before timing.
	res, err := client.Exec(ctx, req)
	if err != nil {
		b.Fatalf("Exec verification: %v", err)
	}
	verifyBenchToolCalls(b, "Exec verification", res.ToolCalls, expectedLen)
	benchChatResultSink = res

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		res, err := client.Exec(ctx, req)
		if err != nil {
			b.Fatalf("Exec iteration %d: %v", i, err)
		}
		verifyBenchToolCalls(b, fmt.Sprintf("Exec iteration %d", i), res.ToolCalls, expectedLen)
		benchChatResultSink = res
	}
}

// BenchmarkStreamToolArgs_ChatStream benchmarks Client.Stream (the chat
// streaming entry point) over the same synthetic SSE payload, driven through
// the same in-memory transport.
func BenchmarkStreamToolArgs_ChatStream(b *testing.B) {
	payload, expectedLen, err := buildBenchSSEStream()
	if err != nil {
		b.Fatal(err)
	}
	client := &Client{
		BaseURL: "http://bench.invalid",
		Kind:    KindOpenAI,
		Model:   "bench-model",
		HTTP:    &http.Client{Transport: benchSSETransport{payload: payload}},
	}
	userContent := "write the file"
	messages := []Message{{Role: "user", Content: &userContent}}
	ctx := context.Background()

	// Verify the assembled result once before timing.
	msg, err := client.Stream(ctx, messages, nil, nil, nil)
	if err != nil {
		b.Fatalf("Stream verification: %v", err)
	}
	verifyBenchToolCalls(b, "Stream verification", msg.ToolCalls, expectedLen)
	benchMessageSink = msg

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		msg, err := client.Stream(ctx, messages, nil, nil, nil)
		if err != nil {
			b.Fatalf("Stream iteration %d: %v", i, err)
		}
		verifyBenchToolCalls(b, fmt.Sprintf("Stream iteration %d", i), msg.ToolCalls, expectedLen)
		benchMessageSink = msg
	}
}
