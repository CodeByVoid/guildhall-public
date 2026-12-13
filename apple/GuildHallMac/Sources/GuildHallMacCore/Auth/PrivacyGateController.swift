// GuildHallMacCore — V6 Privacy Notice Gate controller & service abstraction (R38, CR13, DP §7.16).
// Blocks all workspace routes whenever `ackedVersion < currentVersion`, including after first sign-in
// and whenever a newer `privacy_notice_version` is published.

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// Testable RPC boundary for V6 privacy notice loading & acknowledgement (`MeService`).
public protocol PrivacyServiceClient: Sendable {
    func getPrivacyNotice(version: Int32?) async throws -> Guildhall_V1_GetPrivacyNoticeResponse
    func ackPrivacyNotice(version: Int32, client: String, deviceID: String) async throws -> Guildhall_V1_AckPrivacyNoticeResponse
}

/// Live Connect RPC adapter backed by `GuildKitNet.RPCClient`.
public final class RPCPrivacyServiceClient: PrivacyServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getPrivacyNotice(version: Int32?) async throws -> Guildhall_V1_GetPrivacyNoticeResponse {
        try await rpc.getPrivacyNotice(version: version)
    }

    public func ackPrivacyNotice(
        version: Int32,
        client: String,
        deviceID: String
    ) async throws -> Guildhall_V1_AckPrivacyNoticeResponse {
        try await rpc.ackPrivacyNotice(version: version, client: client, deviceID: deviceID)
    }
}

/// Deterministic in-memory fake for tests and previews.
public actor FakePrivacyServiceClient: PrivacyServiceClient {
    public private(set) var noticesByVersion: [Int32: Guildhall_V1_PrivacyNotice]
    public private(set) var currentVersion: Int32
    public private(set) var contactAdminName: String
    public private(set) var recordedAcks: [(version: Int32, client: String, deviceID: String, ackedAt: Int64)] = []
    public var shouldFailLoad: Bool = false
    public var shouldFailAck: Bool = false

    public init(
        currentVersion: Int32 = 1,
        contactAdminName: String = "Lin (Owner)"
    ) {
        self.currentVersion = currentVersion
        self.contactAdminName = contactAdminName
        var v1 = Guildhall_V1_PrivacyNotice()
        v1.version = 1
        v1.textEn = "Guild Hall records foreground active time, prompts and messages (retained 180 days), and allowlisted crash reports (opt-out available in Settings). Private threads, keystrokes, screen contents, and off-app activity are never recorded."
        v1.textZh = "百工坊记录前台活跃时长、提示词与消息（默认保留 180 天）以及仅含白名单字段的崩溃报告（可在设置中关闭）。私有线程正文、击键、屏幕内容和应用外活动永远不会被记录。"
        v1.publishedAt = 1_797_120_000_000
        self.noticesByVersion = [1: v1]
    }

    public func publishNewVersion(version: Int32, textEn: String, textZh: String, publishedAt: Int64 = 1_797_206_400_000) {
        var notice = Guildhall_V1_PrivacyNotice()
        notice.version = version
        notice.textEn = textEn
        notice.textZh = textZh
        notice.publishedAt = publishedAt
        noticesByVersion[version] = notice
        currentVersion = max(currentVersion, version)
    }

    public func setFailures(load: Bool = false, ack: Bool = false) {
        shouldFailLoad = load
        shouldFailAck = ack
    }

    public func getPrivacyNotice(version: Int32?) async throws -> Guildhall_V1_GetPrivacyNoticeResponse {
        if shouldFailLoad {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Privacy notice unavailable")
        }
        let targetVersion = version ?? currentVersion
        var resp = Guildhall_V1_GetPrivacyNoticeResponse()
        if let notice = noticesByVersion[targetVersion] {
            resp.notice = notice
        }
        resp.contactAdminName = contactAdminName
        return resp
    }

    public func ackPrivacyNotice(
        version: Int32,
        client: String,
        deviceID: String
    ) async throws -> Guildhall_V1_AckPrivacyNoticeResponse {
        if shouldFailAck {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Ack failed")
        }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        recordedAcks.append((version: version, client: client, deviceID: deviceID, ackedAt: nowMs))
        var resp = Guildhall_V1_AckPrivacyNoticeResponse()
        resp.version = version
        resp.ackedAt = nowMs
        var state = Guildhall_V1_PrivacyState()
        state.currentVersion = currentVersion
        state.ackedVersion = version
        resp.privacy = state
        return resp
    }
}

