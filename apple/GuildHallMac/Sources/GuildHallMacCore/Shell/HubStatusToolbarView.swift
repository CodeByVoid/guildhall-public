// GuildHallMacCore — Global header Hub Status Indicator (V6 R48 / DP §7.13 / WP-196 contract)
// and >10 s unreachable banner.
// Rules:
// - Completely hidden when healthy (renders EmptyView, zero reserved toolbar width).
// - Shows highest-priority degraded reason + "+{n}" count with icon + text (never color alone).
// - Neutral profile chip ("8 GB baseline" / "16 GB" / "24 GB+") with tooltip (never warning color).
// - Zero hardcoded window times; always uses {start}, {end}, {countdown}.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Structured localized display block for one active degraded reason in `HubStatusDetailPopoverView`.
public struct HubStatusReasonCopy: Sendable, Equatable, Identifiable {
    public let id: String
    public let kind: String
    public let title: String
    public let body: String
    public let duration: String
    public let action: String
    public let icon: GuildIcon
    public let tone: GuildBadgeTone

    public init(
        kind: String,
        title: String,
        body: String,
        duration: String,
        action: String,
        icon: GuildIcon,
        tone: GuildBadgeTone
    ) {
        self.id = kind
        self.kind = kind
        self.title = title
        self.body = body
        self.duration = duration
        self.action = action
        self.icon = icon
        self.tone = tone
    }
}

/// Pure testable presentation logic for the V6 Global Header Hub Status Indicator (R48, DP §7.13).
@MainActor
public enum HubStatusPresentation {
    public static func activeReasons(
        store: HubStatusStore,
        nowMs: Int64? = nil
    ) -> [DegradedReasonState] {
        var reasons = store.hubState.status?.degraded ?? []
        let unreachableKind = Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName
        if store.isUnreachableExceeded(nowMs: nowMs),
           !reasons.contains(where: { $0.kind == unreachableKind })
        {
            let since: Int64
            if case .reconnecting(_, let s) = store.connectionState {
                since = s
            } else {
                since = nowMs ?? store.clock.nowMs()
            }
            reasons.append(DegradedReasonState(kind: unreachableKind, since: since))
        }
        let sortedKinds = HubReducer.sortDegradedKinds(reasons.map(\.kind))
        return sortedKinds.compactMap { kind in
            reasons.first(where: { $0.kind == kind })
        }
    }

