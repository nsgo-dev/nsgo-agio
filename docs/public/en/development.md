---
title: Build from source
description: Run, test, build and release Agio from a checkout of the repository.
group: Contributing
order: 50
---

From the repository root:

```sh
go tool nsgo dev cmd/agio
```

## Check and test

```sh
go tool nsgo check
go tool nsgo test
```

Tests run the drivers against fake CLIs and the views without a window. The fake CLIs are shell scripts, so Windows skips those tests. [AGENTS.md](../../../AGENTS.md) says how changes are made, and [ARCHITECTURE.md](../../../ARCHITECTURE.md) maps the packages and their boundaries.

## Build the app

```sh
go tool nsgo build cmd/agio
```

It builds Agio for macOS, Windows and Linux, on arm64 and x64. A build updates itself from the latest GitHub release only when built with `NSGO_UPDATES_KEY`, the secret key of `updates.key` in `cmd/agio/nsgo.yaml`.

`go build -tags agiodemo ./cmd/agio` builds a demo that shows scripted tasks instead of running agents, for the READMEs' screenshots; `bun .github/screenshots/screenshots.mjs` retakes them on macOS.

## Release

Pushing a tag `v<version>` matching `version` in `cmd/agio/nsgo.yaml`, such as `v0.1.0`, publishes that version: the Go module, and a GitHub release of Agio built with the `NSGO_UPDATES_KEY` repository secret. Its notes are the version's section of `CHANGELOG.md`, folded from the fragments in [`changelog.d/`](../../../changelog.d/README.md).

Bugs and plans are in [GitHub Issues](https://github.com/nsgo-dev/nsgo-agio/issues).
