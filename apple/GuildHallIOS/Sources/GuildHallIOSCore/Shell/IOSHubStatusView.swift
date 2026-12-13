// GuildHallIOSCore — Global Header HubStatusIndicator & Bottom Sheet (WP-203, WP-196, Dev Plan §7.13).
// Rules:
// - Hidden when hub is healthy (no reserved space).
// - Priority order: hub_unreachable > memory_pressure > on_battery > disk_low > queue_paused > window_active.
// - `window_active` shown ONLY to affected members (`affects_me` contains `window_active`) or admins.
// - Zero hardcoded exclusive-window times (`{start}`, `{end}`, `{countdown}` derived from HubStatus).

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Pure testable presentation model for one degraded reason row in `IOSHubStatusSheet`.
public struct IOSHubStatusReasonCardModel: Identifiable, Sendable, Equatable {
    public let id: String
    public let kind: String
    public let title: String
    public let body: String
    public let duration: String
    public let action: String
    public let tone: GuildBadgeTone
    public let icon: GuildIcon

    public init(
        kind: String,
        title: String,
        body: String,
        duration: String,
        action: String,
        tone: GuildBadgeTone,
        icon: GuildIcon
    ) {
        self.id = kind
        self.kind = kind
        self.title = title
        self.body = body
        self.duration = duration
        self.action = action
        self.tone = tone
        self.icon = icon
    }
}

/// Pure presentation projection for `IOSHubStatusIndicator` and `IOSHubStatusSheet`.
@MainActor
public enum IOSHubStatusPresentation {
    public static func indicator(
        from hubStatusStore: HubStatusStore,
        isAdmin: Bool,
        nowMs: Int64? = nil
    ) -> HeaderIndicatorState {
        let base = hubStatusStore.effectiveHeaderIndicator(nowMs: nowMs)
        guard base.visible else { return base }
        let windowKind = Guildhall_V1_DegradedKind.windowActive.protoEnumName
        if base.primaryKind == windowKind, !isAdmin {
            let affects = hubStatusStore.hubState.status?.affectsMe ?? []
            if !affects.contains(windowKind) {
                return HeaderIndicatorState(visible: false, primaryKind: "", extraCount: 0)
            }
        }
        return base
    }

