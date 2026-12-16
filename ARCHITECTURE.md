# Agio architecture

Agio is the agent core of NSGo apps: drivers that run coding agent CLIs and turn their protocols into one neutral event stream, a host that folds those events into conversations, a wire protocol that carries a host to other processes, and NSGo views that show any of them. Applications compose these into a single process or a server and its clients.

## Code map

| Path | Responsibility |
| --- | --- |
| `.` (`agio`) | `Backend`, the contract between what runs conversations and what shows them, and its state types |
| `agent` | Tool-neutral driver, session, model catalog and event types, and child process plumbing shared by drivers |
| `agent/builtin` | In-process minimalist driver talking to OpenAI Chat Completions, OpenAI Responses (HTTP/WebSocket) and Anthropic Messages endpoints: a single shell tool, model-editable `transcript.json` with frozen images, per-turn meters and progress reminders, automatic compaction, shell env policy, hooks, call tracing and eager/lazy MCP |
| `agent/pi`, `agent/codex`, `agent/claude`, `agent/acp` | One driver per CLI; `acp` runs the CLIs speaking the Agent Client Protocol |
| `agent/codebuddy`, `agent/acpcli` | How each ACP CLI is found and started: CodeBuddy Code, and in `acpcli` OpenCode, Grok Build, Antigravity, Kiro, Muse Code and fx, which reuse the sign-in their CLI keeps |
| `quota` | Account limits read the way providers' CLIs read them, explicit API-key balance fetchers for DeepSeek, EveryAPI and OpenAI-compatible billing endpoints, which account a model uses, and the EveryAPI gateway and relay key its CLI signed in with |
| `mcp` | An MCP server of an application's own tools for the agents it runs, over streamable HTTP on the loopback interface behind tokens only the agents get, one per caller when the application tells its agents apart |
| `naming` | A conversation's title from its first message, asked of an OpenAI-compatible model, for Agio's tasks and other apps' conversations |
| `transcript` | Turns folded from events, and the patches that carry them |
| `host` | A `Backend` running agents in this process: discovery, turning tools and models on and off, account limits, sessions, interruption and choices |
| `wire` | Framed JSON peer, `Serve` for a backend and `Client`, a `Backend` mirroring one |
| `chatview` | NSGo views of any `Backend`, built from `ui/chat`: conversations shown as tasks, New task, agent settings, limits, update checks and the macOS menu bar, with their catalogs in `locales`; an app with a window of its own composes their parts, a conversation showing some of its turns or something in place of its composer |
| `shellenv`, `internal/childproc` | The login shell's environment, and process groups started and stopped as a whole |
| `internal/launchers` | The file manager, terminals, development tools and Git clients installed, which open a folder |
| `cmd/agio` | Agio, the single-process app: its settings and their pages, the window, projects and tasks it resumes, naming new tasks, alerts, keeping awake, launchers and usage statistics; built with `agiodemo`, it shows scripted tasks for the READMEs' screenshots |
| `examples/` | A server and a client |

## Boundaries

- Everything below `chatview` is headless: it never imports NSGo, so a server builds without a UI.
- `host` and `wire` speak only `agent`'s neutral types; no package above the drivers reads a CLI's own protocol.
- Views reach agents only through `agio.Backend`, so the same view shows local and remote agents. Requests run off the engine because a remote backend answers over the network.
- `Create` returns once `State` shows the conversation; views rely on it to select what they created.
- A conversation keeps the directory of its first message, as sessions cannot move between folders. A new message sent while a run is active steers the agent when its session supports mid-turn steering and otherwise queues for delivery after the run settles; `Message.Queue` skips steering and always queues behind an active run, explicit `Stop` cancels the run and discards queued messages, and `Message.Interrupt` aborts first.
- Choosing another tool's model between runs ends the agent and keeps its session in `Earlier`. The next agent's first message opens with the earlier turns, which reading its history drops again.
- Agents run with full access in their directory and are never asked for approval; a host signals only the process groups it started, or that an earlier process recorded in `host.Options.StateDir` and left running when it died, so a resumed session never has two agents writing it.
- Agio persists nothing but the records of live agents' process groups in `StateDir`. An application that keeps conversations stores their `Cursor`, `Earlier`, `Dir`, `Model` and times, and passes its remembered folders to `chatview.App`.
- Agents do not keep the `SystemPrompt`, `Skills`, `MCPServers` and `Env` an application gave, so it passes them again when it resumes a conversation with `Create`.
- Skills are directories holding `SKILL.md`, offered for one session in each CLI's own way: pi's `--skill`, Codex's extra skill roots, and a temporary plugin for Claude Code and CodeBuddy Code, so their names carry the client's prefix; `agent/builtin` and the other ACP CLIs, which load no skills for one session, are told in the system prompt each skill's name, description and `SKILL.md` path.
- System prompts, skills and MCP servers last one session and never change the user's configuration files.
- MCP servers, over stdio or streamable HTTP, join each CLI's own: Claude Code's `--mcp-config`, Codex's thread configuration, ACP's `mcpServers` and a temporary pi extension. In pi, a server of the same name in `mcp.json` wins.
- A conversation's `Env` is set over the environment of its agent's own process, so the commands it runs see it. Its `PATH` only adds directories around the agent's, which `$PATH` stands for.
- Codex also gets `Env`, except `PATH`, through the thread's `shell_environment_policy.set`, as a user's policy may filter names such as `*TOKEN*`.
- `host.Options.NoMemory` turns off the memory a CLI keeps across sessions, for an application keeping its own. It reaches Claude Code, CodeBuddy Code and Codex; the other CLIs are left as they are.
- An application that keeps the agents and models turned off, or the model last used, passes them to `host.Options`. Limits are read again after a restart.

## Core flows

**Discovery.** A host reads the login environment once, then locates each enabled CLI and reads its model catalog in parallel; each tool is usable once its own check ends. A tool turned off is not looked for, and one turned on is looked for unless it was found before.

**A message.** `Send` binds the conversation's model, appends a running turn and starts the agent when needed. Drivers may report events before `Start` returns, so the host holds them until the session is known, then applies every callback in order on one goroutine. `Stop` ends the current turn at once and aborts in the background, so the UI does not wait for the agent to settle. Choices made later are applied to the live agent one at a time, latest last.

**Account limits.** A host given `ReadQuota` reads only the accounts explicitly enabled through `host.Options.Quotas` or `Host.SetQuotas`, in the background with the login environment, at most every five minutes, or fifteen for Claude, whose endpoint rate-limits most; a window resetting sooner brings the read forward, and a rate limit backs off. Credentials are only read, never refreshed. Every enabled account stays present in `State.Quotas` regardless of whether limits could be fetched, and a failed read keeps the previous limits unless credentials are missing. The sidebar's footer ends with a ring for each enabled account showing its shortest window limiting all its models, or the exhausted one blocking longest, or a balance or a sum spent, each opening all of that account's limits or its sign-in or error note.

**Remote clients.** A served session publishes at most about 30 times a second: the tools and conversation headers when they change, and each conversation's turns as transcript patches, so streamed text sends only what arrived.

## Verification

Headless tests run the drivers against fake CLIs, the host and wire against a scripted driver, and `chatview` through `nsgotest`. The fake CLIs are shell scripts, so Windows skips the tests using them. Native windows and real agents need manual review.

## Subjects

| Document | When to read |
| --- | --- |
| [Wire protocol](docs/architecture/wire.md) | Changing how backends travel between processes |
