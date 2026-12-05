package tui

// Reader-role status segment (0.8.24, Block 1): the status line shows
// "reader:<model>" when the reader role is enabled, mirroring the
// "sub:<model>" segment.

import (
	"strings"
	"testing"
)

func TestStatusSegmentsReaderShown(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state:       stateIdle,
		hadTurn:     true,
		model:       "main-model",
		readermodel: "cheap-reader",
	})
	joined := strings.Join(segs, " | ")
	if !strings.Contains(joined, "reader:cheap-reader") {
		t.Errorf("status segments must show reader model; got: %s", joined)
	}
}

func TestStatusSegmentsReaderHiddenWhenOff(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateIdle, hadTurn: true, model: "main-model"})
	joined := strings.Join(segs, " | ")
	if strings.Contains(joined, "reader:") {
		t.Errorf("reader segment must be absent when off; got: %s", joined)
	}
}

func TestStatusSegmentsReaderHiddenWhenSameAsMain(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state:       stateIdle,
		hadTurn:     true,
		model:       "same-model",
		readermodel: "same-model",
	})
	joined := strings.Join(segs, " | ")
	if strings.Contains(joined, "reader:") {
		t.Errorf("reader segment must be hidden when it equals the main model (mirrors sub:); got: %s", joined)
	}
}

func TestStatusSegmentsWriterShown(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state:       stateIdle,
		hadTurn:     true,
		model:       "main-model",
		writermodel: "writer-model",
	})
	joined := strings.Join(segs, " | ")
	if !strings.Contains(joined, "writer:writer-model") {
		t.Errorf("status segments must show writer model; got: %s", joined)
	}
}

func TestStatusSegmentsWriterHiddenWhenOff(t *testing.T) {
	segs := statusSegTexts(statusLineInput{state: stateIdle, hadTurn: true, model: "main-model"})
	joined := strings.Join(segs, " | ")
	if strings.Contains(joined, "writer:") {
		t.Errorf("writer segment must be absent when off; got: %s", joined)
	}
}

func TestStatusSegmentsReaderEndpointShown(t *testing.T) {
	segs := statusSegTexts(statusLineInput{
		state: stateIdle, hadTurn: true, model: "main-model",
		readermodel: "cheap", readerendpoint: "local",
		writermodel: "wmodel", writerendpoint: "cloud",
	})
	joined := strings.Join(segs, " | ")
	if !strings.Contains(joined, "reader:local:cheap") {
		t.Errorf("want reader:local:cheap; got: %s", joined)
	}
	if !strings.Contains(joined, "writer:cloud:wmodel") {
		t.Errorf("want writer:cloud:wmodel; got: %s", joined)
	}
}
