// GuildKitDesign — Shared reusable "What is recorded / never recorded" Privacy Card (WP-185, R38).
// Shown permanently in P17 › Privacy and diagnostics and reused directly by Phase 2 P24 Ledger.
// Rules:
// - Dynamically reflects live notice version and live settings (`prompt_retention_days`,
//   `privacy.active_time.enabled` ON by default, and live crash-reporting state).
// - Zero v5 Q17 banner ("banner until Q17 is answered") anywhere.
// - 100% design tokens (`GuildTokens`), bilingual `en` / `zh-Hans` (never `zh-CN`).

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Live inputs driving `WhatIsRecordedCardView` (shared across P17 Settings & P24 Ledger).
public struct WhatIsRecordedSnapshot: Sendable, Equatable {
    public var noticeVersion: Int32
    public var ackedVersion: Int32
    public var ackedAtMs: Int64?
    public var noticeTextEn: String
    public var noticeTextZh: String
    public var promptRetentionDays: Int32
    public var activeTimeEnabled: Bool
    public var memberCrashReportsEnabled: Bool
    public var adminCrashReportsEnabled: Bool
    public var diagnosticsRetentionDays: Int32

    public var effectiveCrashReportsEnabled: Bool {
        memberCrashReportsEnabled && adminCrashReportsEnabled
    }

    public init(
        noticeVersion: Int32 = 1,
        ackedVersion: Int32 = 1,
        ackedAtMs: Int64? = nil,
        noticeTextEn: String = "",
        noticeTextZh: String = "",
        promptRetentionDays: Int32 = 180,
        activeTimeEnabled: Bool = true,
        memberCrashReportsEnabled: Bool = true,
        adminCrashReportsEnabled: Bool = true,
        diagnosticsRetentionDays: Int32 = 90
    ) {
        self.noticeVersion = noticeVersion
        self.ackedVersion = ackedVersion
        self.ackedAtMs = ackedAtMs
        self.noticeTextEn = noticeTextEn
        self.noticeTextZh = noticeTextZh
        self.promptRetentionDays = promptRetentionDays
        self.activeTimeEnabled = activeTimeEnabled
        self.memberCrashReportsEnabled = memberCrashReportsEnabled
        self.adminCrashReportsEnabled = adminCrashReportsEnabled
        self.diagnosticsRetentionDays = diagnosticsRetentionDays
    }

    @MainActor
    public static func from(appStore: AppStore, ackedAtMs: Int64? = nil) -> WhatIsRecordedSnapshot {
        let notice = appStore.privacyStore.notice
        let privacy = appStore.privacyStore.privacy
        return WhatIsRecordedSnapshot(
            noticeVersion: privacy?.currentVersion ?? notice?.version ?? 1,
            ackedVersion: privacy?.ackedVersion ?? 0,
            ackedAtMs: ackedAtMs,
            noticeTextEn: notice?.textEn ?? "",
            noticeTextZh: notice?.textZh ?? "",
            promptRetentionDays: appStore.promptRetentionDays,
            activeTimeEnabled: appStore.activeTimeEnabled,
            memberCrashReportsEnabled: appStore.crashReportsMemberEnabled,
            adminCrashReportsEnabled: appStore.crashReportsAdminEnabled,
            diagnosticsRetentionDays: appStore.diagnosticsRetentionDays
        )
    }
}

/// Pure testable presentation projection of `WhatIsRecordedCardView` for deterministic bilingual tests.
public struct WhatIsRecordedCardModel: Sendable, Equatable {
    public let title: String
    public let recordedHeading: String
    public let recordedItems: [String]
    public let neverHeading: String
    public let neverItems: [String]
    public let crashStateBadge: String
    public let crashStateTone: GuildBadgeTone
    public let activeTimeBadge: String
    public let ackedFootnote: String?
    public let liveNoticeSummary: String?

