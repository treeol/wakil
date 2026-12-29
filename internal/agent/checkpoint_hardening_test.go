package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// checkpointMockExecutor overrides StatFile/ReadFile for hardening tests.
type checkpointMockExecutor struct {
	*fakeExecutor
	statErr    error
	content    string
	size       int64
	readCalled int
}

func (m *checkpointMockExecutor) StatFile(_ context.Context, _ string) (int64, error) {
	if m.statErr != nil {
		return 0, m.statErr
	}
	if m.size != 0 {
		return m.size, nil
	}
	return int64(len(m.content)), nil
}

func (m *checkpointMockExecutor) ReadFile(_ context.Context, _ string) (string, error) {
	m.readCalled++
	return m.content, nil
}

func TestCheckpointSingleTurn50MiBCap(t *testing.T) {
	content := strings.Repeat("a", 900*1024) // 900 KiB
	mock := &checkpointMockExecutor{
		fakeExecutor: newFakeExecutor(),
		content:      content,
		size:         900 * 1024,
	}
	app := &App{Exec: mock, Out: &strings.Builder{}}
	if !app.startCheckpoint() {
		t.Fatal("startCheckpoint returned false")
	}
	ctx := context.Background()
	for i := 0; i < 60; i++ {
		app.captureForCheckpoint(ctx, fmt.Sprintf("/work/file-%d.txt", i))
	}

	app.cpMu.Lock()
	defer app.cpMu.Unlock()
	if len(app.checkpoints) != 1 {
		t.Fatalf("len(checkpoints)=%d, want 1 (active checkpoint never evicted)", len(app.checkpoints))
	}
	if app.cpTotalBytes > checkpointMaxTotalBytes {
		t.Fatalf("cpTotalBytes=%d > checkpointMaxTotalBytes=%d", app.cpTotalBytes, checkpointMaxTotalBytes)
	}
	if app.cpTotalBytes == 0 {
		t.Fatal("cpTotalBytes should be >0")
	}
	cp := app.checkpoints[0]
	if len(cp.Files) != 60 {
		t.Fatalf("captured files=%d, want 60", len(cp.Files))
	}
	tooLarge := 0
	for i := 0; i < 60; i++ {
		p := fmt.Sprintf("/work/file-%d.txt", i)
		snap, ok := cp.Files[p]
		if !ok {
			t.Fatalf("missing snapshot for %s", p)
		}
		if snap.TooLarge {
			tooLarge++
			if snap.Content != nil {
				t.Errorf("%s: TooLarge snapshot must have Content==nil", p)
			}
		}
	}
	if tooLarge == 0 {
		t.Fatal("expected later files beyond 50 MiB to be TooLarge")
	}
	// Last file must be TooLarge.
	last := cp.Files["/work/file-59.txt"]
	if !last.TooLarge || last.Content != nil {
		t.Fatalf("last file snap=%+v, want TooLarge with nil Content", last)
	}
	// First file must be stored.
	first := cp.Files["/work/file-0.txt"]
	if first.TooLarge || len(first.Content) != 900*1024 {
		t.Fatalf("first file snap TooLarge=%v len(Content)=%d, want stored 900KiB", first.TooLarge, len(first.Content))
	}
}

func TestCheckpointStatFileErrorSkipsReadFile(t *testing.T) {
	mock := &checkpointMockExecutor{
		fakeExecutor: newFakeExecutor(),
		content:      "should-not-be-read",
		statErr:      errors.New("permission denied"),
	}
	app := &App{Exec: mock, Out: &strings.Builder{}}
	app.startCheckpoint()

	p := "/work/secret.txt"
	app.captureForCheckpoint(context.Background(), p)

	if mock.readCalled != 0 {
		t.Fatalf("ReadFile called %d times, want 0 when StatFile fails", mock.readCalled)
	}
	app.cpMu.Lock()
	defer app.cpMu.Unlock()
	if len(app.checkpoints) != 1 {
		t.Fatalf("len(checkpoints)=%d, want 1", len(app.checkpoints))
	}
	snap, ok := app.checkpoints[0].Files[p]
	if !ok {
		t.Fatal("missing snapshot")
	}
	if !snap.Unknown {
		t.Fatalf("snap=%+v, want Unknown:true", snap)
	}
}
