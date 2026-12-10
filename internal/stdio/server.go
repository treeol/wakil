package stdio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/treeol/wakil/internal/core"
	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
)

// maxLineBytes bounds one request line. The largest request planned for the
// protocol carries images as data URLs.
const maxLineBytes = 64 << 20

// bootstrapWait is how long shutdown waits for a running initialize before it
// gives up. Starting a container cannot be cancelled, so a shutdown that
// arrives early lets it finish and then closes it; after this wait the process
// exits anyway and a container may stay behind.
const bootstrapWait = 30 * time.Second

// flushWait is how long the end of the run waits for a client that does not
// read its side of the pipe. Holding back while the client is slow is what the
// writer is for; at shutdown it must not keep the conversation from closing.
const flushWait = 5 * time.Second

var errOutputStuck = errors.New("stdio: the client did not read the output; gave up")

// Runtime is one started conversation.
type Runtime struct {
	Facade    sessionclient.Facade
	Principal core.Principal
	// Close releases the conversation and everything Bootstrap opened.
	Close func()
}

// BootstrapFunc starts the conversation for initialize: config, sandbox,
// executor, session. resumeID is a session id or unique prefix, or "" for a
// fresh session. progress may be called with short status texts. A failure
// should be a *StartupError so the client learns the reason.
type BootstrapFunc func(resumeID string, progress func(text string)) (*Runtime, error)

// Options configures Serve.
type Options struct {
	ServerName    string
	ServerVersion string
	Bootstrap     BootstrapFunc
	// Log receives diagnostics (never the protocol stream). Nil discards them.
	Log io.Writer
}

// nullID answers a message whose id could not be read, as JSON-RPC asks.
var nullID = json.RawMessage("null")

type phase int

const (
	phaseNew phase = iota
	phaseStarting
	phaseReady
	phaseClosed
)

// approval is what the server remembers about one approval request, so it can
// refuse an answer the request did not offer.
type approval struct {
	readAction    bool
	grantEligible bool
	// answered is the wire outcome the approval was resolved with, "" while
	// it is open.
	answered string
}

type server struct {
	opts Options
	out  *lineWriter

	mu         sync.Mutex
	phase      phase
	rt         *Runtime
	sessionID  event.SessionID
	turnActive bool
	approvals  map[event.ApprovalID]*approval
	initDone   chan struct{}

	bootstrapWait time.Duration
}

