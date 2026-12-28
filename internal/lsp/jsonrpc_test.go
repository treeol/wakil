package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockServer simulates a JSON-RPC server. It provides a clientConn (the
// client's view: reads from server, writes to server) and records received
// requests.
type mockServer struct {
	mu           sync.Mutex
	received     []rpcRequest
	handlers     map[string]func(params json.RawMessage) (result any, err *rpcError)
	clientW      io.WriteCloser // client writes to server's stdin
	clientR      io.ReadCloser  // client reads server's stdout
	serverStdout io.WriteCloser // for injecting server→client messages
	writeMu      sync.Mutex     // serializes framed writes to serverStdout
}

// writeServerMessage writes a framed JSON-RPC message to the client's read
// pipe. Both the mock goroutine and injectServerMessage use this so header+body
// are never interleaved across concurrent writers.
func (s *mockServer) writeServerMessage(data []byte) error {
	header := "Content-Length: " + strconv.Itoa(len(data)) + "\r\n\r\n"
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.serverStdout.Write([]byte(header)); err != nil {
		return err
	}
	_, err := s.serverStdout.Write(data)
	return err
}

func newMockServer(t *testing.T, handlers map[string]func(json.RawMessage) (any, *rpcError)) *mockServer {
	t.Helper()
	// Two pipes: client→server (stdin) and server→client (stdout).
	// io.Pipe() returns (*PipeReader, *PipeWriter): reader reads, writer writes.
	stdinR, stdinW := io.Pipe()   // client writes to stdinW, server reads from stdinR
	stdoutR, stdoutW := io.Pipe() // server writes to stdoutW, client reads from stdoutR

	s := &mockServer{
		handlers:     handlers,
		clientW:      stdinW,  // client writes to server's stdin
		clientR:      stdoutR, // client reads server's stdout
		serverStdout: stdoutW, // for injecting server→client messages
	}

	go func() {
		defer stdinR.Close()
		defer stdoutW.Close()
		r := bufio.NewReader(stdinR)
		for {
			msg, err := readMessage(r)
			if err != nil {
				return
			}
			var req rpcRequest
			if err := json.Unmarshal(msg, &req); err != nil {
				continue
			}
			// Skip responses (empty Method) — the mock only handles requests.
			if req.Method == "" {
				continue
			}

			s.mu.Lock()
			s.received = append(s.received, req)
			s.mu.Unlock()

			if req.ID != nil {
				var result any
				var rpcErr *rpcError
				if h, ok := s.handlers[req.Method]; ok {
					result, rpcErr = h(req.Params)
				} else {
					rpcErr = &rpcError{Code: -32601, Message: "method not found"}
				}
				resp := struct {
					JSONRPC string    `json:"jsonrpc"`
					ID      int64     `json:"id"`
					Result  any       `json:"result,omitempty"`
					Error   *rpcError `json:"error,omitempty"`
				}{
					JSONRPC: "2.0",
					ID:      *req.ID,
					Result:  result,
					Error:   rpcErr,
				}
				data, _ := json.Marshal(resp)
				s.writeServerMessage(data)
			}
		}
	}()

	return s
}

// injectServerMessage writes a raw framed message to the client's stdout pipe.
// Used to simulate server→client notifications/requests.
func (s *mockServer) injectServerMessage(data []byte) error {
	return s.writeServerMessage(data)
}

func TestRPCConn_CallAndNotify(t *testing.T) {
	handlers := map[string]func(json.RawMessage) (any, *rpcError){
		"test/call": func(params json.RawMessage) (any, *rpcError) {
			var p struct {
				Name string `json:"name"`
			}
			json.Unmarshal(params, &p)
			return map[string]string{"greeting": "hello " + p.Name}, nil
		},
		"test/error": func(params json.RawMessage) (any, *rpcError) {
			return nil, &rpcError{Code: -32603, Message: "boom"}
		},
	}
	srv := newMockServer(t, handlers)

	conn := newRPCConn(srv.clientW, srv.clientR, nil)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Test call
	result, err := conn.call(ctx, "test/call", map[string]string{"name": "world"})
	if err != nil {
		t.Fatalf("call failed: %v", err)
	}
	var resp struct {
		Greeting string `json:"greeting"`
	}
	if err := json.Unmarshal(result, &resp); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if resp.Greeting != "hello world" {
		t.Errorf("greeting = %q, want %q", resp.Greeting, "hello world")
	}

	// Test error
	_, err = conn.call(ctx, "test/error", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var re *rpcError
	if !errors.As(err, &re) || re.Code != -32603 {
		t.Errorf("error = %v, want code -32603", err)
	}

	// Test notification
	if err := conn.notify("test/notify", map[string]string{"data": "x"}); err != nil {
		t.Fatalf("notify failed: %v", err)
	}

	// Poll for the notification instead of sleeping.
	deadline := time.Now().Add(2 * time.Second)
	found := false
	for time.Now().Before(deadline) && !found {
		srv.mu.Lock()
		for _, r := range srv.received {
			if r.Method == "test/notify" {
				found = true
				break
			}
		}
		srv.mu.Unlock()
		if !found {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !found {
		t.Error("server did not receive notification")
	}
}

func TestReadMessage_Framing(t *testing.T) {
	// Verify Content-Length framing handles multi-byte UTF-8 bodies.
	body := `{"jsonrpc":"2.0","method":"test","params":{"name":"وَكِيل"}}`
	header := "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n"
	r := bufio.NewReader(strings.NewReader(header + body))

	msg, err := readMessage(r)
	if err != nil {
		t.Fatalf("readMessage: %v", err)
	}
	if string(msg) != body {
		t.Errorf("message = %q, want %q", string(msg), body)
	}
}

func TestRPCConn_ServerToClientRequest(t *testing.T) {
	handlers := map[string]func(json.RawMessage) (any, *rpcError){}
	srv := newMockServer(t, handlers)

	handlerDone := make(chan struct{}, 1)
	handler := func(method string, params json.RawMessage, isRequest bool) (any, error) {
		if method == "window/workDoneProgress/create" && isRequest {
			select {
			case handlerDone <- struct{}{}:
			default:
			}
			return nil, nil // void success — result: null
		}
		return nil, nil
	}

	conn := newRPCConn(srv.clientW, srv.clientR, handler)
	defer conn.Close()

	// Inject the server→client request.
	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      int64Ptr(999),
		Method:  "window/workDoneProgress/create",
		Params:  json.RawMessage(`{"token":"progress-1"}`),
	}
	data, _ := json.Marshal(req)
	if err := srv.injectServerMessage(data); err != nil {
		t.Fatalf("inject: %v", err)
	}

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not handle server→client request")
	}
}

func TestRespondToServer_VoidSuccessHasResultNull(t *testing.T) {
	// Unit test: respondToServer with (nil, nil) must produce a response
	// containing "result": null, not an omitted result.
	stdinR, stdinW := io.Pipe()
	stdoutR, _ := io.Pipe()
	defer stdinR.Close()
	defer stdoutR.Close()

	conn := newRPCConn(stdinW, stdoutR, nil)

	// Capture what gets written to stdinW (which the server would read).
	cap := &bytes.Buffer{}
	conn.w = cap

	conn.respondToServer(42, nil, nil)

	written := cap.String()
	if !strings.Contains(written, `"result":null`) {
		t.Errorf("void response must contain result:null, got: %s", written)
	}
	if strings.Contains(written, `"error"`) {
		t.Errorf("void response must not contain error, got: %s", written)
	}
}

func TestRPCConn_ProgressNotification(t *testing.T) {
	handlers := map[string]func(json.RawMessage) (any, *rpcError){}
	srv := newMockServer(t, handlers)

	progressReceived := make(chan string, 1)
	handler := func(method string, params json.RawMessage, isRequest bool) (any, error) {
		if method == "$/progress" && !isRequest {
			var p ProgressParams
			json.Unmarshal(params, &p)
			raw, _ := json.Marshal(p.Value)
			select {
			case progressReceived <- string(raw):
			default:
			}
		}
		return nil, nil
	}

	conn := newRPCConn(srv.clientW, srv.clientR, handler)
	defer conn.Close()

	req := rpcRequest{
		JSONRPC: "2.0",
		Method:  "$/progress",
		Params:  json.RawMessage(`{"token":"t1","value":{"kind":"end","message":"done"}}`),
	}
	data, _ := json.Marshal(req)
	if err := srv.injectServerMessage(data); err != nil {
		t.Fatalf("inject: %v", err)
	}

	select {
	case got := <-progressReceived:
		if !strings.Contains(got, "done") {
			t.Errorf("progress value = %q, want to contain 'done'", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not receive $/progress notification")
	}
}

// blockingWriter blocks on first Write after gate is closed? Simpler: blocks until release.
type blockingWriter struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once
	buf     bytes.Buffer
	mu      sync.Mutex
	closed  chan struct{}
	cOnce   sync.Once
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-b.closed:
		return 0, io.ErrClosedPipe
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *blockingWriter) Close() error {
	b.cOnce.Do(func() { close(b.closed) })
	return nil
}

func TestCallCancelSendsCancelRequestAndUnblocks(t *testing.T) {
	t.Run("wireCancelAndPromptReturn", func(t *testing.T) {
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		var recMu sync.Mutex
		var received []rpcRequest
		serverDone := make(chan struct{})
		go func() {
			defer close(serverDone)
			defer stdinR.Close()
			defer stdoutW.Close()
			r := bufio.NewReader(stdinR)
			for {
				msg, err := readMessage(r)
				if err != nil {
					return
				}
				var req rpcRequest
				if err := json.Unmarshal(msg, &req); err != nil {
					continue
				}
				recMu.Lock()
				received = append(received, req)
				recMu.Unlock()
				// Never respond to test/slow: keep reading so $/cancelRequest arrives.
			}
		}()
		conn := newRPCConn(stdinW, stdoutR, nil)
		defer conn.Close()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { _, err := conn.call(ctx, "test/slow", map[string]string{"x": "y"}); errCh <- err }()

		var reqID int64
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && reqID == 0 {
			recMu.Lock()
			for _, r := range received {
				if r.Method == "test/slow" && r.ID != nil {
					reqID = *r.ID
				}
			}
			recMu.Unlock()
			if reqID == 0 {
				time.Sleep(5 * time.Millisecond)
			}
		}
		if reqID == 0 {
			t.Fatal("server did not receive test/slow request")
		}

		start := time.Now()
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("call error = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("call did not return promptly: %v", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("call did not return promptly after cancel")
		}

		found := false
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !found {
			recMu.Lock()
			for _, r := range received {
				if r.Method == "$/cancelRequest" {
					var prm struct {
						ID int64 `json:"id"`
					}
					if err := json.Unmarshal(r.Params, &prm); err == nil && prm.ID == reqID {
						found = true
					}
				}
			}
			recMu.Unlock()
			if !found {
				time.Sleep(5 * time.Millisecond)
			}
		}
		if !found {
			t.Errorf("$/cancelRequest with id %d not received", reqID)
		}
		conn.Close()
		<-serverDone
	})

	t.Run("blockedWriterDoesNotDeadlock", func(t *testing.T) {
		bw := &blockingWriter{release: make(chan struct{}), entered: make(chan struct{}), closed: make(chan struct{})}
		// Reader never yields a response; pipe that stays open until Close.
		stdoutR, stdoutW := io.Pipe()
		defer stdoutW.Close()
		conn := newRPCConn(bw, stdoutR, nil)
		// newRPCConn stores bw as c (WriteCloser) - Close will unblock writer via closed.
		defer conn.Close()
		// Also release at end to let any blocked cancel goroutine finish before race detector end? Close suffices.

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := conn.call(ctx, "test/blocked", nil)
			errCh <- err
		}()
		// Wait until write is in progress (blocked in writer, possibly before select).
		// If call blocks on write, cancel alone cannot unblock write; production
		// spawns cancel notify in goroutine so call itself... but here call is still
		// in c.write before select. To test select path, we need first write to complete.
		// Strategy: release writer after entered, then cancel while waiting for response.
		select {
		case <-bw.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("writer not entered")
		}
		close(bw.release)
		for {
			conn.pendingMu.Lock()
			n := len(conn.pending)
			conn.pendingMu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// Now make writer block again for cancel? Instead simulate server stops reading:
		// swap underlying writer to a fresh blocking one before cancel, so the
		// async cancel notify blocks but call must still return.
		bw2 := &blockingWriter{release: make(chan struct{}), entered: make(chan struct{}), closed: make(chan struct{})}
		conn.mu.Lock()
		conn.w = bw2
		conn.mu.Unlock()
		defer close(bw2.release)

		start := time.Now()
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("call error = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("call did not return promptly with blocked writer: %v", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("call deadlocked when cancel writer blocked")
		}
	})
}

func int64Ptr(i int64) *int64 { return &i }
