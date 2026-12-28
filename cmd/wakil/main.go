package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/buildinfo"
	"github.com/treeol/wakil/internal/config"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/counsel"
	"github.com/treeol/wakil/internal/diag"
	"github.com/treeol/wakil/internal/initcmd"
	"github.com/treeol/wakil/internal/proxy"
	"github.com/treeol/wakil/internal/sandbox"
	"github.com/treeol/wakil/internal/timeline"
	"github.com/treeol/wakil/internal/tui"
	"github.com/treeol/wakil/internal/wiring"

	tea "github.com/charmbracelet/bubbletea"
)

// bootstrapDoneMsg carries the result of the async bootstrap (NewExecutor +
// BootstrapTUI). It implements tui.BootstrapDone so the loading model can
// distinguish it from mouse/key events and other messages.
type bootstrapDoneMsg struct {
	rt      *wiring.TUIRuntime
	cleanup func()
	exe     interface{ Close() error }
	err     error
}

func (bootstrapDoneMsg) IsBootstrapDone() {}

func main() {
	// The phase timeline (WAKIL_TRACE=1) starts before anything else so config
	// load is timed too; --trace joins it once the flags are parsed.
	mainBegan := time.Now()
	processStart := timeline.ProcessStart(mainBegan)
	// The WAKIL_TUI_PERF start-time line is measured from the same process
	// start (including runtime + package init), so its two times share one
	// origin with the timeline.
	tui.SetPerfStart(processStart)
	if timeline.EnvEnabled() {
		timeline.Start("", "start", processStart)
		// Everything between the kernel starting the process and main
		// beginning: runtime and package initialisation, including any
		// terminal-capability query a dependency makes from an init function.
		timeline.Record("process start to main (runtime + package init)", processStart, mainBegan)
	}
	// "wakil version" / "wakil doctor": no config load, no side effects.
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "version", "--version", "-version":
			printVersion(os.Stdout)
			return
		case "doctor":
			os.Exit(runDoctor(os.Stdout, os.Args[2:], execRunner))
		case "auth":
			os.Exit(runAuth(os.Stdout, os.Stderr, os.Args[2:], os.Getenv))
		}
	}

	// "wakil init": create the config (interactive or by flags).
	if len(os.Args) >= 2 && os.Args[1] == "init" {
		os.Exit(runInit(os.Args[2:]))
	}

	// Machine-readable default for the A/B harness; no user config is loaded.
	if len(os.Args) == 3 && os.Args[1] == "config" && os.Args[2] == "reader-threshold" {
		fmt.Fprintln(os.Stdout, config.DefaultReaderThresholdTokens)
		return
	}

	// "wakil config show [--json]": the effective config with sources.
	if len(os.Args) >= 3 && os.Args[1] == "config" && os.Args[2] == "show" {
		os.Exit(runConfigShow(os.Stdout, os.Stderr, os.Args[3:], os.Getenv))
	}

	// "wakil sandbox trust [dir]": the user approves the project's
	// .wakil/sandbox.json. Interactive only (reads /dev/tty); never reachable
	// with a flag that skips the question.
	if len(os.Args) >= 3 && os.Args[1] == "sandbox" && os.Args[2] == "trust" {
		dir := ""
		if len(os.Args) > 3 {
			dir = os.Args[3]
		}
		if err := wiring.SandboxTrust(os.Stdout, dir, wiring.OpenControllingTTY); err != nil {
			fmt.Fprintln(os.Stderr, "sandbox trust:", err)
			os.Exit(1)
		}
		return
	}

	// "wakil run" subcommand: headless, non-interactive, exits with a code.
	if len(os.Args) >= 2 && os.Args[1] == "run" {
		cfg, err := config.LoadConfig(nil) // flags after "run" are for RunHeadless, not LoadConfig
		if err != nil {
			var nc *config.NoConfigError
			if errors.As(err, &nc) {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(ExitError)
			}
			fmt.Fprintln(os.Stderr, "config error:", err)
			os.Exit(ExitError)
		}
		cfg, err = wiring.ResolveSandbox(context.Background(), cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "startup error:", err)
			os.Exit(ExitError)
		}
		fmt.Fprintln(os.Stderr, cfg.StartupBanner())
		os.Exit(RunHeadless(cfg, os.Args[2:]))
	}

	// "wakil plan gc" subcommand: list and optionally delete dead plan/current
	// (and plan/tainted/) memory entries whose owning session no longer exists.
	if len(os.Args) >= 2 && os.Args[1] == "plan" && len(os.Args) >= 3 && os.Args[2] == "gc" {
		os.Exit(runPlanGC(os.Args[3:]))
	}

	// "wakil state migrate --from-legacy [--apply]" (0.5.0, C3): copy legacy
	// shared-store memory entries into their project's store. Dry-run by default.
	if len(os.Args) >= 2 && os.Args[1] == "state" {
		os.Exit(wiring.RunState(os.Args[2:], os.Stdout, os.Stderr))
	}

	// --list-sessions short-circuits before config resolution so it works even
	// without a configured proxy. Scoped to the launch cwd by default (no config
	// has been loaded yet, so cwd is the only workspace identity available);
	// --all lists every session regardless of folder.
	listAll := false
	wantList := false
	for _, a := range os.Args[1:] {
		switch a {
		case "--list-sessions", "-list-sessions":
			wantList = true
		case "--all", "-all":
			listAll = true
		}
	}
	if wantList {
		cwd, _ := os.Getwd()
		wiring.PrintSessions(os.Stdout, cwd, listAll)
		return
	}

	// --print-workspace-key: report the store keys this launch directory and
	// config would use, then exit (documented in docker-compose.yml). Read-only:
	// no executor, no stores, no network. The flag is removed from argv before
	// the normal flag parse, which does not know it.
	if args, printKeys := stripFlag(os.Args[1:], "print-workspace-key"); printKeys {
		cfg, err := config.LoadConfig(args)
		if err != nil {
			fmt.Fprintln(os.Stderr, "config error:", err)
			os.Exit(2)
		}
		fmt.Print(wiring.WorkspaceKeysReport(cfg))
		return
	}

	endCfg := timeline.Begin("config load")
	cfgStart := time.Now()
	cfg, err := config.LoadConfig(os.Args[1:])
	var noCfg *config.NoConfigError
	if errors.As(err, &noCfg) {
		// First start without a usable config: offer setup on a terminal,
		// otherwise point at `wakil init`. Nothing is written by LoadConfig.
		retry, code := firstRun(noCfg, stdioIsTerminal(), os.Stdin, os.Stdout, os.Stderr, func(o initcmd.Options) int {
			return initcmd.Run(context.Background(), o, initEnv(os.Stdin, os.Stdout, true, noCfg.Path))
		})
		if !retry {
			os.Exit(code)
		}
		cfg, err = config.LoadConfig(os.Args[1:])
	}
	cfgDur := time.Since(cfgStart)
	endCfg()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(2)
	}
	// "approval": "auto" in the config file is the standing --auto (TUI only).
	config.ApplyConfigApproval(&cfg)
	if cfg.TraceTimeline && !timeline.Enabled() {
		timeline.Start("", "start", processStart) // --trace without the env var
		timeline.Record("process start to main (runtime + package init)", processStart, mainBegan)
		timeline.Record("config load", mainBegan, mainBegan.Add(cfgDur))
	}
	if timeline.Enabled() {
		timeline.SetDir(cfg.TraceDir) // honours --trace-dir / trace_dir when set
		timeline.SetMeta(buildinfo.ResolvedVersion(), filepath.Base(cfg.WorkDir), hostName())
	}
	fmt.Fprintf(os.Stderr, "ctx limits: compactAt=%d hardMax=%d keep=%d summary=%d\n",
		cfg.CompactAt, cfg.HardMaxBytes, cfg.KeepBytes, cfg.SummaryBytes)
	// Settle the backend (the default may flip to hisn) BEFORE anything else
	// reads it, and state it with its reason. A broken or unapproved
	// .wakil/sandbox.json is a startup error — no fallback, no session.
	endRes := timeline.Begin("resolve sandbox (hisn probe, project file)")
	cfg, rerr := wiring.ResolveSandbox(context.Background(), cfg)
	endRes()
	if rerr != nil {
		fmt.Fprintln(os.Stderr, "startup error:", rerr)
		os.Exit(ExitError)
	}
	// First-run acknowledgement (interactive TUI only): a missing or mismatched
	// risk ack is offered inline. y writes and approves exactly as
	// `wakil sandbox trust`; N exits with the error. Any other run keeps the
	// hard error from NewExecutor.
	if wiring.IsInteractiveTUI() && cfg.ExecMode != "direct" &&
		cfg.Sandbox.Backend == config.SandboxBackendHisn {
		if ferr := wiring.AckOffer(cfg, os.Stdin, os.Stdout); ferr != nil {
			fmt.Fprintln(os.Stderr, "startup error:", ferr)
			os.Exit(ExitError)
		}
	}
	fmt.Fprintln(os.Stderr, cfg.StartupBanner())
	if hint := sandbox.ContainerHintFor(cfg.Sandbox.DefaultNote); hint != "" {
		fmt.Fprintln(os.Stderr, hint)
	}
	// D4 (0.5.0): once per project, point at the read-only legacy store and the
	// migrate command. Then the WAKIL_WORKSPACE_PATH line (warning only, since
	// 0.5.0 the variable no longer changes store keys).
	endNotice := timeline.Begin("legacy notice + workspace env line")
	if line := wiring.LegacyNotice(cfg); line != "" {
		fmt.Fprintln(os.Stderr, "notice:", line)
	}
	if line := wiring.WorkspaceEnvOverrideLine(cfg); line != "" {
		fmt.Fprintln(os.Stderr, line)
	}
	if line := cfg.IgnoredWorkDirKeysLine(); line != "" {
		fmt.Fprintln(os.Stderr, line)
	}
	endNotice()

	// Resolve --resume / --resume-id to a session id/prefix (global search —
	// the same rule the TUI's /resume <id> follows). Bare --resume (no id)
	// defaults to the most recent session in the CURRENT workspace; --all
	// overrides this to search every folder. The manager's ResumeConversation
	// resolves the prefix and restores the transcript.
	resumeID := ""
	if cfg.Resume || cfg.ResumeID != "" {
		id := cfg.ResumeID
		if id == "" {
			// Most recent session in the current workspace (or everywhere
			// with --all), resolved the same way App.SessionWorkspace() would
			// (host path in docker mode, work dir in direct mode).
			ws := cfg.WorkDir
			if cfg.ExecMode != "direct" {
				ws = cfg.HostWorkDir
			}
			// One workspace (0.8.11): LoadConfig resolved it; use it when
			// present so the recent lookup cannot re-derive a second path.
			if cfg.ResolvedWorkspace != "" {
				ws = cfg.ResolvedWorkspace
			}
			endRecent := timeline.Begin("resolve recent session")
			resolved, err := wiring.ResolveRecentSession(ws, cfg.AllSessions)
			endRecent()
			if err != nil {
				fmt.Fprintln(os.Stderr, "resume error:", err)
				os.Exit(1)
			}
			if resolved != "" {
				id = resolved
			}
		}
		resumeID = id
	}

	// Background tool-cache retention sweep (once per process; 0 = off).
	// A resumed chat (exact id) is exempt even if its spill files are older
	// than the retention window — its transcript still points at them.
	wiring.SweepToolCacheOnce(cfg.ToolCacheRetentionDays, resumeID)

	if code := runTUI(cfg, resumeID, tuiHooks{}); code != 0 {
		os.Exit(code)
	}
}

