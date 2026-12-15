---
title: 从源码构建
description: 从存储库的代码检出运行、测试、构建和发布 Agio。
group: 参与开发
order: 50
---

在存储库根目录运行：

```sh
go tool nsgo dev cmd/agio
```

## 检查和测试

```sh
go tool nsgo check
go tool nsgo test
```

测试用假的 CLI 运行驱动，视图在没有窗口的情况下测试。假的 CLI 是 shell 脚本，所以 Windows 会跳过用到它们的测试。[AGENTS.md](../../../AGENTS.md) 说明了改动的方式，[ARCHITECTURE.md](../../../ARCHITECTURE.md) 说明了各个包和它们之间的边界。

## 构建应用

```sh
go tool nsgo build cmd/agio
```

它为 macOS、Windows 和 Linux 构建 Agio，支持 arm64 和 x64。只有用 `NSGO_UPDATES_KEY`（`cmd/agio/nsgo.yaml` 中 `updates.key` 对应的私钥）构建时，构建出的应用才会从 GitHub 最新版本自动更新。

`go build -tags agiodemo ./cmd/agio` 构建一个演示版，展示脚本化的任务而不运行智能体，用于 README 的截图；在 macOS 上运行 `bun .github/screenshots/screenshots.mjs` 即可重新截取。

## 发布

推送与 `cmd/agio/nsgo.yaml` 中 `version` 一致的标签 `v<version>`（例如 `v0.1.0`）就会发布这个版本：Go 模块，以及用 `NSGO_UPDATES_KEY` 存储库密钥构建的 Agio GitHub 版本。版本说明是 `CHANGELOG.md` 中该版本的章节，由 [`changelog.d/`](../../../changelog.d/README.md) 中的片段汇总而成。

问题和计划在 [GitHub Issues](https://github.com/nsgo-dev/nsgo-agio/issues)。
