---
title: 用库构建
description: 在你自己的 NSGo 应用里运行编程智能体，并用 Agio 的视图展示它们。
group: 库
order: 30
---

```sh
go get github.com/nsgo-dev/nsgo-agio
```

这个库需要 Go 1.27，视图需要一个 [NSGo](https://nsgo.dev/zh/) 应用，另外需要登录 shell 的 `PATH` 中有你想用的智能体 CLI；它用你自己的登录状态运行它们。

## 在应用里展示智能体

`host.Host` 在本进程中运行智能体，`chatview.App` 在窗口中展示它们：

```go
h := host.New(host.Options{Dir: workDir})
nsgo.Run(func(cx *core.Scope) core.Node {
	return chatview.App{Model: chatview.Bind(cx, h)}
})
h.Close()
```

`chatview.App` 带来侧边栏里的任务、新建任务、输入框、模型与推理档位、智能体设置和账号限额。它的字段可以加入应用自己的设置页面、标题栏操作、侧边栏页面和配色。

如果要用自己的布局，`chatview.Conversation` 展示单个对话和它的输入框。给它的父视图一个有界的高度，并以对话 ID 作为它的键。它可以只展示部分轮次，在轮次之间插入应用自己的条目，或者在输入框的位置展示别的内容，例如应用请用户做的决定。

在启动驱动之前，把 `agent.Client` 设成应用的名字，只设一次。Agio 只通过它称呼应用。

## 选择智能体在哪里运行

视图只通过 `agio.Backend` 接触智能体。`host.Host` 是一种后端；`wire.Client` 镜像另一个进程中的 host，也是一种。把任意一个交给 `chatview.Bind`，同一个视图就能展示本机或远程的智能体。见[服务端与客户端](server.md)。

`chatview` 以下都是无头的，从不导入 NSGo，所以服务端不带 UI 也能构建。

## 发送消息

`Backend.Send` 会在需要时启动对话的智能体。

| 有一轮正在运行时 | Message |
| --- | --- |
| 引导智能体，不支持引导时排队 | 默认 |
| 等这一轮结束 | `Queue` |
| 先中止这一轮 | `Interrupt` |

`Stop` 立即结束当前这一轮，并丢弃排队的消息。智能体在自己的文件夹里拥有完全权限，从不请求批准；交互式提问工具也被关闭，所以一轮不会卡在提问上。

## 保存对话

Agio 只在 `host.Options.StateDir` 中记录运行中智能体的进程组，用来结束崩溃的进程留下的智能体，此外什么都不持久化。要在重启后恢复对话，应用保存它的 `Cursor`、`Earlier`、`Dir`、`Model` 和时间，再把它们传回 `Backend.Create`。

智能体不会保留应用给的系统提示词、技能、MCP 服务器和环境变量，所以也要再次传给 `Create`。它们只在一次会话中有效，从不修改用户的配置文件。

## 给智能体指令和工具

在 `host.Options` 中为所有智能体设置，或在 `agio.Create` 中为单个对话设置：

- **系统提示词**：追加在智能体自己的之后。要替换内置智能体对自己身份的说明，设置 `builtin.Driver.Identity`；关于运行框架如何工作的说明仍会保留。
- **技能**：包含 `SKILL.md` 的目录，以每个 CLI 自己的方式提供。
- **MCP 服务器**：通过 stdio 或 streamable HTTP，与 CLI 自己的并列。
- **环境变量**：设在智能体的环境之上，它运行的命令也能看到。

内置智能体会运行模型要求的每条命令。要先逐条决定是否放行，例如询问用户，设置 `builtin.Driver.ApproveTool`。

`host.Options.NoMemory` 关闭 Claude Code、CodeBuddy Code 和 Codex 跨会话保留的记忆，适合自己管理记忆的应用。`host.Options.NoBuiltinSkills` 关闭 Claude Code 和 Codex 默认加载的内置与云端同步技能，保留用户技能和宿主传入的技能。

要把应用自己的功能作为工具提供，`mcp` 包在回环接口上提供它们，只有你的智能体拿得到令牌：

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

`AgentFor` 给每个对话一个自己的令牌，`mcp.Caller` 告诉工具是谁在调用。

## 展示账号限额

给 `host.Options.ReadQuota` 一个读取器，例如 `quota.Reader(home)`，再用 `host.Options.Quotas` 或 `Host.SetQuotas` 打开账号。只有这些账号会在后台被读取，并在侧边栏显示为圆环。`quota` 读取 Claude、ChatGPT 的 Codex、xAI 和 Antigravity 登录的限额，以及 DeepSeek、EveryAPI 和 OpenAI 兼容计费端点的余额。

## 为对话起标题

`naming` 请 OpenAI 兼容端点后面的模型根据对话的第一条消息起一个英文或简体中文的标题，Agio 的任务就是这样命名的。
