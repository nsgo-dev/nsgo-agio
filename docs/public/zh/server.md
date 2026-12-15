---
title: 服务端与客户端
description: 在一台电脑上运行智能体，在另一台电脑的应用里展示它们。
group: 库
order: 40
---

服务端提供自己的 host，客户端用 `wire.Client` 代替 host 来展示：

```go
// Server
wire.ListenAndServe(host.New(host.Options{Dir: workDir}), "127.0.0.1:7788", token)

// Client
c, err := wire.Dial("127.0.0.1:7788", token)
nsgo.Run(func(cx *core.Scope) core.Node {
	return chatview.App{Model: chatview.Bind(cx, c)}
})
```

服务端不依赖 NSGo，Go 能跑的地方它都能跑。`wire.Serve` 可以用任意字节流代替 TCP，例如一个 SSH 会话。

## 运行示例

在存储库的代码检出中：

```sh
go run ./examples/server -token secret
AGIO_TOKEN=secret go tool nsgo dev examples/client
```

| 示例 | 选项 |
| --- | --- |
| [`examples/server`](../../../examples/server) | `-listen` 地址（默认 `127.0.0.1:7788`）、`-token`（默认 `$AGIO_TOKEN`）、`-dir` 新对话的工作目录（默认主目录） |
| [`examples/client`](../../../examples/client) | `AGIO_SERVER` 地址（默认 `127.0.0.1:7788`）、`AGIO_TOKEN` |

## 让服务端保持私有

客户端控制的智能体对服务端的文件拥有完全权限。把服务端放在私有网络里，并给它一个令牌；没有令牌时，示例服务端拒绝在本机以外监听。

## 会怎样运行

- 客户端和服务端必须用同一个协议版本构建；版本不一致会在连接时明确失败，而不是互相读错。
- 回复读起来是实时的：一个会话每秒最多发布约 30 次，流式文本只发送新到达的部分。
- 关闭客户端不会停止服务端的智能体；连接断开会显示在客户端里。

[wire 协议](../../../docs/architecture/wire.md)说明了它的工作方式。
