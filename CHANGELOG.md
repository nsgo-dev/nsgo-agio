# Changelog

Release notes of published versions are on [GitHub Releases](https://github.com/oneo-me/nsgo-agio/releases).

## [0.4.0] - 2026-12-05

### Added

- Show the weekly and five-hour limits of Antigravity's Google account per model group on macOS. (#4, #5, #7 by @oneo-me)
- Show the included usage of Grok Build's xAI account. (#6 by @oneo-me)

### Changed

- Require NSGo 0.5.0. (#12 by @oneo-me)

### Fixed

- End agents left running by an app that died at its next start with `host.Options.StateDir`, so resumed sessions keep their messages. (#8, #9 by @oneo-me)
