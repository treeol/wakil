# Plan: stdio protocol for a desktop GUI (`wakil stdio`)

Status: written against `master` `7c64562` (v0.8.19). The first part is
implemented; [../stdio.md](../stdio.md) describes what exists and lists what is
still missing.

## 1. Goal and non-goals

Goal: a desktop GUI can drive one Wakil conversation the way the TUI does:
streamed answers, tool activity, approvals, subagent tabs, slash commands,
`/new`, `/resume`, `/handoff`. The GUI starts `wakil stdio` as a child process
and talks to it over the child's stdin and stdout.

Non-goals:

- No daemon, no socket, no HTTP, no auth. ADR 0001 removed that stack and this
  plan does not bring it back. The process lives exactly as long as its parent
  keeps the pipes open.
- No change to `wakil run`. Its JSON-lines output and exit codes
  (`docs/headless.md`) stay as they are.
- No new agent behaviour. Every method maps to something the TUI already calls.

## 2. What exists (read in the code)

- **The seam.** `internal/tui` never imports `internal/agent`. It talks to
  `sessionclient.Facade` and `sessionclient.ConversationManager`
  (`internal/core/sessionclient/facade.go`); `internal/wiring` implements both.
- **Commands are data.** `SubmitInput`, `RespondToApproval`, `Interrupt`,
  `DispatchCommand` take values and return values. Approvals have no reply
  channel: the turn parks (`in.ParkApproval` in `newHostConfirmer`,
  `internal/wiring/hostturn.go`) until `RespondToApproval` arrives.
- **Events are data.** 35 kinds in `internal/core/event/event.go`: 23 durable
  (sequenced, replayable) and 12 ephemeral (`Seq == 0`, may be dropped under
  backpressure). One envelope: `SessionID`, `Seq`, `Ts`, `Kind`, `Payload`.
- **A JSON codec exists.** `event.MarshalPayload` / `UnmarshalPayload`
  (`internal/core/event/codec.go`, encoding id `json-v1`) already serialise
  every payload for the SQLite event log.
- **The TUI attaches live-only.** `BootstrapTUI` / `SubscribeLive`
  (`internal/wiring/bootstrap_tui.go`) subscribe at the session's current durable
  head and hydrate the view from `Facade.Snapshot().Conv`. Replaying history
  would re-open dead approval gates.
- **Some state changes emit no event.** Slash commands mutate facade state
  directly; the TUI re-reads `Snapshot()` and `Info()` on demand
  (`applyCommandResult`, `internal/tui/tui_wiring_loop.go`).
- **`wakil run` cannot serve a GUI.** It prints `output`, `warning`, `error`,
  `tokens` and `done` records only (`internal/wiring/headless.go`) and declines
  every call that needs confirmation, because nothing can answer.
- **Stdout discipline is already tested.** `e2eAssertStdioClean`
  (`cmd/wakil/e2e_stdio_test.go`) fails a test when anything writes to
  stdout or stderr out of band.

## 3. Decisions

| # | Decision | Why |
|---|---|---|
| D1 | JSON-RPC 2.0, one JSON object per line, UTF-8, `\n` terminated. | Requests need ids, results and errors. Codex app-server and the Agent Client Protocol use the same framing, so a later ACP adapter stays thin. |
| D2 | Requests go client → server only. The server sends responses and notifications, never requests. | Matches the core rule that events are data-only. An approval is an event plus a later command, not a blocking call. |
| D3 | One process = one workspace = one live conversation. A GUI with several open conversations starts several processes. | It is what the TUI does (one facade at a time, rotation swaps it). No session multiplexing to design or test. |
| D4 | Event payloads go on the wire byte-identical to `json-v1` (Go field names, e.g. `ToolCallID`). Envelope and protocol-owned objects use `snake_case`. | One codec, already covered by tests. The cost is mixed casing; see open question Q1. |
| D5 | The server runs the follow-ups of a slash command (submit, rotate, side question) itself. | Today that logic lives in the TUI. Ordering matters (handoff must subscribe before it submits) and every client would otherwise copy it. |
| D6 | The server owns the mid-turn rules (section 10). | They are safety rules. A client must not be able to skip them by accident. |
| D7 | The command is `wakil stdio`, not `wakil serve`. | `serve` was one of the commands ADR 0001 removed. The name states the transport and promises no listener. |

