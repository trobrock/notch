# RPC mode

Notch RPC mode is a headless, Pi-compatible JSONL control interface for embedding Notch in editors, processes, and custom UIs.

```sh
notch --mode rpc [options]
# Equivalent shorthand:
notch --rpc [options]
```

The initial compatibility surface includes state/status queries, prompt submission, streaming events, steering and follow-up queues, abort, and tool discovery. It is intentionally smaller than Pi's complete RPC API; unsupported commands return a normal failed response rather than being ignored.

## Framing

Commands are JSON objects written to stdin, one per LF-terminated line. Responses and events are JSON objects written to stdout, one per line. CRLF input is accepted by stripping the trailing CR. A final command without LF is rejected. Commands are limited to 16 MiB.

Every command may include an `id` string, number, or JSON value. Its response preserves that ID:

```json
{"id":"state-1","type":"get_state"}
{"id":"state-1","type":"response","command":"get_state","success":true,"data":{}}
```

Diagnostics and startup failures go to stderr so stdout remains machine-readable.

## Commands

### `extension_command`

Run a registered slash command as a user control action, without a model turn:

```json
{"id":"ic-on","type":"extension_command","name":"intercom","args":"on"}
{"id":"ic-on","type":"response","command":"extension_command","success":true,"data":{"content":"Intercom is on."}}
```

Commands run asynchronously so interactive commands can receive `input_response`
and other RPC commands remain usable. Responses may arrive out of order; match
by `id`. Only one extension command executes at a time; another command is
rejected while it runs. Commands that forbid streaming also block prompts and
hold idle wakeups until they finish. `abort` and EOF cancel commands. Closing or
cancelling a live RPC stream also interrupts closable input such as stdin/pipes.
The command's normal streaming policy applies.
This is not a model tool and does not bypass a command's own permission checks.
See [Intercom](intercom.md) for local messaging setup and idle wakeups.

### `get_state`, `get_status`, or `status`

`get_state` is the Pi-compatible spelling. The aliases return the same data with their own command name.

```json
{"id":"state-1","type":"get_state"}
```

The response includes:

```json
{
  "type": "response",
  "command": "get_state",
  "success": true,
  "data": {
    "model": {
      "id": "gpt-5.6-sol",
      "name": "gpt-5.6-sol",
      "api": "openai-codex-responses",
      "provider": "openai-codex",
      "contextWindow": 272000,
      "maxTokens": 8192
    },
    "thinkingLevel": "medium",
    "effectiveThinkingLevel": "medium",
    "isStreaming": false,
    "isCompacting": false,
    "steeringMode": "one-at-a-time",
    "followUpMode": "one-at-a-time",
    "autoCompactionEnabled": true,
    "messageCount": 0,
    "pendingMessageCount": 0,
    "sessionFile": "/home/me/.local/share/notch/sessions/example.jsonl",
    "sessionId": "example",
    "tools": ["bash", "edit", "find", "grep", "ls", "read", "write"]
  }
}
```

`thinkingLevel` is the configured preference. `effectiveThinkingLevel` is `provider_default` for OpenCode Go and otherwise matches the preference. Session fields are omitted under `--no-session`. State queries remain responsive while a provider request or tool is active.

### `get_tools`

Returns each enabled model tool and its source:

```json
{"id":"tools-1","type":"get_tools"}
```

```json
{"id":"tools-1","type":"response","command":"get_tools","success":true,"data":{"tools":[{"name":"read","description":"Read a file","source":"builtin"}]}}
```

### `prompt`

Accepts a prompt and starts work asynchronously:

```json
{"id":"prompt-1","type":"prompt","message":"Inspect the repository"}
{"id":"prompt-1","type":"response","command":"prompt","success":true}
```

The success response is always written before `agent_start` or streaming events. Failure after acceptance is reported through events.

When an agent run is active, `prompt` requires a Pi-compatible `streamingBehavior`:

```json
{"type":"prompt","message":"Focus on the parser","streamingBehavior":"steer"}
{"type":"prompt","message":"Then summarize the changes","streamingBehavior":"followUp"}
```

