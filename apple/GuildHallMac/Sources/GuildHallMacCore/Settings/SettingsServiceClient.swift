// GuildHallMacCore — Service protocol, live Connect RPC adapter, and stateful fake for P17 Settings,
// Devices, Privacy & Diagnostics (WP-185/WP-186), and the V6 Signing link card (WP-145).

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

/// Signed-in device record displayed in P17 Settings › Devices & Sessions.
public struct SignedInDeviceItem: Sendable, Equatable, Identifiable, Hashable {
    public let id: String
    public let memberID: String
    public let clientKind: String
    public let appVersion: String
    public let deviceName: String
    public let lastSeenMs: Int64?
    public let revokedAtMs: Int64?
    public let isCurrent: Bool

    public init(
        id: String,
        memberID: String,
        clientKind: String,
        appVersion: String,
        deviceName: String,
        lastSeenMs: Int64? = nil,
        revokedAtMs: Int64? = nil,
        isCurrent: Bool = false
    ) {
        self.id = id
        self.memberID = memberID
        self.clientKind = clientKind
        self.appVersion = appVersion
        self.deviceName = deviceName
        self.lastSeenMs = lastSeenMs
        self.revokedAtMs = revokedAtMs
        self.isCurrent = isCurrent
    }

    public static func from(_ d: Guildhall_V1_Device) -> SignedInDeviceItem {
        SignedInDeviceItem(
            id: d.id,
            memberID: d.memberID,
            clientKind: d.clientKind.protoEnumName,
            appVersion: d.appVersion,
            deviceName: d.deviceName,
            lastSeenMs: d.hasLastSeen ? d.lastSeen : nil,
            revokedAtMs: d.hasRevokedAt ? d.revokedAt : nil,
            isCurrent: d.isCurrent
        )
    }
}

/// One diagnostic crash report owned by the signed-in member (P17 › My diagnostics, WP-186).
public struct MyDiagnosticReportItem: Sendable, Equatable, Identifiable, Hashable {
    public let id: String
    public let memberID: String
    public let platform: String
    public let appVersion: String
    public let build: String
    public let osVersion: String
    public let deviceClass: String
    public let kind: String
    public let errorCode: String
    public let stackHash: String
    public let stack: String
    public let symbolicated: Bool
    public let createdAtMs: Int64

    public var firstStackLine: String {
        let lines = stack.split(whereSeparator: \.isNewline).map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        return lines.first ?? (errorCode.isEmpty ? "—" : errorCode)
    }

    public init(
        id: String,
        memberID: String,
        platform: String,
        appVersion: String,
        build: String,
        osVersion: String,
        deviceClass: String,
        kind: String,
        errorCode: String,
        stackHash: String,
        stack: String,
        symbolicated: Bool,
        createdAtMs: Int64
    ) {
        self.id = id
        self.memberID = memberID
        self.platform = platform
        self.appVersion = appVersion
        self.build = build
        self.osVersion = osVersion
        self.deviceClass = deviceClass
        self.kind = kind
        self.errorCode = errorCode
        self.stackHash = stackHash
        self.stack = stack
        self.symbolicated = symbolicated
        self.createdAtMs = createdAtMs
    }

    public static func from(_ e: Guildhall_V1_ClientError) -> MyDiagnosticReportItem {
        MyDiagnosticReportItem(
            id: e.id,
            memberID: e.memberID,
            platform: e.platform.protoEnumName,
            appVersion: e.appVersion,
            build: e.build,
            osVersion: e.osVersion,
            deviceClass: e.deviceClass,
            kind: e.kind.protoEnumName,
            errorCode: e.errorCode,
            stackHash: e.stackHash,
            stack: e.stack,
            symbolicated: e.symbolicated,
            createdAtMs: e.createdAt
        )
    }
}

/// Read-only summary rendered on the P17 V6 Signing link card (visible ONLY to release_manager/admin/super_admin).
public struct SigningCardSummary: Sendable, Equatable {
    public let pinCommitSHA: String
    public let verifyState: String
    public let verifyMessage: String
    public let expiriesNext30Days: Int
    public let nextExpiryItem: String?
    public let nextExpiryDateMs: Int64?
    public let windowsProviderKind: String
    public let windowsProviderLabelKey: String
    public let isolationReduced: Bool

