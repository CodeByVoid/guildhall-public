// GuildHallIOSCore — WP-207 iOS Release Precheck, TestFlight Outbox Gating, and §9.8 Performance Targets.
// Spec: Dev Plan §9.8–§9.12, WP-207; Master Plan Part 20 (R1, R6, R23, R44), Part 22.
// Rules:
// - Before the first signing step, checks that the Apple developer account is `confirmed` in
//   P19 › Developer info and signing. If not (e.g. `unconfigured`, `configured`, `failed`), fails early
//   within < 5 s with `developer_account_unconfirmed`, signs NOTHING, and links to `guildhall://admin/p19/signing`.

import Foundation
import GuildKitCore
import GuildKitL10n

/// Status of the Apple Developer account in P19 › Developer info and signing (WP-192, R44).
public enum IOSDeveloperAccountStatus: String, Sendable, Equatable, Codable, CaseIterable {
    case unconfigured
    case configured
    case confirmed
    case failed
}

/// Inputs inspected by `IOSReleasePrecheck` before any signing step executes.
public struct IOSReleasePrecheckInput: Sendable, Equatable {
    public let bundleID: String
    public let teamID: String
    public let appleAccountStatus: IOSDeveloperAccountStatus
    public let matchProfileType: String
    public let releaseManagerSignedOff: Bool
    public let buildNumber: Int

    public init(
        bundleID: String,
        teamID: String,
        appleAccountStatus: IOSDeveloperAccountStatus,
        matchProfileType: String = "appstore",
        releaseManagerSignedOff: Bool = true,
        buildNumber: Int = 1
    ) {
        self.bundleID = bundleID
        self.teamID = teamID
        self.appleAccountStatus = appleAccountStatus
        self.matchProfileType = matchProfileType
        self.releaseManagerSignedOff = releaseManagerSignedOff
        self.buildNumber = buildNumber
    }
}

/// Result returned by `IOSReleasePrecheck.evaluate`.
public struct IOSReleasePrecheckResult: Sendable, Equatable {
    public let approvedForSigning: Bool
    public let approvedForTestFlightUpload: Bool
    public let errorReason: ErrorReason?
    public let message: String
    public let signingSettingsLink: String
    public let didInvokeSigning: Bool
    public let elapsedMs: Int64

    public init(
        approvedForSigning: Bool,
        approvedForTestFlightUpload: Bool,
        errorReason: ErrorReason?,
        message: String,
        signingSettingsLink: String,
        didInvokeSigning: Bool,
        elapsedMs: Int64
    ) {
        self.approvedForSigning = approvedForSigning
        self.approvedForTestFlightUpload = approvedForTestFlightUpload
        self.errorReason = errorReason
        self.message = message
        self.signingSettingsLink = signingSettingsLink
        self.didInvokeSigning = didInvokeSigning
        self.elapsedMs = elapsedMs
    }
}

/// Device performance report validated against Dev Plan §9.8 targets.
public struct IOSPerformanceMetrics: Sendable, Equatable, Codable {
    public static let maxColdStartMs: Int64 = 1_200
    public static let maxMemoryTwoThreadsMB: Double = 150.0
    public static let minStreamingFPS: Double = 60.0
    public static let maxBattery30MinPercent: Double = 4.0
    public static let maxData30MinMB: Double = 10.0

    public let coldStartMs: Int64
    public let memoryTwoThreadsMB: Double
    public let streamingFPS: Double
    public let battery30MinPercent: Double
    public let data30MinMB: Double

    public init(
        coldStartMs: Int64,
        memoryTwoThreadsMB: Double,
        streamingFPS: Double,
        battery30MinPercent: Double,
        data30MinMB: Double
    ) {
        self.coldStartMs = coldStartMs
        self.memoryTwoThreadsMB = memoryTwoThreadsMB
        self.streamingFPS = streamingFPS
        self.battery30MinPercent = battery30MinPercent
        self.data30MinMB = data30MinMB
    }

