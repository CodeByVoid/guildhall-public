// WP147PackagingTests.swift — WP-147 macOS packaging, Sparkle Ed25519 appcast, guild.yaml,
// Hardened Runtime entitlements, Fastlane/shell syntax, and `developer_account_unconfirmed` pre-check tests.

import CryptoKit
import Foundation
import GuildHallMacCore
import Testing

@Suite("WP-147 macOS Packaging, Sparkle Appcast, and guild.yaml")
struct WP147PackagingTests {
    // MARK: - Helpers

    private static var packageRootURL: URL {
        // .../apple/GuildHallMac/Tests/GuildHallMacTests/WP147PackagingTests.swift
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // GuildHallMacTests
            .deletingLastPathComponent() // Tests
            .deletingLastPathComponent() // GuildHallMac
    }

    private static var repoRootURL: URL {
        packageRootURL
            .deletingLastPathComponent() // apple
            .deletingLastPathComponent() // repo root
    }

    private struct ProcessOutput {
        let status: Int32
        let stdout: String
        let stderr: String
    }

    private static func runProcess(
        executable: String,
        arguments: [String],
        currentDirectory: URL? = nil,
        environment: [String: String]? = nil
    ) throws -> ProcessOutput {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: executable)
        proc.arguments = arguments
        if let currentDirectory {
            proc.currentDirectoryURL = currentDirectory
        }
        if let environment {
            proc.environment = environment
        }
        let outPipe = Pipe()
        let errPipe = Pipe()
        proc.standardOutput = outPipe
        proc.standardError = errPipe

        try proc.run()
        proc.waitUntilExit()