    public static func make(snapshot: WhatIsRecordedSnapshot, locale: GuildLocale) -> WhatIsRecordedCardModel {
        let l10n = GuildL10n.shared
        let title = l10n.string("privacy.card.title", locale: locale)
        let recordedHeading = l10n.string("privacy.notice.recorded", locale: locale)
        let neverHeading = l10n.string("privacy.notice.never", locale: locale)

        let activeLine: String
        let activeBadge: String
        if snapshot.activeTimeEnabled {
            activeLine = l10n.string("privacy.notice.item.activeTime", locale: locale)
            activeBadge = locale == .zhHans ? "活跃时间：已开启" : "Active time: On"
        } else {
            activeLine = locale == .zhHans
                ? "活跃时间统计当前已由管理员关闭。"
                : "Active-time tracking is currently turned off by an admin."
            activeBadge = locale == .zhHans ? "活跃时间：已关闭" : "Active time: Off"
        }

        let promptsLine = l10n.string(
            "privacy.notice.item.prompts",
            locale: locale,
            args: [String(snapshot.promptRetentionDays)]
        )

        let crashLine: String
        let crashBadge: String
        let crashTone: GuildBadgeTone
        if !snapshot.adminCrashReportsEnabled {
            crashLine = l10n.string("diagnostics.crash.adminOff", locale: locale)
            crashBadge = locale == .zhHans ? "崩溃报告：管理员已关闭" : "Crash reports: Off (admin)"
            crashTone = .neutral
        } else if !snapshot.memberCrashReportsEnabled {
            crashLine = l10n.string(
                "diagnostics.crash.offNote",
                locale: locale,
                args: [String(snapshot.diagnosticsRetentionDays)]
            )
            crashBadge = locale == .zhHans ? "崩溃报告：已关闭" : "Crash reports: Off"
            crashTone = .neutral
        } else {
            crashLine = l10n.string("privacy.notice.item.crash", locale: locale)
            crashBadge = locale == .zhHans
                ? "崩溃报告：开启（保留 \(snapshot.diagnosticsRetentionDays) 天）"
                : "Crash reports: On (\(snapshot.diagnosticsRetentionDays)d)"
            crashTone = .info
        }

        let neverList = l10n.string("privacy.notice.never.list", locale: locale)

        var ackFootnote: String?
        if snapshot.ackedVersion > 0 {
            let dateStr: String
            if let ackedAtMs = snapshot.ackedAtMs, ackedAtMs > 0 {
                dateStr = GuildL10n.formatShortDate(unixMs: ackedAtMs, locale: locale)
            } else {
                dateStr = "—"
            }
            ackFootnote = l10n.string(
                "privacy.card.readOn",
                locale: locale,
                args: [String(snapshot.ackedVersion), dateStr]
            )
        }

        let rawNotice = locale == .zhHans
            ? (snapshot.noticeTextZh.isEmpty ? snapshot.noticeTextEn : snapshot.noticeTextZh)
            : (snapshot.noticeTextEn.isEmpty ? snapshot.noticeTextZh : snapshot.noticeTextEn)
        let renderedNotice: String? = rawNotice.isEmpty
            ? nil
            : rawNotice.replacingOccurrences(of: "{days}", with: String(snapshot.promptRetentionDays))

        return WhatIsRecordedCardModel(
            title: title,
            recordedHeading: recordedHeading,
            recordedItems: [activeLine, promptsLine, crashLine],
            neverHeading: neverHeading,
            neverItems: [neverList],
            crashStateBadge: crashBadge,
            crashStateTone: crashTone,
            activeTimeBadge: activeBadge,
            ackedFootnote: ackFootnote,
            liveNoticeSummary: renderedNotice
        )
    }

    /// Concatenated visible text for deterministic UI/localization & zero-Q17-banner assertions.
    public var allRenderedText: String {
        var parts: [String] = [title, recordedHeading]
        parts.append(contentsOf: recordedItems)
        parts.append(neverHeading)
        parts.append(contentsOf: neverItems)
        parts.append(activeTimeBadge)
        parts.append(crashStateBadge)
        if let ackedFootnote { parts.append(ackedFootnote) }
        if let liveNoticeSummary { parts.append(liveNoticeSummary) }
        return parts.joined(separator: "\n")
    }
}

/// Shared reusable "What is recorded / never recorded" card component (WP-185 step 6).
/// Designed for permanent placement in P17 › Privacy and diagnostics and direct reuse in Phase 2 P24 Ledger.
public struct WhatIsRecordedCardView: View {
    public let snapshot: WhatIsRecordedSnapshot
    public let locale: GuildLocale
    public let compact: Bool

    public init(
        snapshot: WhatIsRecordedSnapshot,
        locale: GuildLocale = .en,
        compact: Bool = false
    ) {
        self.snapshot = snapshot
        self.locale = locale
        self.compact = compact
    }

    public var model: WhatIsRecordedCardModel {
        WhatIsRecordedCardModel.make(snapshot: snapshot, locale: locale)
    }

    public var body: some View {
        let rendered = model
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .firstTextBaseline, spacing: GuildTokens.Spacing.s2) {
                GuildIcon.privacy.swiftUIImage
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(rendered.title)
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    rendered.activeTimeBadge,
                    tone: snapshot.activeTimeEnabled ? .success : .neutral,
                    icon: .checkCircle
                )
                GuildStatusBadge(
                    rendered.crashStateBadge,
                    tone: rendered.crashStateTone,
                    icon: .diagnostics
                )
            }

            if !compact, let summary = rendered.liveNoticeSummary {
                Text(summary)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }

            HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(rendered.recordedHeading)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    ForEach(rendered.recordedItems, id: \.self) { line in
                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                            Text("•")
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghBrandPrimary)
                            Text(line)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextSecondary)
                                .fixedSize(horizontal: false, vertical: true)
                        }
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(rendered.neverHeading)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    ForEach(rendered.neverItems, id: \.self) { line in
                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                            Text("•")
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghStatusSuccess)
                            Text(line)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextSecondary)
                                .fixedSize(horizontal: false, vertical: true)
                        }
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }

            if let ackedFootnote = rendered.ackedFootnote {
                Text(ackedFootnote)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextMuted)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }
}
