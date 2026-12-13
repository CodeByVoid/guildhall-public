[English](README.md) | 简体中文 | [Français](README.fr.md)

<img src="design/brand/guild-hall.svg" alt="" width="84" height="84">

# Guild Hall 百工坊

同事在电脑上让编程助手改一个小问题，然后去开会。你在手机上看到一条测试失败的消息，打开同一个话题，补了一句「先检查时区，别改日期格式」。等他回来，改动、测试结果和你们的讨论都在一起。

百工坊是一个自托管的团队 AI 工作区。团队用一台 Mac 运行中枢服务 `guildd`，成员可以从不同设备跟进同一项工作。

## 开发预览与当前限制

这个源码预览版包含中枢、客户端、模拟环境和测试。你可以先在本地跑一次演示，再决定是否接入真实的编程助手。

- 这个版本没有预编译安装包、商店发布或托管服务。部分真机和长时间运行测试仍待完成。双向聊天翻译不在本版中。
- 正式环境需要配置飞书登录和成员同步。中枢面向 macOS，8 GB 是设计基准。应用界面提供简体中文和英文。

## 连接方式

所有客户端都不保存 AI 供应商密钥和签名证书，只通过 Connect RPC（`/rpc/`）和单条 WebSocket 流（`/stream`）与中枢通信。`guildd` 本身不直连模型接口，而是拉起并管理本地执行器进程。

```text
各端客户端（Web/H5、macOS、iOS/iPadOS、Android、Windows、电视大屏）
  │  Connect RPC (/rpc/) + WebSocket (/stream)
  ▼
自托管中枢（macOS，默认回环监听，经 Tailscale 等内网访问）
  ├─ guildd（Go + SQLite）──> Hermes、Claude Code、Codex、ACP + 本地 MCP
  ├─ guild-buildd + guild-shim ──> 中枢本地单槽构建（可选远程节点 / 云端执行器）
  └─ guild-signer ──> 经 Unix 套接字隔离签名（临时内存盘与临时钥匙串）
```

## 核心能力

- **在同一个话题里接力。** 成员能补充上下文、查看任务进展。分支锁用于协调并发写入。私聊按创建者隔离，团队大屏只展示共享内容。
- **给构建排队。** 中枢一次运行一个本机构建。大型任务可安排在指定时段执行，也可交给已配置的构建节点。
- **中断后先核实。** 如果推送代码或发送消息的结果不确定，系统会保留记录，等待人工确认。发布签名由独立进程处理。
- **看清用量与操作。** 管理员可以配置模型账号、设置可选的预算上限并查看审计记录。

## 快速开始（本地 `fakehub` 演示）

需准备 `.mise.toml` 中固定的工具版本（Go `1.26.5`、Buf `1.69.0`、`golangci-lint`、Node `24.16.0`、`pnpm` `11.5.0`），在仓库根目录执行：

```bash
mise install
mise exec -- make gen
mise exec -- ./tools/fakehub --scenario busy-thread --quiet
```

打开第二个终端，验证本地模拟中枢已就绪（无需任何外部账号或 API Key）：

```bash
curl -fsS http://127.0.0.1:8480/healthz
# 预期输出：{"status":"ok","boot_id":"...","version":"0.1.0-fakehub"}
```

执行 `./tools/fakehub --list-scenarios` 可查看全部 24 个内置演示场景。常用测试入口：

```bash
mise exec -- make lint test  # 后端 Go、契约、设计令牌与多语言检查
mise exec -- pnpm -C web test  # Web / H5 测试（需先执行 pnpm -C web install）
```

## 主要目录

- `backend/` — `guildd`、`guild-buildd`、`guild-shim`、`guild-signer`、`guild-winagent`、`guildctl` 与 `fakehub`（Go + SQLite）。
- `contracts/` — Protobuf/Buf 接口与事件流契约，以及多端一致性测试样例。
- `web/` — Svelte 5 / SvelteKit 静态 H5 应用与网页大屏（`/app/`、`/wall/`）。
- `apple/`、`android/`、`windows/` — SwiftUI（`GuildKit` + macOS/iOS/tvOS）、Kotlin/Compose 与 .NET 8/WinUI 3 原生客户端。
- `design/`、`i18n/`、`tools/` — 统一设计令牌与图标、`en`/`zh-Hans` 文案词库，以及本地联调与测试工具。

## 隐私与第三方说明

自托管并不意味着数据都留在本机。启用外部服务后，提示词、代码片段、日志、成员信息、备份或发布文件可能会发送给相应的服务商。请先确认你有权处理和传输这些数据，并根据适用法律核对服务商的数据保留、团队使用和商业使用条款。

合并代码、发布软件或依据 AI 输出采取行动前，请由人复核。这里的说明不构成法律意见、合规认证或安全保证。第三方名称和商标归各自权利人所有，提及它们仅为说明兼容性。

## 许可协议

除另有说明外，百工坊的源代码和文档采用 [Apache License 2.0](LICENSE) 授权。第三方组件保留各自的许可和声明。