    public init(
        pinCommitSHA: String = "",
        verifyState: String = Guildhall_V1_TestState.passed.protoEnumName,
        verifyMessage: String = "",
        expiriesNext30Days: Int = 0,
        nextExpiryItem: String? = nil,
        nextExpiryDateMs: Int64? = nil,
        windowsProviderKind: String = Guildhall_V1_WindowsSigningProviderKind.none.protoEnumName,
        windowsProviderLabelKey: String = "signing.windows.unsigned",
        isolationReduced: Bool = false
    ) {
        self.pinCommitSHA = pinCommitSHA
        self.verifyState = verifyState
        self.verifyMessage = verifyMessage
        self.expiriesNext30Days = expiriesNext30Days
        self.nextExpiryItem = nextExpiryItem
        self.nextExpiryDateMs = nextExpiryDateMs
        self.windowsProviderKind = windowsProviderKind
        self.windowsProviderLabelKey = windowsProviderLabelKey
        self.isolationReduced = isolationReduced
    }

    public var shortCommitSHA: String {
        if pinCommitSHA.isEmpty { return "—" }
        return String(pinCommitSHA.prefix(8))
    }
}

/// Live privacy/diagnostics settings snapshot fetched for P17.
public struct SettingsPrivacySnapshot: Sendable, Equatable {
    public let promptRetentionDays: Int32
    public let activeTimeEnabled: Bool
    public let memberCrashReportsEnabled: Bool
    public let adminCrashReportsEnabled: Bool
    public let diagnosticsRetentionDays: Int32
    public let notice: Guildhall_V1_PrivacyNotice?
    public let ackedAtMs: Int64?

    public init(
        promptRetentionDays: Int32 = 180,
        activeTimeEnabled: Bool = true,
        memberCrashReportsEnabled: Bool = true,
        adminCrashReportsEnabled: Bool = true,
        diagnosticsRetentionDays: Int32 = 90,
        notice: Guildhall_V1_PrivacyNotice? = nil,
        ackedAtMs: Int64? = nil
    ) {
        self.promptRetentionDays = promptRetentionDays
        self.activeTimeEnabled = activeTimeEnabled
        self.memberCrashReportsEnabled = memberCrashReportsEnabled
        self.adminCrashReportsEnabled = adminCrashReportsEnabled
        self.diagnosticsRetentionDays = diagnosticsRetentionDays
        self.notice = notice
        self.ackedAtMs = ackedAtMs
    }
}

/// Testable service boundary for P17 Settings.
public protocol SettingsServiceClient: Sendable {
    func listDevices() async throws -> [SignedInDeviceItem]
    func revokeDevice(deviceID: String) async throws -> SignedInDeviceItem
    func updateLanguage(_ languageCode: String) async throws
    func loadPrivacySnapshot() async throws -> SettingsPrivacySnapshot
    func setMyCrashReporting(enabled: Bool) async throws -> (enabled: Bool, adminEnabled: Bool)
    func listMyDiagnostics() async throws -> (reports: [MyDiagnosticReportItem], retentionDays: Int32)
    func deleteMyDiagnostic(id: String) async throws
    func deleteAllMyDiagnostics() async throws -> Int32
    func loadSigningCardSummary(nowMs: Int64) async throws -> SigningCardSummary
}

