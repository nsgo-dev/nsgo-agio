---
title: Use Agio
description: Start tasks, steer agents, and set up providers, limits, naming and alerts.
group: Get started
order: 20
---

A task is a conversation with an agent in one project folder. **New task** (<kbd>⌘N</kbd>, or <kbd>Ctrl</kbd>+<kbd>N</kbd> elsewhere) asks which project to work in and offers the folders you used before; its first message starts the agent. Running tasks lead the sidebar, the others follow by when they were last active, and all of them come back after a restart.

## Send a message

- Pick the model, reasoning level and, where a model offers one, a fast speed in the composer.
- Paste screenshots or drop files into the composer to send them with a message; images go to models that see them.
- A message sent while the agent works steers it when its agent supports that (built-in, Codex, pi) and otherwise waits until the run ends.
- **Stop** ends the run at once and drops waiting messages.
- Choosing another agent's model between runs switches agents; the new one is handed the turns so far.

Each turn shows its thinking, the commands, reads and edits it ran, and the streamed answer, with how long it worked. A task keeps the folder of its first message.

## Open the project

The title bar opens a task's folder in Finder or your file manager, a terminal, a development tool or a Git client. Choose which under **Settings → Tools**, or hide one.

## Settings

Open them from the sidebar or with <kbd>⌘,</kbd> (<kbd>Ctrl</kbd>+<kbd>,</kbd> elsewhere).

| Page | What it sets |
| --- | --- |
| General | Language (English or Simplified Chinese), and Ctrl or Alt for Agio's shortcuts outside macOS |
| Theme | Light, dark or system; a color scheme for each; background grain |
| Quotas | Which accounts' limits show in the sidebar |
| Naming | The model that titles new tasks, its reasoning effort and the titles' language |
| Alerts | A sound and a notification when an agent stops |
| Power | Keep the computer, or also the display, awake while agents work |
| Tools | Terminal, development tool and Git client |
| Providers | Agents and model services |
| Statistics, Updates | Usage statistics and update checks |

## Providers

**Add provider** adds one of:

- **A coding agent.** Agio looks for its CLI at once; turn it and each of its models on or off. pi's page also edits the providers of a `models.json` Agio keeps for pi in its own folder, leaving your own one as it is.
- **Agio's built-in agent.** An OpenAI-compatible URL, API key and models; add it more than once for several endpoints.
- **A model service:** DeepSeek, EveryAPI or any OpenAI-compatible one. Fetch its models or add them by name. Services' models title tasks, and their balances can show under Quotas. EveryAPI borrows the key of the `everyapi` CLI's sign-in when none is written.

A model service's models, and those it newly lists, start turned off, so only those you turn on are offered.

## Account limits

Turn on accounts under **Settings → Quotas**: the CLI accounts Agio can read, such as Claude's, ChatGPT's Codex, xAI's and Antigravity's, and the model services you added. Each shows as a ring at the foot of the sidebar with its tightest limit, a balance or a sum spent; select it for all of its limits, when they reset, or what to do when they cannot be read. Agio reads the CLIs' saved sign-ins but never refreshes or changes them.
