package wiring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Capture baseline: WAKIL_CAPTURE_WRITER_V0827_GOLDENS=1 go test ./internal/wiring/ -run TestWriterV0827Goldens
func TestWriterV0827Goldens(t *testing.T) {
	for i, bg := range []bool{false, true} {
		name := []string{"foreground", "background"}[i]
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("before\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var captured []string
			var completion string
			writerStep, mainStep := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req capturedReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				var frames []string
				switch req.Model {
				case "writer-model":
					writerStep++
					if writerStep == 1 {
						frames = toolCallFrames("w1", "write_file", `{"path":"a.txt","content":"after\n"}`)
					} else {
						frames = []string{contentChunk("writer done")}
					}
				default:
					mainStep++
					for _, msg := range req.Messages {
						if msg.Content != nil && strings.HasPrefix(*msg.Content, "## Async task results (delivered by Wakil") {
							completion = *msg.Content
						}
					}
					switch mainStep {
					case 1:
						args := `{"spec":"overwrite a.txt","files":["a.txt"]}`
						if bg {
							args = `{"spec":"overwrite a.txt","files":["a.txt"],"background":true}`
						}
						frames = toolCallFrames("m1", "write", args)
					case 2:
						captured = append(captured, lastToolResultText(req))
						if bg {
							frames = toolCallFrames("m2", "wait_for_completion", `{}`)
						} else {
							frames = []string{contentChunk("done")}
						}
					default:
						frames = []string{contentChunk("done")}
					}
				}
				sseWriteFrames(w, frames, 10, 20, 0, 0.01)
			}))
			defer srv.Close()
			app := newRealHeadlessWriterApp(t, srv.URL, dir, "writer-model")
			app.Exec = privateWriterTestHost{app.Exec}
			var out strings.Builder
			if code := RunHeadlessApp(context.Background(), app, "overwrite a.txt", false, HeadlessOptions{Auto: true}, &out); code != ExitOK {
				t.Fatalf("exit %d:\n%s", code, out.String())
			}
			b, err := os.ReadFile(filepath.Join(dir, "a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			got, err := json.Marshal([]any{captured, completion, string(b)})
			mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", "writer_v0827_"+name+".golden")
			if os.Getenv("WAKIL_CAPTURE_WRITER_V0827_GOLDENS") == "1" {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Errorf("golden mismatch\n got: %s\nwant: %s", got, want)
			}
		})
	}
}
