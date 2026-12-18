---
title: 下载 Agio
description: 在 macOS、Windows 或 Linux 上安装 Agio，并给它要运行的智能体。
group: 开始使用
order: 10
---

从[最新版本](https://github.com/nsgo-dev/nsgo-agio/releases/latest)下载 Agio。

| 系统 | 架构 |
| --- | --- |
| macOS | arm64、x64 |
| Windows | arm64、x64 |
| Linux | arm64、x64 |

## 添加智能体

Agio 不自带智能体。安装你想用的 CLI，例如 Claude Code、Codex 或 Grok Build，像平常一样登录。然后在 **设置 → 提供商 → 添加提供商** 里逐个添加：Agio 会立即在登录 shell 的 `PATH` 中查找它，并用你的登录状态运行。

Agio 内置智能体不需要 CLI：在同一处添加它，填写 OpenAI 兼容的 URL、API 密钥和模型。见[提供商](app.md#提供商)。

## 更新

Agio 每天检查 GitHub 上是否有新版本，**检查更新…** 会立即检查。

| 系统 | 有新版本时 |
| --- | --- |
| macOS、Windows | 就地安装；Agio 所在文件夹只读时打开发布页面 |
| Linux | 替换 AppImage，或在输入密码后安装发布中的 Debian 或 Arch 软件包；其他情况打开发布页面 |

更新日志在 [GitHub Releases](https://github.com/nsgo-dev/nsgo-agio/releases)。

## 隐私

Agio 会向 Umami 发送匿名使用统计：何时打开和使用，以及消息发给了哪些智能体，从不包含提示词、文件夹或个人数据。可在 **设置 → 隐私** 中关闭。用 `nsgo dev` 运行的构建不发送任何数据。

Agio 把设置和任务保存在用户配置目录下的 `Agio` 文件夹里。