## 4. Transport and framing

- stdin: requests from the client. stdout: responses and notifications only.
  stderr: human-readable diagnostics (startup banner, as `wakil run` does).
- A line is one complete JSON-RPC message. No batching. No `Content-Length`
  headers.
- One writer goroutine owns stdout, so lines never interleave.
- Requests may overlap. A response carries the request's `id`. Do not assume a
  response arrives before the events it causes; correlate by `turn_id`.
- EOF on stdin is a shutdown request.

## 5. Lifecycle

```
client                               wakil stdio
  | -- initialize ------------------->  |  load config, resolve sandbox
  | <-- startup/progress (0..n) ------  |  new executor, manager, conversation
  | <-- result {state} ---------------  |  subscribe at head, start pump
  | <-- info -------------------------  |  when deferred startup finishes
  | -- turn/submit ------------------>  |
  | <-- result {turn_id} -------------  |
  | <-- event ... --------------------  |
  | -- shutdown --------------------->  |  close facade and executor, exit 0
```

- Before `initialize` succeeds every other method fails with `not_initialized`.
- `initialize` does what `runTUI` does in its bootstrap Cmd (`cmd/wakil/main.go`):
  `wiring.NewExecutor`, then `NewConversationManager`, then `NewConversation` or
  `ResumeConversation`. Progress texts mirror `tui.SendLoadingProgress`.
- After the result the server calls `RunDeferredStartup` itself and sends one
  `info` notification when it is done.
- The first-run sandbox acknowledgement (ADR 0009) is never offered here.
  `wakil stdio` counts as non-interactive: an unacknowledged project fails
  `initialize` with `startup_failed` / `sandbox_unacknowledged`, and the user
  runs `wakil sandbox trust` in a terminal. The protocol has no method that
  writes an acknowledgement.

## 6. Methods

| Method | Params | Result | Maps to |
|---|---|---|---|
| `initialize` | `protocol_version`, `client {name, version}`, `resume_id?` | `protocol_version`, `server {name, version}`, `state` | bootstrap (section 5) |
| `turn/submit` | `text`, `read_action?`, `request_id?` | `{turn_id}` or `{queued: true, position}` | `Facade.SubmitInput` |
| `turn/interrupt` | none | `{}` | `Facade.Interrupt` |
| `approval/respond` | `approval_id`, `outcome`, `reason?` | `{}` | `Facade.RespondToApproval` |
| `command/dispatch` | `line` | command result (below) | `Facade.DispatchCommand` plus follow-ups |
| `conversation/rotate` | `type`, `session_id?`, `proceed?` | `{}` (accepted) | `ConversationManager` |
| `session/state` | `transcript?` (default true) | `state` | `Facade.Snapshot`, `Info`, `Consent` |
| `sessions/list` | `all?`, `reconcile?` | `{sessions, hidden}` | `Facade.ListSessions` |
| `images/set` | `images [{path?, data_url, mime, size}]` | `{}` | `Facade.ReplacePendingImages` |
| `shutdown` | none | `{}`, then exit 0 | `ConversationManager.Close`, executor close |

### `state`

Returned by `initialize`, `session/state` and inside `conversation/rotated`.

```json
{
  "session_id": "ses_…", "chat_id": "…", "title": "", "workspace": "/home/u/proj",
  "backend": "openrouter", "model": "…", "last_seq": 41,
  "transcript": [ {"role": "user", "content": "…"},
                  {"role": "assistant", "content": null, "tool_calls": [ … ]},
                  {"role": "tool", "tool_call_id": "…", "name": "run_shell", "content": "…"} ],
  "consent": {"auto_approve": false, "allow_destructive": false, "allow_reads": false,
              "pending_auto_grant": false, "pending_destructive_grant": false},
  "workflow": null,
  "queued": [],
  "startup_note": "",
  "info": { … }
}
```

- `transcript` is `ClientSnapshot.Conv`: `proxy.Message` values in the OpenAI
  chat shape the code already marshals. `Images` has `json:"-"`, so the server
  must add an explicit `images` list (path, mime, size) for display.