/// Live Connect RPC adapter backed by `GuildKitNet.RPCClient`.
public final class RPCSettingsServiceClient: SettingsServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listDevices() async throws -> [SignedInDeviceItem] {
        let resp = try await rpc.listDevices()
        return resp.devices.map(SignedInDeviceItem.from)
    }

    public func revokeDevice(deviceID: String) async throws -> SignedInDeviceItem {
        let resp = try await rpc.revokeDevice(deviceID: deviceID)
        return .from(resp.device)
    }

    public func updateLanguage(_ languageCode: String) async throws {
        var req = Guildhall_V1_UpdateProfileRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.language = languageCode
        _ = try await rpc.updateProfile(req)
    }

    public func loadPrivacySnapshot() async throws -> SettingsPrivacySnapshot {
        let me = try await rpc.getMe()
        let noticeResp = try? await rpc.getPrivacyNotice()
        let retention = try? await rpc.getRetention()
        let hubSettings = try? await rpc.getSettings(
            scope: .hub,
            keys: ["privacy.prompt_retention_days", "privacy.active_time.enabled", "diagnostics.retention_days", "diagnostics.crash_reports.enabled"]
        )

        var promptDays: Int32 = 180
        var activeTime = true
        var diagDays: Int32 = 90
        var adminCrash = me.crashReportsAdminEnabled

        if let rules = retention?.rules {
            for r in rules {
                if r.key == "prompt_text", r.hasDays { promptDays = r.days }
                if r.key == "diagnostics", r.hasDays { diagDays = r.days }
            }
        }
        if let settings = hubSettings?.settings {
            for s in settings {
                let raw = s.valueJson.trimmingCharacters(in: .whitespacesAndNewlines)
                switch s.key {
                case "privacy.prompt_retention_days":
                    if let d = Int32(raw) { promptDays = d }
                case "privacy.active_time.enabled":
                    if raw == "false" { activeTime = false } else if raw == "true" { activeTime = true }
                case "diagnostics.retention_days":
                    if let d = Int32(raw) { diagDays = d }
                case "diagnostics.crash_reports.enabled":
                    if raw == "false" { adminCrash = false } else if raw == "true" { adminCrash = true }
                default:
                    break
                }
            }
        }

        return SettingsPrivacySnapshot(
            promptRetentionDays: promptDays,
            activeTimeEnabled: activeTime,
            memberCrashReportsEnabled: me.crashReports,
            adminCrashReportsEnabled: adminCrash,
            diagnosticsRetentionDays: diagDays,
            notice: noticeResp?.hasNotice == true ? noticeResp?.notice : nil,
            ackedAtMs: noticeResp?.hasAckedAt == true ? noticeResp?.ackedAt : nil
        )
    }

    public func setMyCrashReporting(enabled: Bool) async throws -> (enabled: Bool, adminEnabled: Bool) {
        let resp = try await rpc.setMyCrashReporting(enabled: enabled)
        return (resp.enabled, resp.adminEnabled)
    }

    public func listMyDiagnostics() async throws -> (reports: [MyDiagnosticReportItem], retentionDays: Int32) {
        let resp = try await rpc.listMyDiagnostics()
        return (resp.reports.map(MyDiagnosticReportItem.from), resp.retentionDays)
    }

    public func deleteMyDiagnostic(id: String) async throws {
        _ = try await rpc.deleteMyDiagnostic(id: id)
    }

    public func deleteAllMyDiagnostics() async throws -> Int32 {
        let resp = try await rpc.deleteAllMyDiagnostics(confirm: true)
        return resp.deleted
    }

    public func loadSigningCardSummary(nowMs: Int64) async throws -> SigningCardSummary {
        let overview = try await rpc.getSigningOverview()
        let expiriesResp = try? await rpc.listCredentialExpiries()
        let winResp = try? await rpc.getWindowsSigningProvider()

        let horizonMs = nowMs + Int64(30 * 24 * 3600) * 1000
        let allExpiries = expiriesResp?.expiries ?? []
        let within30 = allExpiries.filter { exp in
            guard exp.hasExpiresAt else { return false }
            return exp.expiresAt <= horizonMs
        }.sorted { ($0.expiresAt) < ($1.expiresAt) }

        let next = within30.first
        let winKind = winResp?.provider.provider ?? .none
        let labelKey: String
        if let rawKey = winResp?.provider.labelKey, !rawKey.isEmpty {
            labelKey = rawKey
        } else {
            switch winKind {
            case .selfSignedTest: labelKey = "signing.windows.testSigned"
            case .localPfx: labelKey = "mac.signing.windows.production"
            default: labelKey = "signing.windows.unsigned"
            }
        }

        return SigningCardSummary(
            pinCommitSHA: overview.pin.commitSha,
            verifyState: overview.verify.state.protoEnumName,
            verifyMessage: overview.verify.message,
            expiriesNext30Days: max(within30.count, Int(overview.counts.expiringSoon)),
            nextExpiryItem: next.map { "\($0.appKey) · \($0.kind)" },
            nextExpiryDateMs: next?.hasExpiresAt == true ? next?.expiresAt : nil,
            windowsProviderKind: winKind.protoEnumName,
            windowsProviderLabelKey: labelKey,
            isolationReduced: overview.isolationReduced
        )
    }
}

