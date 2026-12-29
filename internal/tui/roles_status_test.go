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

func TestStatusSegmentsRolesSameAsMain(t *testing.T) {
	base := statusLineInput{
		state:       stateIdle,
		hadTurn:     true,
		model:       "x",
		readermodel: "x",
		writermodel: "x",
		submodel:    "x",
	}
	compact := base
	compact.compactRoles = true
	joined := strings.Join(statusSegTexts(compact), " | ")
	if !strings.Contains(joined, "(+2 roles)") {
		t.Errorf("compact: want (+2 roles) (reader+writer, not subagent); got: %s", joined)
	}
	expanded := base
	expanded.compactRoles = false
	joined = strings.Join(statusSegTexts(expanded), " | ")
	if !strings.Contains(joined, "reader:x") {
		t.Errorf("expanded: want reader:x; got: %s", joined)
	}
	if !strings.Contains(joined, "writer:x") {
		t.Errorf("expanded: want writer:x; got: %s", joined)
	}
	if strings.Contains(joined, "sub:x") {
		t.Errorf("expanded: must NOT show sub:x; got: %s", joined)
	}
}

func TestStatusSegmentsSubagentEndpointAlt(t *testing.T) {
	base := statusLineInput{
		state:            stateIdle,
		hadTurn:          true,
		model:            "x",
		submodel:         "x",
		subagentendpoint: "alt",
	}
	compact := base
	compact.compactRoles = true
	joined := strings.Join(statusSegTexts(compact), " | ")
	if !strings.Contains(joined, "(+1 role)") {
		t.Errorf("compact: want (+1 role); got: %s", joined)
	}
	expanded := base
	expanded.compactRoles = false
	joined = strings.Join(statusSegTexts(expanded), " | ")
	if !strings.Contains(joined, "sub:alt:x") {
		t.Errorf("expanded: want sub:alt:x; got: %s", joined)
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