    public static func chipLabel(
        indicator: HeaderIndicatorState,
        status: HubStatusState?,
        locale: GuildLocale
    ) -> String {
        switch indicator.primaryKind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName:
            return MacL10n.string("hub.status.unreachable.chip", locale: locale)
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName:
            return MacL10n.string("hub.status.battery.chip", locale: locale)
        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName:
            return MacL10n.string("hub.status.memory.chip", locale: locale)
        case Guildhall_V1_DegradedKind.diskLow.protoEnumName:
            return MacL10n.string("hub.status.disk.chip", locale: locale)
        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
            return MacL10n.string("hub.status.queuePaused.chip", locale: locale)
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName:
            let end = windowEndLabel(status: status, locale: locale)
            return MacL10n.string("hub.status.window.chip", locale: locale, args: [end])
        default:
            return indicator.primaryKind
        }
    }

    public static func profileTooltip(profile: HubProfileState, locale: GuildLocale) -> String {
        let name = !profile.displayKey.isEmpty
            ? MacL10n.string(profile.displayKey, locale: locale)
            : profile.displayName
        let gb = max(1, Int((Double(profile.memoryBytes) / 1_073_741_824.0).rounded()))
        let disk = profile.diskClass.isEmpty ? "standard" : profile.diskClass
        return MacL10n.string("hub.profile.tooltip", locale: locale, args: [name, String(gb), disk])
    }

    public static func describe(
        reason: DegradedReasonState,
        store: HubStatusStore,
        locale: GuildLocale,
        nowMs: Int64? = nil
    ) -> HubStatusReasonCopy {
        let status = store.hubState.status
        switch reason.kind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName:
            let duration: String
            if case .reconnecting(let attempt, _) = store.connectionState {
                duration = MacL10n.string("hub.status.unreachable.duration", locale: locale, args: [String(attempt)])
            } else {
                duration = MacL10n.string("hub.status.unreachable", locale: locale)
            }
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: MacL10n.string("hub.status.unreachable.title", locale: locale),
                body: MacL10n.string("hub.status.unreachable.body", locale: locale),
                duration: duration,
                action: MacL10n.string("hub.status.unreachable.action", locale: locale),
                icon: .alertCritical,
                tone: .critical
            )

        case Guildhall_V1_DegradedKind.onBattery.protoEnumName:
            let mins = status?.ups?.minutesLeft ?? 0
            let duration = mins > 0
                ? MacL10n.string("hub.status.battery.duration", locale: locale, args: [String(mins)])
                : ""
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: MacL10n.string("hub.status.battery.title", locale: locale),
                body: MacL10n.string("hub.status.battery.body", locale: locale),
                duration: duration,
                action: MacL10n.string("hub.status.battery.action", locale: locale),
                icon: .upsBattery,
                tone: .critical
            )

        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName:
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: MacL10n.string("hub.status.memory.title", locale: locale),
                body: MacL10n.string("hub.status.memory.body", locale: locale),
                duration: MacL10n.string("hub.status.memory.duration", locale: locale),
                action: MacL10n.string("hub.status.memory.action", locale: locale),
                icon: .alertWarning,
                tone: .warning
            )

        case Guildhall_V1_DegradedKind.diskLow.protoEnumName:
            let nextCleanup = reason.params["next_cleanup_time"] ?? ""
            let duration = nextCleanup.isEmpty
                ? ""
                : MacL10n.string("hub.status.disk.duration", locale: locale, args: [nextCleanup])
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: MacL10n.string("hub.status.disk.title", locale: locale),
                body: MacL10n.string("hub.status.disk.body", locale: locale),
                duration: duration,
                action: MacL10n.string("hub.status.disk.action", locale: locale),
                icon: .alertCritical,
                tone: .critical
            )

        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName:
            let rawBy = status?.queue?.pausedBy ?? reason.params["name"] ?? ""
            let name = rawBy.isEmpty ? MacL10n.string("role.admin", locale: locale) : rawBy
            let time: String
            if let pausedAt = status?.queue?.pausedAt {
                time = GuildL10n.formatClockTime(unixMs: pausedAt, locale: locale)
            } else {
                time = reason.params["time"] ?? "—"
            }
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: MacL10n.string("hub.status.queuePaused.title", locale: locale, args: [name, time]),
                body: MacL10n.string("hub.status.queuePaused.body", locale: locale, args: [name, time]),
                duration: MacL10n.string("hub.status.queuePaused.duration", locale: locale),
                action: MacL10n.string("hub.status.queuePaused.action", locale: locale, args: [name]),
                icon: .buildQueue,
                tone: .warning
            )

        case Guildhall_V1_DegradedKind.windowActive.protoEnumName:
            let end = windowEndLabel(status: status, locale: locale)
            let win = status?.window
            let countdown: String
            if let rem = store.windowCountdownSeconds(nowMs: nowMs) {
                countdown = GuildL10n.formatCountdown(remainingSeconds: rem, locale: locale)
            } else {
                countdown = ""
            }
            let duration: String
            if let win, win.manual, !win.manualBy.isEmpty, let manualAt = win.manualAt {
                let startedTime = GuildL10n.formatClockTime(unixMs: manualAt, locale: locale)
                duration = MacL10n.string("hub.status.window.manual", locale: locale, args: [win.manualBy, startedTime, end])
            } else if !countdown.isEmpty {
                duration = MacL10n.string("hub.status.window.duration", locale: locale, args: [end, countdown])
            } else {
                duration = ""
            }
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: MacL10n.string("hub.status.window.title", locale: locale),
                body: MacL10n.string("hub.status.window.body", locale: locale, args: [end]),
                duration: duration,
                action: MacL10n.string("hub.status.window.action", locale: locale, args: [end]),
                icon: .exclusiveWindow,
                tone: .warning
            )

        default:
            return HubStatusReasonCopy(
                kind: reason.kind,
                title: reason.kind,
                body: "",
                duration: "",
                action: "",
                icon: .hubStatus,
                tone: .info
            )
        }
    }

    private static func windowEndLabel(status: HubStatusState?, locale: GuildLocale) -> String {
        if let end = status?.window?.end, !end.isEmpty {
            return end
        }
        if let nextEnd = status?.window?.nextEndAt {
            return GuildL10n.formatClockTime(unixMs: nextEnd, locale: locale)
        }
        return "—"
    }
}

