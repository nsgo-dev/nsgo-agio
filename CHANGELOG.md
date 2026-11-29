# Changelog

## [Unreleased]

- Show the weekly and five-hour limits of the Google account Antigravity signs in to, per model group, on macOS (#4 by @oneo-me).
- Show the included usage of the xAI account Grok Build signs in to.
- End the agents an app left running when it died at its next start with `host.Options.StateDir`, so a resumed session no longer loses messages to a second agent writing it (#8 by @oneo-me).

## [0.3.0] - 2026-11-24

- Let apps set environment variables for an agent and the commands it runs with `agio.Create.Env`.
- Let apps turn off the memory Claude Code, CodeBuddy Code and Codex keep across sessions with `host.Options.NoMemory`.
- Let AppImageUpdate and compatible launchers update Agio's AppImages by downloading only what changed.

## [0.2.0] - 2026-11-19

- Add Cursor, OpenCode, Grok Build, Antigravity, Kiro, Muse Code and fx through their ACP servers.
- End a run in the UI as soon as it is stopped, rather than waiting for the agent to settle.
- Let apps add pages of their own after New task in the sidebar with `App.Pages`.
- Let apps append to agents' system prompts with `host.Options.SystemPrompt` and `agio.Create.SystemPrompt`.
- Let apps attach skills to agents with `host.Options.Skills` and `agio.Create.Skills`.
- Let apps attach MCP servers to agents with `host.Options.MCPServers` and `agio.Create.MCPServers`.
- Let apps serve their own tools to agents with `mcp`, an MCP server over streamable HTTP on the loopback interface behind a token, and tell their agents apart with `Server.AgentFor` and `mcp.Caller`.
- Let apps show items of their own among a `Conversation`'s turns with `Entries`, and scroll to them or to a turn with `ConversationRef`.
- Let apps with a window of their own compose chatview's parts: `Quotas`, `SettingsDialog`, `Footer`, `AppMenu` and `Composer`, and a `Conversation` showing some of its turns or something in place of its composer.
- Let apps with settings of their own show the agents' with `chatview.Agents`, and hear of messages sent with `Conversation.OnSend`.
- Let apps title conversations with an OpenAI-compatible model at a reasoning effort with `naming`, and set the effort of Agio's naming model in its settings.
- Let a started conversation switch to another agent between runs, which carries on from the turns so far, and resume every agent's history with `Earlier` (#1).
- Show each account's limit at the sidebar's end, and the context window at the composer's end.
- Fix conversations resumed right after launch failing as their agent being unavailable while it is still looked for.

## [0.1.0] - 2026-11-13

Agio 0.1.0 is the first release of Neorio's agent core as a Go library, and of Agio, the app built on it, for macOS, Windows and Linux.

- Add drivers for pi, Codex, Claude Code and CodeBuddy Code behind one neutral event stream.
- Add `host.Host` to run conversations in this process, and `wire` to serve them to clients over TCP or any byte stream.
- Add `chatview.App` and `chatview.Conversation` to show any backend with NSGo, with tasks, agent and model settings, and account limits.
- Add Agio, the app in `cmd/agio`, for macOS, Windows and Linux on arm64 and x64, with automatic updates.
- Add tasks in projects to Agio, resumed after a restart and titled by a naming model.
- Add color schemes, background grain, notifications and OpenAI-compatible model services to Agio's settings.
- Send anonymous usage statistics from Agio, with a setting to turn them off.