// Serve runs the protocol until the client sends shutdown or closes in. It
// returns nil after a clean end, or the first read or write error.
func Serve(in io.Reader, out io.Writer, opts Options) error {
	if opts.Bootstrap == nil {
		return errors.New("stdio: no bootstrap function")
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	return serve(in, out, opts, bootstrapWait, flushWait)
}

func serve(in io.Reader, out io.Writer, opts Options, bootWait, outWait time.Duration) error {
	s := &server{
		opts:          opts,
		out:           newLineWriter(out, outWait),
		approvals:     make(map[event.ApprovalID]*approval),
		bootstrapWait: bootWait,
	}
	return s.run(in)
}

func (s *server) run(in io.Reader) error {
	r := bufio.NewReaderSize(in, 64<<10)
	var readErr error
	shutdownID, shutdownAsked := json.RawMessage(nil), false
	for {
		line, tooLong, err := readLine(r, maxLineBytes)
		if tooLong {
			s.replyError(nullID, protocolError(codeInvalidRequest, "request line too long"))
		} else if len(bytes.TrimSpace(line)) > 0 {
			if id, stop := s.handleLine(line); stop {
				shutdownID, shutdownAsked = id, true
				break
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}
	// No notification may follow the shutdown answer, so stop them first. This
	// also frees the event pump if it waits on a client that stopped reading,
	// so the conversation below can close.
	s.out.seal()
	s.close()
	var last any
	if shutdownAsked && shutdownID != nil {
		last = response{JSONRPC: "2.0", ID: shutdownID, Result: empty{}}
	}
	s.out.finish(last)
	writeErr := s.out.close()
	if readErr != nil {
		return readErr
	}
	return writeErr
}

// readLine reads up to and including the next newline. A line longer than
// limit is skipped to its end and reported as tooLong.
func readLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := r.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(chunk) > limit {
				tooLong = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		return line, tooLong, rerr
	}
}

// handleLine handles one request line. It reports stop when the line was a
// shutdown request, with that request's id (nil for a notification).
func (s *server) handleLine(line []byte) (id json.RawMessage, stop bool) {
	if !json.Valid(line) {
		s.replyError(nullID, protocolError(codeParseError, "parse error"))
		return nil, false
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		s.replyError(nullID, protocolError(codeInvalidRequest, "not a request object"))
		return nil, false
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if id == nil {
			id = nullID
		}
		s.replyError(id, protocolError(codeInvalidRequest, `a request needs "jsonrpc": "2.0" and a method`))
		return nil, false
	}

	switch req.Method {
	case "shutdown":
		return req.ID, true
	case "initialize":
		s.initialize(req)
		return nil, false
	}

	handler, ok := methods[req.Method]
	if !ok {
		s.replyError(req.ID, protocolError(codeMethodNotFound, "unknown method "+req.Method))
		return nil, false
	}
	rt, sessionID, rerr := s.ready()
	if rerr != nil {
		s.replyError(req.ID, rerr)
		return nil, false
	}
	result, rerr := handler(s, rt, sessionID, req.Params)
	if rerr != nil {
		s.replyError(req.ID, rerr)
		return nil, false
	}
	s.reply(req.ID, result)
	return nil, false
}

type methodFunc func(s *server, rt *Runtime, sessionID event.SessionID, params json.RawMessage) (any, *rpcError)

// methods holds every method that needs a started conversation. initialize and
// shutdown change the lifecycle and are handled in handleLine.
var methods = map[string]methodFunc{
	"turn/submit":      (*server).turnSubmit,
	"turn/interrupt":   (*server).turnInterrupt,
	"approval/respond": (*server).approvalRespond,
	"session/state":    (*server).sessionState,
}

// ready returns the live runtime, or not_initialized.
func (s *server) ready() (*Runtime, event.SessionID, *rpcError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != phaseReady {
		return nil, "", appError(errNotInitialized, "call initialize first")
	}
	return s.rt, s.sessionID, nil
}

func decodeParams(raw json.RawMessage, into any) *rpcError {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return protocolError(codeInvalidParams, "invalid params: "+err.Error())
	}
	return nil
}

// reply answers a request. A notification (no id) gets no answer.
func (s *server) reply(id json.RawMessage, result any) {
	if id == nil {
		return
	}
	s.out.send(response{JSONRPC: "2.0", ID: id, Result: result})
}

// replyError answers a request with an error. A notification gets no answer.
func (s *server) replyError(id json.RawMessage, e *rpcError) {
	if id == nil {
		return
	}
	s.out.send(response{JSONRPC: "2.0", ID: id, Error: e})
}

func (s *server) notify(method string, params any) {
	s.out.sendNotification(notification{JSONRPC: "2.0", Method: method, Params: params})
}

// ---- Lifecycle ----

// initialize starts the conversation in the background: starting a sandbox can
// take long, and the read loop has to stay free for shutdown.
func (s *server) initialize(req request) {
	var p initializeParams
	if rerr := decodeParams(req.Params, &p); rerr != nil {
		s.replyError(req.ID, rerr)
		return
	}
	if p.ProtocolVersion != ProtocolVersion {
		s.replyError(req.ID, protocolError(codeInvalidParams,
			fmt.Sprintf("unsupported protocol_version %d, this server speaks %d", p.ProtocolVersion, ProtocolVersion)))
		return
	}

	s.mu.Lock()
	if s.phase != phaseNew {
		s.mu.Unlock()
		s.replyError(req.ID, appError(errAlreadyInitialized, "initialize was already called"))
		return
	}
	s.phase = phaseStarting
	done := make(chan struct{})
	s.initDone = done
	s.mu.Unlock()

	go func() {
		defer close(done)
		state, rt, rerr := s.start(p)
		if rerr != nil {
			s.replyError(req.ID, rerr)
			return
		}
		result := initializeResult{
			ProtocolVersion: ProtocolVersion,
			Server:          serverInfo{Name: s.opts.ServerName, Version: s.opts.ServerVersion},
			State:           state,
		}
		s.mu.Lock()
		if s.phase != phaseStarting {
			// Shutdown gave up waiting for this startup. Close what it built.
			s.mu.Unlock()
			s.reply(req.ID, result)
			rt.Close()
			return
		}
		s.rt = rt
		s.sessionID = event.SessionID(state.SessionID)
		s.phase = phaseReady
		// The result is queued before the lock is released: a request sees the
		// server ready only once its answer can no longer precede the result,
		// and no event or info precedes it either, the pump starts below.
		s.reply(req.ID, result)
		s.mu.Unlock()
		rt.Facade.StartEventPump(context.Background())
		rt.Facade.RunDeferredStartup(func(note string) { s.sendInfo(rt, note) })
	}()
}

// start runs Bootstrap and subscribes to the conversation's events from its
// current head: history is read from the transcript, and replaying it would
// re-open approvals that are long answered. The pump is not running yet.
func (s *server) start(p initializeParams) (stateDTO, *Runtime, *rpcError) {
	fail := func(rerr *rpcError) (stateDTO, *Runtime, *rpcError) {
		s.mu.Lock()
		if s.phase == phaseStarting {
			s.phase = phaseNew // initialize may be sent again
		}
		s.mu.Unlock()
		return stateDTO{}, nil, rerr
	}

	rt, err := s.opts.Bootstrap(p.ResumeID, func(text string) {
		s.notify("startup/progress", progressParams{Text: text})
	})
	if err != nil {
		return fail(startupError(err))
	}

	ctx := context.Background()
	snap := rt.Facade.Snapshot()
	head := event.Seq(0)
	if hs, err := rt.Facade.SessionSnapshot(ctx, rt.Principal, snap.SessionID); err == nil {
		head = hs.LastSeq
	}
	if _, err := rt.Facade.Subscribe(ctx, rt.Principal, snap.SessionID, head, s.deliver); err != nil {
		rt.Close()
		return fail(startupError(&StartupError{Reason: ReasonSession, Err: fmt.Errorf("subscribe: %w", err)}))
	}
	state := buildState(snap, rt.Facade.Info(), rt.Facade.Consent(), head, rt.Facade.ConsumeStartupNote(), true)
	return state, rt, nil
}

// close ends the conversation. A running initialize is given bootstrapWait to
// finish so that what it started can be closed.
func (s *server) close() {
	s.mu.Lock()
	done := s.initDone
	s.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(s.bootstrapWait):
			s.logf("stdio: shutdown during startup; a sandbox may still be starting")
		}
	}
	s.mu.Lock()
	rt := s.rt
	s.rt = nil
	s.phase = phaseClosed
	s.mu.Unlock()
	if rt != nil {
		rt.Close()
	}
}

