// GuildHallMacCore — Side-by-side Conflict Resolution Sheet (P22 Project board & P29 Backlog item).
// Displays Local version vs Remote / Server version (plus Base ancestor) per conflicting field,
// supporting Keep Local, Keep Remote, and Custom Merge via `ResolveSyncConflict`.
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan Part 7.7, Part 7.9.

import GuildKitDesign
import GuildKitL10n
import SwiftUI

public struct SyncConflictModalView: View {
    public let session: ConflictSession
    public let locale: GuildLocale
    public let resolvingField: String?
    public let errorMessage: String?
    public let onResolve: (String, ConflictResolutionMode) -> Void
    public let onClose: () -> Void

    @State private var customDrafts: [String: String] = [:]
    @State private var expandedCustomField: String?

    public init(
        session: ConflictSession,
        locale: GuildLocale,
        resolvingField: String?,
        errorMessage: String? = nil,
        onResolve: @escaping (String, ConflictResolutionMode) -> Void,
        onClose: @escaping () -> Void
    ) {
        self.session = session
        self.locale = locale
        self.resolvingField = resolvingField
        self.errorMessage = errorMessage
        self.onResolve = onResolve
        self.onClose = onClose
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerSection

            if let errorMessage, !errorMessage.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(errorMessage)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghStatusCritical)
                }
                .padding(GuildTokens.Spacing.s3)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                        .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
                )
            }

            ScrollView {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    ForEach(session.fields) { entry in
                        conflictFieldCard(entry)
                    }
                }
            }
            .frame(minHeight: 240, maxHeight: 460)

            Divider()

            HStack {
                let remaining = session.unresolvedFields.count
                if remaining > 0 {
                    Text(MacL10n.string("mac.conflict.remainingCount", locale: locale, args: [String(remaining)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    GuildStatusBadge(MacL10n.string("mac.conflict.resolved", locale: locale), tone: .success, icon: .checkCircle)
                }
                Spacer()
                Button(MacL10n.string(remaining == 0 ? "mac.conflict.done" : "common.close", locale: locale)) {
                    onClose()
                }
                .buttonStyle(.borderedProminent)
            }
        }
        .padding(GuildTokens.Spacing.s5)
        .frame(minWidth: 660, idealWidth: 740, maxWidth: 840)
        .background(Color.ghSurfaceElevated)
        .onAppear {
            seedCustomDrafts()
        }
        .onChange(of: session.id) { _, _ in
            seedCustomDrafts()
        }
    }

    private var headerSection: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.alertWarning.swiftUIImage
                .font(.ghTitle)
                .foregroundStyle(session.isVersionConflict ? Color.ghStatusWarning : Color.ghStatusCritical)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string(
                        session.isVersionConflict ? "mac.conflict.title.version" : "mac.conflict.title.feishu",
                        locale: locale
                    ))
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghTextPrimary)

                    GuildStatusBadge(session.itemKey, tone: .neutral, icon: .board)
                }

                Text(session.itemTitle)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)

                switch session.source {
                case .versionConflict(let localVer, let serverVer):
                    Text(MacL10n.string(
                        "mac.conflict.subtitle.version",
                        locale: locale,
                        args: ["v\(serverVer)", "v\(localVer)"]
                    ))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                case .feishuSyncConflict:
                    Text(MacL10n.string("mac.conflict.subtitle.feishu", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            Spacer()
        }
    }

    private func conflictFieldCard(_ entry: FieldConflictEntry) -> some View {
        let isBusy = resolvingField == entry.field
        let isCustomOpen = expandedCustomField == entry.field
        let draftBinding = Binding<String>(
            get: { customDrafts[entry.field] ?? entry.localValue },
            set: { customDrafts[entry.field] = $0 }
        )

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(entry.field)
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                Spacer()

                if entry.isResolved {
                    GuildStatusBadge(MacL10n.string("mac.conflict.resolved", locale: locale), tone: .success, icon: .checkCircle)
                } else {
                    GuildStatusBadge(MacL10n.string("mac.board.sync.conflict", locale: locale), tone: .critical, icon: .alertCritical)
                }
            }

            if !entry.baseValue.isEmpty {
                Text(MacL10n.string("mac.conflict.baseHeading", locale: locale, args: [entry.baseValue]))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            // Side-by-side comparison columns: Local version vs Remote / Server version.
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                versionColumn(
                    heading: MacL10n.string("mac.conflict.localHeading", locale: locale),
                    value: entry.localValue,
                    tone: .info,
                    actionTitle: MacL10n.string("mac.conflict.keepLocal", locale: locale),
                    disabled: isBusy || entry.isResolved
                ) {
                    onResolve(entry.field, .keepLocal)
                }

                versionColumn(
                    heading: MacL10n.string("mac.conflict.remoteHeading", locale: locale),
                    value: entry.remoteValue,
                    tone: .warning,
                    actionTitle: MacL10n.string("mac.conflict.keepRemote", locale: locale),
                    disabled: isBusy || entry.isResolved
                ) {
                    onResolve(entry.field, .keepRemote)
                }
            }

            if !entry.isResolved {
                if isCustomOpen {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        TextField(
                            MacL10n.string("mac.conflict.customPlaceholder", locale: locale),
                            text: draftBinding
                        )
                        .textFieldStyle(.roundedBorder)
                        .font(.ghBodyCompact)

                        Button(MacL10n.string("mac.conflict.applyCustom", locale: locale)) {
                            let val = customDrafts[entry.field] ?? entry.localValue
                            onResolve(entry.field, .custom(val))
                            expandedCustomField = nil
                        }
                        .disabled(isBusy)
                        .buttonStyle(.borderedProminent)
                    }
                } else {
                    Button {
                        if customDrafts[entry.field] == nil {
                            customDrafts[entry.field] = entry.localValue
                        }
                        expandedCustomField = entry.field
                    } label: {
                        Text(MacL10n.string("mac.conflict.customMerge", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    .buttonStyle(.plain)
                    .disabled(isBusy)
                }
            }
        }
        .guildCardStyle()
    }

    private func versionColumn(
        heading: String,
        value: String,
        tone: GuildBadgeTone,
        actionTitle: String,
        disabled: Bool,
        action: @escaping () -> Void
    ) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            GuildStatusBadge(heading, tone: tone)

            Text(value.isEmpty ? MacL10n.string("mac.conflict.emptyValue", locale: locale) : value)
                .font(.ghBodyCompact)
                .foregroundStyle(value.isEmpty ? Color.ghTextMuted : Color.ghTextPrimary)
                .frame(maxWidth: .infinity, minHeight: 40, alignment: .topLeading)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

            Button(actionTitle, action: action)
                .disabled(disabled)
                .buttonStyle(.bordered)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                .strokeBorder(tone.border, lineWidth: 1)
        )
    }

    private func seedCustomDrafts() {
        var drafts: [String: String] = [:]
        for entry in session.fields {
            drafts[entry.field] = entry.localValue
        }
        customDrafts = drafts
        expandedCustomField = nil
    }
}
