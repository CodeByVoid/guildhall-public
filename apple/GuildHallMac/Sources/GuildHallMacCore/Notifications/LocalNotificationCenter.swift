// GuildHallMacCore — Local macOS notification dispatcher abstraction wrapping `UNUserNotificationCenter`
// safely in headless SPM test runners, plus Focus Hold & P0/critical bypass policy (Dev Plan §7.7).
// Spec: Dev Plan §7.7, §14.1, §22 WP-144; Master Plan R32, Part 7.12.

import Foundation
import GuildKitCore
import GuildKitState
#if canImport(UserNotifications)
import UserNotifications
#endif

// MARK: - Local Notification Taxonomy & Severity

public enum LocalNotificationCategory: String, CaseIterable, Sendable, Hashable, Identifiable {
    case mention = "tag"
    case needsInput = "needs_input"
    case approval = "signoff"
    case build = "job_ended"
    case alert = "alert_routed"
    case feishuSync = "feishu_sync"

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .mention: return "mac.notifications.cat.tag"
        case .needsInput: return "mac.notifications.cat.needsInput"
        case .approval: return "mac.notifications.cat.signoff"
        case .build: return "mac.notifications.cat.jobEnded"
        case .alert: return "mac.notifications.cat.alertRouted"
        case .feishuSync: return "mac.notifications.cat.feishuSync"
        }
    }

    public static func from(notificationKind kind: String) -> LocalNotificationCategory {
        let lower = kind.lowercased()
        if lower == "tag" || lower.contains("mention") || lower.contains("reply") {
            return .mention
        }
        if lower == "needs_input" || lower.contains("interrupt") {
            return .needsInput
        }
        if lower == "signoff" || lower.contains("approval") || lower.contains("ownership") || lower.contains("two_person") {
            return .approval
        }
        if lower == "job_ended" || lower.contains("build") || lower.contains("job") {
            return .build
        }
        if lower == "alert_routed" || lower.contains("alert") {
            return .alert
        }
        if lower == "feishu_sync" || lower.contains("feishu") || lower.contains("conflict") || lower.contains("backlog") {
            return .feishuSync
        }
        return .mention
    }
}

public enum LocalNotificationSeverity: String, Sendable, Equatable, Hashable {
    case info
    case warning
    case critical

    public static func from(notification: NotificationRecord) -> LocalNotificationSeverity {
        let raw = (notification.params["severity"] ?? notification.params["priority"] ?? "").lowercased()
        if raw == "critical" || raw == "p0" || raw == "urgent" {
            return .critical
        }
        if raw == "warning" || raw == "warn" || raw == "p1" {
            return .warning
        }
        if raw == "info" {
            return .info
        }
        // Alert notifications without explicit severity default to warning; others default to info.
        if notification.kind.lowercased().contains("alert") {
            return .warning
        }
        return .info
    }
}

public struct LocalNotificationPayload: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let category: LocalNotificationCategory
    public let severity: LocalNotificationSeverity
    public let title: String
    public let body: String
    public let deepLink: String
    public let timestampMs: Int64

    public init(
        id: String,
        category: LocalNotificationCategory,
        severity: LocalNotificationSeverity = .info,
        title: String,
        body: String = "",
        deepLink: String = "",
        timestampMs: Int64 = 0
    ) {
        self.id = id
        self.category = category
        self.severity = severity
        self.title = title
        self.body = body
        self.deepLink = deepLink
        self.timestampMs = timestampMs
    }
}

public enum LocalNotificationDeliveryResult: Sendable, Equatable, Hashable {
    case delivered
    case suppressedByFocusHold(untilMs: Int64)
    case suppressedByPreference
    case suppressedInfoAlertOnly
}

// MARK: - Focus Hold & Delivery Policy (Dev Plan §7.7)