// ---- Methods ----

func (s *server) turnSubmit(rt *Runtime, sessionID event.SessionID, params json.RawMessage) (any, *rpcError) {
	var p submitParams
	if rerr := decodeParams(params, &p); rerr != nil {
		return nil, rerr
	}
	// One turn at a time. The session host would queue a second input behind
	// the running turn, which skips the rules for prompts sent mid-turn.
	s.mu.Lock()
	if s.turnActive {
		s.mu.Unlock()
		return nil, appError(errTurnInProgress, "a turn is running")
	}
	s.turnActive = true
	s.mu.Unlock()

	ack, err := rt.Facade.SubmitInput(context.Background(), rt.Principal, core.SubmitInputRequest{
		SessionID:  sessionID,
		Text:       p.Text,
		ReadAction: p.ReadAction,
		RequestID:  p.RequestID,
	})
	if err != nil {
		s.mu.Lock()
		s.turnActive = false
		s.mu.Unlock()
		return nil, facadeError(err)
	}
	return submitResult{TurnID: string(ack.TurnID)}, nil
}

func (s *server) turnInterrupt(rt *Runtime, sessionID event.SessionID, _ json.RawMessage) (any, *rpcError) {
	err := rt.Facade.Interrupt(context.Background(), rt.Principal, sessionID)
	// Nothing in flight: a stop that crosses with the end of the turn has
	// nothing left to do, which is not an error for the client.
	if err != nil && !errors.Is(err, core.ErrInvalidStateTransition) {
		return nil, facadeError(err)
	}
	return empty{}, nil
}

