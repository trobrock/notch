# Providers and authentication

Notch uses native Go HTTP adapters rather than provider SDKs. Select an adapter with `--provider`/`-p` or the `provider` configuration field.

| Provider | API | Authentication |
| --- | --- | --- |
| `openai-codex` | ChatGPT backend's native Codex Responses endpoint | ChatGPT Plus/Pro OAuth |
| `opencode-go` | OpenCode Go Chat Completions | `OPENCODE_API_KEY` (OpenCode Console) |
| `openrouter` | OpenRouter OpenAI-compatible Chat Completions | `OPENROUTER_API_KEY` or OpenRouter OAuth |
| `anthropic` | Native Anthropic Messages | `ANTHROPIC_API_KEY` |
| `anthropic-claude-code` | Native Anthropic Messages | Claude Pro/Max OAuth (or `ANTHROPIC_OAUTH_TOKEN`) |
| `openai` | Native OpenAI Responses | `OPENAI_API_KEY`, or no key for a configured local server such as Ollama |

For agent runs, `base_url` is global-only and ignored in project config. Auth, model-cache, and session paths are fixed below the XDG data root and cannot be configured in JSON. This prevents a repository from redirecting provider traffic or credential/session/cache storage. Provider/model and ordinary behavioral settings may still come from trusted project config.

Model IDs are passed through to the selected service. Availability is determined by the account and provider; a documented example is not a guarantee that a model is enabled for every account.

## Model registry and selection

Notch embeds a small offline model catalog and maintains a mode-0600 cache at `$XDG_DATA_HOME/notch/models.json` (default `~/.local/share/notch/models.json`). Stale entries refresh on startup for the selected provider and when the model selector is opened. `model_refresh_hours` defaults to 24. Refresh is demand-driven: there is no timer or idle polling.

- `anthropic` and `anthropic-claude-code` both use `GET /v1/models` with configured authentication.
- OpenCode Go uses its public `GET /inference/go/v1/models` catalog, with only chat models shown.
- OpenRouter uses its public `GET /models` catalog and records context/reasoning metadata.
- OpenAI and compatible local servers use `GET /v1/models`.
- ChatGPT Codex uses its authenticated subscription model catalog, with the embedded registry as an offline fallback.

Use `notch models [provider]` for a terminal listing or `notch models --refresh [provider]` to force a refresh. `notch models --json [provider]` emits a versioned machine-readable catalog, and `--all` includes every supported provider. This standalone command loads global config only: project provider, model, and `base_url` values do not affect it; the model cache path is fixed below the XDG data root. In fullscreen mode `/model` opens searchable provider/model selectors; `/model refresh` bypasses a fresh cache. Runtime changes preserve context and affect later requests and newly created sessions, but do not modify user/project config.

A provider discovery failure still returns stale cache data or the bundled fallback and reports a warning. Custom OpenAI-compatible `base_url` values receive separate cache scopes so local model catalogs do not overwrite hosted OpenAI data.

All provider adapters require the service's explicit stream completion marker. If an SSE connection closes first, Notch reports an incomplete-stream error rather than accepting partial output as a completed assistant response.

## Reasoning and thinking

Set `thinking_level` in global or project configuration, or pass `--thinking LEVEL`, using one of `off`, `minimal`, `low`, `medium`, `high`, or `xhigh` (default `medium`). The CLI flag has final precedence. In the fullscreen UI, `Shift-Tab` cycles those levels and `/thinking` reports or changes the current value. Runtime changes affect subsequent requests and do not edit configuration.

Except for OpenCode Go, provider adapters transmit the selected level in their native request form. OpenAI Responses, Codex, and OpenRouter use reasoning effort; Anthropic uses adaptive thinking/effort for supported newer models and a bounded thinking-token budget otherwise. `off` omits reasoning settings. Provider APIs and individual models differ: a model may not support all values, and a service may reject, clamp, or reinterpret the requested level. Notch does not treat the configured label as a guarantee of actual reasoning cost or behavior.

The fullscreen UI displays OpenAI/Codex reasoning summaries, Anthropic thinking blocks, and OpenRouter reasoning deltas when the service returns them. If no summary is available, a temporary static thinking indicator is shown instead. Notch cannot force a model to provide a summary.