/// Global header Hub Status Indicator toolbar widget (hidden when healthy, R48 / DP §7.13).
public struct HubStatusToolbarView: View {
    public let store: HubStatusStore
    public let locale: GuildLocale
    public let isAdmin: Bool
    @Binding public var isPopoverPresented: Bool
    public let onOpenAdminHub: () -> Void

    public init(
        store: HubStatusStore,
        locale: GuildLocale,
        isAdmin: Bool,
        isPopoverPresented: Binding<Bool>,
        onOpenAdminHub: @escaping () -> Void
    ) {
        self.store = store
        self.locale = locale
        self.isAdmin = isAdmin
        self._isPopoverPresented = isPopoverPresented
        self.onOpenAdminHub = onOpenAdminHub
    }

    public var body: some View {
        let indicator = store.effectiveHeaderIndicator()
        let status = store.hubState.status
        if indicator.visible {
            let chipText = HubStatusPresentation.chipLabel(indicator: indicator, status: status, locale: locale)
            let tone = toneForKind(indicator.primaryKind)
            let icon = iconForKind(indicator.primaryKind)

            Button {
                isPopoverPresented.toggle()
            } label: {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    icon.swiftUIImage
                        .font(.ghCaption)
                    Text(chipText)
                        .font(.ghLabel)
                        .lineLimit(1)
                    if indicator.extraCount > 0 {
                        Text(MacL10n.string("hub.status.more", locale: locale, args: [String(indicator.extraCount)]))
                            .font(.ghMicro)
                            .padding(.horizontal, GuildTokens.Spacing.s1)
                            .background(Color.ghSurfaceElevated)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                    }
                }
                .foregroundStyle(tone.foreground)
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(tone.background)
                .clipShape(Capsule())
                .overlay(Capsule().strokeBorder(tone.border, lineWidth: 1))
            }
            .buttonStyle(.plain)
            .help(profileTooltipText(status: status))
            .accessibilityLabel(MacL10n.string("hub.status.a11y", locale: locale, args: [chipText]))
            .accessibilityIdentifier("header.hubStatusChip")
            .popover(isPresented: $isPopoverPresented, arrowEdge: .bottom) {
                HubStatusDetailPopoverView(
                    store: store,
                    locale: locale,
                    isAdmin: isAdmin,
                    onOpenAdminHub: {
                        isPopoverPresented = false
                        onOpenAdminHub()
                    },
                    onClose: { isPopoverPresented = false }
                )
            }
        }
    }

    private func profileTooltipText(status: HubStatusState?) -> String {
        if let profile = status?.profile {
            return HubStatusPresentation.profileTooltip(profile: profile, locale: locale)
        }
        return MacL10n.string("hub.status.menuItem", locale: locale)
    }

    private func toneForKind(_ kind: String) -> GuildBadgeTone {
        switch kind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName,
             Guildhall_V1_DegradedKind.onBattery.protoEnumName,
             Guildhall_V1_DegradedKind.diskLow.protoEnumName:
            return .critical
        default:
            return .warning
        }
    }

    private func iconForKind(_ kind: String) -> GuildIcon {
        switch kind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName: return .alertCritical
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName: return .upsBattery
        case Guildhall_V1_DegradedKind.diskLow.protoEnumName: return .alertCritical
        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName: return .buildQueue
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName: return .exclusiveWindow
        default: return .alertWarning
        }
    }
}

/// Detail popover showing active degraded reasons, expected duration / countdown, neutral profile chip, and P18 link.
public struct HubStatusDetailPopoverView: View {
    public let store: HubStatusStore
    public let locale: GuildLocale
    public let isAdmin: Bool
    public let onOpenAdminHub: () -> Void
    public let onClose: () -> Void

    public init(
        store: HubStatusStore,
        locale: GuildLocale,
        isAdmin: Bool,
        onOpenAdminHub: @escaping () -> Void,
        onClose: @escaping () -> Void
    ) {
        self.store = store
        self.locale = locale
        self.isAdmin = isAdmin
        self.onOpenAdminHub = onOpenAdminHub
        self.onClose = onClose
    }