func (s *server) approvalRespond(rt *Runtime, sessionID event.SessionID, params json.RawMessage) (any, *rpcError) {
	var p approvalParams
	if rerr := decodeParams(params, &p); rerr != nil {
		return nil, rerr
	}
	outcome := core.ApprovalOutcome(p.Outcome)
	switch outcome {
	case core.ApprovalDeny, core.ApprovalAllowOnce, core.ApprovalAllowReadsOnce, core.ApprovalGrantTool:
	default:
		return nil, protocolError(codeInvalidParams, fmt.Sprintf("unknown outcome %q", p.Outcome))
	}
	id := event.ApprovalID(p.ApprovalID)

	s.mu.Lock()
	a := s.approvals[id]
	if a == nil {
		s.mu.Unlock()
		return nil, appError(errApprovalNotFound, "no such approval in the running turn")
	}
	if answered := a.answered; answered != "" {
		s.mu.Unlock()
		return resolvedAs(answered, p.Outcome)
	}
	// Only what the request offered. The terminal UI enforces this in its key
	// handler; a pipe client must not be able to skip it.
	offered := true
	switch outcome {
	case core.ApprovalAllowReadsOnce:
		offered = a.readAction
	case core.ApprovalGrantTool:
		offered = a.grantEligible
	}
	s.mu.Unlock()
	if !offered {
		return nil, appError(errApprovalNotOffered, fmt.Sprintf("the approval does not offer %q", p.Outcome))
	}

	err := rt.Facade.RespondToApproval(context.Background(), rt.Principal, core.ApprovalDecision{
		SessionID:  sessionID,
		ApprovalID: id,
		Outcome:    outcome,
		Reason:     p.Reason,
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.Is(err, core.ErrApprovalNotFound) || errors.Is(err, core.ErrApprovalAlreadyResolved) {
		// The session no longer waits for an approval this server still holds
		// as open: an interrupt declined it, and the approval_resolved event
		// that says so has not passed through here yet.
		if a.answered == "" {
			a.answered = string(core.ApprovalDeny)
		}
		return resolvedAs(a.answered, p.Outcome)
	}
	if err != nil {
		return nil, facadeError(err)
	}
	if a.answered == "" {
		a.answered = p.Outcome
	}
	// The event may already have said otherwise: the session accepts an answer
	// that crosses with an interrupt and declines all the same.
	return resolvedAs(a.answered, p.Outcome)
}

// resolvedAs answers a request for an approval that is resolved: the same
// outcome is a success, any other one is refused.
func resolvedAs(answered, asked string) (any, *rpcError) {
	if answered == asked {
		return empty{}, nil
	}
	return nil, appError(errApprovalResolved, "the approval was already resolved as "+answered)
}

func (s *server) sessionState(rt *Runtime, sessionID event.SessionID, params json.RawMessage) (any, *rpcError) {
	var p stateParams
	if rerr := decodeParams(params, &p); rerr != nil {
		return nil, rerr
	}
	withTranscript := p.Transcript == nil || *p.Transcript
	lastSeq := event.Seq(0)
	if hs, err := rt.Facade.SessionSnapshot(context.Background(), rt.Principal, sessionID); err == nil {
		lastSeq = hs.LastSeq
	}
	return buildState(rt.Facade.Snapshot(), rt.Facade.Info(), rt.Facade.Consent(), lastSeq, "", withTranscript), nil
}

// ---- Events ----

// deliver is the event pump's callback: it runs on the pump's goroutine, once
// per event, in order.
func (s *server) deliver(ev event.Event) {
	s.observe(ev)
	params, err := buildEvent(ev)
	if err != nil {
		s.logf("%v", err)
		return
	}
	s.notify("event", params)
	// Model, context use and cost change with a turn and raise no event of
	// their own.
	if ev.Kind == event.KindTurnCompleted {
		s.mu.Lock()
		rt := s.rt
		s.mu.Unlock()
		if rt != nil {
			s.sendInfo(rt, "")
		}
	}
}

func (s *server) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.opts.Log, format+"\n", args...)
}

