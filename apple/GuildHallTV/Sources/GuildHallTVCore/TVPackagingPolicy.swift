// GuildHallTVCore — WP-312 tvOS packaging configuration, bundle ID validation,
// guild-devinfo manifest audit, and `TVReleasePrecheck` (`developer_account_unconfirmed` gate).
// Spec: Dev Plan §12.9, WP-312; Master Plan Part 22.6–22.9, Q28, Q29, R1, R28; ADR 0455.

import Foundation
import GuildKitCore
import GuildKitL10n

/// Status of the team's Apple Developer account in P19 › Developer info and signing › Apple (WP-192).
public enum AppleDeveloperAccountStatus: String, Codable, Sendable, Equatable, CaseIterable {
    case unconfigured
    case draft
    case pendingVerification = "pending_verification"
    case confirmed
    case expired
    case teamMismatch = "team_mismatch"
}

/// Supported tvOS distribution channels (Q28/Q29: TestFlight to team-room Apple TV 4K is default).
public enum TVDistributionChannel: String, Codable, Sendable, Equatable, CaseIterable {
    case testFlight = "testflight"
    case adHoc = "adhoc"

    public var matchType: String {
        switch self {
        case .testFlight: return "appstore"
        case .adHoc: return "adhoc"
        }
    }

    public var exportMethod: String {
        switch self {
        case .testFlight: return "app-store-connect"
        case .adHoc: return "ad-hoc"
        }
    }
}

/// Signing job kind for tvOS builds (Master Plan Part 22.8).
public enum TVSigningJobKind: String, Codable, Sendable, Equatable, CaseIterable {
    case package
    case release
    case upload
    case signingMaintenance = "signing_maintenance"

    public var requiresReleaseManagerApproval: Bool {
        self == .release || self == .upload
    }
}

/// Complete typed input evaluated by `TVReleasePrecheck` before dispatching a tvOS signing/TestFlight job.
public struct TVPackagingConfig: Codable, Sendable, Equatable {
    public static let defaultBundleIDTemplate = "com.guildhall.app.tv"
    public static let defaultTargetDevice = "Apple TV 4K"
    public static let defaultMinimumTVOSVersion = "26.0"
    public static let p19AppleSigningLink = "guildhall://admin/people/signing/apple"

    public var appKey: String
    public var bundleID: String
    public var marketingVersion: String
    public var buildNumber: Int
    public var channel: TVDistributionChannel
    public var jobKind: TVSigningJobKind
    public var targetDevice: String
    public var minimumTVOSVersion: String
    public var appleAccountStatus: AppleDeveloperAccountStatus
    public var devinfoPinVerified: Bool
    public var releaseApprovalGranted: Bool
    public var credentialsValid: Bool
    public var locale: GuildLocale

    public init(
        appKey: String = "guild-hall",
        bundleID: String = TVPackagingConfig.defaultBundleIDTemplate,
        marketingVersion: String = "0.1.0",
        buildNumber: Int = 1,
        channel: TVDistributionChannel = .testFlight,
        jobKind: TVSigningJobKind = .release,
        targetDevice: String = TVPackagingConfig.defaultTargetDevice,
        minimumTVOSVersion: String = TVPackagingConfig.defaultMinimumTVOSVersion,
        appleAccountStatus: AppleDeveloperAccountStatus = .unconfigured,
        devinfoPinVerified: Bool = true,
        releaseApprovalGranted: Bool = true,
        credentialsValid: Bool = true,
        locale: GuildLocale = .en
    ) {
        self.appKey = appKey
        self.bundleID = bundleID
        self.marketingVersion = marketingVersion
        self.buildNumber = buildNumber
        self.channel = channel
        self.jobKind = jobKind
        self.targetDevice = targetDevice
        self.minimumTVOSVersion = minimumTVOSVersion
        self.appleAccountStatus = appleAccountStatus
        self.devinfoPinVerified = devinfoPinVerified
        self.releaseApprovalGranted = releaseApprovalGranted
        self.credentialsValid = credentialsValid
        self.locale = locale
    }
}

/// Validates tvOS bundle identifiers against Master Plan Part 22.6 (`STANDARD.md`):
/// `com.<team>.guildhall.tv` or template `com.guildhall.app.tv` (always ending in `.tv`).
public enum TVBundleIDValidator {
    private static let pattern = #"^com\.[a-z][a-z0-9-]{1,30}\.(?:guildhall|app)\.tv$"#

    public static func isValid(_ bundleID: String) -> Bool {
        let trimmed = bundleID.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty,
              let rx = try? NSRegularExpression(pattern: pattern)
        else {
            return false
        }
        let range = NSRange(trimmed.startIndex..<trimmed.endIndex, in: trimmed)
        return rx.firstMatch(in: trimmed, options: [], range: range) != nil
    }

