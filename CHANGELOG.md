# Changelog

Release notes of published versions are on [GitHub Releases](https://github.com/oneo-me/nsgo-agio/releases).

## [0.5.0] - 2026-12-12

### Added

- Add a built-in minimalist coding agent with a single shell tool, model-editable context, automatic context compaction and per-model selection from Model services. (#20 by @oneo-me)
- Add EveryAPI as a preset model service provider in Settings. (#28 by @oneo-me)
- Add EveryAPI under Providers, reaching the gateway the everyapi CLI signed in to with its key when none is written, drawn with its AI Logo mark. (#23 by @houko)
- Show the EveryAPI wallet balance of the account the everyapi CLI signed in to among the accounts' limits. (#18 by @houko)
- Without the everyapi CLI's sign-in, show the credit left on an EveryAPI service's API key, or what a key without a limit spent. (#23 by @houko)
- Remember the last used model across new tasks and restarts, without scoping it per project. (#26 by @oneo-me)
- Each provider's page turns all of its models on or off at once, and a provider whose models are all off is dimmed in the settings sidebar. (#23 by @houko)
- Each turn says the tokens its model read and wrote and how fast it writes, live while it runs, as Claude Code, Codex and the built-in agent report them; the speed counts only the time the model spent writing, not waiting in a queue or reading the prompt. (#23 by @houko)
- Agio finds Otty, cmux, Rex and kitty as terminals, Antigravity as a development tool, and Tower, GitHub Desktop, Sourcetree, GitKraken, Sublime Merge, GitButler and GitSquid as Git clients on macOS. (#23 by @houko)

### Changed

- Unify coding agents and model services under a Providers settings section with `/models` fetching, custom model toggles, DeepSeek preset, Pi's `models.json` configuration, and a separate Theme page. (#24 by @oneo-me)
- Keep the coding agents an earlier version had on as providers when upgrading, and read accounts' limits with no agent added. (#23 by @houko)
- Configure built-in Agio providers' name, base URL, API key and models directly on their own settings pages, with support for multiple instances. (#25 by @oneo-me)
- Remove the sidebar appearance menu and show enabled providers' limits as quota rings in the sidebar footer. (#27 by @oneo-me)
- Agio opens maximized, unless it was left in full screen. (#23 by @houko)
- Require NSGo at commit 7edc2c6, after 0.6.1-nightly.20261211, for its dimmed settings categories. (#16, #21 by @oneo-me, #23 by @houko)

### Removed

- Drop the Cursor agent, now part of Grok Build, and tell conversations saved with it to choose another agent. (#14 by @oneo-me)

### Fixed

- Let Antigravity sessions start with MCP servers over HTTP, which it reaches without declaring. (#15 by @oneo-me)
- Label an account whose stored token aged out as refreshing on next use instead of a sign-in that expired. (#17 by @houko)
- Give the ACP agents that load no skills for one session, such as Antigravity, Kiro, Muse Code and fx, their skills in the system prompt: each one's name, description and where its `SKILL.md` is. (#19 by @houko)
- Models that Claude Code lists through a gateway are named after it, as everyapi/gpt-6.2-astra with EveryAPI's mark under their own heading in the model picker, instead of being called Claude. (#23 by @houko)
- Typing into a built-in Agio provider's fields no longer loses characters when Agio looks for the agent again. (#23 by @houko)
- Removing, adding or turning on a provider's models keeps the settings page where it was scrolled. (#23 by @houko)
- Claude Code's EveryAPI models follow the EveryAPI provider: removing or turning one off there takes it out of the model picker. (#23 by @houko)
