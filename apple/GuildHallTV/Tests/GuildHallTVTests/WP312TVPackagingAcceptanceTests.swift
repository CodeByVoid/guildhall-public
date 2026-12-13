// WP-312 Acceptance Tests: tvOS packaging through guild-devinfo (`com.<team>.guildhall.tv`),
// Info.plist / Entitlements / ExportOptions.plist / fastlane Appfile & Fastfile audit (TestFlight
// Q28/Q29 Apple TV 4K), zero committed secrets, and `TVReleasePrecheck` early fail with
// `developer_account_unconfirmed` when Apple developer account is not confirmed (WP-192).

import Foundation
import GuildHallTVCore
import GuildKitCore
import GuildKitL10n
import XCTest

final class WP312TVPackagingAcceptanceTests: XCTestCase {
    private func packagingDirectoryURL() -> URL {
        // apple/GuildHallTV/Tests/GuildHallTVTests/<file> -> apple/GuildHallTV/Packaging
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .appendingPathComponent("Packaging")
    }

    func testPackagingManifestsAreValidAndContainZeroSecrets() throws {
        let dir = packagingDirectoryURL()
        let report = try TVPackagingManifestAuditor.audit(packagingDirectory: dir)

        XCTAssertTrue(report.hasInfoPlist)
        XCTAssertTrue(report.hasEntitlements)
        XCTAssertTrue(report.hasExportOptions)
        XCTAssertTrue(report.hasFastlaneAppfile)
        XCTAssertTrue(report.hasFastlaneFastfile)
        XCTAssertTrue(report.fastfileChecksDeveloperAccount)
        XCTAssertEqual(report.exportMethod, "app-store-connect")
        XCTAssertTrue(report.bundleIDTemplate.contains("com.guildhall.app.tv"))
        XCTAssertTrue(report.secretFindings.isEmpty, "Forbidden secrets found: \(report.secretFindings)")
        XCTAssertTrue(report.isHealthy)

        // Verify Info.plist carries bilingual `en` + `zh-Hans` (never `zh-CN`), tvOS device family 3,
        // and monotonic `GUILD_BUILD_NUMBER` wiring.
        let infoData = try Data(contentsOf: dir.appendingPathComponent("Info.plist"))
        let info = try XCTUnwrap(PropertyListSerialization.propertyList(from: infoData, format: nil) as? [String: Any])
        let localizations = try XCTUnwrap(info["CFBundleLocalizations"] as? [String])
        XCTAssertEqual(localizations, ["en", "zh-Hans"])
        XCTAssertFalse(localizations.contains("zh-CN"))
        XCTAssertEqual(info["UIDeviceFamily"] as? [Int], [3])
        XCTAssertTrue(((info["CFBundleVersion"] as? String) ?? "").contains("GUILD_BUILD_NUMBER"))
        XCTAssertEqual(info["MinimumOSVersion"] as? String, "26.0")

        // Verify fastlane Appfile & Fastfile target Apple TV 4K TestFlight with readonly match.
        let appfile = try String(contentsOf: dir.appendingPathComponent("fastlane/Appfile"), encoding: .utf8)
        XCTAssertTrue(appfile.contains("GUILDHALL_TV_BUNDLE_ID"))
        XCTAssertTrue(appfile.contains("com.guildhall.app.tv"))

        let fastfile = try String(contentsOf: dir.appendingPathComponent("fastlane/Fastfile"), encoding: .utf8)
        XCTAssertTrue(fastfile.contains("default_platform(:tvos)"))
        XCTAssertTrue(fastfile.contains("readonly: true"))
        XCTAssertTrue(fastfile.contains("upload_to_testflight"))
        XCTAssertTrue(fastfile.contains("appletvos"))
        XCTAssertTrue(fastfile.contains("developer_account_unconfirmed"))
        XCTAssertTrue(fastfile.contains("GUILDHALL_APPLE_ACCOUNT_STATUS"))
    }

    func testBundleIDValidationFollowsStandardTVConvention() {
        XCTAssertTrue(TVBundleIDValidator.isValid("com.guildhall.app.tv"))
        XCTAssertTrue(TVBundleIDValidator.isValid("com.example.guildhall.tv"))
        XCTAssertTrue(TVBundleIDValidator.isValid("com.team-alpha.guildhall.tv"))
        XCTAssertEqual(TVBundleIDValidator.makeBundleID(team: "Example Studio"), "com.example.guildhall.tv")

        // Invalid formats must fail validation.
        XCTAssertFalse(TVBundleIDValidator.isValid("com.example.guildhall")) // missing .tv
        XCTAssertFalse(TVBundleIDValidator.isValid("com.example.guildhall.mac"))
        XCTAssertFalse(TVBundleIDValidator.isValid("org.example.guildhall.tv"))
        XCTAssertFalse(TVBundleIDValidator.isValid("com.UPPER.guildhall.tv"))
        XCTAssertFalse(TVBundleIDValidator.isValid(""))
    }

