---
title: Server and clients
description: Run agents on one computer and show them in an app on another.
group: Library
order: 40
---

A server serves its host, and a client shows a `wire.Client` in place of the host:

```go
// Server
wire.ListenAndServe(host.New(host.Options{Dir: workDir}), "127.0.0.1:7788", token)

// Client
c, err := wire.Dial("127.0.0.1:7788", token)
nsgo.Run(func(cx *core.Scope) core.Node {
	return chatview.App{Model: chatview.Bind(cx, c)}
})
```

The server builds without NSGo, so it runs anywhere Go does. `wire.Serve` serves any byte stream instead of TCP, such as an SSH session.

## Run the examples

From a checkout of the repository:

```sh
go run ./examples/server -token secret
AGIO_TOKEN=secret go tool nsgo dev examples/client
```

| Example | Options |
| --- | --- |
| [`examples/server`](../../../examples/server) | `-listen` address (default `127.0.0.1:7788`), `-token` (default `$AGIO_TOKEN`), `-dir` where new conversations work (default the home folder) |
| [`examples/client`](../../../examples/client) | `AGIO_SERVER` address (default `127.0.0.1:7788`), `AGIO_TOKEN` |

## Keep a server private

A client controls agents with full access to the server's files. Keep a server on a private network and give it a token; the example server refuses to listen beyond this computer without one.

## What to expect

- Client and server must be built from the same protocol version; a mismatch fails at connection instead of misreading.
- Replies read live: a session publishes at most about 30 times a second, and streamed text sends only what arrived.
- Closing the client leaves the server's agents running; a lost connection shows in the client.

[The wire protocol](../../../docs/architecture/wire.md) explains how it works.
