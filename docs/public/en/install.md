---
title: Download Agio
description: Install Agio on macOS, Windows or Linux and give it agents to run.
group: Get started
order: 10
---

Download Agio from the [latest release](https://github.com/nsgo-dev/nsgo-agio/releases/latest).

| System | Architectures |
| --- | --- |
| macOS | arm64, x64 |
| Windows | arm64, x64 |
| Linux | arm64, x64 |

## Give it agents

Agio does not bundle agents. Install the CLIs you want, such as Claude Code, Codex or Grok Build, and sign in to them as usual. Then add each under **Settings → Providers → Add provider**: Agio looks for it on the login shell's `PATH` at once and runs it with your sign-in.

Agio's built-in agent needs no CLI: add it there with an OpenAI-compatible URL, API key and models. See [Providers](app.md#providers).

## Updates

Agio checks GitHub for a newer release daily, and **Check for Updates…** checks now.

| System | A new release |
| --- | --- |
| macOS, Windows | Installs in place, or opens its release page when Agio's folder is read-only |
| Linux | Replaces the AppImage, or installs the release's Debian or Arch package after asking for your password; otherwise opens its release page |

Release notes are on [GitHub Releases](https://github.com/nsgo-dev/nsgo-agio/releases).

## Privacy

Agio sends anonymous usage statistics to Umami: when it is open and used, and which agents messages go to, never prompts, folders or personal data. Turn them off under **Settings → Privacy**. Builds run with `nsgo dev` send nothing.

Agio keeps its settings and tasks in an `Agio` folder in the user's configuration directory.
