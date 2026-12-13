// GuildHallMacCore — Full-screen V6 Privacy Notice Gate (R38, CR13, Dev Plan §7.16).
// Covers the entire app before any workspace route whenever `ackedVersion < currentVersion`.
// Has exactly ONE action button ("I have read this" / "我已阅读") — no decline and no close (Q17 / R38).

import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct PrivacyNoticeGateView: View {
    @Bindable public var coordinator: WorkspaceCoordinator
    @State private var showOtherLanguage: Bool = false

    public init(coordinator: WorkspaceCoordinator) {
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var privacyStore: PrivacyStore { coordinator.appStore.privacyStore }

    private var effectiveBodyLocale: GuildLocale {
        showOtherLanguage ? (locale == .en ? .zhHans : .en) : locale
    }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s4) {
            Spacer()

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                HStack(spacing: GuildTokens.Spacing.s3) {
                    GuildIcon.privacy.swiftUIImage
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghBrandPrimary)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("privacy.notice.title", locale: locale))
                            .font(.ghTitleLarge)
                            .foregroundStyle(Color.ghTextPrimary)
                        if let notice = privacyStore.notice {
                            let dateStr = notice.publishedAt > 0
                                ? GuildL10n.formatShortDate(unixMs: notice.publishedAt, locale: locale)
                                : "—"
                            HStack(spacing: GuildTokens.Spacing.s3) {
                                Text(MacL10n.string("privacy.notice.version", locale: locale, args: [String(notice.version), dateStr]))
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)

                                Button {
                                    showOtherLanguage.toggle()
                                } label: {
                                    let toggleKey = effectiveBodyLocale == .en
                                        ? "mac.privacy.otherLanguage.toZh"
                                        : "mac.privacy.otherLanguage.toEn"
                                    Text(MacL10n.string(toggleKey, locale: locale))
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghBrandPrimary)
                                }
                                .buttonStyle(.plain)
                            }
                        }
                    }
                    Spacer()
                }

                if privacyStore.isLoading && privacyStore.notice == nil {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ProgressView().controlSize(.small)
                        Text(MacL10n.string("privacy.notice.loading", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .padding(.vertical, GuildTokens.Spacing.s4)
                } else if privacyStore.errorMessage != nil && privacyStore.notice == nil {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                        Text(MacL10n.string("privacy.notice.loadError", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghStatusCritical)
                        Button(MacL10n.string("common.retry", locale: locale)) {
                            Task {
                                if let rpc = coordinator.appStore.rpcClient {
                                    await privacyStore.loadNotice(rpc: rpc)
                                }
                            }
                        }
                    }
                    .padding(.vertical, GuildTokens.Spacing.s4)
                } else {
                    ScrollView {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                            if let notice = privacyStore.notice {
                                let text = effectiveBodyLocale == .zhHans
                                    ? (notice.textZh.isEmpty ? notice.textEn : notice.textZh)
                                    : (notice.textEn.isEmpty ? notice.textZh : notice.textEn)
                                if !text.isEmpty {
                                    Text(text)
                                        .font(.ghBody)
                                        .foregroundStyle(Color.ghTextPrimary)
                                        .frame(maxWidth: .infinity, alignment: .leading)
                                }
                            }

                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                Text(MacL10n.string("privacy.notice.recorded", locale: locale))
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text("• \(MacL10n.string("privacy.notice.item.activeTime", locale: locale))")
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text("• \(MacL10n.string("privacy.notice.item.prompts", locale: locale, args: ["180"]))")
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text("• \(MacL10n.string("privacy.notice.item.crash", locale: locale))")
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                            }
                            .padding(GuildTokens.Spacing.s4)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                            )

                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                Text(MacL10n.string("privacy.notice.never", locale: locale))
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text(MacL10n.string("privacy.notice.never.list", locale: locale))
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                            }
                            .padding(GuildTokens.Spacing.s4)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                            )

                            let adminName = privacyStore.contactAdminName.isEmpty
                                ? MacL10n.string("role.owner", locale: locale)
                                : privacyStore.contactAdminName
                            Text(MacL10n.string("privacy.notice.contact", locale: locale, args: [adminName]))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }
                    .frame(maxHeight: 340)

                    if privacyStore.errorMessage != nil {
                        GuildStatusBadge(
                            MacL10n.string("privacy.notice.notSaved", locale: locale),
                            tone: .critical,
                            icon: .alertCritical
                        )
                    }

                    // Exactly ONE acknowledgement action — no decline or close button (R38 / Q17).
                    Button {
                        Task {
                            await coordinator.appStore.acknowledgePrivacyAndContinue()
                            await coordinator.flushPendingDeepLinkIfUnlocked()
                        }
                    } label: {
                        HStack {
                            Spacer()
                            Text(privacyStore.isSubmitting
                                ? MacL10n.string("common.loading", locale: locale)
                                : MacL10n.string("privacy.notice.ack", locale: locale))
                                .font(.ghHeadline)
                            Spacer()
                        }
                        .padding(.vertical, GuildTokens.Spacing.s3)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(privacyStore.isSubmitting)
                }
            }
            .guildCardStyle(elevated: true)
            .frame(maxWidth: 620)

            Spacer()
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
    }
}