    public var body: some View {
        let status = store.hubState.status
        let reasons = HubStatusPresentation.activeReasons(store: store)

        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("hub.status.menuItem", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("common.close", locale: locale), action: onClose)
                    .buttonStyle(.plain)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            if reasons.isEmpty {
                GuildStatusBadge(
                    MacL10n.string("mac.shell.healthy", locale: locale),
                    tone: .success,
                    icon: .checkCircle
                )
            } else {
                ForEach(reasons, id: \.kind) { reason in
                    let copy = HubStatusPresentation.describe(reason: reason, store: store, locale: locale)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            copy.icon.swiftUIImage
                                .foregroundStyle(copy.tone.foreground)
                            Text(copy.title)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                        if !copy.body.isEmpty {
                            Text(copy.body)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                        if !copy.duration.isEmpty {
                            Text(copy.duration)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        if !copy.action.isEmpty {
                            Text(copy.action)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(copy.tone.background)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                            .strokeBorder(copy.tone.border, lineWidth: 1)
                    )
                }
            }

            if isAdmin {
                adminSummaryBlock(status: status)
            }

            Divider()

            HStack(spacing: GuildTokens.Spacing.s2) {
                if let profile = status?.profile {
                    HubProfileChip(profile: profile, locale: locale)
                        .help(HubStatusPresentation.profileTooltip(profile: profile, locale: locale))
                }
                Spacer()
                if isAdmin {
                    Button(action: onOpenAdminHub) {
                        Text(MacL10n.string("hub.status.openAdmin", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .background(Color.ghBrandPrimaryTint)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                    .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
                            )
                    }
                    .buttonStyle(.plain)
                }
            }

            if let primary = status?.onDuty?.primary, !primary.name.isEmpty {
                let until = GuildL10n.formatClockTime(unixMs: primary.until, locale: locale)
                Text(MacL10n.string("admin.onduty.nowUntil", locale: locale, args: [primary.name, until]))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
        .padding(GuildTokens.Spacing.s4)
        .frame(width: 360)
        .background(Color.ghSurfaceElevated)
    }

    @ViewBuilder
    private func adminSummaryBlock(status: HubStatusState?) -> some View {
        let openAlerts = Int64(status?.alerts?.open ?? 0)
        let storageTargets = store.hubState.storage?.targets.count ?? 0
        if openAlerts > 0 || store.hubState.storage != nil || status?.memory != nil {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                if openAlerts > 0 {
                    GuildStatusBadge(
                        MacL10n.plural("admin.alerts.count", count: openAlerts, locale: locale),
                        tone: (status?.alerts?.critical ?? 0) > 0 ? .critical : .warning,
                        icon: .alertWarning
                    )
                }
                if let storage = store.hubState.storage {
                    let backupText = storageTargets == 0
                        ? MacL10n.string("admin.storage.backup.empty", locale: locale)
                        : "\(MacL10n.string("admin.storage.backup.title", locale: locale)): \(storageTargets) · \(storage.archiveStatus)"
                    Text(backupText)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
        }
    }
}

/// Persistent banner displayed when the hub stream has been disconnected for > 10 s (DP §7.13, CR4).
public struct HubUnreachableBannerView: View {
    public let locale: GuildLocale
    public let onInspect: () -> Void

    public init(locale: GuildLocale, onInspect: @escaping () -> Void) {
        self.locale = locale
        self.onInspect = onInspect
    }

    public var body: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertCritical.swiftUIImage
                .foregroundStyle(Color.ghStatusCritical)
            Text(MacL10n.string("mac.shell.unreachableBanner", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextPrimary)
            Spacer()
            Button(MacL10n.string("common.learnMore", locale: locale), action: onInspect)
                .buttonStyle(.plain)
                .font(.ghLabel)
                .foregroundStyle(Color.ghStatusCritical)
        }
        .padding(.horizontal, GuildTokens.Spacing.s4)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(Color.ghStatusCriticalTint)
        .overlay(
            Rectangle()
                .frame(height: 1)
                .foregroundStyle(Color.ghStatusCriticalBorder),
            alignment: .bottom
        )
    }
}