    public var passesAllTargets: Bool {
        coldStartMs <= Self.maxColdStartMs
            && memoryTwoThreadsMB <= Self.maxMemoryTwoThreadsMB
            && streamingFPS >= Self.minStreamingFPS
            && battery30MinPercent <= Self.maxBattery30MinPercent
            && data30MinMB <= Self.maxData30MinMB
    }
}

/// Early pre-signing validator for WP-207 iOS TestFlight releases through `guild-devinfo`.
public enum IOSReleasePrecheck {
    public static let signingSettingsDeepLink = "guildhall://admin/p19/signing"

    /// Evaluates release prerequisites before any signing step runs.
    /// Guaranteed to fail in `< 5 s` with `ErrorReason.developerAccountUnconfirmed` and `didInvokeSigning == false`
    /// whenever `appleAccountStatus != .confirmed`.
    public static func evaluate(
        _ input: IOSReleasePrecheckInput,
        locale: GuildLocale = .en,
        signingStep: (() throws -> Void)? = nil
    ) -> IOSReleasePrecheckResult {
        let start = Date()
        let elapsed: () -> Int64 = {
            Int64(max(0, Date().timeIntervalSince(start) * 1000.0))
        }

        guard input.appleAccountStatus == .confirmed else {
            return IOSReleasePrecheckResult(
                approvedForSigning: false,
                approvedForTestFlightUpload: false,
                errorReason: .developerAccountUnconfirmed,
                message: IOSL10n.string("ios.release.unconfirmed", locale: locale, args: [input.appleAccountStatus.rawValue]),
                signingSettingsLink: signingSettingsDeepLink,
                didInvokeSigning: false,
                elapsedMs: elapsed()
            )
        }

        guard !input.bundleID.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              !input.teamID.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        else {
            return IOSReleasePrecheckResult(
                approvedForSigning: false,
                approvedForTestFlightUpload: false,
                errorReason: .settingInvalid("bundle_or_team_id"),
                message: "Missing bundle ID or Apple Team ID from guild-devinfo.",
                signingSettingsLink: signingSettingsDeepLink,
                didInvokeSigning: false,
                elapsedMs: elapsed()
            )
        }

        guard input.matchProfileType == "appstore" || input.matchProfileType == "adhoc" else {
            return IOSReleasePrecheckResult(
                approvedForSigning: false,
                approvedForTestFlightUpload: false,
                errorReason: .signingNotAllowed,
                message: "Unsupported match profile type '\(input.matchProfileType)'.",
                signingSettingsLink: signingSettingsDeepLink,
                didInvokeSigning: false,
                elapsedMs: elapsed()
            )
        }

        var ranSigning = false
        if let signingStep {
            do {
                try signingStep()
                ranSigning = true
            } catch {
                return IOSReleasePrecheckResult(
                    approvedForSigning: false,
                    approvedForTestFlightUpload: false,
                    errorReason: .internalError,
                    message: error.localizedDescription,
                    signingSettingsLink: signingSettingsDeepLink,
                    didInvokeSigning: true,
                    elapsedMs: elapsed()
                )
            }
        }

        guard input.releaseManagerSignedOff else {
            return IOSReleasePrecheckResult(
                approvedForSigning: true,
                approvedForTestFlightUpload: false,
                errorReason: .signoffRequired,
                message: "TestFlight upload waits in Held state until a release manager presses Sign off release (R6).",
                signingSettingsLink: signingSettingsDeepLink,
                didInvokeSigning: ranSigning,
                elapsedMs: elapsed()
            )
        }

        return IOSReleasePrecheckResult(
            approvedForSigning: true,
            approvedForTestFlightUpload: true,
            errorReason: nil,
            message: "Ready for TestFlight release (build \(input.buildNumber)).",
            signingSettingsLink: signingSettingsDeepLink,
            didInvokeSigning: ranSigning,
            elapsedMs: elapsed()
        )
    }
}