- `info` carries the fields of `sessionclient.InfoSnapshot` the status line and
  info panel show: endpoint, cwd, executor mode, model and backend selection,
  context limit and usage, MCP servers, grounding, costs. `Costs` is a
  synchronised `*proxy.CostTracker` today; the wire needs a plain DTO.

### `command/dispatch` result

```json
{"handled": true, "notice": "…", "quit": false,
 "resume_picker": false, "clipboard_image": false,
 "compacted": false, "rewound": false, "rotating": false,
 "turn_id": "trn_…", "op_id": "op_…", "info": { … }}
```

What the server does itself (D5), mirroring `applyCommandResult`:

- `Submit` → submits the turn and returns its `turn_id`.
- `Rotate` → starts the rotation, returns `rotating: true`; the outcome arrives
  as `conversation/rotated` or `conversation/rotation_failed`.
- `SideQuestion` → starts it, returns `op_id`; progress and completion arrive as
  `side_question_progress` / `side_question_completed` events.

What stays with the client:

- `notice`: show it. `quit`: call `shutdown`.
- `resume_picker`: call `sessions/list` and show a picker.
- `clipboard_image`: read the host clipboard, then `images/set`.
- `rewound`: the transcript was truncated; call `session/state` and rebuild.

### `conversation/rotate`

`type` is `new`, `resume` (needs `session_id`, an id or unique prefix) or
`handoff` (`proceed` auto-starts the continuation turn). The call returns as
soon as the rotation is accepted. Exactly one notification follows:

- `conversation/rotated` `{type, state, note}`: the old conversation is closed,
  its events have stopped, and every later event carries the new `session_id`.
  For `handoff` with `proceed` the server submits the continuation only after the
  new subscription is live (`ConsumePendingContinuation`), as `applyRotation`
  does.
- `conversation/rotation_failed` `{type, error, note}`: the old conversation is
  still live.

While a rotation runs, `turn/submit`, `command/dispatch` and a second
`conversation/rotate` fail with `rotation_in_progress`.

## 7. Notifications

| Method | Params | When |
|---|---|---|
| `event` | envelope (section 8) | every event of the live conversation |
| `startup/progress` | `{text}` | during `initialize` |
| `info` | `{info, consent, workflow, queued}` | after deferred startup, after each `turn_completed`, after each handled command |
| `conversation/rotated` | `{type, state, note}` | a rotation finished |
| `conversation/rotation_failed` | `{type, error, note}` | a rotation failed |

`info` exists because the TUI polls `Info()` and `Consent()` on every render and
a pipe client cannot. The three trigger points are the places where that state
changes without an event.

## 8. Events on the wire

```json
{"jsonrpc": "2.0", "method": "event", "params": {
  "session_id": "ses_…", "seq": 17, "ts": "2026-12-03T10:15:04.211Z",
  "kind": "tool_call_completed", "class": "durable",
  "payload": {"ToolCallID": "tcl_…", "Name": "run_shell", "Status": "ok",
              "ResultPreview": "…", "DurationMs": 412, "ToolLine": "…"}}}
```

- `payload` is the output of `event.MarshalPayload(kind, payload)`.
- `class` is `durable` or `ephemeral`. Durable `seq` values are contiguous per
  session. Ephemeral events have `seq` 0 and may be dropped; a client must not
  build state that cannot be rebuilt without them.
- `TenantID` is not sent; the process always runs as `core.EmbeddedPrincipal()`.
- A client ignores kinds and payload fields it does not know.
- Subscription gaps are the server's problem: `EventPump` already resubscribes
  from the last durable `seq` (`internal/wiring/event_pump.go`).

Conventions a client has to know (they are code conventions today, not types):

- `tool_call_started.ArgDigest` holds the display command, not a hash
  (`internal/wiring/projection.go`).
- `tool_call_completed.ToolLine` is the prebuilt one-line summary; `ResultPreview`
  is bounded.
- `subagent_progress` with `Text == "[active]"` means queued → running; with
  `Finished == true` it is the early display-only completion.
- `turn_completed.Outcome` is `complete`, `empty`, `stream_error` or `cancelled`;
  `WorkflowWillContinue` means the host has already queued the next step.
- User input is authoritative in `user_message_committed`; a client may render
  from it instead of echoing locally.

## 9. Approvals

