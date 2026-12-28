# Card tools over MCP

`shipit mcp` is a [Model Context Protocol](https://modelcontextprotocol.io)
server that gives one Claude Code or Codex session eleven tools for one card.
It is opt-in, and reporting through the `shipit` commands keeps working beside
it.

- The server is a client of the daemon's socket, like the CLI. It opens no
  database.
- The project, the card and the actor are fixed when it starts. No tool takes
  any of them, and no tool takes a file path.
- Shipit registers it on the command line of one launch. It writes nothing to a
  harness's configuration, and your own MCP servers keep loading.

## Turn it on

Set `shipit_mcp` in a [launch profile](configuration.md#launch-settings) of
`config.json`. `project launch set` does not write it.

```json
"launch": {
  "codex": {"default": {"shipit_mcp": true}},
  "claude-code": {"phases": {"build": {"shipit_mcp": true}}}
}
```

A profile for a phase inherits the default's setting, and cannot turn it off.

| Launch | Scope | Actor |
| --- | --- | --- |
| Autopilot run with a card, headless or in a managed Codex session | `run` | The run's skill |
| Dispatch from the overview, in tmux or in the foreground | `session` | The dispatch's skill, or `claude` or `codex` without one |
| Conversation resume, and a [reopened run](harness-execution.md#reopening-an-ended-run) | `session` | `claude` or `codex` |

A run without a card gets no server, because every tool is about one card.
Without the setting no command line changes.

## Scopes

**`run`** is the server of an autopilot run. It needs the
[run-scoped credential](flows.md#run-scoped-credentials) in
`SHIPIT_FLOW_CREDENTIAL` and sends it with every request, so the daemon limits
each call as it limits that run's `shipit` commands. Without the variable the
server writes the reason to stderr and exits with code 4 (`mcp_credential`)
before it answers anything.

**`session`** is the server of a session that a person started. It sends no
credential, whatever its environment holds, and acts with your full authority,
as a `shipit` command typed in that session does. The fixed tools and the fixed
card limit what the server offers. They are not a security boundary.

## Tools

All tools exist in both scopes. A harness shows them to the model as
`mcp__shipit__TOOL`.

| Tool | Arguments | Result |
| --- | --- | --- |
| `task_get` | none | The card |
| `task_report` | `revision`, `status`, `summary`; optional `to_phase`, `to_status` | The card and the audit event, as `task report` |
| `task_move` | `revision`, `phase`, `status`; optional `summary` | The card and the audit event, as `task move` |
| `task_link_pr` | `revision`, `pr_url` | The card |
| `task_create` | `title`; optional `original_report`, `phase`, `priority`, `labels`, `pr_url` | The new card |
| `inbox_create` | `kind`, `message`; optional `action_hint`, `artifacts` (each `id` and `version`) | The new entry |
| `artifact_list` | optional `cursor`, `limit` | A page of the card's artifacts at their latest version |
| `artifact_versions` | `artifact_id`; optional `cursor`, `limit` | A page of that artifact's versions |
| `artifact_read` | `artifact_id`, `version` | `artifact` (the version's metadata) and `body` (its text) |
| `decision_list` | optional `cursor`, `limit` | A page of the card's decisions |
| `comment_list` | optional `cursor`, `limit` | A page of the card's comments |

- A result is one text item that holds the JSON that the matching command
  prints with `--json`.
- `task_report` and `task_move` record the server's actor. In scope `run` the
  daemon also records the run.
- `task_link_pr` reads the card again and sends its title, description,
  priority and labels back unchanged, so only the link changes. In scope
  `session` this is the only rule that keeps it to the link.
- `inbox_create` attaches the entry to the card, with source `harness` and the
  actor as author.
- `artifact_read` returns a body only after the export verified its size and
  digest. It refuses a body over 256 KiB (`artifact_too_large_to_read`) and one
  that is not valid UTF-8 (`artifact_not_text`).
- The six tools that only read (`task_get`, the three `artifact_` tools,
  `decision_list` and `comment_list`) carry `readOnlyHint`.

## Errors

A refusal is a tool result with `isError` and one JSON text:

```json
{"error":"conflict","message":"The record already exists or its expected revision, subject or parent differs. Read the current record.","next":"The card changed. Decide again from its current revision, phase and status, and send the call again only if it still applies.","revision":7,"phase":"build","status":"running"}
```

- `error` and `message` are the [CLI's code and wording](cli.md#output-and-exit-codes).
  `next` says what to do.
- After `conflict` on a report, a move or a link, the server reads the card again
  and adds its `revision`, `phase` and `status`.
- The server never repeats a write that ended in `uncertain_write`. For a report,
  a move and a link it reads the card again and returns it in `task`. For
  `task_create` and `inbox_create` it says that the item may exist and must not be
  sent again. There is no way to check afterwards.
- `flow_credential_denied` means that the run's credential does not allow the
  call.

Arguments that do not match a tool's schema, unknown ones included, are a
JSON-RPC error `-32602` and reach no daemon.

## Registration

The server's command is the absolute path of the running Shipit executable with
these arguments:

```text
--runtime-dir DIR mcp --scope run|session --project-id ID --task-id ID --actor NAME
```

`DIR` is the daemon's runtime directory. It is an argument because Codex gives
a server only a short list of environment variables. The credential is never an
argument.

**Claude Code** gets one attached argument, and a headless run also gets one
`--allowedTools=mcp__shipit__TOOL` for each tool:

```text
--mcp-config={"mcpServers":{"shipit":{"command":"/path/to/shipit","args":["--runtime-dir","DIR","mcp",…]}}}
```

Shipit does not pass `--strict-mcp-config`. A headless run with the server has
one more line in its prompt, which says that the Shipit MCP tools are available
and replace the `shipit` commands that a skill names.

**Codex** gets `-c` overrides whose values are TOML:

```text
-c mcp_servers.shipit.command="/path/to/shipit"
-c mcp_servers.shipit.args=["--runtime-dir","DIR","mcp",…]
```

A run also gets these three:

| Override | Why |
| --- | --- |
| `mcp_servers.shipit.env_vars=["SHIPIT_FLOW_CREDENTIAL"]` | Codex clears a server's environment and refills it from a fixed list |
| `mcp_servers.shipit.required=true` | A server that does not start ends the run |
| `mcp_servers.shipit.default_tools_approval_mode="approve"` | Nobody can answer an approval in a run |

In a session neither harness is told to approve anything. Your own permission
settings decide whether a tool call asks first, and the session still opens when
the server cannot start.

### Refused launches

Shipit refuses a launch with the server when Claude Code's `--help` does not
offer `--mcp-config`. Remove `shipit_mcp` or upgrade Claude Code.

| Launch | How the refusal shows |
| --- | --- |
| Autopilot run | The run fails to start and an `integration_failure` inbox entry gives the reason |
| Dispatch, resume or reopened run in tmux | `dispatch.start` and `dispatch.open_run` answer [`dispatch_card_tools`](daemon.md#dispatch-sessions) |
| Dispatch or resume in the foreground | The overview shows `launch_card_tools` |

Shipit also refuses a registration that it cannot encode: an executable or
runtime directory path that is not absolute or holds a NUL byte or invalid
UTF-8. Codex's `-c` option is not probed, as for the other launch settings.

## Protocol

- Transport: stdio, one JSON-RPC 2.0 message per line of at most 1 MiB.
  Diagnostics go to stderr only.
- Methods: `initialize`, `ping`, `tools/list` and `tools/call`. Notifications
  are never answered.
- `initialize` answers version `2024-11-05` or `2025-06-18` with the version
  asked for, and any other with `2025-06-18`. The server does not require
  `initialize` first: Codex probes with `server/discover`, which is an unknown
  method.
- Request IDs are echoed as received.
- The server handles one request at a time. It exits with code 0 when stdin
  closes and with 130 on SIGINT or SIGTERM, so it does not outlive its harness.

| JSON-RPC error | When |
| --- | --- |
| `-32700` | The line is not JSON |
| `-32600` | Not a request object, or a line longer than 1 MiB. A batch is one of these |
| `-32601` | Unknown method |
| `-32602` | Unknown tool, or arguments that do not match its schema |

## What is not verified

Validation makes no paid model call, so no real Claude Code or Codex session is
part of it. Synthetic harnesses that act as MCP clients test the registration
and the tools. Check once by hand that a real session loads the server.

- A server named `shipit` in your own Codex `config.toml` is merged key by key
  with this one, and can change it or make the launch fail.
- Claude Code keeps a tool result over 25,000 tokens out of the conversation and
  saves it to a file, so a large `artifact_read` can reach the model as a path.
- The bundled skills still name the `shipit` commands. In a session the model
  learns of the tools from their descriptions only.
