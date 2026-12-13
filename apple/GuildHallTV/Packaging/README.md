# Guild Hall TV Packaging (`WP-312`)

Packaging configuration for `GuildHallTV` (Apple TV 4K, tvOS 26+, TestFlight Q28/Q29) built through `guild-devinfo` and `guild-signer` (Master Plan Part 22.6–22.9, Dev Plan §12.9).

## Conventions

- **Bundle ID**: `com.<team>.guildhall.tv` (configurable template default: `com.guildhall.app.tv`, supplied via `GUILDHALL_TV_BUNDLE_ID` from pinned `guild-devinfo`).
- **Versioning**: `CFBundleShortVersionString` from `GUILD_VERSION_NAME`; `CFBundleVersion` from `GUILD_BUILD_NUMBER` (guildd monotonic counter).
- **Signing & Secrets**: Zero secrets, Team IDs, certificates, provisioning profiles, or App Store Connect API keys are committed here. At signing time, `guild-signer` mounts an ephemeral APFS RAM disk and temporary keychain owned by `guildsign`, runs `fastlane match appstore --readonly --platform tvos`, builds/exports via `ExportOptions.plist`, uploads to TestFlight (`pilot`), and tears down the RAM disk and temp keychain.
- **Account Gate**: Every signing lane and `TVReleasePrecheck` fails early with `developer_account_unconfirmed` unless the team's Apple developer account is `confirmed` in `P19 › Developer info and signing › Apple` (WP-192).
