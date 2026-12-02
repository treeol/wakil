//go:build !race

package main

import (
	"fmt"
	"testing"
	"time"
)

func TestZZDump(t *testing.T) {
	e := startE2E(t, e2eOpts{bootDelay: 2 * time.Second})
	for _, d := range []time.Duration{100, 400, 900, 1500, 2200, 3000} {
		time.Sleep(d * time.Millisecond)
		fmt.Printf("=== t=%dms ===\n%s\n", d, e.screen())
	}
	e.quit()
}