// observe keeps the turn and approval state the method handlers check.
func (s *server) observe(ev event.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p := ev.Payload.(type) {
	case event.TurnStarted:
		s.turnActive = true
	case event.TurnCompleted:
		// With WorkflowWillContinue the host has the next step queued already.
		// A session_error does not free the turn a second time: it follows the
		// turn_completed of a failed turn and could arrive after the client has
		// submitted the next one.
		s.turnActive = p.WorkflowWillContinue
		for id, a := range s.approvals {
			if a.answered != "" {
				delete(s.approvals, id)
			}
		}
	case event.ApprovalRequested:
		s.approvals[p.ApprovalID] = &approval{readAction: p.ReadAction, grantEligible: p.GrantEligible}
	case event.ApprovalResolved:
		if a := s.approvals[p.ApprovalID]; a != nil {
			a.answered = wireOutcome(p.Outcome)
		}
	}
}

// wireOutcome maps approval_resolved.Outcome back to the outcome a client
// sends in approval/respond.
func wireOutcome(resolved string) string {
	switch resolved {
	case "approved":
		return string(core.ApprovalAllowOnce)
	case "allowed_reads":
		return string(core.ApprovalAllowReadsOnce)
	case "granted":
		return string(core.ApprovalGrantTool)
	default:
		return string(core.ApprovalDeny)
	}
}

// sendInfo sends the state that changes without an event. It does nothing once
// rt is no longer the live conversation.
func (s *server) sendInfo(rt *Runtime, note string) {
	s.mu.Lock()
	live := s.phase == phaseReady && s.rt == rt
	s.mu.Unlock()
	if !live {
		return
	}
	snap := rt.Facade.Snapshot()
	s.notify("info", infoParams{
		Info:     buildInfo(rt.Facade.Info()),
		Consent:  buildConsent(rt.Facade.Consent()),
		Workflow: buildWorkflow(snap.Workflow),
		Queued:   []queuedPrompt{},
		Note:     note,
	})
}

// ---- Output ----

// lineWriter owns the output stream: one goroutine writes, so lines never
// interleave, and a slow reader holds back the producers instead of growing a
// buffer without bound.
type lineWriter struct {
	w    io.Writer
	wait time.Duration
	ch   chan []byte
	// gate is a one-slot semaphore that serialises producers, so that seal
	// and finish take effect between two lines.
	gate chan struct{}
	// sealing is closed by seal: a notification waiting for room gives up.
	sealing chan struct{}
	// quit is closed by stop: every producer gives up and the loop writes
	// what is queued and ends.
	quit chan struct{}
	done chan struct{}

	sealOnce sync.Once
	quitOnce sync.Once

	// Guarded by gate.
	sealed   bool
	finished bool

	errMu sync.Mutex
	err   error
}

