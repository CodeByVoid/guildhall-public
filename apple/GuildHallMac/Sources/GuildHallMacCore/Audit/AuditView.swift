// GuildHallMacCore — P20 Admin · Audit log view (WP-145).
// Query, filter, hash-chain verification badge, JSON detail inspector, and export (strictly immutable).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct AuditView: View {
    @Bindable public var viewModel: AuditViewModel
    public let locale: GuildLocale

    public init(viewModel: AuditViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            HStack {
                Text(MacL10n.string("audit.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    viewModel.chainStatusText(locale: locale),
                    tone: viewModel.chainVerified ? .success : .critical,
                    icon: viewModel.chainVerified ? .checkCircle : .alertCritical
                )
                Button(MacL10n.string("mac.audit.export", locale: locale)) {
                    Task { _ = await viewModel.export() }
                }
                .disabled(viewModel.isExporting)
            }

            if let export = viewModel.lastExport {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.checkCircle.swiftUIImage
                        .foregroundStyle(Color.ghStatusSuccess)
                    Text(MacL10n.string("mac.audit.exportedSummary", locale: locale, args: [export.name, String(export.sizeBytes)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    Text(String(export.sha256.prefix(16)))
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusSuccessTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }

            // Filter bar
            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(MacL10n.string("audit.filter.actor", locale: locale), text: $viewModel.actorFilter)
                    .textFieldStyle(.roundedBorder)
                    .frame(maxWidth: 180)
                TextField(MacL10n.string("audit.filter.action", locale: locale), text: $viewModel.actionFilter)
                    .textFieldStyle(.roundedBorder)
                    .frame(maxWidth: 220)
                TextField(MacL10n.string("mac.audit.filter.target", locale: locale), text: $viewModel.targetFilter)
                    .textFieldStyle(.roundedBorder)
                    .frame(maxWidth: 180)
                if viewModel.isSuperAdmin {
                    Toggle(MacL10n.string("mac.audit.filter.security", locale: locale), isOn: $viewModel.includeSecurityEvents)
                }
                Button(MacL10n.string("common.search", locale: locale)) {
                    Task { await viewModel.query() }
                }
                .disabled(viewModel.isLoading)
            }
            .guildCardStyle()

            if let err = viewModel.errorMessage {
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [MacL10n.string("audit.title", locale: locale), err]),
                    details: err,
                    locale: locale,
                    onRetry: { Task { await viewModel.query() } }
                )
            } else if viewModel.isLoading && viewModel.records.isEmpty {
                AdminTabLoadingSkeletonView(locale: locale)
            } else if viewModel.records.isEmpty {
                GuildEmptyStateView(
                    icon: .lock,
                    title: MacL10n.string("audit.empty", locale: locale),
                    detail: MacL10n.string("mac.audit.immutableNote", locale: locale)
                )
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        ForEach(viewModel.records) { rec in
                            Button {
                                viewModel.selectedRecord = rec
                            } label: {
                                HStack(spacing: GuildTokens.Spacing.s3) {
                                    Text("#\(rec.seq)")
                                        .font(.ghMonoSmall)
                                        .foregroundStyle(Color.ghTextMuted)
                                        .frame(width: 56, alignment: .leading)
                                    Text(GuildL10n.formatShortDate(unixMs: rec.atMs, locale: locale))
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                        .frame(width: 72, alignment: .leading)
                                    GuildStatusBadge(rec.action, tone: rec.action.hasPrefix("security.") ? .warning : .info)
                                    Text(rec.actor)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    Text(rec.target)
                                        .font(.ghMonoSmall)
                                        .foregroundStyle(Color.ghTextSecondary)
                                        .lineLimit(1)
                                    Spacer()
                                    Text(rec.clientKind)
                                        .font(.ghMicro)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                                .padding(GuildTokens.Spacing.s3)
                                .background(Color.ghSurfacePrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                .overlay(
                                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                        .strokeBorder(Color.ghBorderSubtle, lineWidth: 1)
                                )
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.query()
        }
        .sheet(item: $viewModel.selectedRecord) { rec in
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack {
                    Text("#\(rec.seq) · \(rec.action)")
                        .font(.ghTitle)
                    Spacer()
                    Button(MacL10n.string("common.close", locale: locale)) {
                        viewModel.selectedRecord = nil
                    }
                }
                Text("\(rec.actor) → \(rec.target) · \(rec.clientKind) (\(rec.deviceID))")
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                if !rec.hashHex.isEmpty {
                    Text("SHA-256: \(rec.hashHex)")
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextMuted)
                }
                ScrollView {
                    Text(rec.detailsJSON)
                        .font(.ghMonoSmall)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(GuildTokens.Spacing.s3)
                }
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }
            .padding(GuildTokens.Spacing.s6)
            .frame(minWidth: 520, minHeight: 340)
        }
    }
}