// tuiHooks lets a caller add program options and observe the Bubble Tea
// program. The zero value is the production behaviour.
type tuiHooks struct {
	programOptions []tea.ProgramOption
	onProgram      func(*tea.Program)
	// beforeBootstrap, when set, runs at the start of the async bootstrap.
	// Tests use it to make start-up slow; production leaves it nil.
	beforeBootstrap func()
	// onSwap, when set, runs on the Bubble Tea event-loop goroutine inside
	// swapFn immediately before the real model is returned (after
	// SubscribeLive/StartEventPump). Tests use it as the exact "the real
	// model is installed; the next key belongs to it" signal, because the
	// loading model renders the same placeholder but ignores Enter. It must
	// be non-blocking (a channel close); production leaves it nil.
	onSwap func()
}

// runTUI runs the interactive TUI for a loaded, sandbox-resolved config and
// returns the process exit code. It owns the stderr redirect, the async
// bootstrap, the program loop and the teardown.
func runTUI(cfg config.Config, resumeID string, hooks tuiHooks) int {
	// Honor WAKIL_TUI_PERF read at process start (init ran before
	// the variable could be set by a parent scheduler embedding us).
	tui.RefreshPerfFromEnv()
	// Redirect os.Stderr to a temp file so any fmt.Fprintln(os.Stderr, ...)
	// during the async bootstrap (NewExecutor, BuildApp, BootstrapTUI) cannot
	// garble the alt-screen terminal. The temp file contents are copied into
	// the session log after bootstrap completes, then removed.
	stderrFile, err := os.CreateTemp("", "wakil-stderr-*.log")
	if err != nil {
		fmt.Fprintln(os.Stderr, "startup error: cannot create stderr redirect:", err)
		return 1
	}
	var sessionLogActive bool
	origStderr := os.Stderr
	os.Stderr = stderrFile
	diag.Redirect(stderrFile)
	var restoreOnce sync.Once
	restoreStderr := func() {
		restoreOnce.Do(func() {
			if !sessionLogActive {
				diag.Redirect(nil)
			}
			os.Stderr = origStderr
			_ = stderrFile.Close()
		})
	}

	// Build the bootstrap tea.Cmd: runs NewExecutor + attach-image + BootstrapTUI
	// as one unit. SubscribeLive + StartEventPump run in the swap function
	// (they need prog.Send which is only live after prog.Run() starts).
	counselMode := cfg.AutoCounsel // "" = not set: the level decides (see resolveCounselMode)
	// The cap stays 0 when the user set none — autoCounselCap applies the
	// default at use time, so a level-driven auto can fire without the
	// startup path baking a value in.
	counselMax := cfg.CounselMaxPerSession

	// bootstrapDoneMsg carries the result of the async bootstrap.
	// Defined at package level so it can implement
	// the tui.BootstrapDone interface.

	// postRunCleanup holds the composed cleanup function (runtime + session
	// log) set by the swap function and called after prog.Run() returns.
	var postRunCleanup func()
	var postRunExeClose func() error
	// performance summary destination (log path captured at swap time)
	var postRunLogPath string

	// bsResult stores the bootstrap goroutine's result for cleanup if the
	// user quits before the swap function runs.
	var bsResult *bootstrapDoneMsg
	var bsResultMu sync.Mutex
	bsDone := make(chan struct{}) // closed when the bootstrap goroutine finishes

	// swapHandled is set to true when swapFn handles cleanup itself (error
	// paths). main() checks this to avoid double-cleanup.
	var swapHandled bool

	bootstrapCmd := func() tea.Msg {
		if hooks.beforeBootstrap != nil {
			hooks.beforeBootstrap()
		}
		// NewExecutor (container startup — the biggest cost).
		if cfg.ExecMode == "direct" {
			tui.SendLoadingProgress("starting executor…")
		} else {
			tui.SendLoadingProgress("starting container…")
		}
		endExe := timeline.Begin("new executor (sandbox backend)")
		exe, err := wiring.NewExecutor(cfg)
		endExe()
		if err != nil {
			r := bootstrapDoneMsg{err: fmt.Errorf("executor: %w", err)}
			bsResultMu.Lock()
			bsResult = &r
			bsResultMu.Unlock()
			close(bsDone)
			return r
		}

		// --attach-image: load into pending images for the first message.
		var attach []proxy.ImagePart
		if cfg.AttachImage != "" {
			tui.SendLoadingProgress("loading images…")
			for _, p := range strings.Split(cfg.AttachImage, ",") {
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				img, err := proxy.LoadImage(p)
				if err != nil {
					exe.Close()
					r := bootstrapDoneMsg{err: fmt.Errorf("attach-image: %w", err)}
					bsResultMu.Lock()
					bsResult = &r
					bsResultMu.Unlock()
					close(bsDone)
					return r
				}
				attach = append(attach, img)
			}
		}

		// BootstrapTUI builds the ConversationManager + first conversation.
		if resumeID != "" {
			tui.SendLoadingProgress("resuming session…")
		} else {
			tui.SendLoadingProgress("creating session…")
		}
		endBoot := timeline.Begin("bootstrap tui (manager + first conversation)")
		rt, cleanup, err := wiring.BootstrapTUI(cfg, exe, resumeID, nil, wiring.BootstrapTUIOpts{
			AttachImages:        attach,
			RestoreRepoState:    true,
			CounselMode:         counselMode,
			CounselMax:          counselMax,
			ComposeStartupNotes: true,
		})
		endBoot()
		if err != nil {
			exe.Close()
			r := bootstrapDoneMsg{err: fmt.Errorf("bootstrap: %w", err)}
			bsResultMu.Lock()
			bsResult = &r
			bsResultMu.Unlock()
			close(bsDone)
			return r
		}

		tui.SendLoadingProgress("setting up…")
		r := bootstrapDoneMsg{rt: rt, cleanup: cleanup, exe: exe}
		bsResultMu.Lock()
		bsResult = &r
		bsResultMu.Unlock()
		close(bsDone)
		return r
	}

	// swapFn is called when the bootstrap Cmd completes. It installs the
	// real TUI model, wires up event delivery, and sets up cleanup.
	// On error it returns nil + tea.Quit so prog.Run() unwinds normally
	// (terminal is restored by Bubble Tea) before main() prints the error.
	var progRef *tea.Program // set before prog.Run
	swapFn := func(msg tea.Msg) (tea.Model, tea.Cmd) {
		done := msg.(bootstrapDoneMsg)

		if done.err != nil {
			// Don't os.Exit — let tea.Quit unwind so the terminal is restored.
			// The error is stored in bsResult for main() to print after
			// prog.Run() returns. Keep stderrFile intact until main() reads it.
			swapHandled = true
			if done.exe != nil {
				done.exe.Close()
			}
			return nil, tea.Quit
		}

		// Prime the OpenRouter model-context cache in the background.
		if panelsUseOpenRouter(cfg) {
			go func() {
				defer func() {
					if r := recover(); r != nil {
						diag.Printf("cache priming panic (non-fatal): %v\n", r)
					}
				}()
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_, _ = counsel.FetchModelContextLimits(ctx)
			}()
		}

		// Build the real TUI model.
		endModel := timeline.Begin("build tui model")
		model := tui.NewTUIModelWithFacade(done.rt.Facade, done.rt.Manager, done.rt.Principal)
		endModel()

		// Wire up event delivery. progRef is set before prog.Run() so this
		// is never nil. SubscribeLive registers the deliver callback; the
		// pump is started immediately after.
		endSub := timeline.Begin("subscribe + event pump")
		if err := done.rt.SubscribeLive(context.Background(), func(ev event.Event) {
			progRef.Send(ev)
		}); err != nil {
			// Subscription failed — return nil + Quit so the terminal is
			// restored before main() prints the error.
			swapHandled = true
			done.cleanup()
			done.exe.Close()
			_ = os.Remove(stderrFile.Name())
			return nil, tea.Quit
		}
		done.rt.StartEventPump(context.Background())
		endSub()

		// Compose cleanup: runtime cleanup + session log teardown.
		// Both run after prog.Run() returns, in the right order
		// (runtime first, then diag redirect restore + log close).
		var sessionLogClose func()
		if snap := done.rt.Facade.Snapshot(); snap.ChatID != "" {
			if f := diag.OpenSessionLog(wiring.ShortID(snap.ChatID)); f != nil {
				sessionLogActive = true
				sessionLogClose = func() {
					diag.Redirect(nil)
					f.Close()
				}
			}
		}

		// Copy early diagnostics (from the stderr temp file) into the
		// session log. Keep os.Stderr redirected away from the terminal
		// until prog.Run() returns so late background writes cannot scroll
		// and corrupt the alt-screen.
		if sessionLogClose != nil {
			if data, err := os.ReadFile(stderrFile.Name()); err == nil && len(data) > 0 {
				_, _ = diag.Write(data)
			}
		}
		if devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
			if sessionLogClose == nil {
				diag.Redirect(devNull)
			}
			os.Stderr = devNull
			_ = stderrFile.Close()
			_ = os.Remove(stderrFile.Name())
			prevRestore := restoreStderr
			var devNullOnce sync.Once
			restoreStderr = func() {
				devNullOnce.Do(func() {
					prevRestore()
					_ = devNull.Close()
				})
			}
		}

		// Capture the session-log path now: after sessionLogClose
		// the diag sink is restored and CurrentPath is gone.
		postRunLogPath = diag.CurrentPath()

		// Store composed cleanup for after prog.Run() returns.
		postRunCleanup = func() {
			tui.PrintPerfSummary()
			done.cleanup()
			if sessionLogClose != nil {
				sessionLogClose()
			}
		}
		postRunExeClose = done.exe.Close

		if hooks.onSwap != nil {
			hooks.onSwap()
		}
		return model, model.Init()
	}

	// WithoutCatchPanics is not set, so Bubbletea's deferred recover
	// (tea.go `if !p.startupOptions.has(withoutCatchPanics) { defer ...
	// p.recoverFromPanic(r) }`) restores the terminal state — alt screen,
	// mouse mode, cursor, raw mode — before printing the stack trace and
	// returning ErrProgramPanic. That covers the main loop.
	//
	// Goroutines Bubbletea itself spawns (the Cmd handlers, the renderer's
	// flush loop, the input reader) are recovered the same way through
	// recoverFromGoPanic (tea.go), which cancels the program and restores
	// the terminal. Goroutines WAKIL spawns directly (the tracker pump,
	// bootstrap, squash/compact) are NOT covered by Bubbletea: a panic
	// there would crash the process with the terminal left raw. Part 4,
	// item 6 requires that gap to be closed (TestPanickingGoroutineRestores
	// below). The guard is `safe.RecoverGoroutine` — added here if the
	// wiring loop's goroutines don't already funnel through it; if they
	// do, this is a no-op and the test is the proof.
	loadingStatus := "starting container…"
	if resumeID != "" {
		loadingStatus = "resuming session…"
	}
	loading := tui.NewLoadingModel(loadingStatus, bootstrapCmd, swapFn)
	opts := append([]tea.ProgramOption{tea.WithAltScreen(), tea.WithMouseCellMotion()}, hooks.programOptions...)
	prog := tea.NewProgram(loading, opts...)
	progRef = prog
	tui.SetProgramSend(prog.Send)
	if hooks.onProgram != nil {
		hooks.onProgram(prog)
	}
	timeline.Event("tui program starting (alt screen)")

	if _, err := prog.Run(); err != nil {
		restoreStderr()
		fmt.Fprintln(os.Stderr, "tui error:", err)
		if postRunCleanup != nil {
			postRunCleanup()
		}
		if postRunExeClose != nil {
			_ = postRunExeClose()
		}
		_ = os.Remove(stderrFile.Name())
		return 1
	}

	// prog.Run() returned. If the swap function ran, postRunCleanup is set.
	// If the user quit during bootstrap, wait briefly for the bootstrap
	// goroutine to finish so we can clean up any resources it created.
	if postRunCleanup == nil {
		// Wait up to 3s for the bootstrap goroutine to complete.
		select {
		case <-bsDone:
		case <-time.After(3 * time.Second):
			// Bootstrap is still running (e.g., Docker is slow). We can't
			// cancel it (NewExecutor takes no context), so warn and exit.
			// The container may be left running.
		}
		bsResultMu.Lock()
		r := bsResult
		bsResultMu.Unlock()
		restoreStderr()
		if swapHandled {
			// swapFn already cleaned up — just print the error if any.
			if r != nil && r.err != nil {
				fmt.Fprintln(os.Stderr, "startup error:", r.err)
				if data, _ := os.ReadFile(stderrFile.Name()); len(data) > 0 {
					fmt.Fprintln(os.Stderr, "startup diagnostics:")
					_, _ = os.Stderr.Write(data)
				}
				_ = os.Remove(stderrFile.Name())
			}
		} else if r != nil {
			if r.err != nil {
				fmt.Fprintln(os.Stderr, "startup aborted:", r.err)
			} else {
				// Bootstrap completed but the user already quit — clean up.
				if r.cleanup != nil {
					r.cleanup()
				}
				if r.exe != nil {
					r.exe.Close()
				}
			}
		} else {
			fmt.Fprintln(os.Stderr, "startup aborted — a container may still be starting (Docker cannot be cancelled)")
		}
		// Quitting before the TUI started: still print the perf
		// summary state (no frames recorded) so WAKIL_TUI_PERF=1
		// users get an answer either way.
		tui.PrintPerfSummaryTo(os.Stderr, postRunLogPath)
		_ = os.Remove(stderrFile.Name())
		return 1
	}

	// Normal teardown: restore os.Stderr now that Bubble Tea has left
	// alt-screen, then close the facade and executor resources.
	restoreStderr()
	_ = os.Remove(stderrFile.Name())
	timeline.EnterOnce("exit")
	timeline.Event("tui program returned (terminal restored)")
	if postRunCleanup != nil {
		endClean := timeline.Begin("facade cleanup (host session, jobs, stores)")
		postRunCleanup()
		endClean()
	}
	if postRunExeClose != nil {
		endExeClose := timeline.Begin("executor close (sandbox session stop)")
		_ = postRunExeClose()
		endExeClose()
	}
	if p, err := timeline.Flush(); p != "" {
		if err != nil {
			fmt.Fprintln(os.Stderr, "timeline: cannot write", p+":", err)
		} else {
			fmt.Fprintln(os.Stderr, "timeline:", p)
		}
	}

	// Frame-timing summary on stdout (WAKIL_TUI_PERF=1 only): the
	// terminal is restored by now (prog.Run returned), so this is
	// visible. The per-frame lines are in the named log file.
	tui.PrintPerfSummaryTo(os.Stderr, postRunLogPath)

	// End-of-session cost summary (printed to stderr after terminal is restored).
	// The facade's Snapshot gives us the CostTracker, which is still valid
	// after Close (it's a heap pointer; Close doesn't nil it).
	if bsResult != nil && bsResult.rt != nil {
		snap := bsResult.rt.Facade.Snapshot()
		if snap.Costs != nil {
			total, rows := snap.Costs.Snapshot()
			var inTok, outTok int64
			for _, r := range rows {
				inTok += r.InputTok
				outTok += r.OutputTok
			}
			if total > 0 || inTok > 0 || outTok > 0 {
				fmt.Fprintf(os.Stderr, "session cost: %s | tokens: %dk in, %dk out\n",
					proxy.FmtUSDCompact(total), inTok/1000, outTok/1000)
			}
		}
	}
	return 0
}

