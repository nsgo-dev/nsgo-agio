---
title: Introduction
description: What Agio is, the app and the library, and where to start.
group: Get started
order: 1
---

Agio is the agent core of [NSGo](https://nsgo.dev/) apps. It runs coding agent CLIs and shows their work on phones and desktops, in one process or as a server and its clients.

It comes in two parts:

- **An app.** Agio is a window for working with agents: tasks in projects, agent and model settings, color schemes, notifications and automatic updates. It is also where the library is demonstrated and tested.
- **A library.** Other NSGo apps build their own development environments on it: a driver for each agent CLI, a host that runs them on macOS, Windows or Linux, a wire protocol to reach them from another process or a phone, and views for phones and desktops, behind one neutral API.

## Supported agents

| Agent | Talks to Agio through |
| --- | --- |
| pi, Codex, Claude Code | Its own protocol |
| OpenCode, Grok Build, Antigravity, Kiro, Muse Code, fx, CodeBuddy Code | The Agent Client Protocol |
| Agio's built-in agent | OpenAI-compatible Chat Completions endpoints you configure |

Agio runs the CLIs it finds on the login shell's `PATH` with your own sign-ins. Agents run with full access in their folder and are never asked for approval.

## Where to start

1. [Download Agio](install.md) for macOS, Windows or Linux.
2. [Use Agio](app.md): start tasks, steer agents, and choose providers, limits and alerts.
3. [Build with the library](library.md): show agents in your own NSGo app.
4. [Server and clients](server.md): run agents on one computer and show them on another.
5. [Build from source](development.md): run, build and release Agio from a checkout.

The [Go reference](https://pkg.go.dev/github.com/nsgo-dev/nsgo-agio) lists every package and type, and [ARCHITECTURE.md](../../../ARCHITECTURE.md) maps them.
