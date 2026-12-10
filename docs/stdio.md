# Driving Wakil from another program: `wakil stdio`

`wakil stdio` runs one conversation for a parent process, for example a desktop
GUI. The parent starts it as a child, writes requests to the child's stdin and
reads answers and events from its stdout. There is no socket, no port and no
daemon; the process ends when the parent sends `shutdown` or closes stdin.

```sh
wakil stdio [flags]
```

Flags are parsed like the interactive command's (`--config`, `--model`, …).
The working directory of the process is the workspace. Source:
`cmd/wakil/stdio.go` (the subcommand), `internal/wiring/stdio.go` (startup) and
`internal/stdio` (the protocol).

This is the first part of the protocol planned in
[plans/stdio-protocol.md](plans/stdio-protocol.md). It covers one conversation
from start to shutdown: turns, events, approvals and state. What is still
missing is listed under [Not implemented yet](#not-implemented-yet).

## Transport

- JSON-RPC 2.0, one JSON object per line, UTF-8, `\n` terminated. No batching.
- stdin carries requests. stdout carries responses and notifications, nothing
  else. stderr carries diagnostics for a person (the startup banner, warnings).
- Only the client sends requests. The server answers and sends notifications.
- A request without an `id` is a notification and is never answered.
- A response may arrive after the events its request caused. Match turns by
  `turn_id`, not by order.
- A line longer than 64 MiB is refused with `-32600`.

## Lifecycle

```
client                               wakil stdio
  | -- initialize ------------------->  |  config, sandbox, executor, session
  | <-- startup/progress (0..n) ------  |
  | <-- result {state} ---------------  |
  | <-- info -------------------------  |  when the deferred startup finishes
  | -- turn/submit ------------------>  |
  | <-- result {turn_id} -------------  |
  | <-- event ... --------------------  |
  | -- shutdown --------------------->  |  close the session and the sandbox
  | <-- result {} --------------------  |  last line, then exit 0
```

- Before `initialize` succeeds every other method fails with `not_initialized`.
- `initialize` runs in the background. `shutdown` is accepted while it runs:
  the server lets the startup finish (up to 30 s), closes what it started and
  then answers.
- A failed `initialize` may be sent again, for example after the user ran
  `wakil sandbox trust`.
- End of input on stdin is a shutdown without an answer.
- The config is loaded by `initialize`, not at process start, so a missing or
  broken config is an answer the client can show.
- `"approval": "auto"` in the config file is not applied, as for `wakil run`.
- The first-run sandbox acknowledgement
  ([ADR 0009](adr/0009-first-run-risk-acknowledgement.md)) is never offered
  here. An unacknowledged workspace fails `initialize` with the reason
  `sandbox_unacknowledged`; the user runs `wakil sandbox trust` in a terminal.

## Methods

| Method | Params | Result |
|---|---|---|
| `initialize` | `protocol_version` (must be `1`), `client {name, version}`, `resume_id?` | `protocol_version`, `server {name, version}`, `state` |
| `turn/submit` | `text`, `read_action?`, `request_id?` | `{turn_id}` |
| `turn/interrupt` | none | `{}` |
| `approval/respond` | `approval_id`, `outcome`, `reason?` | `{}` |
| `session/state` | `transcript?` (default `true`) | `state` |
| `shutdown` | none | `{}`, then the process exits with code 0 |

`resume_id` is a session id or a unique prefix of one. Without it a new session
starts.

`turn/submit` sends the text as it is. While a turn runs it fails with
`turn_in_progress`; the server never hands a second prompt to the running
session.

`turn/interrupt` succeeds when no turn runs, so a stop that crosses with the
end of a turn is not an error.

At shutdown a client that no longer reads stdout is given 5 s; then the
session is closed and the process exits without writing the rest.

### `state`

```json
{
  "session_id": "ses_…", "chat_id": "…", "title": "", "workspace": "/home/u/proj",
  "backend": "openrouter", "model": "…", "last_seq": 41,
  "transcript": [ {"role": "user", "content": "…", "images": [{"path": "a.png", "mime": "image/png", "size": 2048}]},
                  {"role": "assistant", "content": null, "tool_calls": [{"id": "…", "type": "function", "function": {"name": "run_shell", "arguments": "{…}"}}]},
                  {"role": "tool", "tool_call_id": "…", "name": "run_shell", "content": "…"} ],
  "consent": {"auto_approve": false, "allow_destructive": false, "allow_reads": false,
              "pending_auto_grant": false, "pending_destructive_grant": false},
  "workflow": null,
  "queued": [],
  "startup_note": "",
  "info": { … }
}
```

- `last_seq` is the last durable event of the session. Events sent after
  `initialize` start above it; older ones are in `transcript`.
- `transcript` holds the messages in the OpenAI chat shape. An attached image
  is listed by path, MIME type and size; its data is not sent. Messages with
  the role `system` are Wakil's own instructions to the model, put in front
  when the first turn starts; a client would not show them.
- `startup_note` is filled in the `initialize` result only.
- `queued` is always empty and both `pending_*` fields are always `false` until
  the prompt queue and `/auto` exist here.
- `info` is what the terminal UI shows in its status line and info panel:
  endpoint (`base_url`), `cwd`, `exec_mode`, the models in use, `context`
  (`limit`, `usable`, `used`, `exact`, `source`), `mcp_servers`, `grounding`
  and `costs` (`total_usd` and one row per source with calls, tokens and cost).

### Approvals

1. An `approval_requested` event arrives. The turn waits.
2. The client answers with `approval/respond`:

   | `outcome` | Accepted when | `approval_resolved.Outcome` |
   |---|---|---|
   | `deny` | always | `declined` |
   | `allow_once` | always | `approved` |
   | `allow_reads_once` | the request has `ReadAction: true` | `allowed_reads` |
   | `grant_tool` | the request has `GrantEligible: true` | `granted` |

3. An `approval_resolved` event arrives and the turn goes on.

An outcome the request did not offer fails with `approval_outcome_not_offered`
and does not reach the session. A second answer with the same outcome
succeeds; a different one fails with `approval_already_resolved`. This also
holds when the approval was resolved without the client: `turn/interrupt`
declines a waiting approval. The `approval_resolved` event decides how an
approval ended: an answer that crosses with an interrupt can be accepted and
still end as `declined`. Once the turn has ended its approvals are forgotten
(`approval_not_found`).

## Notifications

| Method | Params | When |
|---|---|---|
| `event` | the envelope below | every event of the conversation, in order |
| `startup/progress` | `{text}` | while `initialize` runs |
| `info` | `{info, consent, workflow, queued, note?}` | when the deferred startup has finished, and after every `turn_completed` |

`info` exists because model, context use and costs change without an event.
`note` is a text for the user from the deferred startup, for example
`memory: 2 proposals pending`.

### Events

```json
{"jsonrpc": "2.0", "method": "event", "params": {
  "session_id": "ses_…", "seq": 17, "ts": "2026-12-03T10:15:04.211Z",
  "kind": "tool_call_completed", "class": "durable",
  "payload": {"ToolCallID": "tcl_…", "Name": "run_shell", "Status": "ok", "…": "…"}}}
```

- `payload` is byte-identical to what the event log stores for the kind
  (`event.MarshalPayload`), so its fields keep their Go names. The envelope and
  every other object of the protocol use `snake_case`.
- `class` is `durable` or `ephemeral`. Durable events have a `seq` that rises
  without gaps. Ephemeral events (`message_delta`, `reasoning_delta`,
  `session_note`, …) have `seq` 0 and may be dropped under load: do not build
  state on them that cannot be rebuilt without them.
- A `session_error` with `seq` 0 comes from the server itself: its event
  subscription failed and no further events will arrive. Start a new process
  and resume the session with `resume_id`.
- Ignore kinds and payload fields you do not know.
- The kinds and payloads are defined in `internal/core/event`.

## Errors

`-32700`, `-32600`, `-32601`, `-32602` and `-32603` keep their JSON-RPC
meaning. Errors of the application use code `-32000` and a stable string in
`error.data.code`. Branch on that string; `error.message` is the Go error text.

| `data.code` | Meaning |
|---|---|
| `not_initialized` | `initialize` has not succeeded yet |
| `already_initialized` | `initialize` was sent a second time |
| `startup_failed` | `initialize` failed; `data.reason` says where |
| `turn_in_progress` | `turn/submit` while a turn runs |
| `session_closed`, `session_busy`, `invalid_input` | from the session (`invalid_input`: for example an empty text) |
| `approval_not_found`, `approval_already_resolved`, `approval_outcome_not_offered` | see [Approvals](#approvals) |

`data.reason` of `startup_failed`:

| Reason | Meaning |
|---|---|
| `no_config` | no usable config; the user runs `wakil init` |
| `config` | the config or a flag could not be read |
| `sandbox` | the sandbox backend could not be resolved, or `.wakil/sandbox.json` is broken or not approved |
| `sandbox_unacknowledged` | the workspace's sandbox risk is not acknowledged; the user runs `wakil sandbox trust` |
| `executor` | the sandbox did not start |
| `resume_not_found` | the session named by `resume_id` could not be loaded: no match, an ambiguous prefix, or an unreadable file |
| `session` | the conversation could not be created |

## Not implemented yet

Planned in [plans/stdio-protocol.md](plans/stdio-protocol.md), not in this
version:

- `command/dispatch`: slash commands, including `/auto`, `/model` and `/plan`.
- `conversation/rotate`: `/new`, `/resume` and `/handoff` inside a running
  process. Until then a client starts a new process, with `resume_id` to
  resume.
- `sessions/list` and `images/set`.
- The prompt queue and the other mid-turn rules. Today `turn/submit` during a
  turn is refused.
- `@` file mentions. The terminal UI expands them before it submits; here the
  text goes to the model unchanged.