// panelsUseOpenRouter reports whether any configured mashura panel or the
// new mashura block routes at least one model through OpenRouter
// ("openrouter:..." prefix). Used to decide whether priming the OpenRouter
// model-context cache is worthwhile at startup.
func panelsUseOpenRouter(cfg config.Config) bool {
	for _, panel := range cfg.MashuraPanels {
		for _, m := range panel.Models {
			if strings.HasPrefix(m, "openrouter:") {
				return true
			}
		}
	}
	if cfg.Mashura != nil {
		for _, m := range cfg.Mashura.Members {
			if strings.HasPrefix(m, "openrouter:") {
				return true
			}
		}
		for _, ov := range cfg.Mashura.Overrides {
			for _, m := range ov.Members {
				if strings.HasPrefix(m, "openrouter:") {
					return true
				}
			}
		}
	}
	return false
}

// stripFlag removes every occurrence of --name / -name (a boolean flag) from
// args and reports whether it was present.
func stripFlag(args []string, name string) ([]string, bool) {
	var out []string
	found := false
	for _, a := range args {
		if a == "--"+name || a == "-"+name {
			found = true
			continue
		}
		out = append(out, a)
	}
	return out, found
}

// hostName is the machine name written in the timeline header ("" if unknown).
func hostName() string {
	h, _ := os.Hostname()
	return h
}
