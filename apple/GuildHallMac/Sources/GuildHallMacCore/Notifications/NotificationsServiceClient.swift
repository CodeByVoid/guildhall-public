// GuildHallMacCore — Injectable Notifications & Focus Hold RPC service protocol, live Connect RPC
// adapter, and deterministic FakeNotificationsServiceClient for WP-144 (P30 Notifications).
// Spec: Dev Plan §2.3, §7.7, §14.1, §22 WP-144.

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

// MARK: - Notification Preference Record

public struct NotificationPreferenceRecord: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { kind }
    public var kind: String
    public var push: Bool
    public var feishu: Bool
    public var inApp: Bool

    public init(kind: String, push: Bool = true, feishu: Bool = true, inApp: Bool = true) {
        self.kind = kind
        self.push = push
        self.feishu = feishu
        self.inApp = inApp
    }

    public static func from(_ proto: Guildhall_V1_NotificationPreference) -> NotificationPreferenceRecord {
        NotificationPreferenceRecord(
            kind: proto.kind,
            push: proto.push,
            feishu: proto.feishu,
            inApp: proto.inApp
        )
    }

    public func toProto() -> Guildhall_V1_NotificationPreference {
        var proto = Guildhall_V1_NotificationPreference()
        proto.kind = kind
        proto.push = push
        proto.feishu = feishu
        proto.inApp = inApp
        return proto
    }

    public static var defaults: [NotificationPreferenceRecord] {
        [
            NotificationPreferenceRecord(kind: LocalNotificationCategory.mention.rawValue, push: true, feishu: true, inApp: true),
            NotificationPreferenceRecord(kind: LocalNotificationCategory.needsInput.rawValue, push: true, feishu: true, inApp: true),
            NotificationPreferenceRecord(kind: LocalNotificationCategory.approval.rawValue, push: true, feishu: true, inApp: true),
            NotificationPreferenceRecord(kind: LocalNotificationCategory.build.rawValue, push: true, feishu: false, inApp: true),
            NotificationPreferenceRecord(kind: LocalNotificationCategory.alert.rawValue, push: true, feishu: true, inApp: true),
            NotificationPreferenceRecord(kind: LocalNotificationCategory.feishuSync.rawValue, push: true, feishu: false, inApp: true),
        ]
    }
}

// MARK: - Injectable Service Protocol

public protocol NotificationsServiceClient: Sendable {
    func listNotifications(
        states: [Guildhall_V1_NotificationState]
    ) async throws -> (notifications: [NotificationRecord], unread: Int32, preferences: [NotificationPreferenceRecord])
    func markRead(ids: [String]) async throws -> Int32
    func markAllRead() async throws
    func updatePreferences(_ preferences: [NotificationPreferenceRecord]) async throws -> [NotificationPreferenceRecord]
    func updateFocusUntil(_ focusUntilMs: Int64) async throws -> Int64?
}

// MARK: - Live Connect RPC Adapter

public actor RPCNotificationsServiceClient: NotificationsServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listNotifications(
        states: [Guildhall_V1_NotificationState] = []
    ) async throws -> (notifications: [NotificationRecord], unread: Int32, preferences: [NotificationPreferenceRecord]) {
        let resp = try await rpc.listNotifications(states: states)
        return (
            resp.notifications.map(NotificationRecord.from),
            resp.unread,
            resp.preferences.map(NotificationPreferenceRecord.from)
        )
    }

    public func markRead(ids: [String]) async throws -> Int32 {
        let resp = try await rpc.markNotificationsRead(ids: ids)
        return resp.unread
    }

    public func markAllRead() async throws {
        _ = try await rpc.markAllNotificationsRead()
    }

    public func updatePreferences(
        _ preferences: [NotificationPreferenceRecord]
    ) async throws -> [NotificationPreferenceRecord] {
        let resp = try await rpc.updateNotificationPreferences(preferences.map { $0.toProto() })
        return resp.preferences.map(NotificationPreferenceRecord.from)
    }

    public func updateFocusUntil(_ focusUntilMs: Int64) async throws -> Int64? {
        let resp = try await rpc.updateFocusUntil(focusUntilMs)
        if resp.hasMember && resp.member.hasFocusUntil && resp.member.focusUntil > 0 {
            return resp.member.focusUntil
        }
        return focusUntilMs > 0 ? focusUntilMs : nil
    }
}

// MARK: - Deterministic Fake Service (WP-144 Acceptance Tests)

public actor FakeNotificationsServiceClient: NotificationsServiceClient {
    public private(set) var notifications: [NotificationRecord] = []
    public private(set) var preferences: [NotificationPreferenceRecord] = NotificationPreferenceRecord.defaults
    public private(set) var focusUntilMs: Int64?

    public private(set) var focusUpdateCalls: [Int64] = []
    public private(set) var preferenceUpdateCalls: [[NotificationPreferenceRecord]] = []
    public private(set) var markedReadCalls: [[String]] = []
    public private(set) var markAllReadCount: Int = 0

    public init(
        notifications: [NotificationRecord] = [],
        preferences: [NotificationPreferenceRecord] = NotificationPreferenceRecord.defaults,
        focusUntilMs: Int64? = nil
    ) {
        self.notifications = notifications
        self.preferences = preferences
        self.focusUntilMs = focusUntilMs
    }

    public func seedNotifications(_ list: [NotificationRecord]) {
        notifications = list
    }

    public func listNotifications(
        states: [Guildhall_V1_NotificationState]
    ) async throws -> (notifications: [NotificationRecord], unread: Int32, preferences: [NotificationPreferenceRecord]) {
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        let filtered: [NotificationRecord]
        if states.isEmpty {
            filtered = notifications
        } else {
            let names = Set(states.map(\.protoEnumName))
            filtered = notifications.filter { names.contains($0.state) }
        }
        let unread = Int32(notifications.filter { $0.state == unreadEnum }.count)
        return (filtered, unread, preferences)
    }

    public func markRead(ids: [String]) async throws -> Int32 {
        markedReadCalls.append(ids)
        let idSet = Set(ids)
        let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        for idx in notifications.indices where idSet.contains(notifications[idx].id) {
            notifications[idx].state = readEnum
        }
        return Int32(notifications.filter { $0.state == unreadEnum }.count)
    }

    public func markAllRead() async throws {
        markAllReadCount += 1
        let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
        for idx in notifications.indices {
            notifications[idx].state = readEnum
        }
    }

    public func updatePreferences(
        _ preferences: [NotificationPreferenceRecord]
    ) async throws -> [NotificationPreferenceRecord] {
        self.preferences = preferences
        preferenceUpdateCalls.append(preferences)
        return preferences
    }

    public func updateFocusUntil(_ focusUntilMs: Int64) async throws -> Int64? {
        focusUpdateCalls.append(focusUntilMs)
        let normalized: Int64? = focusUntilMs > 0 ? focusUntilMs : nil
        self.focusUntilMs = normalized
        return normalized
    }
}
