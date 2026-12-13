// GuildHallMacCore — P30 Notifications ViewModel:
// Manages Focus Hold (`focus_until`: 30 min / 1 h / 2 h / Until tomorrow / Clear),
// local macOS notification dispatch with P0/critical bypass (Dev Plan §7.7),
// per-category delivery preferences, and notification history list.
// Spec: Dev Plan §7.7, §14.1, §22 WP-144.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

public enum FocusHoldPreset: String, CaseIterable, Sendable, Identifiable {
    case thirtyMinutes
    case oneHour
    case twoHours
    case untilTomorrow
    case clear

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .thirtyMinutes: return "mac.notifications.focus.preset.30m"
        case .oneHour: return "mac.notifications.focus.preset.1h"
        case .twoHours: return "mac.notifications.focus.preset.2h"
        case .untilTomorrow: return "mac.notifications.focus.preset.tomorrow"
        case .clear: return "mac.notifications.focus.preset.clear"
        }
    }

    /// Computes target `focus_until` Unix ms (`0` clears) using dynamic clock + calendar (never hardcoded window times).
    public func targetTimestampMs(from nowMs: Int64, timeZone: TimeZone = .current) -> Int64 {
        switch self {
        case .thirtyMinutes:
            return nowMs + 30 * 60 * 1_000
        case .oneHour:
            return nowMs + 60 * 60 * 1_000
        case .twoHours:
            return nowMs + 120 * 60 * 1_000
        case .untilTomorrow:
            var cal = Calendar(identifier: .gregorian)
            cal.timeZone = timeZone
            let nowDate = Date(timeIntervalSince1970: Double(nowMs) / 1000.0)
            let startOfToday = cal.startOfDay(for: nowDate)
            if let tomorrowMorning = cal.date(byAdding: DateComponents(day: 1, hour: 9), to: startOfToday) {
                return Int64(tomorrowMorning.timeIntervalSince1970 * 1000.0)
            }
            return nowMs + 12 * 3_600 * 1_000
        case .clear:
            return 0
        }
    }
}

public enum NotificationHistoryFilter: String, CaseIterable, Sendable, Identifiable {
    case all
    case unread
    case held
    case critical

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.notifications.filter.all"
        case .unread: return "mac.notifications.filter.unread"
        case .held: return "mac.notifications.filter.held"
        case .critical: return "mac.notifications.filter.critical"
        }
    }
}

@Observable
@MainActor
public final class NotificationsViewModel {
    public let appStore: AppStore
    private let service: any NotificationsServiceClient
    public let localCenter: any LocalNotificationCenter
    public let timeZone: TimeZone

    public private(set) var fetchedNotifications: [NotificationRecord] = []
    public var preferences: [NotificationPreferenceRecord] = NotificationPreferenceRecord.defaults
    public private(set) var focusUntilMs: Int64?
    public var historyFilter: NotificationHistoryFilter = .all
    public private(set) var localNotificationsAuthorized: Bool = false