func newLineWriter(w io.Writer, wait time.Duration) *lineWriter {
	lw := &lineWriter{
		w:       w,
		wait:    wait,
		ch:      make(chan []byte, 256),
		gate:    make(chan struct{}, 1),
		sealing: make(chan struct{}),
		quit:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go lw.loop()
	return lw
}

func (lw *lineWriter) loop() {
	defer close(lw.done)
	for {
		select {
		case b := <-lw.ch:
			lw.write(b)
		case <-lw.quit:
			for {
				select {
				case b := <-lw.ch:
					lw.write(b)
				default:
					return
				}
			}
		}
	}
}

// write writes one line. After the first failure (the parent is gone) the
// rest is discarded, so producers never block on a dead pipe.
func (lw *lineWriter) write(b []byte) {
	lw.errMu.Lock()
	failed := lw.err != nil
	lw.errMu.Unlock()
	if failed {
		return
	}
	if _, err := lw.w.Write(b); err != nil {
		lw.setErr(err)
	}
}

func (lw *lineWriter) setErr(err error) {
	lw.errMu.Lock()
	if lw.err == nil {
		lw.err = err
	}
	lw.errMu.Unlock()
}

// send queues a response.
func (lw *lineWriter) send(v any) { lw.enqueue(v, false) }

// sendNotification queues a notification; it is dropped once the writer is
// sealed.
func (lw *lineWriter) sendNotification(v any) { lw.enqueue(v, true) }

func (lw *lineWriter) enqueue(v any, isNotification bool) {
	b, ok := encodeLine(v)
	if !ok {
		return
	}
	select {
	case lw.gate <- struct{}{}:
	case <-lw.quit:
		return
	}
	defer func() { <-lw.gate }()
	if lw.finished || (isNotification && lw.sealed) {
		return
	}
	// Only a notification gives up when the writer is sealed; a response
	// waits for room until the writer stops.
	var sealing <-chan struct{}
	if isNotification {
		sealing = lw.sealing
	}
	select {
	case lw.ch <- b:
	case <-sealing:
	case <-lw.quit:
	}
}

func encodeLine(v any) ([]byte, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		// Every wire type is a plain struct; this cannot fail for them.
		return nil, false
	}
	return append(b, '\n'), true
}

// acquire takes the gate. It gives up after lw.wait: a response is then stuck
// behind a client that does not read, and the writer is stopped.
func (lw *lineWriter) acquire() bool {
	t := time.NewTimer(lw.wait)
	defer t.Stop()
	select {
	case lw.gate <- struct{}{}:
		return true
	case <-lw.quit:
		return false
	case <-t.C:
		lw.setErr(errOutputStuck)
		lw.stop()
		return false
	}
}

// seal stops notifications; responses still pass. No notification is queued
// after seal returns, and one that waits for room is released.
func (lw *lineWriter) seal() {
	lw.sealOnce.Do(func() { close(lw.sealing) })
	if lw.acquire() {
		lw.sealed = true
		<-lw.gate
	}
}

// finish queues last (nil for none) as the final line; whatever a producer
// sends afterwards is dropped.
func (lw *lineWriter) finish(last any) {
	if !lw.acquire() {
		return
	}
	defer func() { <-lw.gate }()
	lw.finished = true
	b, ok := encodeLine(last)
	if last == nil || !ok {
		return
	}
	t := time.NewTimer(lw.wait)
	defer t.Stop()
	select {
	case lw.ch <- b:
	case <-lw.quit:
	case <-t.C:
		lw.setErr(errOutputStuck)
		lw.stop()
	}
}

func (lw *lineWriter) stop() {
	lw.quitOnce.Do(func() { close(lw.quit) })
}

// close writes what is queued, stops the writer and returns the first write
// error. A client that does not read is given lw.wait.
func (lw *lineWriter) close() error {
	lw.stop()
	t := time.NewTimer(lw.wait)
	defer t.Stop()
	select {
	case <-lw.done:
	case <-t.C:
		lw.setErr(errOutputStuck)
	}
	lw.errMu.Lock()
	defer lw.errMu.Unlock()
	return lw.err
}
