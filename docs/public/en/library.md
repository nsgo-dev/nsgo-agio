---
title: Build with the library
description: Run coding agents in your own NSGo app and show them with Agio's views.
group: Library
order: 30
---

```sh
go get github.com/nsgo-dev/nsgo-agio
```

The library needs Go 1.27 and an [NSGo](https://nsgo.dev/) app for its views, and the agent CLIs you want on the login shell's `PATH`; it runs them with your own sign-ins.

## Show agents in your app

A `host.Host` runs agents in this process, and `chatview.App` shows them in a window:

```go
h := host.New(host.Options{Dir: workDir})
nsgo.Run(func(cx *core.Scope) core.Node {
	return chatview.App{Model: chatview.Bind(cx, h)}
})
h.Close()
```

`chatview.App` brings the tasks in a sidebar, New task, the composer, model and reasoning choices, agent settings and account limits. Its fields add your app's own settings pages, header actions, pages in the sidebar and colors.

For your own layout, `chatview.Conversation` shows a single conversation and its composer. Give its parent a bounded height and key it by the conversation's ID. It can show only some turns, put your own entries among them, or show something in place of the composer, such as a decision your app asks of the user.

Set `agent.Client` to your app's name once, before starting drivers. Agio names the application only through it.

## Choose where agents run

Views reach agents only through `agio.Backend`. A `host.Host` is one; a `wire.Client`, which mirrors a host in another process, is another. Hand either to `chatview.Bind`, and the same view shows local or remote agents. See [Server and clients](server.md).

Everything below `chatview` is headless and never imports NSGo, so a server builds without a UI.

## Send messages

`Backend.Send` starts the conversation's agent when needed.

| While a run is active | Message |
| --- | --- |
| Steer the agent, or queue when it cannot be steered | default |
| Wait until the run ends | `Queue` |
| Abort the run first | `Interrupt` |

`Stop` ends the current run at once and drops queued messages. Agents run with full access in their folder and are never asked for approval, and interactive question tools are turned off, so a turn never waits on a question.

## Keep conversations

Agio persists nothing but records of live agents' process groups in `host.Options.StateDir`, used to end agents a crashed process left running. To resume a conversation after a restart, your app stores its `Cursor`, `Earlier`, `Dir`, `Model` and times, and passes them back to `Backend.Create`.

Agents do not keep the system prompt, skills, MCP servers and environment your app gave, so pass them to `Create` again too. They last one session and never change the user's configuration files.

## Give agents instructions and tools

Set them for every agent in `host.Options` or for one conversation in `agio.Create`:

- **System prompt**, appended to the agent's own. To replace who the built-in agent says it is, set `builtin.Driver.Identity`; how its harness works stays in the prompt.
- **Skills**: directories holding `SKILL.md`, offered in each CLI's own way.
- **MCP servers** over stdio or streamable HTTP, beside the CLI's own.
- **Environment** set over the agent's, seen by the commands it runs.

The built-in agent runs every command the model asks for. To decide on each one first, such as by asking the user, set `builtin.Driver.ApproveTool`.

`host.Options.NoMemory` turns off the memory Claude Code, CodeBuddy Code and Codex keep across sessions, for an app that keeps its own. `host.Options.NoBuiltinSkills` turns off the built-in and cloud-synced skills Claude Code and Codex load by default while keeping user and host skills.

To offer your app's own functions as tools, the `mcp` package serves them on the loopback interface behind a token only your agents get:

```go
srv, err := mcp.Listen(mcp.Options{
	Name:  "notes",
	Tools: []mcp.Tool{{Name: "add_note", Description: "Save a note", InputSchema: schema}},
	Call: func(ctx context.Context, name string, args json.RawMessage) (string, bool) {
		return saveNote(args), false
	},
})
// Offer srv.Agent() in host.Options.MCPServers or agio.Create.MCPServers.
```

`AgentFor` gives each conversation a token of its own, and `mcp.Caller` tells a tool whose call it is.

## Show account limits

Give `host.Options.ReadQuota` a reader, such as `quota.Reader(home)`, and turn accounts on with `host.Options.Quotas` or `Host.SetQuotas`. Only those accounts are read, in the background, and show as rings in the sidebar. `quota` reads the limits of Claude, ChatGPT's Codex, xAI and Antigravity sign-ins, and the balances of DeepSeek, EveryAPI and OpenAI-compatible billing endpoints.

## Title conversations

`naming` asks a model behind an OpenAI-compatible endpoint for a conversation's title from its first message, in English or Simplified Chinese, as Agio titles its tasks.
