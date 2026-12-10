// stdio.go: the startup behind `wakil stdio`.
//
// The protocol server (internal/stdio) knows the conversation only through
// sessionclient.Facade. This file gives it one: it runs the same startup as
// the terminal UI (config, sandbox, executor, manager, first conversation) and
// names the step that failed, so a GUI can tell the user what to do.

package wiring

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/sandbox/hisn"
	"github.com/treeol/wakil/internal/stdio"
)

// BootstrapStdio returns the bootstrap function for `wakil stdio`. args are
// the command-line flags after the subcommand; they are parsed like the
// terminal UI's flags when the client calls initialize.
//
// The run counts as non-interactive: the first-run sandbox acknowledgement is
// never offered here. An unacknowledged workspace fails with the reason
// sandbox_unacknowledged and the user runs `wakil sandbox trust` in a
// terminal.
func BootstrapStdio(args []string) stdio.BootstrapFunc {
	return func(resumeID string, progress func(text string)) (*stdio.Runtime, error) {
		cfg, err := config.LoadConfig(args)
		if err != nil {
			var noCfg *config.NoConfigError
			if errors.As(err, &noCfg) {
				return nil, &stdio.StartupError{Reason: stdio.ReasonNoConfig, Err: err}
			}
			return nil, &stdio.StartupError{Reason: stdio.ReasonConfig, Err: fmt.Errorf("config: %w", err)}
		}
		cfg, err = ResolveSandbox(context.Background(), cfg)
		if err != nil {
			return nil, &stdio.StartupError{Reason: stdio.ReasonSandbox, Err: err}
		}
		fmt.Fprintln(os.Stderr, cfg.StartupBanner())

		if cfg.ExecMode == "direct" {
			progress("starting executor…")
		} else {
			progress("starting container…")
		}
		exe, err := NewExecutor(cfg)
		if err != nil {
			reason := stdio.ReasonExecutor
			var ack *hisn.RiskAckError
			if errors.As(err, &ack) {
				reason = stdio.ReasonSandboxUnacknowledged
			}
			return nil, &stdio.StartupError{Reason: reason, Err: fmt.Errorf("executor: %w", err)}
		}

		if resumeID != "" {
			progress("resuming session…")
		} else {
			progress("creating session…")
		}
		rt, cleanup, err := BootstrapTUI(cfg, exe, resumeID, nil, BootstrapTUIOpts{
			CounselMode:         cfg.AutoCounsel,
			CounselMax:          cfg.CounselMaxPerSession,
			ComposeStartupNotes: true,
		})
		if err != nil {
			_ = exe.Close()
			reason := stdio.ReasonSession
			var load *ResumeLoadError
			if errors.As(err, &load) {
				reason = stdio.ReasonResumeNotFound
			}
			return nil, &stdio.StartupError{Reason: reason, Err: err}
		}
		SweepToolCacheOnce(cfg.ToolCacheRetentionDays, resumeID)

		return &stdio.Runtime{
			Facade:    rt.Facade,
			Principal: rt.Principal,
			Close: func() {
				cleanup()
				_ = exe.Close()
			},
		}, nil
	}
}