1. `approval_requested` arrives: `ApprovalID`, `ToolName`, `Headline`, `Detail`,
   `ReadAction`, `GrantEligible`. The turn is parked.
2. The client answers with `approval/respond`:

   | `outcome` | Shown when | `approval_resolved.Outcome` |
   |---|---|---|
   | `deny` | always | `declined` |
   | `allow_once` | always | `approved` |
   | `allow_reads_once` | `ReadAction` is true | `allowed_reads` |
   | `grant_tool` | `GrantEligible` is true | `granted` |

3. `approval_resolved` arrives and the turn continues.

- Policy rules, session grants and `/auto` are evaluated before step 1; an
  auto-approved call produces a `session_note`, not an approval.
- `turn/interrupt` while parked resolves the approval as declined with the
  system principal as resolver.
- A second answer with the same outcome is accepted; a different outcome fails
  with `approval_already_resolved`.
- `approval/respond` never accepts an outcome the event did not offer
  (`allow_reads_once` without `ReadAction`, `grant_tool` without `GrantEligible`).
  The TUI enforces this on the key handler today; the server must.

## 10. Mid-turn rules the server owns

These live in `handleKey` and `finishWiringTurn` (`internal/tui`) today. They
move behind the protocol so that every client gets them.

- **Prompt queue.** `turn/submit` while a turn runs is held by the server and
  answered with `{queued: true, position}`. When a turn ends with outcome
  `complete`, `cancelled` or `empty` and `WorkflowWillContinue` is false, the
  server submits the first queued prompt; the next one follows that turn's end.
  Nothing is flushed after `stream_error`. `/queue`, `/queue clear` and
  `/queue drop N` act on this queue.
- **Cancel-and-send.** `turn/submit` with plain text while the turn is suspended
  on async work (`turn_suspended`) interrupts the turn and queues the prompt;
  it is sent when `turn_completed{cancelled}` arrives.
- **`/auto` mid-turn.** Turning auto off applies at once (`RevokeAuto`). Turning
  it on is deferred: it applies when a turn ends with outcome `complete` and
  `WorkflowWillContinue` false, before the queue is flushed. A second `/auto`
  cancels the pending grant. The same holds for `/auto destructive`, which also
  needs auto to be on. `consent.pending_auto_grant` and
  `consent.pending_destructive_grant` report the deferred state.
- **Other slash commands mid-turn.** `/auto`, `/queue` and `/ask` are accepted
  while a turn runs; every other command fails with `turn_in_progress`. (`/info`
  is also allowed in the TUI, but it only toggles the TUI's own panel; a GUI
  handles its panel locally.)

## 11. Errors

JSON-RPC codes `-32700`, `-32600`, `-32601`, `-32602` keep their standard
meaning. Application errors use code `-32000` and a stable string in
`error.data.code`:

| `data.code` | From |
|---|---|
| `not_initialized`, `already_initialized` | lifecycle |
| `startup_failed` (`data.reason`: `no_config`, `sandbox_unacknowledged`, `executor`, `resume_not_found`) | `initialize` |
| `session_closed`, `session_busy`, `invalid_input` | `core.ErrSessionClosed`, `ErrSessionBusy`, `ErrInvalidInput` |
| `approval_not_found`, `approval_already_resolved`, `approval_outcome_not_offered` | approvals |
| `rotation_in_progress`, `turn_in_progress` | sections 6 and 10 |

`error.message` is the Go error text, for logs. Clients branch on `data.code`.

## 12. Example exchange