    /// Formats a team-specific tvOS bundle ID `com.<team>.guildhall.tv`.
    public static func makeBundleID(team: String) -> String {
        let clean = team.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !clean.isEmpty else { return TVPackagingConfig.defaultBundleIDTemplate }
        return "com.\(clean).guildhall.tv"
    }
}

/// Result of `TVReleasePrecheck.evaluate(_:)`.
public struct TVReleasePrecheckResult: Sendable, Equatable {
    public let allowed: Bool
    public let failureReason: ErrorReason?
    public let message: String
    public let actionLink: String?
    public let matchType: String
    public let exportMethod: String

    public init(
        allowed: Bool,
        failureReason: ErrorReason? = nil,
        message: String,
        actionLink: String? = nil,
        matchType: String = "appstore",
        exportMethod: String = "app-store-connect"
    ) {
        self.allowed = allowed
        self.failureReason = failureReason
        self.message = message
        self.actionLink = actionLink
        self.matchType = matchType
        self.exportMethod = exportMethod
    }
}

/// Early-fail pre-check gate enforcing Master Plan Part 22.8 & WP-192 / WP-312 rules before
/// any tvOS signing or TestFlight upload job executes.
public enum TVReleasePrecheck {
    public static func evaluate(_ config: TVPackagingConfig) -> TVReleasePrecheckResult {
        // Gate 1 (WP-192 / Part 22.8 item 7): Apple developer account MUST be `confirmed`.
        guard config.appleAccountStatus == .confirmed else {
            let msg = config.locale == .zhHans
                ? "Apple 开发者账号尚未确认。请前往 管理 › 人员、账号与策略 › 开发者信息与签名 › Apple 完成确认后再发起 tvOS 签名构建。"
                : "Apple developer account is not confirmed. Confirm it in Admin › People, accounts and policies › Developer info and signing › Apple before running a tvOS signing job."
            return TVReleasePrecheckResult(
                allowed: false,
                failureReason: .developerAccountUnconfirmed,
                message: msg,
                actionLink: TVPackagingConfig.p19AppleSigningLink,
                matchType: config.channel.matchType,
                exportMethod: config.channel.exportMethod
            )
        }

        // Gate 2 (Part 22.6): Bundle ID must conform to `com.<team>.guildhall.tv` (or template `com.guildhall.app.tv`).
        guard TVBundleIDValidator.isValid(config.bundleID) else {
            let msg = config.locale == .zhHans
                ? "tvOS Bundle ID 必须符合 com.<team>.guildhall.tv 规范。"
                : "tvOS bundle ID must conform to com.<team>.guildhall.tv."
            return TVReleasePrecheckResult(
                allowed: false,
                failureReason: .devinfoAppUnknown,
                message: msg,
                matchType: config.channel.matchType,
                exportMethod: config.channel.exportMethod
            )
        }

        // Gate 3 (Part 22.8 item 3): Verified devinfo pin required.
        guard config.devinfoPinVerified else {
            let msg = config.locale == .zhHans
                ? "guild-devinfo 固定提交尚未通过校验。"
                : "The pinned guild-devinfo commit has not passed verification."
            return TVReleasePrecheckResult(
                allowed: false,
                failureReason: .devinfoPinUnverified,
                message: msg,
                actionLink: TVPackagingConfig.p19AppleSigningLink,
                matchType: config.channel.matchType,
                exportMethod: config.channel.exportMethod
            )
        }

        // Gate 4 (Part 22.8 item 6): Credentials must not be expired.
        guard config.credentialsValid else {
            let msg = config.locale == .zhHans
                ? "所需 Apple 签名凭据已过期，请先轮换凭据。"
                : "Required Apple signing credentials have expired; rotate them in guild-devinfo first."
            return TVReleasePrecheckResult(
                allowed: false,
                failureReason: .credentialExpired,
                message: msg,
                actionLink: TVPackagingConfig.p19AppleSigningLink,
                matchType: config.channel.matchType,
                exportMethod: config.channel.exportMethod
            )
        }

        // Gate 5 (Part 22.8 item 5): Release and Upload jobs require release-manager approval.
        if config.jobKind.requiresReleaseManagerApproval && !config.releaseApprovalGranted {
            let msg = config.locale == .zhHans
                ? "发布与上传任务需要发布管理员审批后方可执行。"
                : "Release and TestFlight upload jobs require release-manager approval."
            return TVReleasePrecheckResult(
                allowed: false,
                failureReason: .signingApprovalRequired,
                message: msg,
                matchType: config.channel.matchType,
                exportMethod: config.channel.exportMethod
            )
        }

        // Gate 6 (Part 22.9): Monotonic positive build number required.
        guard config.buildNumber >= 1 else {
            let msg = config.locale == .zhHans
                ? "构建号必须为正整数（来自 guildd 单调计数器）。"
                : "Build number must be a positive integer issued by guildd's monotonic counter."
            return TVReleasePrecheckResult(
                allowed: false,
                failureReason: .settingInvalid("build_number"),
                message: msg,
                matchType: config.channel.matchType,
                exportMethod: config.channel.exportMethod
            )
        }

        let okMsg = config.locale == .zhHans
            ? "tvOS 打包前置检查通过（目标：\(config.targetDevice)，渠道：\(config.channel.rawValue)）。"
            : "tvOS packaging pre-check passed (target: \(config.targetDevice), channel: \(config.channel.rawValue))."
        return TVReleasePrecheckResult(
            allowed: true,
            failureReason: nil,
            message: okMsg,
            actionLink: nil,
            matchType: config.channel.matchType,
            exportMethod: config.channel.exportMethod
        )
    }

