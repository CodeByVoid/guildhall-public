# apple/

GuildKit Swift package plus the macOS, iOS/iPadOS and tvOS apps.

Spec: Dev Plan §7, §9, §12; Master Plan Part 20 C27–C29, C33; first built by WP-025.

- `GuildKit/`: Swift 6 package with `GuildKitCore`, `GuildKitNet`, `GuildKitState`, `GuildKitData` (GRDB), `GuildKitDesign`, and `GuildKitL10n` (ADR 0135). Run `make gen` before building so git-ignored `Gen/` outputs exist.
- `GuildHallMac/`: macOS SwiftUI spike (`swift build --package-path apple/GuildHallMac`): P01 sign-in (Feishu PKCE + fakehub dev-token), V6 privacy gate, P03 project list, P05 read-only live thread, and global header hub status indicator.
- `GuildHallMobile/`, `GuildHallTV/`, `GuildHall.xcworkspace`: Phase 1–3 packages (WP-140+, WP-203+, WP-310+).
