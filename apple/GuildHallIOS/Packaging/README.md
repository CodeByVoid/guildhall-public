# GuildHallIOS Packaging & TestFlight Release (WP-207)

Spec: Development Plan §9.8–§9.12, WP-207; Master Plan Part 22, R4, R6, R23, R44.

## Files

- `Info.plist`: Universal iPhone/iPad bundle metadata, `en` & `zh-Hans` localizations, `guildhall://` URL scheme, `BGTaskSchedulerPermittedIdentifiers` (`com.guildhall.ios.refresh`), `NSFaceIDUsageDescription`.
- `GuildHallIOS.entitlements`: Shared Keychain group for tokens & Secure Enclave P-256 emergency signing key, optional APNs production entitlement.
- `ExportOptions.plist`: App Store Connect / TestFlight manual export using `match AppStore $(GUILDHALL_IOS_BUNDLE_ID)` with dSYM upload enabled for hub crash symbolication (`WP-186`).
- `fastlane/Appfile` & `fastlane/Fastfile`:
  - `precheck`: Fails fast (`< 5 s`) with `developer_account_unconfirmed` and link `guildhall://admin/p19/signing` when `GUILDHALL_APPLE_ACCOUNT_STATUS != confirmed`, signing nothing.
  - `ui_test`: Runs `GuildHallIOS.xctestplan` on iOS Simulator inside heavy `ui-test` jobs (node, cloud runner, or 8 GB exclusive window).
  - `release`: Enforces `precheck`, fetches `match` `appstore` profiles into the ephemeral RAM-disk keychain owned by `guildsign`, archives IPA + dSYMs.
  - `upload_testflight`: Uploads signed IPA through the hub outbox only after release-manager `"Sign off release"` (R6, D9).
- `GuildHallIOS.xctestplan` & `UITests/GuildHallIOSUITests.swift`: Bilingual (`en` & `zh-Hans`) XCUITest plan covering respond flows, background/reconnect, offline outbox, and P18 Level-E biometric confirmations.

## Zero-Secret Hygiene

No Apple IDs, App Store Connect `.p8` keys, provisioning profiles, certificates, or keychain passwords are stored in this repository. All signing secrets exist solely on the signing job's RAM disk owned by `guildsign`.
