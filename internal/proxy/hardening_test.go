package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClient_ConcurrentRetryAfterIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ra := r.Header.Get("X-Test-Retry-After")
		if ra == "" {
			ra = "3"
		}
		w.Header().Set("Retry-After", ra)
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":"rate limited"}`)
	}))
	defer srv.Close()

	type ctxKey struct{}
	c := &Client{
		BaseURL:         srv.URL,
		Kind:            KindOpenAI,
		ConfiguredModel: "test-model",
		HTTP:            srv.Client(),
		AuthSource: func(ctx context.Context) (string, string, error) {
			if v, ok := ctx.Value(ctxKey{}).(string); ok && v != "" {
				return "X-Test-Retry-After", v, nil
			}
			return "Authorization", "", nil
		},
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 40; i++ {
		wantStr := "3"
		want := 3 * time.Second
		if i%2 == 1 {
			wantStr = "17"
			want = 17 * time.Second
		}
		wg.Add(1)
		go func(wantStr string, want time.Duration) {
			defer wg.Done()
			ctx := context.WithValue(context.Background(), ctxKey{}, wantStr)
			_, err := c.Stream(ctx, []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
			if err == nil {
				errs <- fmt.Errorf("want error, got nil")
				return
			}
			if got := RetryAfterFromError(err); got != want {
				errs <- fmt.Errorf("RetryAfterFromError=%v want %v err=%v", got, want, err)
			}
			if !errors.Is(err, ErrBackendStream) {
				errs <- fmt.Errorf("want ErrBackendStream, got %v", err)
			}
		}(wantStr, want)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestClient_StreamAggregateCap_OpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":5}}\n\n")
		chunk := strings.Repeat("x", 100)
		for i := 0; i < 20; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", chunk)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Kind: KindOpenAI, ConfiguredModel: "m", HTTP: srv.Client(), maxStreamBytes: 512}
	_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err == nil || !errors.Is(err, ErrBackendFatal) {
		t.Fatalf("err=%v want ErrBackendFatal", err)
	}
	if got := c.LastUsage(); got.InputTok != 42 {
		t.Fatalf("LastUsage=%+v want InputTok 42 preserved", got)
	}
	if got := c.LastUsage(); got.Exact {
		t.Fatalf("LastUsage=%+v want Exact=false on mid-stream cap abort", got)
	}
}

func TestClient_StreamAggregateCap_Google(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}],\"usageMetadata\":{\"promptTokenCount\":33,\"candidatesTokenCount\":2}}\n\n")
		for i := 0; i < 20; i++ {
			fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":%q}]}}]}\n\n", strings.Repeat("y", 100))
		}
		fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Kind: KindGoogle, ConfiguredModel: "gemini-2.5-pro", HTTP: srv.Client(), maxStreamBytes: 512}
	_, err := c.Stream(context.Background(), []Message{{Role: "user", Content: strPtr("hi")}}, nil, nil, nil)
	if err == nil || !errors.Is(err, ErrBackendFatal) {
		t.Fatalf("err=%v want ErrBackendFatal", err)
	}
	if got := c.LastUsage(); got.InputTok != 33 {
		t.Fatalf("LastUsage=%+v want InputTok 33 preserved", got)
	}
	if got := c.LastUsage(); got.Exact {
		t.Fatalf("LastUsage=%+v want Exact=false on mid-stream cap abort", got)
	}
}

func TestClient_ExecAggregateCap_JSONAndSSE(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		body := `{"choices":[{"message":{"content":"` + strings.Repeat("z", 600) + `"}}]}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		}))
		defer srv.Close()
		c := &Client{HTTP: srv.Client(), maxStreamBytes: 512}
		_, err := c.Exec(context.Background(), ChatRequest{BaseURL: srv.URL + "/v1/chat/completions", Model: "m", Body: []byte(`{}`)})
		if err == nil || !errors.Is(err, ErrBackendFatal) {
			t.Fatalf("err=%v want ErrBackendFatal", err)
		}
	})
	t.Run("sse", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":1}}\n\n")
			for i := 0; i < 20; i++ {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", strings.Repeat("s", 100))
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()
		c := &Client{HTTP: srv.Client(), maxStreamBytes: 512}
		res, err := c.Exec(context.Background(), ChatRequest{BaseURL: srv.URL + "/v1/chat/completions", Model: "m", Body: []byte(`{}`)})
		if err == nil || !errors.Is(err, ErrBackendFatal) {
			t.Fatalf("err=%v want ErrBackendFatal res=%+v", err, res)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("StatusCode=%d want 200", res.StatusCode)
		}
		if res.Usage.InputTok != 11 {
			t.Fatalf("res.Usage.InputTok=%d want 11", res.Usage.InputTok)
		}
		if res.Usage.Exact {
			t.Fatalf("res.Usage=%+v want Exact=false on mid-stream cap abort", res.Usage)
		}
	})
}
