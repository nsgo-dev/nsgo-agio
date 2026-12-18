### Added

- Add OpenAI Responses and Anthropic Messages endpoints to the built-in agent. (#47 by @oneo-me)
- Add prompt caching, cost budgets and automatic error recovery to the built-in agent. (#47 by @oneo-me)
- Add lifecycle hooks, a shell environment policy and lazily discovered MCP tools to the built-in agent. (#47 by @oneo-me)

### Fixed

- Keep the built-in agent's background jobs and long outputs, and recover from stalled streams and failed MCP servers. (#47 by @oneo-me)
