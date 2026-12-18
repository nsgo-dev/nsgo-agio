---
title: 简介
description: Agio 是什么、它的应用和库，以及从哪里开始。
group: 开始使用
order: 1
---

Agio 是 [NSGo](https://nsgo.dev/zh/) 应用的智能体核心。它运行编程智能体 CLI，并在手机与桌面上展示它们的工作，既可以在同一个进程里，也可以分成服务端和客户端。

它由两部分组成：

- **应用。** Agio 是一个与智能体协作的窗口：按项目管理任务，设置智能体和模型，配色方案、通知和自动更新。库的功能也在这里演示和测试。
- **库。** 其他 NSGo 应用在它之上搭建自己的开发环境：每个智能体 CLI 一个驱动，一个在 macOS、Windows 或 Linux 上运行它们的 host，一套从其他进程或手机连接它们的 wire 协议，以及面向手机与桌面的视图，共用一套中立的 API。

## 支持的智能体

| 智能体 | 与 Agio 通信的方式 |
| --- | --- |
| pi、Codex、Claude Code | 各自的协议 |
| OpenCode、Grok Build、Antigravity、Kiro、Muse Code、fx、CodeBuddy Code | Agent Client Protocol |
| Agio 内置智能体 | 你配置的 OpenAI 兼容 Chat Completions 端点 |

Agio 运行它在登录 shell 的 `PATH` 中找到的 CLI，使用你自己的登录状态。智能体在自己的文件夹里拥有完全权限，从不请求批准。

## 从哪里开始

1. [下载 Agio](install.md)：支持 macOS、Windows 和 Linux。
2. [使用 Agio](app.md)：新建任务、引导智能体，选择提供商、额度和提醒。
3. [用库构建](library.md)：在你自己的 NSGo 应用里展示智能体。
4. [服务端与客户端](server.md)：在一台电脑上运行智能体，在另一台上展示。
5. [从源码构建](development.md)：从代码检出运行、构建和发布 Agio。

[Go 参考文档](https://pkg.go.dev/github.com/nsgo-dev/nsgo-agio)列出了每个包和类型，[ARCHITECTURE.md](../../../ARCHITECTURE.md) 说明了它们的结构。
