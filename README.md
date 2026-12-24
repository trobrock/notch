# Notch

[![CI](https://github.com/trobrock/notch/actions/workflows/ci.yml/badge.svg)](https://github.com/trobrock/notch/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/trobrock/notch)](https://github.com/trobrock/notch/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Notch is a small coding agent distributed as a single Go binary. It has native adapters for Anthropic Messages, OpenAI Responses, ChatGPT's Codex Responses endpoint, and Chat Completions through OpenRouter or OpenCode Go; it streams model output, executes tools, and stores conversations as append-only JSONL sessions. The OpenAI provider also works with a local Ollama server exposing its OpenAI-compatible Responses endpoint.

Notch is an MVP, not a drop-in reimplementation of [Pi](https://github.com/badlogic/pi-mono). It favors a dependency-light native core and portable extension protocols and does not embed a JavaScript runtime.

## What is included

- Native Anthropic Messages, OpenAI and Codex Responses, and Chat Completions providers (no provider SDKs)
- Claude Pro/Max through the installed `claude` program (`claude-agent`), without reading Claude credentials
- Provider OAuth for ChatGPT Plus/Pro (`openai-codex`), legacy Claude OAuth (`anthropic-claude-code`), and OpenRouter
- API-key access for Anthropic, OpenAI, OpenRouter, and OpenCode Go, plus local Ollama through OpenAI Responses
- Built-in `read`, `write`, `edit`, `bash`, `grep`, `find`, and `ls` tools with strict allow/exclude controls
- Pi-style fullscreen TUI with searchable provider/model selection, themed Markdown, tool cards, streamed thinking summaries or a fallback thinking indicator, and a multiline composer, plus a line-oriented fallback for pipes
- Streaming interactive and one-shot operation, including JSONL events and a Pi-compatible RPC subset
- Durable JSONL sessions, `--continue`, `/new`, and persisted conversation compaction
- Built-in opt-in [Intercom](docs/intercom.md) for durable local session messages, bounded wakeups, and replies
- Embedded self-configuration and extension-authoring skills, plus Markdown skills and prompt templates
- In-process Lua extensions
- Executable, line-delimited JSON-RPC 2.0 plugins in any language
- Decentralized extension packages installable and upgradeable from GitHub, Git, or local directories
- Native MCP client support over stdio and Streamable HTTP

See the [fullscreen TUI guide](docs/tui.md), [personal and work profiles](docs/profiles.md), [reusable specialist roles](docs/roles.md), [RPC mode](docs/rpc.md), [themes](docs/themes.md), [compaction](docs/compaction.md), [providers and authentication](docs/providers.md), [releases and upgrades](docs/releases.md), [architecture](docs/architecture.md), [extension API](docs/extensions.md), [coordinated helpers](docs/coordinated-helpers.md), [extension packages](docs/extension-packages.md), [migration from Pi](docs/migration-from-pi.md), and the [migration plan for the reviewed Pi extensions](docs/current-pi-extension-plan.md).

## Status and deliberate gaps

Notch has a Pi-style fullscreen terminal UI with a multiline composer, transcript scrolling, Markdown-aware rendering, themes, thinking controls, context compaction, and extension prompts, plus a line-oriented fallback for redirection and automation. It does **not** yet have session branching/tree navigation. The TUI supports app-owned mouse-wheel scrollback and drag selection with `Ctrl-Y` copy (including tmux when mouse forwarding is enabled), and mouse capture can be disabled to restore terminal-native selection. It does not yet provide configurable keybindings, inline (non-alternate-screen) mode, or tool-output expand/collapse. Its Markdown support covers common prose and code constructs, but not terminal table layout, image display, or extensions such as task lists and strikethrough. Themes can be built in or loaded from simple semantic JSON files. MCP HTTP supports static headers and OAuth authorization-code login for standards-compliant protected resources. Provider OAuth is implemented for `openai-codex`, `anthropic`, and `openrouter`, but sessions and configuration are not automatically imported from Pi; credentials have an explicit one-time import command. Existing Pi TypeScript extensions do not run in Notch and must be ported to Lua or the executable JSON-RPC protocol.

Tools, extensions, plugins, and MCP servers run with the user's privileges. Notch has no sandbox or per-command approval prompts: once a workspace is trusted, enabled project code and model-requested tools execute automatically. See [Workspace trust](#workspace-trust) and [SECURITY.md](SECURITY.md).

## Build and install

Building Notch requires Go 1.23 or newer.

```sh
git clone https://github.com/trobrock/notch.git
cd notch
make test
make build
./bin/notch --version
```

Prebuilt archives for Linux, macOS, and Windows on amd64 and arm64 are attached to each [GitHub release](https://github.com/trobrock/notch/releases). On Linux or macOS, the POSIX installer downloads the latest compatible archive, verifies its SHA-256 checksum, and installs it to `~/.local/bin`:

```sh
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -sSfL https://raw.githubusercontent.com/trobrock/notch/main/install.sh | sh
```

To choose an exact version or installation directory, download the script and pass options (or set `NOTCH_VERSION` and `NOTCH_INSTALL_DIR`):

```sh
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -sSfLo install.sh https://raw.githubusercontent.com/trobrock/notch/main/install.sh
sh install.sh --version v0.2.0 --install-dir "$HOME/.local/bin"
rm install.sh
```

For Windows, or to install manually, verify the archive against the release's `checksums.txt`, unpack it, and place `notch` or `notch.exe` on `PATH`. Alternatively, install directly into `GOBIN`/`$GOPATH/bin` with Go:

```sh
go install github.com/trobrock/notch/cmd/notch@latest
```

Notch can report detailed build metadata and replace a writable installation with a verified release:

```sh
notch version
notch upgrade --check
notch upgrade
```

See [releases and upgrades](docs/releases.md) for exact-version installs, downgrade rules, checksums, and package-manager installations. The resulting Notch executable needs no Node.js, npm, or runtime package installation. Executable extensions and stdio MCP servers may, of course, require their own runtimes.

## Quick start

Create the standard directories and starter config:

```sh
notch --init
```

For Anthropic:

```sh
export ANTHROPIC_API_KEY=sk-ant-...
notch --provider anthropic --model claude-sonnet-4-5
```

For OpenAI:

```sh
export OPENAI_API_KEY=sk-...
notch --provider openai --model gpt-5
```

For a ChatGPT Plus/Pro subscription or OpenRouter:

```sh
notch login openai-codex
notch --provider openai-codex --model gpt-5.6-terra

# Alternatively, use OpenRouter OAuth or OPENROUTER_API_KEY.
notch login openrouter
notch --provider openrouter --model anthropic/claude-sonnet-4.5
```

For an [OpenCode Go](docs/providers.md#opencode-go) subscription, set `OPENCODE_API_KEY` to an OpenCode Console API key and run:

```sh
notch --provider opencode-go
```

Kimi K3.1 Pro is the default. Run `notch models --refresh opencode-go` for the current catalog.

For Claude Pro or Max, install Claude Code, sign in, and use the native Claude Agent provider. Notch launches `claude` through its stream-JSON agent protocol and never reads or copies the saved OAuth token:

```sh
claude auth login
notch --provider claude-agent --model sonnet
```

Set `NOTCH_CLAUDE_PATH` when `claude` is not on `PATH`. The older `anthropic-claude-code` direct-OAuth provider remains for compatibility, but `claude` now resolves to `claude-agent`. Direct `ANTHROPIC_API_KEY` authentication uses the `anthropic` provider. See [providers and authentication](docs/providers.md) for details.

A tested local setup uses Ollama's OpenAI-compatible Responses endpoint. Start Ollama, install a model that supports the Responses/tool-calling behavior you need, and point Notch at the server:

```sh
ollama serve
# In another terminal; substitute an installed tool-capable model.
ollama pull qwen3.5:9b
mkdir -p "${XDG_CONFIG_HOME:-$HOME/.config}/notch"
cat > "${XDG_CONFIG_HOME:-$HOME/.config}/notch/config.json" <<'JSON'
{
  "provider": "openai",
  "model": "qwen3.5:9b",
  "base_url": "http://localhost:11434"
}
JSON
notch "Inspect this repository and summarize it."
```

When `base_url` is set, Notch does not require `OPENAI_API_KEY`. It sends requests to `<base_url>/v1/responses`; the model and Ollama release must support that endpoint and the features used by the prompt. The setup above is the tested path, rather than the older Chat Completions endpoint.

## CLI

```text
notch [flags] [prompt words...]

  --provider string       openai-codex, claude-agent, anthropic-claude-code, opencode-go, openrouter, anthropic, or openai
  --model, -m string      model ID
  --thinking string       off, minimal, low, medium, high, or xhigh
  --max-turns int         maximum model turns per run (0 is unlimited)
  --max-cost-usd float    maximum cumulative cost in USD (0 is unlimited)
  --idle-timeout duration cancel after no provider or tool events (for example 2m)
  --setting-sources list  user, project, user,project (default), or none
  --print, -p             process the prompt non-interactively and exit
  --system-prompt string  override the configured system prompt
  --system-prompt-file    read the system prompt override from a file
  --continue              continue the latest session for this working directory
  --no-session            do not create or update a session
  --json                  emit JSONL agent events
  --no-tui                use the line-oriented interface
  --mode rpc              run Pi-compatible JSONL RPC mode
  --rpc                   shorthand for --mode rpc
  --tools, -t string      strict comma-separated tool allowlist
  --exclude-tools string  comma-separated tools to disable
  --safe                  skip project configuration, extensions, and resources
  --trust-workspace       persist trust for this workspace (automation/CI)
  --no-builtin-tools      disable built-in tools
  --no-extensions         disable official and configured extensions
  --no-resources          disable skills and prompt templates
  --no-tools              disable all model tools
  --mcp-config string     path to MCP JSON config
  --init                  create the Notch directories and starter config
  --version               print the version
```

Version commands are:

```text
notch version [--json]
notch upgrade [--check] [--version VERSION] [--force]
```

Authentication commands are:

```text
notch login PROVIDER
notch logout PROVIDER
notch auth status
notch auth import-pi [path]
```

Extension package commands are:

```text
notch extensions init [--name NAME] [DIRECTORY]
notch extensions validate [--json] [DIRECTORY]
notch extensions install [--ref REF] [--subdir PATH] SOURCE
notch extensions list [--json]
notch extensions update [--force] [NAME...]
notch extensions remove NAME
```

`login` supports `openai-codex`, `anthropic-claude-code`, and `openrouter`. Positional words are the initial prompt. On a terminal they start the fullscreen TUI and leave it open after the response; `--print`/`-p` processes the prompt non-interactively and exits:

```sh
notch "Explain internal/agent"
notch -p "Explain internal/agent"
notch --json "Run the tests and report failures" | jq -c .
printf '%s\n' '{"id":"s","type":"get_state"}' | notch --mode rpc --no-session --tools read,grep
notch models openrouter
notch models --json --all
notch models --refresh anthropic
notch --continue
notch --resume
notch --resume 20260823T221401
notch --no-session
notch --mcp-config ./mcp.json
```

Fullscreen interactive commands include `/help`, `/model [refresh]`, `/tools`, `/skills`, `/thinking [LEVEL]`, `/theme [NAME]`, `/compact [instructions]`, `/goal [start|status|resume|clear]`, `/new`, `/resume`, `/clear`, `/exit`, and `/quit`, plus commands registered by extensions. `/goal` runs a bounded, durable single-agent objective and requires session persistence; see [goal mode](docs/goals.md). The built-in `software-team` skill describes how to turn a user or Developerly handoff into measurable goal checks, choose direct work or specialist helpers through `coordinate_helpers`, integrate changes, and verify the result. Typing `/` opens a filtered command menu with descriptions; Up/Down selects an entry and Tab or Enter completes it. Skills are invoked as `/skill:name arguments`; prompt templates use `/name arguments`. See the [TUI guide](docs/tui.md) for runtime command behavior.

To inspect a local screenshot or other picture, ask Notch to read its path (for example, `Describe screenshot.png`). The built-in `read` tool accepts PNG, JPEG, and GIF files up to 3 MiB and 8,000 pixels per side. It sends the image to the selected model, which must support image input, and saves a copy in the session so it can be used when resuming. Line offsets and limits apply only to text files.

`--mode rpc` exposes asynchronous Pi-style command responses and streaming events over strict JSONL; see [RPC mode](docs/rpc.md). Tool flags apply to every run mode after built-in, extension, and MCP registration. JSONL runs emit `session_start` with the resolved model, tools, skills, instructions, and workspace trust state, then a terminal `run_end` with cumulative usage, cost accounting status, turns, elapsed time, final text, and stop reason. Reaching `--max-turns` or `--max-cost-usd` exits with status 2; clean runs exit 0 and errors exit 1. Unknown pricing is explicit and prevents enforcement of a requested cost ceiling.

An interactive invocation uses the fullscreen TUI when both stdin and stdout are terminals, including when positional words provide an initial prompt. `--print`/`-p`, `--no-tui`, and `--json` use the line-oriented non-interactive path; redirected input/output does too unless RPC mode was selected explicitly. The fullscreen UI runs in the terminal's alternate screen. While a model is active, Enter queues steering for the next safe turn boundary and Alt-Enter queues a follow-up for after the run would otherwise settle; pending messages remain visible above the composer until delivered. It mirrors Pi's presentation: padded full-width user background boxes, plain assistant prose, Markdown styling, provider-supplied thinking summaries with a static fallback indicator, and tool cards with state-colored backgrounds and pending/success/error icons. Transcript entries use consistent blank-row spacing; tool arguments are compact, while output is visually barred and shortened when large. Rendering wraps by terminal display width (including Unicode), is cached by text, width, and theme where styling applies, and sanitizes untrusted text so model/tool content cannot inject terminal controls. See [the TUI guide](docs/tui.md) for details, keys, extension prompts, and fallback behavior.

`--continue` selects the latest session whose original working directory matches the current working directory, regardless of its saved profile. Bare `--resume` opens a compact, in-place picker for the five most recently active sessions from the current working directory; use Up/Down and Enter, or type to filter the first-prompt preview. `--resume ID-OR-PREFIX` opens a specific session by ID, filename, unambiguous prefix, or path. Fullscreen `/resume` presents saved sessions with time, original directory, model, and prompt preview. Resumed requests use the current provider/model configuration while preserving the selected session's conversation context. Each completed provider response, including compaction summaries, appends a `usage` record with provider, model, uncached input, output, cache-read, cache-write, and reasoning token counts. Usage records retain provider-reported cost when available, a versioned API-list-price estimate for known direct-provider models, the effective cost, its source, and the stop reason.

## Efficient tool defaults

- `read` defaults to 100 lines. Use `offset` and `limit` for targeted excerpts. Truncated pages include the next `offset`; set `limit` explicitly for larger reads.
- `grep` returns up to 50 matching lines by default. If truncated, narrow `path`, `glob`, or `pattern`, or raise `limit` (the byte cap still applies). Recursive searches skip nested `.git` directories and files with NUL bytes in their first 8 KiB. Use `includeGit` or `includeBinary` to opt in; an explicit `.git` path is searched without `includeGit`.
- Notch can shorten saved tool results again when building a model request. A notice at the top marks the missing middle. Use its `read_tool_result` call ID and byte offset to recover a slice without rerunning the tool. This only retrieves saved output, not anything the tool already omitted.
- `monitor_command` defaults to `kind: "task"` for work that should finish, such as an export. Use `kind: "service"` for a long-lived dev server that should not keep the agent marked Working. Task triggers wake the agent. Service readiness and clean completion notify the UI without waking the agent unless the selected event has an explicit `prompt`. Timeouts and unexpected service failures still wake the agent. Do not poll for completion.
- `list_monitors` defaults to active summaries. Set `status: "all"` for retained completed monitors, or `id` for one monitor. `includeOutput: true` requires `id`. Pass a returned `Snapshot` timestamp as `since` to see only changed statuses/output; this is not a durable change log and excludes pruned monitors. Wakeups carry a short output tail; `list_monitors` can retrieve a longer tail, not a full log. See [workflow guidance](docs/workflows.md#keep-original-check-evidence) for retaining full check output.
- Repeated `skill` loads return an acknowledgment only while the identical full instructions remain in the model's current context. Truncation, compaction, reset, or context-hook removal allows a full reload. Session history is unchanged.
- Read-only subagents support `read,grep,find,ls`. `bash` is write-capable even when intended for inspection; set `allowWriteTools=true` to authorize write-capable tools for that helper invocation.

## Workspace trust

Project-controlled `.notch` and `.agents` inputs, plus root-level `AGENTS.md` and `AGENTS.local.md`, are loaded only for a trusted workspace. Notch loads project inputs from the active worktree's canonical Git root, while trust is keyed by the repository's canonical Git common directory, so one decision applies to the primary checkout and all linked worktrees. Outside Git, the canonical current directory is used for both. If supported project inputs exist and the repository is not already trusted, a run with terminal stdin and stdout prompts once and persists an accepted decision in `$XDG_DATA_HOME/notch/trusted-workspaces.json` (default `~/.local/share/notch/trusted-workspaces.json`). Runs without project inputs do not prompt.

Noninteractive runs never prompt and skip untrusted project config, MCP, extensions, resources, themes, and AGENTS instructions unless trust was previously persisted. Use `--trust-workspace` to persist trust explicitly for automation or CI. Use `--safe` to bypass project trust and project inputs for that invocation; it cannot be combined with `--trust-workspace`. Global inputs and installed extension packages remain available. For reproducible automation, `--setting-sources project` excludes user configuration, extensions, skills, prompts, themes, and installed extension packages while retaining trusted project inputs; `none` excludes both user and project sources. Trust is an execution boundary, not an approval workflow: Notch has no per-command approvals, and tools/extensions execute automatically after loading.

For a trusted workspace, Notch appends `<workspace-root>/AGENTS.md` to the configured system prompt when present, followed by `<workspace-root>/AGENTS.local.md`. The local file therefore has final instruction precedence and can hold machine-specific guidance without changing the shared file. Instruction discovery is intentionally root-scoped; Notch does not walk parent or child directories. The combined files are limited to 1 MiB.

## XDG paths and clean break

Notch uses a strict XDG split. Configuration (`config.json`, `mcp.json`, extensions, skills, prompts, and themes) lives under `$XDG_CONFIG_HOME/notch`, defaulting to `~/.config/notch`. Private data (OAuth stores, sessions, model cache, workspace trust, and installed package state/content) lives under `$XDG_DATA_HOME/notch`, defaulting to `~/.local/share/notch`. Set XDG variables must be absolute.

This is a clean break: Notch does not read, migrate, or fall back to `~/.notch`, and `NOTCH_HOME` is ignored. Existing users must manually copy configuration/resources to the config root and private runtime data to the data root, preserving restrictive permissions for secrets. Relative paths in global config resolve from the config root; relative project paths remain workspace-relative.

## Configuration

Configuration is JSON. For trusted workspaces, Notch starts with defaults, then merges:

1. `$XDG_CONFIG_HOME/notch/config.json`, or `~/.config/notch/config.json` when unset
2. `<workspace-root>/.notch/config.json` (trusted workspaces only)
3. `NOTCH_PROVIDER`, `NOTCH_MODEL`, `NOTCH_EXPLORE_MODEL`, and `NOTCH_THINKING_LEVEL`
4. CLI overrides such as `--provider`, `--model`, and `--thinking`

Later non-empty values replace earlier ones, so CLI flags take precedence over environment variables and environment variables take precedence over project and user config. Empty or whitespace-only values for the four runtime environment variables are ignored and fall back to the merged config files. Non-empty directory arrays replace the complete earlier array; they are not appended. `base_url` and `auto_update` are global-only and ignored in project config. `auth_file`, `mcp_auth_file`, `session_dir`, and `model_cache` are not JSON settings: they are fixed below the XDG data root and JSON keys with those names are ignored. API keys can come from environment variables; OAuth credentials are kept separately from config in the protected auth store. Standalone `notch login`, `logout`, `auth`, and `models` commands also load global configuration only.

```json
{
  "provider": "anthropic",
  "model": "claude-sonnet-4-5",
  "explore_model": "openai-codex/gpt-5.4-mini",
  "base_url": "",
  "max_tokens": 16384,
  "theme": "dark",
  "thinking_level": "medium",
  "cache_retention": "short",
  "context_window": 0,
  "max_context_window": 200000,
  "model_refresh_hours": 24,
  "auto_update": true,
  "compaction": {
    "enabled": true,
    "reserveTokens": 16384,
    "keepRecentTokens": 20000
  },
  "system_prompt": "You are a coding agent. Help the user understand and modify their codebase.",
  "mcp_config": "/home/me/.config/notch/mcp.json",
  "extension_dirs": [
    "/home/me/.config/notch/extensions",
    "/work/project/.notch/extensions"
  ],
  "skill_dirs": [
    "/home/me/.config/notch/skills",
    "/work/project/.notch/skills"
  ],
  "prompt_dirs": [
    "/home/me/.config/notch/prompts",
    "/work/project/.notch/prompts"
  ],
  "theme_dirs": [
    "/home/me/.config/notch/themes",
    "/work/project/.notch/themes"
  ]
}
```

For example, a shell or per-command override can select a runtime without editing either config file:

```sh
NOTCH_PROVIDER=openai-codex NOTCH_MODEL=gpt-5.6-sol NOTCH_EXPLORE_MODEL=openai-codex/gpt-5.4-mini NOTCH_THINKING_LEVEL=high notch
```

When the optional [`rtk`](https://github.com/rtk-ai/rtk) executable is on `PATH` at startup, Notch's official RTK extension automatically rewrites supported `bash` calls through `rtk rewrite` so command output is filtered before entering model context. RTK is not bundled: if it is absent, Notch shows a startup warning and leaves bash unchanged; if RTK declines a command or cannot rewrite it, Notch silently runs the original command. RTK's own configuration controls command exclusions and output recovery. Use `--no-extensions` to disable the integration for a Notch invocation.

Exploration guidance is enabled by default—no experimental flag is needed. For broad discovery, `explore_codebase` asks workers for evidence-first reports (normally at most 500 words) with file/line references, relevant test evidence, and uncertainties. The parent is guided to verify critical claims with targeted reads rather than repeat the entire search; focused lookups stay direct. This is prompt guidance, not enforced routing or a guarantee of cost savings. Tool permissions are unchanged.

Provider, parent model, and explore model overrides are independent: unset values come from the merged config. `explore_model` selects the default child model for `explore_codebase`; use a provider-qualified value such as `openai-codex/gpt-5.4-mini` only when that cross-provider delegation is intentional. An explicit tool-call model still wins, while an empty or omitted tool model uses `explore_model`, then falls back to the current parent provider/model when `explore_model` is unset. Unqualified tool-call and explore model IDs are resolved on the currently selected parent provider, including after an in-session model switch. Per-task overrides win over the batch default. Notch instructs the agent not to cross providers silently: another provider should be used only when the user explicitly requests it or configures a provider-qualified delegation model. If a requested model is unavailable on the current provider and no alternate provider was named, the agent should ask before trying one. If an explore model is rejected as unavailable, the tool tells the parent to call `list_models` for the selected provider and retry once with a returned model in the closest family/capability tier rather than inventing an ID. `notch models [provider]` lists provider-discovered or fallback models; add `--refresh` to bypass the cache, `--json` for a versioned machine-readable catalog, or `--all` for every supported provider. Fullscreen `/model` selects a provider and filters its models, while `/model refresh` forces discovery. Runtime selection changes subsequent turns and new sessions but does not edit config files. The paths above illustrate the defaults; actual home and workspace-root paths are resolved at startup. `XDG_CONFIG_HOME` relocates config and user resources; `XDG_DATA_HOME` relocates private runtime data. Both must be absolute when set. `NOTCH_HOME` is ignored. Trusted project resources remain under `<workspace-root>/.notch`. Only global configured resource directories are created before trust; trusted project directories may then be created. Notch also discovers shared skills in `~/.agents/skills` and trusted `<workspace-root>/.agents/skills`, plus command templates in `~/.agents/commands` and trusted `<workspace-root>/.agents/commands`; these shared directories are discovered but never created by Notch. `theme` and `thinking_level` can be set in either global or trusted project config. Direct JSON files in `theme_dirs` add or override themes; see [themes](docs/themes.md) for the small semantic schema. The mode-0600 model cache refreshes stale selected-provider data on startup or selector use without a polling timer; `model_refresh_hours` defaults to 24. Interactive release builds also install a newer verified stable release at most once per day by default and relaunch immediately before opening a session; set global `auto_update` to `false` to opt out. See [releases and upgrades](docs/releases.md). `context_window: 0` means use the provider/model default; omit it for the same behavior. `max_context_window` caps that effective window for context reporting and automatic compaction, including after `/model` switches. For example, set it to `200000` to keep a million-token model from growing beyond 200,000 tokens. An explicit smaller `context_window` still wins. The compaction object deliberately uses Pi-compatible camelCase keys. See [themes](docs/themes.md), [thinking controls](docs/tui.md#commands-and-thinking-level), and [compaction](docs/compaction.md).

`cache_retention` accepts `none`, `short`, or `long` and defaults to `short`. Short caching uses provider-default retention; long caching requests one-hour Anthropic or 24-hour OpenAI retention where supported. Normal turns share a stable session affinity key, while one-off compaction summaries disable cache writes. Cache writes can cost more than ordinary input, so use `none` for retention-sensitive workloads or sessions unlikely to reuse a prompt prefix.

Provider credentials:

- `openai-codex`: ChatGPT Plus/Pro OAuth from `notch login openai-codex`.
- `openrouter`: `OPENROUTER_API_KEY` or `notch login openrouter`.
- `anthropic`: `ANTHROPIC_API_KEY`.
- `anthropic-claude-code`: Claude Pro/Max OAuth from `notch login anthropic-claude-code` (or `ANTHROPIC_OAUTH_TOKEN`).
- `openai`: `OPENAI_API_KEY`, unless `base_url` points to a local service such as Ollama.

OAuth credentials are stored in `~/.local/share/notch/auth.json` (or `$XDG_DATA_HOME/notch/auth.json`) with mode `0600` and refreshed when close to expiry. Full details and current real-service verification notes are in [docs/providers.md](docs/providers.md).

## Skills and prompt templates

See [workflow guidance](docs/workflows.md) for short handoffs and a copyable CI-repair section for a user-defined `/ship` prompt.

Every binary includes two built-in skills:

- `/skill:notch-config` configures providers, models, authentication, themes, thinking, compaction, sessions, resources, and MCP;
- `/skill:notch-extension` builds and tests Lua extensions or executable JSON-RPC plugins and explains when MCP or a core change is more appropriate.

The built-ins require no source checkout or external documentation. A user or project skill declaring the same name overrides the bundled version, so the defaults remain customizable.

Additional skills may be either `skills/name.md` or `skills/name/SKILL.md`. Notch discovers them in `~/.agents/skills`, configured `skill_dirs` (defaulting to the user path and, for a trusted workspace, project `.notch/skills`), and trusted `<workspace-root>/.agents/skills`. Command/prompt templates are top-level `.md` files discovered from matching `.agents/commands` and configured prompt directories. Later locations win when names collide, so trusted project `.agents` resources have final precedence. Untrusted/noninteractive and `--safe` runs skip all project resources.

```markdown
---
name: review
description: Review a change for correctness
---
Review the current changes with this focus: $ARGUMENTS
```

Put that file at `.notch/prompts/review.md` or `.agents/commands/review.md` and run `/review concurrency`. Front matter supports scalar `name`, `description`, and `argument-hint` fields (including simple quoted or `|`/`>` values), not arbitrary YAML. `argument-hint` is shown in slash-command completion. Every `$ARGUMENTS` occurrence is replaced. Loaded resource names and descriptions are also added to the system prompt.

## MCP

The default global MCP file is `$XDG_CONFIG_HOME/notch/mcp.json` (or `~/.config/notch/mcp.json` when unset). It is only loaded if the file exists. A trusted project can add servers in `.notch/mcp.json`, or select another project file with `mcp_config` in `.notch/config.json`. Global and project servers are merged. When both files use the same server name, the project definition wins.
Because `mcp.json` is configuration rather than a private credential store, do not put literal secrets in MCP `headers` or `env`. Values in those objects support strict `${NAME}` environment-variable interpolation; loading fails if a referenced variable is unset or malformed. Use `$$` for a literal `$`. Prefer MCP OAuth when available; OAuth credentials are stored privately under the data root.

```json
{
  "mcpServers": {
    "files": {
      "command": "/absolute/path/to/server",
      "args": ["--root", "/work"],
      "env": {"LOG_LEVEL": "warn", "TOKEN": "${FILES_TOKEN}"}
    },
    "remote": {
      "url": "https://mcp.example.test/mcp",
      "headers": {"X-API-Key": "${REMOTE_API_KEY}"}
    },
    "oauth-remote": {
      "url": "https://mcp.example.test/mcp",
      "auth": "oauth"
    },
    "off": {
      "command": "some-server",
      "enabled": false
    }
  }
}
```

A server must specify exactly one of `command` or `url`. `enabled` defaults to true. `${NAME}` references are expanded only in `env` values and HTTP `headers` values when the config loads; unset or malformed references are errors, and `$$` produces a literal `$`. Stdio children receive only a minimal inherited process environment plus the resolved variables explicitly supplied in that server's `env` object; provider credentials and typical CI secrets are not inherited automatically. For OAuth-protected Streamable HTTP servers, set `"auth": "oauth"`, then run `notch mcp login NAME`; `notch mcp status` and `notch mcp logout NAME` inspect or remove the login. Existing Linux `pi-mcp-adapter` keyring entries can be copied with `notch mcp import-pi [PATH]` after the same server names and URLs are present in Notch's global MCP config. OAuth uses protected-resource and authorization-server metadata discovery, dynamic client registration, S256 PKCE, loopback browser callbacks, RFC 8707 resource binding, refresh tokens, and a separate mode-0600 credential store at `~/.local/share/notch/mcp-auth.json`. An optional `"oauth": {"scope": "scope1 scope2"}` object can request explicit scopes instead of the server-advertised defaults. Project MCP configurations may use only a global credential already bound to the exact configured URL; they cannot redirect it to another server.

MCP schemas are discovered on demand. The model initially sees a compact `mcp_search` tool instead of every remote schema. It searches server/tool names and descriptions using case-insensitive keywords (all words must match), revealing up to three matching tools by default, or five with `limit`. Exact tool-name matches rank first, then matches in tool names, then description-only matches; ties are alphabetical. Revealed schemas appear in the next model request; calls use their original `mcp__<server>__<tool>` names through the normal execution, hook, and logging path. Discovery does not execute a remote tool.

For example, `mcp_search({"query":"sentry issues"})` reveals matching issue tools. Refine broad queries to avoid loading unnecessary schemas. Frequently used tools can be pinned by adding `"directTools": ["search_issues"]` to that server's MCP configuration (use exact **remote**, unprefixed tool names). `"directTools": ["*"]` restores eager schema exposure for that server. Unavailable pinned names are configuration errors.

This is lazy **schema disclosure**, not lazy server startup: connections and `tools/list` still happen at startup. Revealed tools remain exposed for the registration's lifetime; restarting or reloading MCP resets disclosure to configured pins. Resuming a session in a new process may require searching again. `/tools` and RPC `get_tools` retain the inventory of permitted tools, including deferred tools; JSONL `session_start.tools` lists schemas currently advertised to the model.

Tool permissions are unchanged. `--exclude-tools` removes targets from both discovery and execution. Explicit `--tools` and active-tool selections expose the selected tools directly; adding only `mcp_search` to a strict allowlist does **not** grant access to excluded targets. Disabling extensions does not disable MCP discovery, but `--no-tools` does. Hiding a schema is not an access-control boundary; a known permitted tool name can still be called directly. Actual savings depend on discovery overhead, tool use, and caching.

Remote tools are registered as `mcp__<server>__<tool>`. Notch performs the MCP 2025-06-18 handshake, follows paginated `tools/list`, and calls tools over stdio or HTTP responses in JSON or SSE form. Resource/prompt MCP capabilities are not implemented yet.

## Sessions and JSON output

Unless `--no-session` is used, every new invocation creates a mode-0600 JSONL file under the configured session directory. The first record is metadata (format version, ID, time, CWD, provider, model); subsequent records contain messages, per-turn provider usage, and durable compaction records. Each append is synced before continuing. In the fullscreen UI, `/new` creates a distinct durable session and clears transcript context and input history; under `--no-session` it performs the same reset in memory. `/resume` switches to a selected saved session and restores its effective transcript, context, and submitted-input history.

`--json` emits one JSON object per line. Current event types include `turn_start`, `text_delta`, `thinking_delta`, `turn_end` (with provider token usage), `provider_retry` (attempt, maximum attempts, delay, and the transient error), `tool_start`, `tool_update`, `tool_end`, `delegation_usage` (separate child input/output tokens, calls, turns, and elapsed `wall_ms`), `queue_update`, `queue_delivered`, compaction events, and `error`. For parallel `explore_codebase` calls, delegated token counts are summed while `wall_ms` is batch elapsed time rather than the sum of child durations. This lets evaluations compare direct and delegated runs without mixing provider and subagent tokens. The `--json` stream is a one-way event interface, not the on-disk session format. Use `--mode rpc` for bidirectional state, prompt, queue, and abort commands.

## Herdr

Notch automatically becomes a first-class [Herdr](https://herdr.dev/docs/) agent when it runs in a Herdr pane. It reports idle, working, and blocked states without delaying agent work, publishes a `notch --resume` command for durable sessions, updates that command after session changes, and releases the pane on exit. No Notch plugin or Herdr integration install is required. Runs outside Herdr are unchanged. Isolated `run_subagent`, `explore_codebase`, and coordinated-helper child processes strip inherited `HERDR_*` variables because they do not own the parent pane; a child can no longer overwrite or release the lead's Herdr lifecycle state.

To let Notch create panes or coordinate other agents, install [Herdr's agent skill](https://herdr.dev/docs/agent-skill/). Notch discovers shared skills under `~/.agents/skills`.

## Extensions

Place `.lua` files or executable-plugin directories below either:

- `$XDG_CONFIG_HOME/notch/extensions` (or `~/.config/notch/extensions` when unset)
- `<workspace-root>/.notch/extensions` (trusted workspaces only)

Lua is a first-class extension format alongside executable plugins. Lua files are loaded directly from each extension directory; executable manifests named `plugin.json` are discovered recursively. Each extension's tools, commands, and hooks register atomically, and registrations are removed when that Lua state, plugin, or MCP connection closes, so failed loads do not leave partial entries behind. Extensions can register model tools, interactive slash commands, and agent hooks. Full examples and the wire protocol are in [docs/extensions.md](docs/extensions.md).

Use `notch extensions install SOURCE` to install a shareable package from GitHub, generic Git, or a local directory. Installed content and its exact commit/digest lock live under `$XDG_DATA_HOME/notch` or `~/.local/share/notch`; updates and removals are atomic. See [extension packages](docs/extension-packages.md) for the manifest, source syntax, integrity checks, security model, and publishing workflow.

## Community

- Read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request.
- Follow the [Code of Conduct](CODE_OF_CONDUCT.md) in project spaces.
- Report vulnerabilities privately using [SECURITY.md](SECURITY.md).
- Notch is available under the [MIT License](LICENSE).