/// Coordinates the full-screen V6 Privacy Notice Gate (R38, CR13).
/// Synchronizes with `AppStore.privacyStore` so all windows and routes obey the exact same gate state.
@Observable
@MainActor
public final class PrivacyGateController {
    public let privacyStore: PrivacyStore
    private let service: any PrivacyServiceClient
    public let clientDescriptor: String
    public let deviceID: String
    public var promptRetentionDays: Int = 180
    public var showOtherLanguage: Bool = false
    public private(set) var isLoading: Bool = false
    public private(set) var isSubmitting: Bool = false
    public private(set) var loadError: String?
    public private(set) var ackError: String?

    public init(
        privacyStore: PrivacyStore,
        service: any PrivacyServiceClient,
        clientDescriptor: String = "macos 0.1.0",
        deviceID: String = GuildULID.generate(prefix: "dev_")
    ) {
        self.privacyStore = privacyStore
        self.service = service
        self.clientDescriptor = clientDescriptor
        self.deviceID = deviceID
    }

    /// True whenever the member must acknowledge the current privacy notice before reaching any workspace page.
    public var isBlockingWorkspace: Bool {
        privacyStore.needsAcknowledgement
    }

    public var currentVersion: Int32 {
        privacyStore.privacy?.currentVersion ?? privacyStore.notice?.version ?? 0
    }

    public var ackedVersion: Int32 {
        privacyStore.privacy?.ackedVersion ?? 0
    }

    /// Returns the notice body text in either the user's locale or the toggled alternate language.
    public func noticeBody(for locale: GuildLocale) -> String {
        guard let notice = privacyStore.notice else { return "" }
        let target: GuildLocale = showOtherLanguage ? (locale == .en ? .zhHans : .en) : locale
        if target == .zhHans {
            return notice.textZh.isEmpty ? notice.textEn : notice.textZh
        }
        return notice.textEn.isEmpty ? notice.textZh : notice.textEn
    }

    public func toggleAlternateLanguage() {
        showOtherLanguage.toggle()
    }

    /// Updates privacy state (e.g. from `CompleteLogin`, `GetMe`, `Welcome`, or `privacy.notice_published`)
    /// and automatically loads the notice when `ackedVersion < currentVersion`.
    public func syncPrivacyState(_ state: PrivacyRecord) async {
        privacyStore.update(privacy: state)
        if state.needsAck {
            await loadCurrentNotice()
        }
    }

    /// Re-triggers the blocking gate when the hub publishes a newer notice version (R38).
    public func handlePublishedNoticeVersion(_ newVersion: Int32) async {
        let acked = privacyStore.privacy?.ackedVersion ?? 0
        let updated = PrivacyRecord(
            currentVersion: newVersion,
            ackedVersion: acked,
            needsAck: acked < newVersion
        )
        await syncPrivacyState(updated)
    }

    /// Loads the latest notice content from `MeService.GetPrivacyNotice`.
    public func loadCurrentNotice() async {
        isLoading = true
        loadError = nil
        defer { isLoading = false }
        do {
            let resp = try await service.getPrivacyNotice(version: nil)
            privacyStore.applyNoticeResponse(resp)
        } catch {
            loadError = error.localizedDescription
        }
    }

    /// Calls `MeService.AckPrivacyNotice` for the current version; unblocks workspace only on server confirmation.
    @discardableResult
    public func acknowledgeCurrentNotice() async -> Bool {
        let version = privacyStore.privacy?.currentVersion ?? privacyStore.notice?.version ?? 0
        guard version > 0 else { return false }
        isSubmitting = true
        ackError = nil
        defer { isSubmitting = false }
        do {
            let resp = try await service.ackPrivacyNotice(
                version: version,
                client: clientDescriptor,
                deviceID: deviceID
            )
            if resp.hasPrivacy {
                privacyStore.update(privacy: .from(resp.privacy))
            } else {
                privacyStore.update(privacy: PrivacyRecord(
                    currentVersion: max(currentVersion, version),
                    ackedVersion: version,
                    needsAck: version < currentVersion
                ))
            }
            return !isBlockingWorkspace
        } catch {
            ackError = error.localizedDescription
            return false
        }
    }
}
