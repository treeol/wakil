//go:build !race

package main

import (
	"testing"
	"time"
)

// Temporary reproduction for the master-red-pr48 investigation.
func TestZZRaceRepro(t *testing.T) {
	e := startE2E(t, e2eOpts{bootDelay: 3 * time.Second})
	e.waitScreen("type a task", 20*time.Second)
	e.submit("/exit")
	if !e.waitExit(10 * time.Second) {
		t.Fatalf("TUI did not exit on /exit (boot delayed)\n%s", e.tail(500))
	}
}