`steer` is delivered at the next safe turn boundary after current tool results. `followUp` waits until the run would otherwise settle. Skill and command-template input is expanded before submission. Images are not supported in the initial RPC surface.

Interactive extension input is exposed as an event instead of terminal UI. A client answers the exact pending request by ID:

```json
{"type":"input_request","requestId":"input-1","kind":"select","prompt":"Ship now?","options":["Yes","No"],"sessionId":"session-id"}
{"id":"answer-1","type":"input_response","requestId":"input-1","value":"No"}
```

For free-form input, `kind` is `input` and the event may include `placeholder`. A `select` response value must exactly match one of the emitted options. To cancel either kind, send `"cancelled":true`. A run ending before an answer makes that request stale. Request IDs belong to the running RPC process; reconnecting clients should use the durable session ID to decide whether an older displayed question is stale.

### Structured questions (opt-in)

`get_state` includes `data.capabilities: ["structured_questions_v1"]`. A client
that understands structured questions must opt in while idle, before prompting:

```json
{"id":"questions","type":"set_capabilities","capabilities":["structured_questions_v1"]}
```

The successful response echoes enabled capabilities in `data.capabilities`.
Unknown capabilities or changes during active work/input are rejected. Without
opt-in, `ask_user_question` retains its Select/Input behavior, including the old
two-step custom-entry flow. Generic Host.Input/Select calls are unchanged.

With opt-in, one official question emits one request containing only real choices:

```json
{"type":"input_request","requestId":"input-PROCESS-1","kind":"question","prompt":"Continue diagnosis?","options":[{"label":"Continue","description":"Bounded local diagnosis"},{"label":"Stop","description":"Report the blocker"}],"allowCustomResponse":true,"placeholder":"Your limits"}
{"id":"answer","type":"input_response","requestId":"input-PROCESS-1","value":"Only ten minutes","wasCustom":true}
```

For a choice, send its exact label with `wasCustom:false`; for typed text send
`wasCustom:true`. The discriminator is required even when typed text equals a
choice label. No synthetic "Type a custom response" option is emitted, and that
text has no special protocol meaning. Labels must be unique; up to 100 options,
8,000 bytes per label/answer and 16,000 bytes per description are supported.
Custom answers are rejected when disallowed; blank answers and unknown choices
are rejected without consuming the pending request. No choices plus
`allowCustomResponse:true` is a structured free-form question.

Cancel with `cancelled:true`, without nonempty `value` or `wasCustom`; the tool
returns its normal cancelled result, not an invented answer. The cancellation
only closes this question, not the whole task. Request identity/lifetime and
session recovery rules are the same as legacy input. Esc cancels the question modal without aborting the whole desk turn, so a desk
can forward cancellation; Ctrl-C still cancels the active run. Answers are bounded
to stay below immediate tool-result context trimming rather than silently losing
constraints from a long answer. The tool's result preserves
selected/custom meaning in its text and details for a relaying desk. Hosts may
implement the optional `extension.QuestionHost`; unsupported hosts use the
existing Select/Input fallback, and the Herdr reporting wrapper preserves it.

Dedicated queue commands are also accepted:

```json
{"type":"steer","message":"Focus on errors"}
{"type":"follow_up","message":"Then run the tests"}
```

### `abort`

Cancels the current provider/tool context. It succeeds even when no prompt is active:

```json
{"id":"abort-1","type":"abort"}
```

## Events

Notch emits the Pi event names needed by streaming clients:

- `agent_start`, `agent_end`, and `agent_settled`
- `turn_start` and `turn_end`
- `message_start`, `message_update`, and `message_end`
- `tool_execution_start`, `tool_execution_update`, and `tool_execution_end`
- `queue_update`
- `input_request` for extension questions
- `compaction_start` and `compaction_end` (`compaction_end` always terminates a started compaction and includes `aborted`, `canceled`, `willRetry`, and an `error` string on failure)
- `error`

Text and thinking use Pi's delta envelope:

```json
{
  "type": "message_update",
  "usage": {"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"reasoning":0,"totalTokens":0,"cost":{"total":0},"costKnown":false},
  "assistantMessageEvent": {
    "type": "text_delta",
    "contentIndex": 0,
    "delta": "Hello"
  }
}
```

`message_end.message` is authoritative. `turn_end` contains the assistant message and tool results. Tool calls use `toolCallId` for correlation. A `tool_execution_update` may include additive `updateMode: "replace"`, indicating transient progress where clients should replace the previous update for that call instead of appending it; omitted mode retains append behavior. Provider token counts include uncached input, output, cache reads, cache writes, and the reasoning-token subset. `cost.total` is the effective USD value; `costKnown` distinguishes it from the protocol-compatible zero placeholder. `costSource` is `provider` for provider-reported cost or `api_list_price_estimate` for a versioned local estimate. `providerCostUSD`, `estimatedCostUSD`, and `pricingVersion` preserve the attribution details.

Failed commands use Pi's response envelope:

```json
{"id":"bad-1","type":"response","command":"prompt","success":false,"error":"prompt message is required"}
```

Malformed records use command `parse`.

## Tool restrictions

Tool policy is applied after built-ins, extensions, and MCP servers have registered, and before the agent is created:

```sh
# Strict allowlist across all tool sources.
notch --mode rpc --tools read,grep,find

# Disable selected tools.
notch --mode rpc --exclude-tools write,edit,bash

# Keep extension/MCP tools but do not register built-ins.
notch --mode rpc --no-builtin-tools

# Expose no model tools.
notch --mode rpc --no-tools
```

Shorthands compatible with Pi are `-t`, `-xt`, `-nbt`, and `-nt`. Unknown allowlisted or excluded names fail startup instead of silently weakening the requested policy. `--tools` is a strict allowlist across built-in, extension, and MCP tools. `--no-builtin-tools` only affects Notch's seven built-ins; it does not disable extension hooks, commands, or host privileges.

These flags work in fullscreen, line, JSON event, one-shot, and RPC modes. Workspace trust is resolved before mode selection: noninteractive RPC/JSON/one-shot runs skip untrusted project `.notch` and `.agents` inputs. Persist trust ahead of automation with `--trust-workspace`, or use `--safe` to force a global-only run. Neither flag adds per-command approvals; trusted execution remains automatic.

## Minimal Python client

```python
import json
import subprocess

agent = subprocess.Popen(
    ["notch", "--mode", "rpc", "--no-session", "--tools", "read,grep,find"],
    stdin=subprocess.PIPE,
    stdout=subprocess.PIPE,
    text=True,
)

def send(command):
    agent.stdin.write(json.dumps(command) + "\n")
    agent.stdin.flush()

send({"id": "state", "type": "get_state"})
send({"id": "prompt", "type": "prompt", "message": "Summarize this repository"})

for line in agent.stdout:
    event = json.loads(line)
    if event.get("type") == "message_update":
        delta = event.get("assistantMessageEvent", {})
        if delta.get("type") == "text_delta":
            print(delta["delta"], end="", flush=True)
    if event.get("type") == "agent_settled":
        break
```

Close stdin or terminate the process when the client is done. Closing stdin cancels an active prompt and waits for it to settle before Notch exits.

## Current compatibility boundary

Notch does not yet implement Pi RPC model switching, session switching/forking, message/entry export, direct bash commands, extension UI dialogs, image input, retry controls, or compaction commands. The command/response envelope, request IDs, prompt queue behavior, core state fields, and core streaming event names above are the supported subset.

### Recovery and tool timing

`tool_execution_end` and its live tool-result message include `durationMs` (handler time, zero for skipped calls or sub-millisecond work). Batches run up to eight handlers concurrently. Built-in `write` and `edit` calls wait for preceding handlers and finish before later handlers start. Other tools, including shell commands, may still overlap.

Compaction events can also report `reason: "overflow"`. With automatic compaction enabled, a provider input-size rejection before streamed output can trigger one compaction and request rebuild per turn. Incomplete summaries that hit the output limit do not replace history.
