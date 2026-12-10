package main

// stdio.go is the CLI shim for the "wakil stdio" subcommand: it hands the
// process's stdin and stdout to the protocol server. The protocol lives in
// internal/stdio and the startup in internal/wiring. Like run.go, this file
// must NOT import internal/agent or internal/tui.

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/stdio"
	"github.com/treeol/wakil/internal/wiring"
)

// runStdio serves the stdio protocol on the process's own pipes and returns
// the exit code.
func runStdio(args []string) int {
	// The protocol owns stdout: one stray line from anywhere else in the
	// process would break the client's parser. Everything that prints to
	// os.Stdout from here on goes to stderr instead.
	out := os.Stdout
	os.Stdout = os.Stderr
	// A parent that dies leaves stdout and stderr as broken pipes. Without
	// this, the first write to either kills the process with SIGPIPE before
	// the session and the sandbox are closed; with it the write fails and the
	// end of input shuts the conversation down in order.
	signal.Ignore(syscall.SIGPIPE)
	return serveStdio(os.Stdin, out, os.Stderr, args)
}

// serveStdio runs the protocol on the given streams until the client shuts it
// down or closes in.
func serveStdio(in io.Reader, out, log io.Writer, args []string) int {
	err := stdio.Serve(in, out, stdio.Options{
		ServerName:    "wakil",
		ServerVersion: buildinfo.ResolvedVersion(),
		Bootstrap:     wiring.BootstrapStdio(args),
		Log:           log,
	})
	if err != nil {
		fmt.Fprintln(log, "stdio:", err)
		return ExitError
	}
	return ExitOK
}