    public static func chipTitle(
        indicator: HeaderIndicatorState,
        status: HubStatusState?,
        locale: GuildLocale
    ) -> String {
        switch indicator.primaryKind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName:
            return IOSL10n.string("hub.status.unreachable.chip", locale: locale)
        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName:
            return IOSL10n.string("hub.status.memory.chip", locale: locale)
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName:
            return IOSL10n.string("hub.status.battery.chip", locale: locale)
        case Guildhall_V1_DegradedKind.diskLow.protoEnumName:
            return IOSL10n.string("hub.status.disk.chip", locale: locale)
        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
            return IOSL10n.string("hub.status.queuePaused.chip", locale: locale)
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName:
            let end = status?.window?.end ?? ""
            if !end.isEmpty {
                return GuildL10n.shared.hubStatusWindowActive(end: end, locale: locale)
            }
            return IOSL10n.string("hub.status.window.chip", locale: locale)
        default:
            return indicator.primaryKind
        }
    }

    public static func reasonCards(
        hubStatusStore: HubStatusStore,
        isAdmin: Bool,
        locale: GuildLocale,
        nowMs: Int64? = nil,
        timeZone: TimeZone = .current
    ) -> [IOSHubStatusReasonCardModel] {
        var reasons = hubStatusStore.hubState.status?.degraded ?? []
        let unreachableKind = Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName
        if hubStatusStore.isUnreachableExceeded(nowMs: nowMs),
           !reasons.contains(where: { $0.kind == unreachableKind })
        {
            reasons.insert(DegradedReasonState(kind: unreachableKind, since: nowMs ?? hubStatusStore.clock.nowMs()), at: 0)
        }

        let windowKind = Guildhall_V1_DegradedKind.windowActive.protoEnumName
        let affectsMe = hubStatusStore.hubState.status?.affectsMe ?? []
        let filtered = reasons.filter { r in
            if r.kind == windowKind && !isAdmin && !affectsMe.contains(windowKind) {
                return false
            }
            return true
        }

        let priorityOrder: [String: Int] = [
            Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName: 1,
            Guildhall_V1_DegradedKind.memoryPressure.protoEnumName: 2,
            Guildhall_V1_DegradedKind.onBattery.protoEnumName: 3,
            Guildhall_V1_DegradedKind.diskLow.protoEnumName: 4,
            Guildhall_V1_DegradedKind.queuePaused.protoEnumName: 5,
            Guildhall_V1_DegradedKind.windowActive.protoEnumName: 6,
        ]
        let sorted = filtered.sorted { (priorityOrder[$0.kind] ?? 99) < (priorityOrder[$1.kind] ?? 99) }
        let status = hubStatusStore.hubState.status

        return sorted.map { reason in
            switch reason.kind {
            case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName:
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: IOSL10n.string("hub.status.unreachable.chip", locale: locale),
                    body: IOSL10n.string("hub.status.unreachable.body", locale: locale),
                    duration: IOSL10n.string("hub.status.unreachable.retry", locale: locale, args: ["10"]),
                    action: IOSL10n.string("hub.status.unreachable.action", locale: locale),
                    tone: .critical,
                    icon: .alertCritical
                )

            case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName:
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: IOSL10n.string("hub.status.memory.chip", locale: locale),
                    body: IOSL10n.string("hub.status.memory.body", locale: locale),
                    duration: IOSL10n.string("hub.status.memory.duration", locale: locale),
                    action: IOSL10n.string("hub.status.memory.action", locale: locale),
                    tone: .warning,
                    icon: .alertWarning
                )

            case Guildhall_V1_DegradedKind.onBattery.protoEnumName:
                let pct = status?.ups?.percent ?? 0
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: IOSL10n.string("hub.status.battery.chip", locale: locale),
                    body: IOSL10n.string("hub.status.battery.body", locale: locale, args: [String(pct)]),
                    duration: IOSL10n.string("hub.status.battery.duration", locale: locale),
                    action: IOSL10n.string("hub.status.battery.action", locale: locale),
                    tone: .critical,
                    icon: .upsBattery
                )

            case Guildhall_V1_DegradedKind.diskLow.protoEnumName:
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: IOSL10n.string("hub.status.disk.chip", locale: locale),
                    body: IOSL10n.string("hub.status.disk.body", locale: locale),
                    duration: IOSL10n.string("hub.status.disk.duration", locale: locale),
                    action: IOSL10n.string("hub.status.disk.action", locale: locale),
                    tone: .warning,
                    icon: .alertWarning
                )

            case Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
                let by = status?.queue?.pausedBy ?? "Admin"
                let onDuty = status?.onDuty?.primary?.name ?? "Admin"
                let pausedAtStr: String = {
                    if let ts = status?.queue?.pausedAt, ts > 0 {
                        return GuildL10n.formatClockTime(unixMs: ts, locale: locale, timeZone: timeZone)
                    }
                    return "—"
                }()
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: IOSL10n.string("hub.status.queuePaused.chip", locale: locale),
                    body: IOSL10n.string("hub.status.queuePaused.body", locale: locale, args: [by, pausedAtStr]),
                    duration: IOSL10n.string("hub.status.queuePaused.duration", locale: locale),
                    action: IOSL10n.string("hub.status.queuePaused.action", locale: locale, args: [by, onDuty]),
                    tone: .warning,
                    icon: .buildQueue
                )

            case Guildhall_V1_DegradedKind.windowActive.protoEnumName:
                let end = status?.window?.end ?? ""
                let remaining = hubStatusStore.windowCountdownSeconds(nowMs: nowMs) ?? 0
                let countdown = GuildL10n.formatCountdown(remainingSeconds: remaining, locale: locale)
                let body: String
                if let win = status?.window, win.manual, !win.manualBy.isEmpty {
                    let atStr = win.manualAt.map { GuildL10n.formatClockTime(unixMs: $0, locale: locale, timeZone: timeZone) } ?? "—"
                    body = IOSL10n.string("ios.home.window.manualBy", locale: locale, args: [win.manualBy, atStr])
                } else {
                    body = IOSL10n.string("ios.home.window.bannerDuring", locale: locale, args: [end, countdown])
                }
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: IOSL10n.string("hub.status.window.chip", locale: locale),
                    body: body,
                    duration: countdown,
                    action: IOSL10n.string("hub.status.window.action", locale: locale, args: [end]),
                    tone: .info,
                    icon: .exclusiveWindow
                )

            default:
                return IOSHubStatusReasonCardModel(
                    kind: reason.kind,
                    title: reason.kind,
                    body: reason.kind,
                    duration: "—",
                    action: "",
                    tone: .neutral,
                    icon: .hubStatus
                )
            }
        }
    }
}

/// Global navigation-bar hub status indicator (WP-203, WP-196, §7.13).
public struct IOSHubStatusIndicator: View {
    public let hubStatusStore: HubStatusStore
    public let isAdmin: Bool
    public let locale: GuildLocale
    public let onOpenAdmin: (() -> Void)?