    /// Throws a canonical `GuildError` when pre-check fails (enabling clean async/throws callers).
    public static func requireAllowed(_ config: TVPackagingConfig) throws -> TVReleasePrecheckResult {
        let result = evaluate(config)
        guard result.allowed else {
            throw GuildError(
                code: .failedPrecondition,
                reason: result.failureReason ?? .signingNotAllowed,
                message: result.message,
                link: result.actionLink ?? ""
            )
        }
        return result
    }
}

/// Verifies WP-312 tracked packaging files contain valid plists, TestFlight config, and zero secrets.
public enum TVPackagingManifestAuditor {
    public struct AuditReport: Sendable, Equatable {
        public let bundleIDTemplate: String
        public let exportMethod: String
        public let hasInfoPlist: Bool
        public let hasEntitlements: Bool
        public let hasExportOptions: Bool
        public let hasFastlaneAppfile: Bool
        public let hasFastlaneFastfile: Bool
        public let fastfileChecksDeveloperAccount: Bool
        public let secretFindings: [String]

        public var isHealthy: Bool {
            hasInfoPlist
                && hasEntitlements
                && hasExportOptions
                && hasFastlaneAppfile
                && hasFastlaneFastfile
                && fastfileChecksDeveloperAccount
                && exportMethod == "app-store-connect"
                && secretFindings.isEmpty
        }
    }

    private static let forbiddenSecretPatterns: [String] = [
        "-----BEGIN PRIVATE KEY-----",
        "-----BEGIN EC PRIVATE KEY-----",
        "AGE-SECRET-KEY-1",
        "MATCH_PASSWORD=",
        "sk-ant-",
    ]

    public static func audit(packagingDirectory dir: URL) throws -> AuditReport {
        let fm = FileManager.default
        let infoURL = dir.appendingPathComponent("Info.plist")
        let entURL = dir.appendingPathComponent("GuildHallTV.entitlements")
        let exportURL = dir.appendingPathComponent("ExportOptions.plist")
        let appfileURL = dir.appendingPathComponent("fastlane/Appfile")
        let fastfileURL = dir.appendingPathComponent("fastlane/Fastfile")

        let hasInfo = fm.fileExists(atPath: infoURL.path)
        let hasEnt = fm.fileExists(atPath: entURL.path)
        let hasExport = fm.fileExists(atPath: exportURL.path)
        let hasAppfile = fm.fileExists(atPath: appfileURL.path)
        let hasFastfile = fm.fileExists(atPath: fastfileURL.path)

        var bundleTemplate = ""
        if hasInfo,
           let data = try? Data(contentsOf: infoURL),
           let plist = try PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        {
            bundleTemplate = (plist["CFBundleIdentifier"] as? String) ?? ""
        }

        var exportMethod = ""
        if hasExport,
           let data = try? Data(contentsOf: exportURL),
           let plist = try PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        {
            exportMethod = (plist["method"] as? String) ?? ""
        }

        // Validate entitlements parses cleanly as a PropertyList.
        var entitlementsValid = false
        if hasEnt,
           let data = try? Data(contentsOf: entURL),
           let _ = try? PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        {
            entitlementsValid = true
        }

        let fastfileText = (try? String(contentsOf: fastfileURL, encoding: .utf8)) ?? ""
        let checksAccount = fastfileText.contains("developer_account_unconfirmed")
            && fastfileText.contains("GUILDHALL_APPLE_ACCOUNT_STATUS")

        var secretFindings: [String] = []
        for url in [infoURL, entURL, exportURL, appfileURL, fastfileURL] where fm.fileExists(atPath: url.path) {
            if let text = try? String(contentsOf: url, encoding: .utf8) {
                for forbidden in forbiddenSecretPatterns where text.contains(forbidden) {
                    secretFindings.append("\(url.lastPathComponent): matched forbidden pattern \(forbidden)")
                }
            }
        }

        return AuditReport(
            bundleIDTemplate: bundleTemplate,
            exportMethod: exportMethod,
            hasInfoPlist: hasInfo,
            hasEntitlements: entitlementsValid,
            hasExportOptions: hasExport,
            hasFastlaneAppfile: hasAppfile,
            hasFastlaneFastfile: hasFastfile,
            fastfileChecksDeveloperAccount: checksAccount,
            secretFindings: secretFindings
        )
    }
}