public enum FocusHoldPolicy {
    /// Evaluates whether `payload` should deliver locally on macOS given `focusUntilMs`, `nowMs`,
    /// and the member's per-category notification preferences.
    ///
    /// Rules per Dev Plan §7.7 & WP-144:
    /// 1. Info-severity on-duty alerts go only to the P18 inbox (never raise a local notification).
    /// 2. Critical (P0) alerts ALWAYS bypass Focus Hold and deliver immediately!
    /// 3. Non-critical notifications are held while `focusUntilMs > nowMs`.
    /// 4. Category `push` preference controls non-critical local notification delivery.
    public static func evaluate(
        payload: LocalNotificationPayload,
        focusUntilMs: Int64?,
        nowMs: Int64,
        preferences: [NotificationPreferenceRecord]
    ) -> LocalNotificationDeliveryResult {
        if payload.category == .alert && payload.severity == .info {
            return .suppressedInfoAlertOnly
        }

        // Critical (P0) alerts bypass Focus Hold AND deliver even during Do Not Disturb (§7.7).
        if payload.severity == .critical {
            return .delivered
        }

        if let pref = preferences.first(where: { $0.kind == payload.category.rawValue }), !pref.push {
            return .suppressedByPreference
        }

        if let until = focusUntilMs, until > nowMs {
            return .suppressedByFocusHold(untilMs: until)
        }

        return .delivered
    }
}

// MARK: - Local Notification Center Abstraction (Safe in Headless SPM Tests)

public protocol LocalNotificationCenter: Sendable {
    func requestAuthorization() async -> Bool
    func isAuthorized() async -> Bool
    func post(_ payload: LocalNotificationPayload) async throws
    func deliveredPayloads() async -> [LocalNotificationPayload]
}

/// Live macOS `UNUserNotificationCenter` wrapper that safely no-ops when invoked outside an `.app` bundle
/// (for example inside `swift test` CLI executables where `UNUserNotificationCenter.current()` asserts).
public actor UserNotificationCenterBridge: LocalNotificationCenter {
    private var recordedPayloads: [LocalNotificationPayload] = []
    private var authorized: Bool = false

    public init() {}

    /// True only when running inside a real macOS `.app` bundle with a bundle identifier.
    public static var canUseSystemNotificationCenter: Bool {
        guard let bundleID = Bundle.main.bundleIdentifier, !bundleID.isEmpty else {
            return false
        }
        return Bundle.main.bundleURL.pathExtension.lowercased() == "app"
    }

    public func requestAuthorization() async -> Bool {
        #if canImport(UserNotifications)
        guard Self.canUseSystemNotificationCenter else {
            authorized = true
            return true
        }
        do {
            let granted = try await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge])
            authorized = granted
            return granted
        } catch {
            return false
        }
        #else
        authorized = true
        return true
        #endif
    }

    public func isAuthorized() async -> Bool {
        #if canImport(UserNotifications)
        guard Self.canUseSystemNotificationCenter else {
            return authorized
        }
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        let ok = settings.authorizationStatus == .authorized || settings.authorizationStatus == .provisional
        authorized = ok
        return ok
        #else
        return authorized
        #endif
    }

    public func post(_ payload: LocalNotificationPayload) async throws {
        recordedPayloads.append(payload)
        #if canImport(UserNotifications)
        guard Self.canUseSystemNotificationCenter else {
            return
        }
        let content = UNMutableNotificationContent()
        content.title = payload.title
        content.body = payload.body
        content.sound = .default
        if payload.severity == .critical {
            content.interruptionLevel = .timeSensitive
        }
        if !payload.deepLink.isEmpty {
            content.userInfo = ["link": payload.deepLink]
        }
        let req = UNNotificationRequest(identifier: payload.id, content: content, trigger: nil)
        try await UNUserNotificationCenter.current().add(req)
        #endif
    }

    public func deliveredPayloads() async -> [LocalNotificationPayload] {
        recordedPayloads
    }
}

/// Deterministic in-memory local notification center for WP-144 acceptance & unit tests.
public actor InMemoryLocalNotificationCenter: LocalNotificationCenter {
    public private(set) var authorizationGranted: Bool
    public private(set) var posted: [LocalNotificationPayload] = []

    public init(authorized: Bool = true) {
        self.authorizationGranted = authorized
    }

    public func requestAuthorization() async -> Bool {
        authorizationGranted = true
        return true
    }

    public func isAuthorized() async -> Bool {
        authorizationGranted
    }

    public func post(_ payload: LocalNotificationPayload) async throws {
        posted.append(payload)
    }

    public func deliveredPayloads() async -> [LocalNotificationPayload] {
        posted
    }

    public func clear() {
        posted.removeAll()
    }
}
