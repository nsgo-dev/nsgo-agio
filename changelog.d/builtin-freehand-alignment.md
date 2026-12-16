### Added

- Add OpenAI Responses (HTTP SSE and WebSocket with live `response.steer`), native Anthropic Messages, gateway routing, and cross-protocol transcript conversion to `agent/builtin`. (#47 by @oneo-me)
- Add active prompt caching, Anthropic long-command cache keepalive, tiered USD cost accounting with `MaxCostUSD` budgets, and 5-stage error self-healing to `agent/builtin`. (#47 by @oneo-me)
- Add safe image freezing, silent progress reminders, out-of-session call tracing, `ShellEnvPolicy`, lifecycle hooks, lazy MCP discovery, and offline model metadata to `agent/builtin` and `cmd/agio`. (#47 by @oneo-me)

### Fixed

- Preserve detached background jobs on normal `bash` exit, bound large `bash` and MCP outputs on disk, detect stalled streams, isolate per-model capability fallbacks, and degrade gracefully when an MCP server fails to start. (#47 by @oneo-me)