    @State private var showSheet = false

    public init(
        hubStatusStore: HubStatusStore,
        isAdmin: Bool,
        locale: GuildLocale,
        onOpenAdmin: (() -> Void)? = nil
    ) {
        self.hubStatusStore = hubStatusStore
        self.isAdmin = isAdmin
        self.locale = locale
        self.onOpenAdmin = onOpenAdmin
    }

    public var body: some View {
        let indicator = IOSHubStatusPresentation.indicator(from: hubStatusStore, isAdmin: isAdmin)
        if indicator.visible {
            let text = IOSHubStatusPresentation.chipTitle(
                indicator: indicator,
                status: hubStatusStore.hubState.status,
                locale: locale
            )
            let tone = toneFor(indicator.primaryKind)
            let icon = iconFor(indicator.primaryKind)
            Button {
                showSheet = true
            } label: {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    icon.swiftUIImage
                        .font(.ghCaption)
                    Text(text)
                        .font(.ghLabel)
                        .lineLimit(1)
                    if indicator.extraCount > 0 {
                        Text("+\(indicator.extraCount)")
                            .font(.ghMicro)
                    }
                }
                .foregroundStyle(tone.foreground)
                .padding(.horizontal, GuildTokens.Spacing.s2)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(tone.background)
                .clipShape(Capsule())
                .overlay(Capsule().strokeBorder(tone.border, lineWidth: 1))
            }
            .buttonStyle(.plain)
            .accessibilityLabel(text)
            .sheet(isPresented: $showSheet) {
                IOSHubStatusSheet(
                    hubStatusStore: hubStatusStore,
                    isAdmin: isAdmin,
                    locale: locale,
                    onOpenAdmin: {
                        showSheet = false
                        onOpenAdmin?()
                    }
                )
            }
        }
    }

    private func toneFor(_ kind: String) -> GuildBadgeTone {
        switch kind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName,
             Guildhall_V1_DegradedKind.onBattery.protoEnumName:
            return .critical
        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName,
             Guildhall_V1_DegradedKind.diskLow.protoEnumName,
             Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
            return .warning
        default:
            return .info
        }
    }

    private func iconFor(_ kind: String) -> GuildIcon {
        switch kind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName: return .alertCritical
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName: return .upsBattery
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName: return .exclusiveWindow
        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName: return .buildQueue
        default: return .alertWarning
        }
    }
}

/// Bottom sheet showing all active degraded hub reasons (WP-203 / WP-196).
public struct IOSHubStatusSheet: View {
    public let hubStatusStore: HubStatusStore
    public let isAdmin: Bool
    public let locale: GuildLocale
    public let onOpenAdmin: () -> Void
    @Environment(\.dismiss) private var dismiss

    public init(
        hubStatusStore: HubStatusStore,
        isAdmin: Bool,
        locale: GuildLocale,
        onOpenAdmin: @escaping () -> Void = {}
    ) {
        self.hubStatusStore = hubStatusStore
        self.isAdmin = isAdmin
        self.locale = locale
        self.onOpenAdmin = onOpenAdmin
    }

    public var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                    let cards = IOSHubStatusPresentation.reasonCards(
                        hubStatusStore: hubStatusStore,
                        isAdmin: isAdmin,
                        locale: locale
                    )
                    if cards.isEmpty {
                        GuildEmptyStateView(
                            icon: .checkCircle,
                            title: IOSL10n.string("ios.shell.live", locale: locale)
                        )
                    } else {
                        ForEach(cards) { card in
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    card.icon.swiftUIImage
                                        .font(.ghHeadline)
                                        .foregroundStyle(card.tone.foreground)
                                    Text(card.title)
                                        .font(.ghHeadline)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    Spacer()
                                    GuildStatusBadge(card.duration, tone: card.tone)
                                }
                                Text(card.body)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextSecondary)
                                if !card.action.isEmpty {
                                    Text(card.action)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                }
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()
                        }
                    }

                    if isAdmin {
                        Button(action: onOpenAdmin) {
                            HStack {
                                GuildIcon.hubStatus.swiftUIImage
                                Text(IOSL10n.string("ios.shell.openHubStatus", locale: locale))
                                    .font(.ghHeadline)
                            }
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, GuildTokens.Spacing.s3)
                            .background(Color.ghBrandPrimary)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                }
                .padding(GuildTokens.Spacing.s4)
            }
            .background(Color.ghSurfaceCanvas)
            .navigationTitle(IOSL10n.string("page.p18.title", locale: locale))
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button(IOSL10n.string("ios.shell.close", locale: locale)) {
                        dismiss()
                    }
                }
            }
        }
    }
}