See the [TUI thinking controls](tui.md#commands-and-thinking-level).

## Prompt caching and cost attribution

`cache_retention` accepts `none`, `short`, or `long` and defaults to `short`. Notch uses explicit system/tool/conversation breakpoints for Anthropic, `prompt_cache_key` for OpenAI and Codex, and `session_id` for OpenRouter sticky routing. Anthropic models routed through OpenRouter receive compatible explicit breakpoints; upstreams with automatic caching continue to use it. Long retention requests one hour from Anthropic and 24 hours from OpenAI where supported. Compaction summaries set retention to `none` because those prompts are normally used once.

Every usage record stores an effective `cost_usd` and `cost_source` when cost is known. OpenRouter's reported cost wins and is retained as `provider_cost_usd`. For known direct Anthropic and OpenAI models, Notch computes `estimated_cost_usd` from a versioned API-list-price catalog and records `pricing_version`; the TUI labels this value as estimated. Subscription/OAuth sessions therefore show API-list-price equivalents, not an assertion about the user's actual subscription bill. Unknown models remain without a cost instead of receiving a guessed rate.

## OAuth commands

```sh
notch login openai-codex
notch login anthropic-claude-code
notch login openrouter

notch logout PROVIDER
notch auth status
```

`notch login`, `notch logout`, `notch auth status`, and `notch auth import-pi` load global configuration only. Credential storage is fixed below the XDG data root; `auth_file` JSON keys are ignored. `notch login PROVIDER` opens a browser authorization flow and also prints the authorization URL. Login is supported for `openai-codex`, `anthropic-claude-code`, and `openrouter`; the `openai` and `anthropic` providers use API keys instead. `logout` removes that provider's stored credential. `auth status` reports credentials in Notch's store (not API keys currently supplied through the environment).

Notch stores credentials at `~/.local/share/notch/auth.json`, or `$XDG_DATA_HOME/notch/auth.json` when set. The file is written with mode `0600`; when Notch must create its parent directory, it uses mode `0700`. Treat the file as a secret: it can contain access and refresh tokens. OAuth credentials that have a refresh token and are within five minutes of expiry are refreshed automatically before use, and the replacement is saved. The stored credential is re-read before every `openai-codex` and `anthropic-claude-code` request rather than cached for the life of the process, so a refresh written by another Notch process is picked up without a restart. If the service still rejects a token with HTTP 401, that request refreshes the credential and is retried once; a session that outlives its access token therefore recovers on its own instead of failing until Notch is restarted. A failed refresh reports the original authorization error with the refresh failure appended. OpenRouter's OAuth exchange produces a non-expiring API key rather than a refreshable token.

## Importing credentials from Pi

A one-time import can copy Pi's provider credentials into Notch:

```sh
# Default source: ~/.pi/agent/auth.json
notch auth import-pi

# Or provide another Pi auth file.
notch auth import-pi /path/to/auth.json
```

The import merges credentials into Notch's own auth store and preserves the ChatGPT account ID needed by Codex. It does not create ongoing synchronization and does not import sessions, config, model registries, or extensions. The import is performed directly by the Notch binary, so Pi and Node.js do not need to be installed or running. After verifying the imported login, Pi's file can remain untouched; use `notch logout PROVIDER` to remove the Notch copy.

## Provider details

### `openai-codex`

Use this provider for a ChatGPT Plus or Pro subscription:

```sh
notch login openai-codex
notch --provider openai-codex --model gpt-5.6-terra
```

This is not the public OpenAI API adapter. It sends native Responses requests to ChatGPT's Codex endpoint and uses the OAuth account scope captured during login. A real subscription request producing text and successfully calling the built-in `read` tool has been tested after temporarily importing a Pi credential. That verifies the provider path and the one-time import path; it does not imply every model or account tier has been tested.

### `opencode-go`

Subscribe to [OpenCode Go](https://opencode.ai/console/go) and create a personal API key in OpenCode Console. Set it as `OPENCODE_API_KEY` in your environment; there is no `notch login` flow for this provider.

```sh
notch --provider opencode-go                       # Defaults to kimi-k3.1-pro
notch --provider opencode-go --model glm-5.4
notch --provider opencode-go --model minimax-m4
notch models --refresh opencode-go                # No key needed to list models
```

Notch uses the Go subscription endpoint, identifies itself with its own user agent, and sends the same conversation ID with each request in a session (even with `--no-session` or `cache_retention: "none"`). OpenCode Go controls reasoning effort and prompt caching; Notch uses the gateway's model defaults. Notch does not send reasoning controls, even when the saved preference is `off`. The footer and `/thinking` show **provider default**; changing the preference still takes effect when you switch to a provider that honors it. The JSON session metadata and `--show-effective-settings` report `effective_thinking_level: "provider_default"` while keeping `thinking_level` unchanged. [RPC state](rpc.md#get_state-get_status-or-status) follows the same distinction. Notch tracks token usage, not your remaining subscription quota. See [OpenCode Go](https://opencode.ai/docs/console/go/) for model availability and plan limits.

Most users should leave `base_url` unset. For a compatible gateway override, set the global `base_url` to the Go API root (the equivalent of `https://opencode.ai/inference/go`), without a trailing `/openai/v1`. Use HTTPS, except for a local loopback IP. Notch does not follow redirects from the gateway.

### `openrouter`

Use either an environment key or browser login:

```sh
export OPENROUTER_API_KEY=...
notch --provider openrouter --model anthropic/claude-sonnet-4.5

# Alternative:
notch login openrouter
notch --provider openrouter --model anthropic/claude-sonnet-4.5
```

`OPENROUTER_API_KEY` takes precedence over a stored OpenRouter login. This adapter uses OpenRouter's streaming Chat Completions API, including tool calls and tool results; it does not route through the Responses adapter. A real request producing text and successfully calling `read` has been tested with `OPENROUTER_API_KEY`. The OAuth implementation has automated coverage, but that real-service test used the environment key.

### `anthropic`

Use an API key for direct access to the Anthropic Messages API:

```sh
export ANTHROPIC_API_KEY=sk-ant-...
notch --provider anthropic --model claude-sonnet-4-5
```

The adapter sends native streaming Messages requests and supports Anthropic tool-use blocks. `ANTHROPIC_API_KEY` is the only authentication method for this provider; there is no stored OAuth credential path for `anthropic`.

### `claude-agent`

Use this provider for a Claude Pro/Max plan or any other login supported by Claude Code. Install Claude Code 2.1.248 or later and sign in first:

```sh
claude auth login
notch --provider claude-agent --model sonnet
```

Notch runs the installed `claude` executable through its stream-JSON Agent SDK protocol. Claude Code owns authentication and model requests. Notch never reads, stores, or copies Claude's OAuth token. Notch disables Claude Code's built-in tools and exposes Notch tools through an in-process MCP bridge, so the usual Notch permissions, tool results, and JSONL history remain authoritative.

Set `NOTCH_CLAUDE_PATH=/absolute/path/to/claude` to choose another executable. The provider disables Claude Code project instructions, memory, and auto-compaction so they do not conflict with Notch. It starts a fresh Claude process for each user turn and replays the durable Notch transcript; one process remains alive across that turn's tool calls. The model catalog currently uses conservative bundled `sonnet`, `opus`, and `haiku` aliases instead of probing Claude Code.

The short provider alias `claude` selects `claude-agent`.

### `anthropic-claude-code` (legacy)

This older provider sends Claude OAuth tokens directly to the Messages API. It remains available for backwards compatibility, but new setups should use `claude-agent`, which follows the current Claude Agent integration model and leaves credentials inside Claude Code.

Use the legacy provider for a Claude Pro or Max subscription via OAuth:

```sh
notch login anthropic-claude-code
notch --provider anthropic-claude-code --model claude-sonnet-4-5
```

Alternatively, supply an OAuth access token through `ANTHROPIC_OAUTH_TOKEN` without running `notch login`. The adapter uses the same native Anthropic Messages API as `anthropic`. Legacy stored `anthropic` OAuth credentials are migrated automatically to `anthropic-claude-code` on first use. Remove a stored credential with `notch logout anthropic-claude-code`.

Anthropic OAuth login, refresh, request headers, and provider behavior have implementation and automated tests. A locally imported Anthropic token was stale, however, so a real Claude Pro/Max subscription call has **not yet been verified**. Do not interpret the automated coverage as a successful production subscription test.

### `openai` and local Ollama

The `openai` adapter calls the public native Responses API:

```sh
export OPENAI_API_KEY=sk-...
notch --provider openai --model gpt-5
```

With a non-empty `base_url`, it calls `<base_url>/v1/responses` and does not require `OPENAI_API_KEY`. This is the adapter used for local Ollama:

```json
{
  "provider": "openai",
  "model": "qwen3.5:9b",
  "base_url": "http://localhost:11434"
}
```

The Ollama release and model must support the Responses endpoint and the tool-calling behavior required by the prompt. A Chat Completions-only local server is not sufficient for this adapter.

### Pricing refresh

Model refresh also checks pricing from `https://models.dev/api.json`. Normal refresh uses `model_refresh_hours` (default 24); `notch models --refresh` and `/model refresh` force both updates. `--all` downloads the pricing catalog only once. Models still come from provider APIs, not the pricing catalog.

Pricing is cached at `$XDG_DATA_HOME/notch/pricing.json` (default `~/.local/share/notch/pricing.json`) and loaded before startup refresh. Failed downloads keep the last valid cache; missing or incomplete entries fall back to bundled rates when available. Otherwise the cost remains unknown, not zero. Model and pricing failures do not discard each other's usable data. Startup refresh is best-effort; explicit refresh reports failures.

Set `"disable_pricing_refresh": true` in config to disable public pricing downloads and use bundled prices only. The public catalog request sends no API credentials or conversation data. Estimates record the catalog content hash in `pricing_version`; past session costs are never recalculated. These are USD API-list-price estimates, not bills. New rates are available only after the public catalog publishes them. OpenRouter's reported request costs remain authoritative.