```
→ {"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocol_version":1,"client":{"name":"wakil-desktop","version":"0.1.0"}}}
← {"jsonrpc":"2.0","method":"startup/progress","params":{"text":"starting container…"}}
← {"jsonrpc":"2.0","id":1,"result":{"protocol_version":1,"server":{"name":"wakil","version":"0.8.19"},"state":{…}}}
→ {"jsonrpc":"2.0","id":2,"method":"turn/submit","params":{"text":"run the tests"}}
← {"jsonrpc":"2.0","id":2,"result":{"turn_id":"trn_01"}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":2,"kind":"user_message_committed","class":"durable","payload":{"TurnID":"trn_01","Text":"run the tests"},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":3,"kind":"turn_started","class":"durable","payload":{"TurnID":"trn_01","TurnIndex":1},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":0,"kind":"message_delta","class":"ephemeral","payload":{"Text":"I'll run "},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":4,"kind":"approval_requested","class":"durable","payload":{"ApprovalID":"apr_01","ToolName":"run_shell","Headline":"…","Detail":"go test ./...","ReadAction":false,"GrantEligible":true},…}}
→ {"jsonrpc":"2.0","id":3,"method":"approval/respond","params":{"approval_id":"apr_01","outcome":"allow_once"}}
← {"jsonrpc":"2.0","id":3,"result":{}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":5,"kind":"approval_resolved","class":"durable","payload":{"ApprovalID":"apr_01","Outcome":"approved","Reason":"","Resolver":"usr_local"},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":6,"kind":"tool_call_started","class":"durable","payload":{"TurnID":"trn_01","ToolCallID":"tcl_01","Name":"run_shell","ArgDigest":"go test ./..."},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":7,"kind":"tool_call_completed","class":"durable","payload":{"ToolCallID":"tcl_01","Name":"run_shell","Status":"ok","ResultPreview":"ok …","DurationMs":8120,"ToolLine":"…"},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":8,"kind":"message_committed","class":"durable","payload":{"TurnID":"trn_01","Text":"All tests pass."},…}}
← {"jsonrpc":"2.0","method":"event","params":{"seq":9,"kind":"turn_completed","class":"durable","payload":{"TurnID":"trn_01","Outcome":"complete","Warn":"","WorkflowWillContinue":false},…}}
← {"jsonrpc":"2.0","method":"info","params":{…}}
```

The sequence numbers, ids and the exact order of `user_message_committed` and
`turn_started` are illustrative; they were not captured from a run.

## 13. What the implementation touches

- `cmd/wakil/stdio.go`: the subcommand, next to `run.go`. Config load and
  `wiring.ResolveSandbox` as for `wakil run`; banner to stderr.
- `internal/wiring/stdio_server.go`: read loop, single writer, method table,
  wire DTOs for `state` and `info`. Uses `NewExecutor`,
  `NewConversationManager` and the facade; imports nothing from `internal/tui`.
- The follow-up and mid-turn logic of sections 6 and 10 moves out of
  `internal/tui` into a place both the TUI and the server can call, or is
  written twice. Sharing it is the larger change and the safer one.
- Tests in the style of `cmd/wakil/e2e_*_test.go`: fake SSE model, drive the
  process over pipes, assert on the lines. `e2eAssertStdioClean` covers stdout.
- `docs/stdio.md` once the protocol is implemented; this file is the plan.

## 14. Open questions

- **Q1. Payload casing.** D4 keeps Go field names in payloads. The alternative is
  JSON tags or wire DTOs for all 35 payloads, which changes the stored `json-v1`
  encoding or doubles the types.
- **Q2. Two processes in one workspace.** D3 assumes a GUI may run several
  `wakil stdio` processes in the same folder. Not checked: whether two live
  conversations share a sandbox session, staging store or repo state safely.
- **Q3. Windows.** `go build ./cmd/wakil` fails on windows/amd64
  (`internal/exec`, `internal/sandbox/hisn/ctl`, `internal/browser` use
  Unix-only syscalls). A Windows GUI would start `wakil stdio` inside WSL; the
  pipes pass through.
- **Q4. Transcript shape.** Sending `proxy.Message` as-is makes the GUI rebuild
  what `convItemsFrom` builds for the TUI. A server-side item list would be
  shared but is a new type.
- **Q5. Where the shared mid-turn logic lives** (section 13, third point).
- **Q6. First-run acknowledgement in a GUI.** Section 5 keeps the sandbox risk
  acknowledgement in the terminal, so a GUI can only show the failure, name
  `wakil sandbox trust` and retry `initialize`. A GUI has a person at the screen;
  a method that returns the capability labels and writes the acknowledgement
  after an explicit yes would match the inline offer of the TUI (ADR 0009), but
  it lets a non-tty client write `risk_ack`.

## 15. Later

Not part of this plan: an ACP adapter (`initialize`, `session/new`,
`session/prompt`, `session/update`, `session/request_permission`) for Zed and
JetBrains; durable replay over the pipe (`Facade.ListEvents`); completion
sources for `@` and slash commands; cancelling a side question by `op_id`.
