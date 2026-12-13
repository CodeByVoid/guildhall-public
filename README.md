English | [简体中文](README.zh-CN.md) | [Français](README.fr.md)

<img src="design/brand/guild-hall.svg" alt="" width="84" height="84">

# Guild Hall (百工坊)

A teammate asks a coding agent to fix a bug, then heads into a meeting. A test fails. You open the same thread on your phone and add, “Check the time zone first. Leave the date format alone.” When your teammate returns, the changes, test results and discussion are in one place.

Guild Hall is a self-hosted AI workspace for software teams. One Mac runs the hub, `guildd`, so teammates can follow the same task across devices.

## Developer Preview & Current Limits

This source preview includes the hub, client projects, a local simulator and tests. Try the simulator before connecting a real coding agent.

- This snapshot ships without installers, app-store releases or a hosted service. Device testing and long-running trials are still in progress. Bidirectional chat translation is outside this snapshot.
- Production sign-in and directory sync require Feishu configuration. The hub targets macOS with an 8 GB design baseline. The app interface is available in English and Simplified Chinese.

## How It Connects

Clients hold no AI vendor keys or release-signing credentials and talk only to your hub over Connect RPC (`/rpc/`) and a multiplexed WebSocket stream (`/stream`). `guildd` never calls model APIs directly; it supervises local executors on the hub.

```text
Clients (Web/H5, macOS, iOS/iPadOS, Android, Windows, TV Wall)
  │  Connect RPC (/rpc/) + WebSocket (/stream)
  ▼
Self-Hosted Hub (macOS, loopback behind a private network such as Tailscale)
  ├─ guildd (Go + SQLite) ──> Hermes, Claude Code, Codex, ACP + loopback MCP
  ├─ guild-buildd + guild-shim ──> 1 local hub slot (+ optional remote nodes / cloud runners)
  └─ guild-signer ──> isolated signing over Unix socket (ephemeral RAM disk & temp keychain)
```

## Key Capabilities

- **Pick up a shared thread.** Add context and follow a task while branch locks coordinate writes. Private threads are designed for their creators. The team display shows shared activity.
- **Queue builds.** The hub runs one local build at a time. Schedule heavier jobs for a quieter window or assign them to a configured build node.
- **Check before retrying.** If a push or notification has an uncertain outcome after a crash, the outbox records it for human review. Release signing runs in a separate process.
- **Track usage and decisions.** Administrators can configure provider accounts, set optional spending limits and review the audit log.

## Quick Start (Local `fakehub`)

Requires the pinned toolchains in `.mise.toml` (Go `1.26.5`, Buf `1.69.0`, `golangci-lint`, Node `24.16.0`, `pnpm` `11.5.0`). Run from the repository root:

```bash
mise install
mise exec -- make gen
mise exec -- ./tools/fakehub --scenario busy-thread --quiet
```

In a second terminal, verify the local simulated hub is ready (no external accounts or API keys required):

```bash
curl -fsS http://127.0.0.1:8480/healthz
# Expected: {"status":"ok","boot_id":"...","version":"0.1.0-fakehub"}
```

Run `./tools/fakehub --list-scenarios` to inspect all 24 scripted scenarios. To run the automated test suites:

```bash
mise exec -- make lint test  # Go backend, contracts, design tokens, and i18n
mise exec -- pnpm -C web test  # Web / H5 Vitest suite (after `pnpm -C web install`)
```

## Repository Layout

- `backend/` — `guildd`, `guild-buildd`, `guild-shim`, `guild-signer`, `guild-winagent`, `guildctl`, and `fakehub` (Go + SQLite).
- `contracts/` — Protobuf/Buf API & stream contracts and cross-platform reducer conformance fixtures.
- `web/` — Svelte 5 / SvelteKit static H5 app and web TV wall (`/app/`, `/wall/`).
- `apple/`, `android/`, `windows/` — Native SwiftUI (`GuildKit` + macOS/iOS/tvOS), Kotlin/Compose, and .NET 8/WinUI 3 clients.
- `design/`, `i18n/`, `tools/` — Shared design tokens/icons, `en`/`zh-Hans` catalogs, and local dev/test harnesses.

## Privacy & Third-Party Notice

Self-hosting still allows data to leave your network. Depending on the integrations you enable, providers may receive prompts, code snippets, logs, member information, backups or release files. Check your authority to process and share that data. Review applicable law and each provider’s terms for retention, team access and commercial use.

Have a person review AI output before merging, releasing or acting on it. This documentation offers no legal advice, compliance certification or security guarantee. Third-party names and trademarks belong to their respective owners. References describe compatibility and do not imply endorsement.

## License

Unless otherwise noted, Guild Hall’s source code and documentation are licensed under the [Apache License 2.0](LICENSE). Third-party components retain their own licenses and notices.
