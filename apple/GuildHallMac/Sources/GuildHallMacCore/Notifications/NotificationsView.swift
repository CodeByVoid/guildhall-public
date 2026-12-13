// GuildHallMacCore — P30 Notifications View:
// Focus Hold control (`focus_until`: 30 min / 1 h / 2 h / Until tomorrow / Clear),
// macOS notification authorization status, per-category channel preferences,
// and filterable notification history list.
// Spec: Dev Plan §7.7, §14.1, §22 WP-144.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct NotificationsView: View {
    @Bindable public var viewModel: NotificationsViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: NotificationsViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection

                if let error = viewModel.errorMessage, !error.isEmpty {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertCritical.swiftUIImage
                            .foregroundStyle(Color.ghStatusCritical)
                        Text(error)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghStatusCritical)
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghStatusCriticalTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }

                focusHoldCard
                preferencesCard
                historySection
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.load()
        }
    }

    // MARK: - Header

    private var headerSection: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.bell.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("page.p30.title", locale: locale))
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)
                    if viewModel.unreadCount > 0 {
                        GuildStatusBadge(
                            MacL10n.string("mac.home.unreadCount", locale: locale, args: [String(viewModel.unreadCount)]),
                            tone: .info,
                            icon: .bell
                        )
                    }
                }
                Text(MacL10n.string("mac.notifications.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            HStack(spacing: GuildTokens.Spacing.s2) {
                if viewModel.localNotificationsAuthorized {
                    GuildStatusBadge(
                        MacL10n.string("mac.notifications.localAuth.enabled", locale: locale),
                        tone: .success,
                        icon: .checkCircle
                    )
                } else {
                    Button(MacL10n.string("mac.notifications.localAuth.request", locale: locale)) {
                        Task { await viewModel.requestLocalNotificationAuthorization() }
                    }
                    .buttonStyle(.bordered)
                }

                Button(MacL10n.string("notifications.markAllRead", locale: locale)) {
                    Task { await viewModel.markAllRead() }
                }
                .buttonStyle(.bordered)
                .disabled(viewModel.unreadCount == 0)
            }
        }
    }

    // MARK: - Focus Hold Card (`focus_until`)

    private var focusHoldCard: some View {
        let active = viewModel.isFocusHoldActive()

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .center) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.notifications.focus.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.notifications.focus.subtitle", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                GuildStatusBadge(
                    viewModel.focusStatusText(locale: locale),
                    tone: active ? .warning : .neutral,
                    icon: active ? .clockEta : .bell
                )
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(FocusHoldPreset.allCases) { preset in
                    let isClear = preset == .clear
                    Button {
                        Task { await viewModel.applyFocusPreset(preset) }
                    } label: {
                        Text(MacL10n.string(preset.titleKey, locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(isClear ? Color.ghStatusCritical : Color.ghTextPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(isClear ? Color.ghStatusCriticalTint : Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                    .strokeBorder(isClear ? Color.ghStatusCriticalBorder : Color.ghBorderDefault, lineWidth: 1)
                            )
                    }
                    .buttonStyle(.plain)
                    .disabled(isClear && !active)
                }
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.alertCritical.swiftUIImage
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
                Text(MacL10n.string("mac.notifications.focus.criticalNote", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    // MARK: - Per-Category Preferences

    private var preferencesCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.notifications.prefs.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if viewModel.preferencesSavedBanner {
                    GuildStatusBadge(
                        MacL10n.string("mac.notifications.prefs.saved", locale: locale),
                        tone: .success,
                        icon: .checkCircle
                    )
                }
                Button(MacL10n.string("mac.notifications.prefs.save", locale: locale)) {
                    Task { await viewModel.savePreferences() }
                }
                .buttonStyle(.borderedProminent)
                .disabled(viewModel.isSavingPreferences)
            }

            HStack {
                Text(MacL10n.string("mac.notifications.prefs.col.category", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
                Text(MacL10n.string("mac.notifications.prefs.col.localPush", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 96)
                Text(MacL10n.string("mac.notifications.prefs.col.feishu", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 84)
                Text(MacL10n.string("mac.notifications.prefs.col.inApp", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 84)
            }

            Divider()

            ForEach($viewModel.preferences) { $pref in
                let cat = LocalNotificationCategory.from(notificationKind: pref.kind)
                HStack {
                    Text(MacL10n.string(cat.titleKey, locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                        .frame(maxWidth: .infinity, alignment: .leading)

                    Toggle("", isOn: $pref.push)
                        .labelsHidden()
                        .frame(width: 96)

                    Toggle("", isOn: $pref.feishu)
                        .labelsHidden()
                        .frame(width: 84)

                    Toggle("", isOn: $pref.inApp)
                        .labelsHidden()
                        .frame(width: 84)
                }
                .padding(.vertical, GuildTokens.Spacing.s1)
            }
        }
        .guildCardStyle()
    }

    // MARK: - Notification History List

    private var historySection: some View {
        let items = viewModel.filteredNotifications
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        let heldEnum = Guildhall_V1_NotificationState.held.protoEnumName

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.notifications.history.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(NotificationHistoryFilter.allCases) { filter in
                        let selected = viewModel.historyFilter == filter
                        Button {
                            viewModel.historyFilter = filter
                        } label: {
                            Text(MacL10n.string(filter.titleKey, locale: locale))
                                .font(.ghLabel)
                                .foregroundStyle(selected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                                .padding(.horizontal, GuildTokens.Spacing.s3)
                                .padding(.vertical, GuildTokens.Spacing.s1)
                                .background(selected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                .overlay(
                                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                        .strokeBorder(selected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                                )
                        }
                        .buttonStyle(.plain)
                    }
                }
            }

            if items.isEmpty {
                GuildEmptyStateView(
                    icon: .bell,
                    title: MacL10n.string("notifications.empty", locale: locale)
                )
                .frame(minHeight: 160)
                .guildCardStyle()
            } else {
                ForEach(items) { notif in
                    let isUnread = notif.state == unreadEnum
                    let isHeld = notif.state == heldEnum
                    let severity = LocalNotificationSeverity.from(notification: notif)
                    let targetRoute = viewModel.route(for: notif)

                    HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                        stateBadge(isUnread: isUnread, isHeld: isHeld, heldUntil: notif.heldUntil, severity: severity)

                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(viewModel.displayTitle(for: notif, locale: locale))
                                .font(isUnread ? .ghLabel : .ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)

                            HStack(spacing: GuildTokens.Spacing.s2) {
                                Text(notif.kind)
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextMuted)
                                if notif.at > 0 {
                                    Text(GuildL10n.formatClockTime(unixMs: notif.at, locale: locale, timeZone: viewModel.timeZone))
                                        .font(.ghMicro)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                            }
                        }

                        Spacer()

                        HStack(spacing: GuildTokens.Spacing.s2) {
                            if isUnread {
                                Button(MacL10n.string("mac.inbox.markRead", locale: locale)) {
                                    Task { await viewModel.markRead(id: notif.id) }
                                }
                                .buttonStyle(.bordered)
                            }
                            if let targetRoute {
                                Button(MacL10n.string("mac.inbox.openTarget", locale: locale)) {
                                    if isUnread {
                                        Task { await viewModel.markRead(id: notif.id) }
                                    }
                                    onNavigate(targetRoute)
                                }
                                .buttonStyle(.borderedProminent)
                            }
                        }
                    }
                    .guildCardStyle()
                }
            }
        }
    }

    private func stateBadge(
        isUnread: Bool,
        isHeld: Bool,
        heldUntil: Int64?,
        severity: LocalNotificationSeverity
    ) -> some View {
        if severity == .critical {
            return GuildStatusBadge("P0", tone: .critical, icon: .alertCritical)
        }
        if isHeld {
            let label: String
            if let until = heldUntil, until > 0 {
                let clock = GuildL10n.formatClockTime(unixMs: until, locale: locale, timeZone: viewModel.timeZone)
                label = MacL10n.string("mac.notifications.state.held", locale: locale, args: [clock])
            } else {
                label = MacL10n.string("mac.notifications.state.heldShort", locale: locale)
            }
            return GuildStatusBadge(label, tone: .warning, icon: .clockEta)
        }
        if isUnread {
            return GuildStatusBadge(MacL10n.string("mac.notifications.state.unread", locale: locale), tone: .info, icon: .bell)
        }
        return GuildStatusBadge(MacL10n.string("mac.notifications.state.read", locale: locale), tone: .neutral, icon: .checkCircle)
    }
}