    func testReleasePrecheckFailsEarlyWhenAppleDeveloperAccountUnconfirmed() {
        let nonConfirmedStatuses: [AppleDeveloperAccountStatus] = [
            .unconfigured,
            .draft,
            .pendingVerification,
            .expired,
            .teamMismatch,
        ]

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            for status in nonConfirmedStatuses {
                let config = TVPackagingConfig(
                    bundleID: "com.example.guildhall.tv",
                    buildNumber: 12,
                    channel: .testFlight,
                    jobKind: .release,
                    appleAccountStatus: status,
                    devinfoPinVerified: true,
                    releaseApprovalGranted: true,
                    credentialsValid: true,
                    locale: locale
                )
                let res = TVReleasePrecheck.evaluate(config)
                XCTAssertFalse(res.allowed, "status \(status) must be blocked")
                XCTAssertEqual(res.failureReason, .developerAccountUnconfirmed, "status \(status)")
                XCTAssertEqual(res.failureReason?.canonicalString, "developer_account_unconfirmed")
                XCTAssertEqual(res.actionLink, TVPackagingConfig.p19AppleSigningLink)
                XCTAssertFalse(res.message.isEmpty)

                XCTAssertThrowsError(try TVReleasePrecheck.requireAllowed(config)) { err in
                    guard let ge = err as? GuildError else {
                        XCTFail("Expected GuildError, got \(err)")
                        return
                    }
                    XCTAssertEqual(ge.code, .failedPrecondition)
                    XCTAssertEqual(ge.reason, .developerAccountUnconfirmed)
                }
            }
        }
    }

    func testReleasePrecheckPassesWhenConfirmedAndEnforcesSecondaryGates() throws {
        let confirmedConfig = TVPackagingConfig(
            bundleID: "com.example.guildhall.tv",
            marketingVersion: "1.0.0",
            buildNumber: 42,
            channel: .testFlight,
            jobKind: .release,
            appleAccountStatus: .confirmed,
            devinfoPinVerified: true,
            releaseApprovalGranted: true,
            credentialsValid: true,
            locale: .en
        )
        let ok = try TVReleasePrecheck.requireAllowed(confirmedConfig)
        XCTAssertTrue(ok.allowed)
        XCTAssertNil(ok.failureReason)
        XCTAssertEqual(ok.matchType, "appstore")
        XCTAssertEqual(ok.exportMethod, "app-store-connect")

        // Ad-hoc package job without release approval succeeds when account confirmed.
        var adhocPkg = confirmedConfig
        adhocPkg.channel = .adHoc
        adhocPkg.jobKind = .package
        adhocPkg.releaseApprovalGranted = false
        let adhocRes = TVReleasePrecheck.evaluate(adhocPkg)
        XCTAssertTrue(adhocRes.allowed)
        XCTAssertEqual(adhocRes.matchType, "adhoc")
        XCTAssertEqual(adhocRes.exportMethod, "ad-hoc")

        // Release job without release-manager approval is held/blocked.
        var unapprovedRelease = confirmedConfig
        unapprovedRelease.releaseApprovalGranted = false
        XCTAssertEqual(TVReleasePrecheck.evaluate(unapprovedRelease).failureReason, .signingApprovalRequired)

        // Unverified devinfo pin is rejected.
        var unverifiedPin = confirmedConfig
        unverifiedPin.devinfoPinVerified = false
        XCTAssertEqual(TVReleasePrecheck.evaluate(unverifiedPin).failureReason, .devinfoPinUnverified)

        // Expired credentials are rejected.
        var expiredCred = confirmedConfig
        expiredCred.credentialsValid = false
        XCTAssertEqual(TVReleasePrecheck.evaluate(expiredCred).failureReason, .credentialExpired)

        // Invalid bundle ID is rejected.
        var badBundle = confirmedConfig
        badBundle.bundleID = "com.example.guildhall"
        XCTAssertEqual(TVReleasePrecheck.evaluate(badBundle).failureReason, .devinfoAppUnknown)
    }
}