/// Deterministic stateful in-memory fake for P17 Settings & WP-185/186 acceptance tests.
/// Supports multi-member diagnostic isolation so tests can prove Delete / DeleteAll affect ONLY the caller's rows!
public actor FakeSettingsServiceClient: SettingsServiceClient {
    public let callerMemberID: String
    public private(set) var devices: [SignedInDeviceItem]
    public private(set) var allDiagnostics: [MyDiagnosticReportItem]
    public private(set) var promptRetentionDays: Int32
    public private(set) var activeTimeEnabled: Bool
    public private(set) var memberCrashReportsEnabled: Bool
    public private(set) var adminCrashReportsEnabled: Bool
    public private(set) var diagnosticsRetentionDays: Int32
    public private(set) var signingSummary: SigningCardSummary
    public private(set) var updatedLanguages: [String] = []
    public private(set) var revokedDeviceIDs: [String] = []
    public private(set) var auditedActions: [String] = []
    public var shouldFailLoad: Bool = false

    private var notice: Guildhall_V1_PrivacyNotice

    public init(
        callerMemberID: String = "mem_alice",
        devices: [SignedInDeviceItem]? = nil,
        diagnostics: [MyDiagnosticReportItem]? = nil,
        promptRetentionDays: Int32 = 180,
        activeTimeEnabled: Bool = true,
        memberCrashReportsEnabled: Bool = true,
        adminCrashReportsEnabled: Bool = true,
        diagnosticsRetentionDays: Int32 = 90,
        signingSummary: SigningCardSummary? = nil
    ) {
        self.callerMemberID = callerMemberID
        self.devices = devices ?? [
            SignedInDeviceItem(
                id: "dev_mac_1",
                memberID: callerMemberID,
                clientKind: Guildhall_V1_ClientKind.macos.protoEnumName,
                appVersion: "0.1.0",
                deviceName: "MacBook Pro (This Mac)",
                lastSeenMs: 1_797_120_000_000,
                isCurrent: true
            ),
            SignedInDeviceItem(
                id: "dev_ios_2",
                memberID: callerMemberID,
                clientKind: Guildhall_V1_ClientKind.ios.protoEnumName,
                appVersion: "0.1.0",
                deviceName: "iPhone 16 Pro",
                lastSeenMs: 1_797_116_400_000,
                isCurrent: false
            ),
        ]
        self.allDiagnostics = diagnostics ?? []
        self.promptRetentionDays = promptRetentionDays
        self.activeTimeEnabled = activeTimeEnabled
        self.memberCrashReportsEnabled = memberCrashReportsEnabled
        self.adminCrashReportsEnabled = adminCrashReportsEnabled
        self.diagnosticsRetentionDays = diagnosticsRetentionDays
        self.signingSummary = signingSummary ?? SigningCardSummary(
            pinCommitSHA: "a1b2c3d4e5f67890",
            verifyState: Guildhall_V1_TestState.passed.protoEnumName,
            verifyMessage: "Verified nightly",
            expiriesNext30Days: 2,
            nextExpiryItem: "guild-hall · apple_distribution_cert",
            nextExpiryDateMs: 1_798_329_600_000,
            windowsProviderKind: Guildhall_V1_WindowsSigningProviderKind.selfSignedTest.protoEnumName,
            windowsProviderLabelKey: "signing.windows.testSigned"
        )
        var n = Guildhall_V1_PrivacyNotice()
        n.version = 1
        n.textEn = "Guild Hall records foreground active time, prompts and messages kept for {days} days, and allowlisted crash reports. Private threads, keystrokes, and off-app activity are never recorded."
        n.textZh = "百工坊记录前台活跃时间、保留 {days} 天的提示词和消息以及仅含白名单字段的崩溃报告。私有会话、按键和应用外活动从不记录。"
        n.publishedAt = 1_797_120_000_000
        self.notice = n
    }

    public func setPromptRetentionDays(_ days: Int32) {
        promptRetentionDays = days
    }

    public func setAdminCrashReportsEnabled(_ enabled: Bool) {
        adminCrashReportsEnabled = enabled
    }

    public func setSigningSummary(_ summary: SigningCardSummary) {
        signingSummary = summary
    }

    public func seedDiagnostic(_ item: MyDiagnosticReportItem) {
        allDiagnostics.append(item)
    }

    public func remainingDiagnosticIDs(for memberID: String) -> [String] {
        allDiagnostics.filter { $0.memberID == memberID }.map(\.id)
    }

    public func listDevices() async throws -> [SignedInDeviceItem] {
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Devices unavailable")
        }
        return devices
    }

    public func revokeDevice(deviceID: String) async throws -> SignedInDeviceItem {
        guard let idx = devices.firstIndex(where: { $0.id == deviceID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Device not found")
        }
        let d = devices[idx]
        let updated = SignedInDeviceItem(
            id: d.id,
            memberID: d.memberID,
            clientKind: d.clientKind,
            appVersion: d.appVersion,
            deviceName: d.deviceName,
            lastSeenMs: d.lastSeenMs,
            revokedAtMs: Int64(Date().timeIntervalSince1970 * 1000),
            isCurrent: d.isCurrent
        )
        devices[idx] = updated
        revokedDeviceIDs.append(deviceID)
        auditedActions.append("device.revoked:\(deviceID)")
        return updated
    }

    public func updateLanguage(_ languageCode: String) async throws {
        updatedLanguages.append(languageCode)
    }

    public func loadPrivacySnapshot() async throws -> SettingsPrivacySnapshot {
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Privacy snapshot unavailable")
        }
        return SettingsPrivacySnapshot(
            promptRetentionDays: promptRetentionDays,
            activeTimeEnabled: activeTimeEnabled,
            memberCrashReportsEnabled: memberCrashReportsEnabled,
            adminCrashReportsEnabled: adminCrashReportsEnabled,
            diagnosticsRetentionDays: diagnosticsRetentionDays,
            notice: notice,
            ackedAtMs: 1_797_120_100_000
        )
    }

    public func setMyCrashReporting(enabled: Bool) async throws -> (enabled: Bool, adminEnabled: Bool) {
        memberCrashReportsEnabled = enabled
        auditedActions.append("setting.changed:me.crash_reports=\(enabled)")
        return (memberCrashReportsEnabled, adminCrashReportsEnabled)
    }

    public func listMyDiagnostics() async throws -> (reports: [MyDiagnosticReportItem], retentionDays: Int32) {
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Diagnostics unavailable")
        }
        let mine = allDiagnostics
            .filter { $0.memberID == callerMemberID }
            .sorted { $0.createdAtMs > $1.createdAtMs }
        return (mine, diagnosticsRetentionDays)
    }

    public func deleteMyDiagnostic(id: String) async throws {
        guard let idx = allDiagnostics.firstIndex(where: { $0.id == id && $0.memberID == callerMemberID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Report not found for caller")
        }
        allDiagnostics.remove(at: idx)
        auditedActions.append("diagnostics.deleted:\(id)")
    }

    public func deleteAllMyDiagnostics() async throws -> Int32 {
        let before = allDiagnostics.count
        allDiagnostics.removeAll { $0.memberID == callerMemberID }
        let removed = Int32(before - allDiagnostics.count)
        auditedActions.append("diagnostics.deleted_all:\(callerMemberID):\(removed)")
        return removed
    }

    public func loadSigningCardSummary(nowMs: Int64) async throws -> SigningCardSummary {
        _ = nowMs
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Signing overview unavailable")
        }
        return signingSummary
    }
}
