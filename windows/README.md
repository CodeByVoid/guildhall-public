# windows/

Windows client: .NET 8 cross-platform core engine (`GuildHall.Core`), WinUI 3 design system (`GuildHall.Design`), WinUI 3 desktop application (`GuildHall.App`), and xUnit test suite (`GuildHall.Core.Tests`).

Spec: Dev Plan §2.7, §8, §14; Master Plan Part 20 C30; WP-150 & WP-151; ADR 0415.

## Projects

- `src/GuildHall.Core` (`net8.0`, plus `net8.0-windows10.0.22621.0` on Windows): Connect unary RPC client with single-flight refresh, `ClientWebSocket` multiplexed stream client with ref-counted multi-window subscriptions and gap/resync handling, all 9 canonical stream reducers + Inbox/Board projections, SQLite cache (2,000-event ring, 20-thread LRU) and offline FIFO outbox (refusing emergency actions offline), `PasswordVault` token store + PKCE loopback OAuth helper, V6 allowlisted crash reporter (stack text only, zero memory dumps), `PrivacyGateStore`, `HubStatusStore`, `SetupWizardStore`, and `.resw` / `L10n.g.cs` bilingual localization (`en` + `zh-Hans`).
- `src/GuildHall.Design` (`net8.0-windows10.0.22621.0`): WinUI 3 `GuildThemeDictionary` wrapping generated `Tokens.xaml` and `Icons.xaml`, `StatusChip`, `WhatIsRecordedCard`, `HubStatusIndicator`, `FourStateHost`, and `CheckListView`.
- `src/GuildHall.App` (`net8.0-windows10.0.22621.0`, `win-x64` + `win-arm64`, Windows 11 23H2+): WinUI 3 `NavigationView` shell, `Ctrl+K` command palette, multi-window manager sharing one `StreamClient`, global header `HubStatusIndicator`, `guildhall://` protocol activation, P01 Sign in + V6 Privacy Notice Gate, and P28 First-run setup (steps 1–5 + extensible slots 6–13 for WP-197).
- `tests/GuildHall.Core.Tests` (`net8.0`): xUnit test suite covering all 14 `contracts/conformance/*.json` fixtures across all 9 topics plus stream, outbox, cache, RPC, privacy gate, crash reporter, hub status, deep-link, localization, and P28 setup tests.

## Build & Test

Run code generation from the repository root first (populates git-ignored `Gen/` directories):

```bash
make gen
```

Run cross-platform Core unit and conformance tests (macOS, Linux, or Windows with .NET 8 SDK):

```bash
dotnet test windows/tests
```

Build the WinUI 3 desktop app on Windows 11 (x64 or Arm64):

```powershell
dotnet build windows/GuildHall.sln -c Release -p:Platform=x64
dotnet publish windows/src/GuildHall.App/GuildHall.App.csproj -c Release -r win-x64
dotnet publish windows/src/GuildHall.App/GuildHall.App.csproj -c Release -r win-arm64
```