        let outData = outPipe.fileHandleForReading.readDataToEndOfFile()
        let errData = errPipe.fileHandleForReading.readDataToEndOfFile()
        return ProcessOutput(
            status: proc.terminationStatus,
            stdout: String(decoding: outData, as: UTF8.self),
            stderr: String(decoding: errData, as: UTF8.self)
        )
    }

    // MARK: - 1. Root guild.yaml Validation

    @Test("Root guild.yaml declares devinfo.app = guild-hall and valid macOS notarization config")
    func rootGuildYAMLStructure() throws {
        let guildYAMLURL = Self.repoRootURL.appendingPathComponent("guild.yaml")
        let yamlText = try String(contentsOf: guildYAMLURL, encoding: .utf8)

        let summary = try GuildYAMLInspector.inspect(yamlText: yamlText)
        #expect(summary.schema == 1)
        #expect(summary.devinfoApp == MacPackagingConstants.devinfoAppKey)
        #expect(summary.macOSScheme == MacPackagingConstants.macOSScheme)
        #expect(summary.macOSWorkspace == "apple/GuildHall.xcworkspace")
        #expect(summary.macOSConfiguration == "Release")
        #expect(summary.macOSNotarize == true)
        #expect(summary.protectedBranches.contains("main"))
        #expect(summary.protectedBranches.contains("release/*"))
        #expect(summary.releaseTags.contains("v*"))
        #expect(summary.releaseChecklist == "default")

        // All 5 Guild Hall platforms are declared for devinfo cross-checks.
        #expect(yamlText.contains("ios:"))
        #expect(yamlText.contains("macos:"))
        #expect(yamlText.contains("tvos:"))
        #expect(yamlText.contains("android:"))
        #expect(yamlText.contains("windows:"))
        #expect(MacPlistInspector.scanForForbiddenSecrets(in: yamlText).isEmpty)
    }

    // MARK: - 2. Info.plist, GuildHallMac.entitlements, ExportOptions.plist & dmg-layout.json

    @Test("Info.plist, GuildHallMac.entitlements, and ExportOptions.plist are valid XML plists with Hardened Runtime and zero secrets")
    func plistsAndEntitlementsAreValidAndHardened() throws {
        let packagingDir = Self.packageRootURL.appendingPathComponent("Packaging")
        let infoURL = packagingDir.appendingPathComponent("Info.plist")
        let entitlementsURL = packagingDir.appendingPathComponent("GuildHallMac.entitlements")
        let exportOptionsURL = packagingDir.appendingPathComponent("ExportOptions.plist")
        let dmgLayoutURL = packagingDir.appendingPathComponent("dmg-layout.json")

        // 1. Validate with Apple's plutil -lint.
        let lint = try Self.runProcess(
            executable: "/usr/bin/plutil",
            arguments: ["-lint", infoURL.path, entitlementsURL.path, exportOptionsURL.path]
        )
        #expect(lint.status == 0, "plutil -lint failed: \(lint.stdout) \(lint.stderr)")

        // 2. Inspect Info.plist.
        let infoData = try Data(contentsOf: infoURL)
        let infoText = String(decoding: infoData, as: UTF8.self)
        let info = try MacPlistInspector.inspectInfoPlist(data: infoData)

        #expect(info.bundleIdentifier == "$(PRODUCT_BUNDLE_IDENTIFIER)")
        #expect(info.shortVersionString == "$(MARKETING_VERSION)")
        #expect(info.bundleVersion == "$(CURRENT_PROJECT_VERSION)")
        #expect(info.suFeedURL.hasSuffix(MacPackagingConstants.appcastFeedPath))
        #expect(info.suFeedURL.hasPrefix("https://"))
        #expect(info.suPublicEDKey == "$(GUILDHALL_SPARKLE_PUBLIC_ED_KEY)")
        #expect(info.urlSchemes == [MacPackagingConstants.deepLinkScheme])
        #expect(info.localizations.contains("en"))
        #expect(info.localizations.contains("zh-Hans"))
        #expect(!info.localizations.contains("zh-CN")) // R22: zh-Hans everywhere
        #expect(info.allowsArbitraryLoads == false)
        #expect(MacPlistInspector.scanForForbiddenSecrets(in: infoText).isEmpty)

        // 3. Inspect GuildHallMac.entitlements (strict Hardened Runtime + Keychain + outbound client only).
        let entitlementsData = try Data(contentsOf: entitlementsURL)
        let entitlementsText = String(decoding: entitlementsData, as: UTF8.self)
        let entitlements = try MacPlistInspector.inspectEntitlements(data: entitlementsData)

        #expect(entitlements.isHardenedRuntimeStrict == true)
        #expect(entitlements.getTaskAllow == false)
        #expect(entitlements.allowJIT == false)
        #expect(entitlements.allowUnsignedExecutableMemory == false)
        #expect(entitlements.allowDyldEnvironmentVariables == false)
        #expect(entitlements.disableLibraryValidation == false)
        #expect(entitlements.disableExecutablePageProtection == false)
        #expect(entitlements.networkClient == true)
        #expect(entitlements.networkServer == false)
        #expect(entitlements.keychainAccessGroups == ["$(AppIdentifierPrefix)$(PRODUCT_BUNDLE_IDENTIFIER)"])
        #expect(entitlements.forbiddenPrivacyEntitlements.isEmpty)
        #expect(MacPlistInspector.scanForForbiddenSecrets(in: entitlementsText).isEmpty)

        // 4. Inspect ExportOptions.plist (Developer ID manual export, zero hardcoded teamID).
        let exportData = try Data(contentsOf: exportOptionsURL)
        let exportText = String(decoding: exportData, as: UTF8.self)
        let exportOpts = try MacPlistInspector.inspectExportOptions(data: exportData)

        #expect(exportOpts.method == MacPackagingConstants.exportMethodDeveloperID)
        #expect(exportOpts.signingStyle == "manual")
        #expect(exportOpts.signingCertificate == "Developer ID Application")
        #expect(exportOpts.teamID == "$(DEVELOPMENT_TEAM)")
        #expect(exportOpts.stripSwiftSymbols == true)
        #expect(exportOpts.manageAppVersionAndBuildNumber == false)
        #expect(MacPlistInspector.scanForForbiddenSecrets(in: exportText).isEmpty)

        // 5. Inspect dmg-layout.json (valid JSON + 40 MiB bundle size cap per DP §7.8).
        let layoutData = try Data(contentsOf: dmgLayoutURL)
        let layoutJSON = try #require(
            try JSONSerialization.jsonObject(with: layoutData) as? [String: Any]
        )
        #expect((layoutJSON["volume_name"] as? String) == "Guild Hall")
        #expect((layoutJSON["app_name"] as? String) == "GuildHallMac.app")
        #expect((layoutJSON["format"] as? String) == "UDZO")
        #expect((layoutJSON["max_bundle_size_bytes"] as? Int64) == MacPackagingConstants.maxAppBundleSizeBytes)
    }

    // MARK: - 3. Sparkle Ed25519 Appcast Generation, Verification, and Pilot -> Release Upgrade Detection

    @Test("generate-appcast.sh signs DMG with Ed25519 and MacUpdateChecker detects pilot 0.9.0 (10) -> 1.0.0 (11) upgrade")
    func sparkleAppcastGenerationSignatureAndUpgradeDetection() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("wp147-appcast-test-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        // 1. Create an ephemeral Ed25519 keypair in Swift CryptoKit and write raw Sparkle base64 seed file.
        let privateKey = Curve25519.Signing.PrivateKey()
        let publicKeyBase64 = SparkleSignatureVerifier.publicKeyBase64(for: privateKey)
        let seedFileURL = tempDir.appendingPathComponent("sparkle-ed25519.key")
        let seedBase64 = privateKey.rawRepresentation.base64EncodedString()
        try seedBase64.write(to: seedFileURL, atomically: true, encoding: .utf8)

        // 2. Write two deterministic DMG payloads: previous pilot 0.9.0 (10) and new release 1.0.0 (11).
        let pilotDMG = tempDir.appendingPathComponent("GuildHall-0.9.0-10.dmg")
        let releaseDMG = tempDir.appendingPathComponent("GuildHall-1.0.0-11.dmg")
        let pilotPayload = Data("guildhall-macos-pilot-0.9.0-build-10-dmg-payload".utf8)
        let releasePayload = Data("guildhall-macos-release-1.0.0-build-11-notarized-dmg-payload".utf8)
        try pilotPayload.write(to: pilotDMG)
        try releasePayload.write(to: releaseDMG)

        let scriptURL = Self.packageRootURL
            .appendingPathComponent("Packaging/scripts/generate-appcast.sh")
        let appcastURL = tempDir.appendingPathComponent("appcast.xml")
        let hubBase = "https://hub.guildhall.ts.net"
        let feedURLString = "\(hubBase)/updates/mac/appcast.xml"

        // 3. First generate appcast with previous pilot build 0.9.0 (10).
        let pilotRun = try Self.runProcess(
            executable: "/bin/bash",
            arguments: [
                scriptURL.path,
                "--dmg", pilotDMG.path,
                "--version", "0.9.0",
                "--build", "10",
                "--dmg-url", "\(hubBase)/downloads/guild-hall/0.9.0/GuildHall-0.9.0-10.dmg",
                "--feed-url", feedURLString,
                "--output", appcastURL.path,
                "--ed-key-file", seedFileURL.path,
                "--min-system-version", "15.0",
                "--release-notes", "<p>Pilot build 10</p>",
            ]
        )
        #expect(pilotRun.status == 0, "pilot generate-appcast.sh failed: \(pilotRun.stderr)")

        // 4. Coordinate next build number via MacVersionBuildCoordinator (10 -> 11) and publish 1.0.0 (11).
        let coordinator = MacVersionBuildCoordinator()
        let pilotVersion = try MacAppVersion(marketingVersion: "0.9.0", buildNumber: 10)
        let nextVersion = try coordinator.nextReleaseVersion(
            registryMarketingVersion: "1.0.0",
            currentHubBuildNumber: pilotVersion.buildNumber
        )
        #expect(nextVersion.marketingVersion.description == "1.0.0")
        #expect(nextVersion.buildNumber == 11)
        try coordinator.validateMonotonicProgression(previous: pilotVersion, candidate: nextVersion)
        #expect(coordinator.dmgFilename(for: nextVersion) == "GuildHall-1.0.0-11.dmg")

        let releaseRun = try Self.runProcess(
            executable: "/bin/bash",
            arguments: [
                scriptURL.path,
                "--dmg", releaseDMG.path,
                "--version", nextVersion.marketingVersion.description,
                "--build", String(nextVersion.buildNumber),
                "--dmg-url", "\(hubBase)/downloads/guild-hall/1.0.0/GuildHall-1.0.0-11.dmg",
                "--feed-url", feedURLString,
                "--output", appcastURL.path,
                "--existing-appcast", appcastURL.path,
                "--ed-key-file", seedFileURL.path,
                "--min-system-version", "15.0",
                "--release-notes", "<p>Release 1.0.0 (Build 11)</p>",
            ]
        )
        #expect(releaseRun.status == 0, "release generate-appcast.sh failed: \(releaseRun.stderr)")

        // 5. Parse appcast.xml and verify both items, metadata, and real Ed25519 signature!
        let appcastData = try Data(contentsOf: appcastURL)
        let parser = SparkleAppcastParser()
        let feed = try parser.parse(appcastData)
        #expect(feed.link.absoluteString == feedURLString)
        #expect(feed.items.count == 2)

        let latestItem = try #require(feed.items.first(where: { $0.buildNumber == 11 }))
        #expect(latestItem.shortVersionString == "1.0.0")
        #expect(latestItem.enclosureLength == Int64(releasePayload.count))
        #expect(latestItem.enclosureURL.absoluteString == "\(hubBase)/downloads/guild-hall/1.0.0/GuildHall-1.0.0-11.dmg")

        // Real cryptographic Ed25519 verification via Apple CryptoKit!
        let checker = MacUpdateChecker()
        try checker.verifyDownloadedUpdate(
            dmgData: releasePayload,
            item: latestItem,
            publicKeyBase64: publicKeyBase64
        )

        // Tampering a single byte MUST fail Ed25519 verification.
        var tamperedPayload = releasePayload
        tamperedPayload[0] ^= 0xFF
        #expect(throws: MacPackagingError.signatureVerificationFailed) {
            try checker.verifyDownloadedUpdate(
                dmgData: tamperedPayload,
                item: latestItem,
                publicKeyBase64: publicKeyBase64
            )
        }

        // 6. Upgrade detection from previous pilot build 0.9.0 (10) -> 1.0.0 (11).
        let hubURL = try #require(URL(string: hubBase))
        let resolvedFeedURL = try checker.appcastURL(forHubBaseURL: hubURL)
        #expect(resolvedFeedURL.absoluteString == feedURLString)

        struct StubFetcher: SparkleFeedFetcher {
            let xml: Data
            func fetchAppcast(from url: URL) async throws -> Data { xml }
        }

        let upgradeDecision = try await checker.checkForUpdate(
            installed: pilotVersion,
            currentMacOSVersion: SemanticVersion(major: 15, minor: 2, patch: 0),
            hubBaseURL: hubURL,
            fetcher: StubFetcher(xml: appcastData)
        )
        #expect(upgradeDecision == .updateAvailable(item: latestItem, from: pilotVersion, to: nextVersion))

        // Already running 1.0.0 (11) reports .upToDate.
        let upToDateDecision = try checker.checkForUpdate(
            installed: nextVersion,
            currentMacOSVersion: SemanticVersion(major: 15, minor: 2, patch: 0),
            feedXML: appcastData,
            expectedHubHost: "hub.guildhall.ts.net"
        )
        #expect(upToDateDecision == .upToDate(installed: nextVersion))

        // Off-hub enclosure host MUST be rejected (DP §7.11 item 5: traffic only to hub host).
        #expect(throws: MacPackagingError.offHubUpdateURL(
            expectedHost: "other.guildhall.ts.net",
            actualHost: "hub.guildhall.ts.net"
        )) {
            _ = try checker.checkForUpdate(
                installed: pilotVersion,
                currentMacOSVersion: SemanticVersion(major: 15, minor: 2, patch: 0),
                feedXML: appcastData,
                expectedHubHost: "other.guildhall.ts.net"
            )
        }

        // Build number regression MUST be rejected by MacVersionBuildCoordinator.
        #expect(throws: MacPackagingError.buildNumberRegression(previous: 11, candidate: 10)) {
            try coordinator.validateMonotonicProgression(previous: nextVersion, candidate: pilotVersion)
        }
    }

    // MARK: - 4. V6 `developer_account_unconfirmed` Pre-Check Gate

    @Test("Release pre-check rejects developer_account_unconfirmed before signing and accepts confirmed account")
    func releasePrecheckEnforcesDeveloperAccountConfirmed() throws {
        let gate = MacReleaseGate()

        for unconfirmedStatus in [
            AppleDeveloperAccountStatus.unconfigured,
            AppleDeveloperAccountStatus.configured,
            AppleDeveloperAccountStatus.failed,
        ] {
            let input = MacReleasePrecheckInput(
                devinfoAppKey: MacPackagingConstants.devinfoAppKey,
                appleAccountStatus: unconfirmedStatus,
                appleTeamID: "TEAMPLACE1",
                marketingVersion: "1.0.0",
                buildNumber: 11,
                hasReleaseManager: true,
                hasDevinfoPin: true
            )
            let result = gate.evaluate(input)
            #expect(result.allowed == false)
            #expect(result.reasonCode == MacPackagingConstants.developerAccountUnconfirmedCode)
            #expect(result.detailDeepLink == MacPackagingConstants.appleSigningDeepLink)
            #expect(result.messageEN.contains("not confirmed"))
            #expect(result.messageZH.contains("尚未确认"))

            #expect(throws: MacPackagingError.self) {
                try gate.validate(input)
            }
        }

        // Confirmed Apple developer account with valid metadata passes cleanly.
        let confirmedInput = MacReleasePrecheckInput(
            devinfoAppKey: MacPackagingConstants.devinfoAppKey,
            appleAccountStatus: .confirmed,
            appleTeamID: "TEAMPLACE1",
            marketingVersion: "1.0.0",
            buildNumber: 11,
            hasReleaseManager: true,
            hasDevinfoPin: true,
            sparkleKeyDevinfoPath: MacPackagingConstants.sparkleKeyDevinfoPath
        )
        let okResult = gate.evaluate(confirmedInput)
        #expect(okResult.allowed == true)
        #expect(okResult.reasonCode == nil)
        try gate.validate(confirmedInput)

        // Missing release manager is rejected with `no_release_manager`.
        let noRMResult = gate.evaluate(
            MacReleasePrecheckInput(
                appleAccountStatus: .confirmed,
                marketingVersion: "1.0.0",
                buildNumber: 11,
                hasReleaseManager: false,
                hasDevinfoPin: true
            )
        )
        #expect(noRMResult.allowed == false)
        #expect(noRMResult.reasonCode == MacPackagingConstants.noReleaseManagerCode)

        // Unencrypted Sparkle key path is rejected.
        let badSparkleResult = gate.evaluate(
            MacReleasePrecheckInput(
                appleAccountStatus: .confirmed,
                marketingVersion: "1.0.0",
                buildNumber: 11,
                hasReleaseManager: true,
                hasDevinfoPin: true,
                sparkleKeyDevinfoPath: "apple/sparkle/plaintext.key"
            )
        )
        #expect(badSparkleResult.allowed == false)
        #expect(badSparkleResult.reasonCode == "invalid_sparkle_key_path")
    }

    // MARK: - 5. Fastlane Ruby Syntax, Shell Script Syntax, and Pipeline Contract Audit

    @Test("Fastlane Appfile/Fastfile/Matchfile pass ruby -c, scripts pass bash -n, and pipeline enforces WP-147 gates")
    func fastlaneAndShellScriptsPassSyntaxAndContractChecks() throws {
        let fastlaneDir = Self.packageRootURL.appendingPathComponent("fastlane")
        let scriptsDir = Self.packageRootURL.appendingPathComponent("Packaging/scripts")

        let rubyFiles = ["Appfile", "Fastfile", "Matchfile"].map {
            fastlaneDir.appendingPathComponent($0)
        }
        for file in rubyFiles {
            let check = try Self.runProcess(
                executable: "/usr/bin/env",
                arguments: ["ruby", "-c", file.path]
            )
            #expect(check.status == 0, "ruby -c failed for \(file.lastPathComponent): \(check.stderr)")
            let text = try String(contentsOf: file, encoding: .utf8)
            #expect(MacPlistInspector.scanForForbiddenSecrets(in: text).isEmpty)
        }

        let shellFiles = ["package-dmg.sh", "generate-appcast.sh"].map {
            scriptsDir.appendingPathComponent($0)
        }
        for file in shellFiles {
            let check = try Self.runProcess(
                executable: "/bin/bash",
                arguments: ["-n", file.path]
            )
            #expect(check.status == 0, "bash -n failed for \(file.lastPathComponent): \(check.stderr)")
            let text = try String(contentsOf: file, encoding: .utf8)
            #expect(MacPlistInspector.scanForForbiddenSecrets(in: text).isEmpty)
        }

        // Verify Fastfile contains the complete WP-147 release contract.
        let fastfileText = try String(contentsOf: fastlaneDir.appendingPathComponent("Fastfile"), encoding: .utf8)
        #expect(fastfileText.contains("developer_account_unconfirmed"))
        #expect(fastfileText.contains("require_apple_account_confirmed!"))
        #expect(fastfileText.contains("ENABLE_HARDENED_RUNTIME=YES"))
        #expect(fastfileText.contains("notarytool"))
        #expect(fastfileText.contains("stapler"))
        #expect(fastfileText.contains(MacPackagingConstants.sparkleKeyDevinfoPath))
        #expect(fastfileText.contains(MacPackagingConstants.appcastFeedPath))
        #expect(fastfileText.contains("package-dmg.sh"))
        #expect(fastfileText.contains("generate-appcast.sh"))
    }
}