    public var isLoading: Bool = false
    public var isSavingPreferences: Bool = false
    public var preferencesSavedBanner: Bool = false
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        service: (any NotificationsServiceClient)? = nil,
        localCenter: any LocalNotificationCenter = UserNotificationCenterBridge(),
        timeZone: TimeZone = .current
    ) {
        self.appStore = appStore
        self.localCenter = localCenter
        self.timeZone = timeZone
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCNotificationsServiceClient(rpc: rpc)
        } else {
            self.service = FakeNotificationsServiceClient()
        }
        self.focusUntilMs = appStore.currentMember?.focusUntil
    }

    // MARK: - Focus Hold State

    public func isFocusHoldActive(nowMs: Int64? = nil) -> Bool {
        let now = nowMs ?? appStore.clock.nowMs()
        guard let until = focusUntilMs else { return false }
        return until > now
    }

    public func focusStatusText(locale: GuildLocale, nowMs: Int64? = nil) -> String {
        let now = nowMs ?? appStore.clock.nowMs()
        guard let until = focusUntilMs, until > now else {
            return MacL10n.string("mac.notifications.focus.inactiveBadge", locale: locale)
        }
        let clockStr = GuildL10n.formatClockTime(unixMs: until, locale: locale, use24Hour: true, timeZone: timeZone)
        let remainingSec = max(0, (until - now) / 1000)
        let countdown = GuildL10n.formatCountdown(remainingSeconds: remainingSec, locale: locale)
        return MacL10n.string("mac.notifications.focus.activeBadge", locale: locale, args: [clockStr, countdown])
    }

    public func applyFocusPreset(_ preset: FocusHoldPreset, nowMs: Int64? = nil) async {
        let now = nowMs ?? appStore.clock.nowMs()
        let targetMs = preset.targetTimestampMs(from: now, timeZone: timeZone)
        errorMessage = nil
        do {
            let updated = try await service.updateFocusUntil(targetMs)
            focusUntilMs = updated
            appStore.updateFocusUntil(updated)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    // MARK: - Local Notification Dispatch with Focus Hold + P0 Critical Bypass (§7.7)

    @discardableResult
    public func dispatchLocalNotification(
        _ payload: LocalNotificationPayload,
        nowMs: Int64? = nil
    ) async -> LocalNotificationDeliveryResult {
        let now = nowMs ?? appStore.clock.nowMs()
        let decision = FocusHoldPolicy.evaluate(
            payload: payload,
            focusUntilMs: focusUntilMs,
            nowMs: now,
            preferences: preferences
        )
        if decision == .delivered {
            do {
                try await localCenter.post(payload)
            } catch {
                errorMessage = error.localizedDescription
            }
        }
        return decision
    }

    /// Evaluates & dispatches a stream `NotificationRecord` through `FocusHoldPolicy` and `localCenter`.
    @discardableResult
    public func handleIncomingNotification(
        _ record: NotificationRecord,
        locale: GuildLocale,
        nowMs: Int64? = nil
    ) async -> LocalNotificationDeliveryResult {
        let category = LocalNotificationCategory.from(notificationKind: record.kind)
        let severity = LocalNotificationSeverity.from(notification: record)
        let title = displayTitle(for: record, locale: locale)
        let payload = LocalNotificationPayload(
            id: record.id,
            category: category,
            severity: severity,
            title: title,
            body: record.params["body"] ?? record.ref,
            deepLink: record.link,
            timestampMs: record.at
        )
        return await dispatchLocalNotification(payload, nowMs: nowMs)
    }

    public func requestLocalNotificationAuthorization() async {
        localNotificationsAuthorized = await localCenter.requestAuthorization()
    }

    // MARK: - Preferences

    public func togglePreference(kind: String, push: Bool? = nil, feishu: Bool? = nil, inApp: Bool? = nil) {
        preferencesSavedBanner = false
        if let idx = preferences.firstIndex(where: { $0.kind == kind }) {
            if let push { preferences[idx].push = push }
            if let feishu { preferences[idx].feishu = feishu }
            if let inApp { preferences[idx].inApp = inApp }
        } else {
            preferences.append(NotificationPreferenceRecord(
                kind: kind,
                push: push ?? true,
                feishu: feishu ?? true,
                inApp: inApp ?? true
            ))
        }
    }

    public func savePreferences() async {
        isSavingPreferences = true
        preferencesSavedBanner = false
        errorMessage = nil
        defer { isSavingPreferences = false }
        do {
            let saved = try await service.updatePreferences(preferences)
            if !saved.isEmpty {
                preferences = mergeWithDefaults(saved)
            }
            preferencesSavedBanner = true
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    // MARK: - History & Read Actions

    public var allNotifications: [NotificationRecord] {
        var byID: [String: NotificationRecord] = [:]
        for n in fetchedNotifications { byID[n.id] = n }
        for n in appStore.inboxStore.state.notifications { byID[n.id] = n }
        return byID.values.sorted { lhs, rhs in
            if lhs.at != rhs.at { return lhs.at > rhs.at }
            return lhs.id < rhs.id
        }
    }

    public var filteredNotifications: [NotificationRecord] {
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        let heldEnum = Guildhall_V1_NotificationState.held.protoEnumName
        switch historyFilter {
        case .all:
            return allNotifications
        case .unread:
            return allNotifications.filter { $0.state == unreadEnum }
        case .held:
            return allNotifications.filter { $0.state == heldEnum }
        case .critical:
            return allNotifications.filter { LocalNotificationSeverity.from(notification: $0) == .critical }
        }
    }

    public var unreadCount: Int {
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        return allNotifications.filter { $0.state == unreadEnum }.count
    }

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        localNotificationsAuthorized = await localCenter.isAuthorized()
        do {
            let resp = try await service.listNotifications(states: [])
            fetchedNotifications = resp.notifications
            appStore.inboxStore.replaceNotifications(resp.notifications, unread: resp.unread)
            if !resp.preferences.isEmpty {
                preferences = mergeWithDefaults(resp.preferences)
            }
            if let memberFocus = appStore.currentMember?.focusUntil, memberFocus > 0 {
                focusUntilMs = memberFocus
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func markRead(id: String) async {
        errorMessage = nil
        do {
            _ = try await service.markRead(ids: [id])
            let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
            if let idx = fetchedNotifications.firstIndex(where: { $0.id == id }) {
                fetchedNotifications[idx].state = readEnum
            }
            appStore.inboxStore.markNotificationsRead(ids: [id])
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func markAllRead() async {
        errorMessage = nil
        do {
            try await service.markAllRead()
            let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
            for idx in fetchedNotifications.indices {
                fetchedNotifications[idx].state = readEnum
            }
            appStore.inboxStore.markAllNotificationsRead()
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func displayTitle(for notification: NotificationRecord, locale: GuildLocale) -> String {
        if !notification.titleKey.isEmpty {
            if GuildL10n.shared.contains(key: notification.titleKey) {
                return GuildL10n.shared.icu(notification.titleKey, locale: locale, params: notification.params)
            }
            if MacL10n.supplementEntry(for: notification.titleKey) != nil {
                return MacL10n.string(notification.titleKey, locale: locale)
            }
            return notification.titleKey
        }
        return notification.ref.isEmpty ? notification.kind : "\(notification.kind) · \(notification.ref)"
    }

    public func route(for notification: NotificationRecord) -> MacRoute? {
        if !notification.link.isEmpty, let parsed = GuildDeepLink.parse(notification.link) {
            return MacRoute.from(deepLink: parsed)
        }
        if notification.ref.hasPrefix("thr_") {
            let seq = notification.params["seq"].flatMap(Int64.init)
            return .thread(threadID: notification.ref, scrollToSeq: seq)
        }
        if notification.ref.hasPrefix("alr_") {
            return .adminHub(tab: .health, alertID: notification.ref)
        }
        if notification.ref.hasPrefix("job_") {
            return .buildWorkspace(jobID: notification.ref)
        }
        if notification.ref.hasPrefix("bkl_") {
            return .backlogItem(itemID: notification.ref)
        }
        return nil
    }

    private func mergeWithDefaults(_ serverPrefs: [NotificationPreferenceRecord]) -> [NotificationPreferenceRecord] {
        var byKind = Dictionary(uniqueKeysWithValues: NotificationPreferenceRecord.defaults.map { ($0.kind, $0) })
        for pref in serverPrefs {
            byKind[pref.kind] = pref
        }
        return LocalNotificationCategory.allCases.map { cat in
            byKind[cat.rawValue] ?? NotificationPreferenceRecord(kind: cat.rawValue)
        }
    }
}
