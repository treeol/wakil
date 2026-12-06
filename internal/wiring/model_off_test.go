package wiring

// model_off_test.go: pins the TUI /model <role> off and re-enable paths
// through the real headless app constructions used by the writer and
// read_with_reader integration tests. /model writer off must disable the
// writer role even when roles.writer.model is set in config, and setting
// a model again must re-enable it; likewise for the reader role.

import (
	"testing"

	"github.com/treeol/wakil/internal/agent"
)

func TestModelWriterOff_DisablesWriterRole(t *testing.T) {
	app := newRealHeadlessWriterApp(t, "http://unused", t.TempDir(), "writer-model")
	if got := app.EffectiveWriterModel(); got != "writer-model" {
		t.Fatalf("pre: EffectiveWriterModel() = %q, want writer-model", got)
	}

	handled, _, _ := agent.HandleTUICommand("/model writer off", app)
	if !handled {
		t.Error("/model writer off: handled = false, want true")
	}
	if got := app.EffectiveWriterModel(); got != "" {
		t.Errorf("after off: EffectiveWriterModel() = %q, want \"\"", got)
	}
	if !app.WriterDisabled {
		t.Error("after off: WriterDisabled = false, want true")
	}

	handled, _, _ = agent.HandleTUICommand("/model writer meta/muse-ember", app)
	if !handled {
		t.Error("/model writer meta/muse-ember: handled = false, want true")
	}
	if app.WriterDisabled {
		t.Error("after re-enable: WriterDisabled = true, want false")
	}
	if got := app.EffectiveWriterModel(); got != "meta/muse-ember" {
		t.Errorf("after re-enable: EffectiveWriterModel() = %q, want meta/muse-ember", got)
	}
}

func TestModelReaderOff_DisablesReaderRole(t *testing.T) {
	app := newBlock1App(t, "http://unused", t.TempDir())
	if got := app.EffectiveReaderModel(); got != "reader-model" {
		t.Fatalf("pre: EffectiveReaderModel() = %q, want reader-model", got)
	}

	handled, _, _ := agent.HandleTUICommand("/model reader off", app)
	if !handled {
		t.Error("/model reader off: handled = false, want true")
	}
	if got := app.EffectiveReaderModel(); got != "" {
		t.Errorf("after off: EffectiveReaderModel() = %q, want \"\"", got)
	}
	if !app.ReaderDisabled {
		t.Error("after off: ReaderDisabled = false, want true")
	}

	handled, _, _ = agent.HandleTUICommand("/model reader meta/muse-ember", app)
	if !handled {
		t.Error("/model reader meta/muse-ember: handled = false, want true")
	}
	if app.ReaderDisabled {
		t.Error("after re-enable: ReaderDisabled = true, want false")
	}
	if got := app.EffectiveReaderModel(); got != "meta/muse-ember" {
		t.Errorf("after re-enable: EffectiveReaderModel() = %q, want meta/muse-ember", got)
	}
}
