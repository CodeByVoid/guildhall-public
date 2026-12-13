// GuildHallMacCore — P29 Backlog Item Detail View:
// Full field editor with `expected_version` optimistic locking, Feishu sync banner & review action,
// side-by-side Conflict Resolution Sheet, structured Base fields, linked threads/PRs, and edit/sync history.
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan Part 7.7, Part 7.9, C25.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct BacklogItemView: View {
    @Bindable public var viewModel: BacklogItemViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    private static let priorityOptions: [(id: String, key: String)] = [
        ("P0", "mac.backlog.priority.p0"),
        ("P1", "mac.backlog.priority.p1"),
        ("P2", "mac.backlog.priority.p2"),
        ("P3", "mac.backlog.priority.p3"),
    ]

    public init(
        viewModel: BacklogItemViewModel,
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
                if let item = viewModel.item {
                    headerSection(item: item)
                    bannersSection(item: item)

                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                        editorColumn(item: item)
                            .frame(maxWidth: .infinity, alignment: .leading)

                        sidebarColumn(item: item)
                            .frame(minWidth: 280, idealWidth: 320, maxWidth: 360, alignment: .leading)
                    }
                } else if viewModel.isLoading {
                    ProgressView()
                        .frame(maxWidth: .infinity, minHeight: 280)
                } else {
                    GuildEmptyStateView(
                        icon: .board,
                        title: MacL10n.string("mac.backlog.notFound", locale: locale),
                        detail: viewModel.errorMessage ?? MacL10n.string("mac.backlog.notFoundDetail", locale: locale)
                    )
                }
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task(id: viewModel.itemID) {
            await viewModel.load()
        }
        .sheet(item: $viewModel.activeConflictSession) { session in
            SyncConflictModalView(
                session: session,
                locale: locale,
                resolvingField: viewModel.resolvingField,
                errorMessage: viewModel.errorMessage,
                onResolve: { field, mode in
                    Task { await viewModel.resolveConflictField(field: field, choice: mode) }
                },
                onClose: {
                    viewModel.dismissConflictModal()
                }
            )
        }
    }

    // MARK: - Header & Banners

    private func headerSection(item: BacklogItemRecord) -> some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.board.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(item.key.isEmpty ? item.id : item.key)
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(item.title.isEmpty ? MacL10n.string("page.p29.title", locale: locale) : item.title)
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)
                }

                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(
                        MacL10n.string("mac.board.versionChip", locale: locale, args: [String(item.version)]),
                        tone: .neutral
                    )
                    if let badge = viewModel.syncBadge(locale: locale) {
                        GuildStatusBadge(badge.label, tone: badge.tone, icon: badge.icon)
                    }
                }
            }

            Spacer()

            HStack(spacing: GuildTokens.Spacing.s2) {
                if !item.projectID.isEmpty {
                    Button {
                        onNavigate(.projectBoard(projectID: item.projectID))
                    } label: {
                        Text(MacL10n.string("mac.backlog.backToBoard", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghSurfacePrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            .overlay(
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                            )
                    }
                    .buttonStyle(.plain)

                    Button {
                        onNavigate(.newThread(projectID: item.projectID))
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            GuildIcon.thread.swiftUIImage
                                .font(.ghCaption)
                            Text(MacL10n.string("backlog.createThread", locale: locale))
                                .font(.ghLabel)
                        }
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
    }

    @ViewBuilder
    private func bannersSection(item: BacklogItemRecord) -> some View {
        if let savedVer = viewModel.savedVersionBanner {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.checkCircle.swiftUIImage
                    .foregroundStyle(Color.ghStatusSuccess)
                Text(MacL10n.string("mac.backlog.savedBanner", locale: locale, args: [String(savedVer)]))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghStatusSuccess)
                Spacer()
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghStatusSuccessTint)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                    .strokeBorder(Color.ghStatusSuccessBorder, lineWidth: 1)
            )
        }

        if viewModel.hasSyncConflict {
            HStack(spacing: GuildTokens.Spacing.s3) {
                GuildIcon.alertCritical.swiftUIImage
                    .foregroundStyle(Color.ghStatusCritical)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.conflict.title.feishu", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(MacL10n.string("mac.conflict.subtitle.feishu", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Button(MacL10n.string("mac.board.resolveConflict", locale: locale)) {
                    viewModel.openFeishuConflictModal()
                }
                .buttonStyle(.borderedProminent)
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghStatusCriticalTint)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                    .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
            )
        } else if viewModel.hasFeishuRemoteChange {
            HStack(spacing: GuildTokens.Spacing.s3) {
                GuildIcon.alertWarning.swiftUIImage
                    .foregroundStyle(Color.ghStatusWarning)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.board.sync.changedInFeishu", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghStatusWarning)
                    if !viewModel.feishuChangedFields.isEmpty {
                        Text(MacL10n.string(
                            "mac.board.feishuReviewSheet.changedFields",
                            locale: locale,
                            args: [viewModel.feishuChangedFields.joined(separator: ", ")]
                        ))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    }
                }
                Spacer()
                Button(MacL10n.string("mac.board.markReviewed", locale: locale)) {
                    Task { await viewModel.markFeishuChangeReviewed() }
                }
                .buttonStyle(.borderedProminent)
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghStatusWarningTint)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                    .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
            )
        }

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
    }

    // MARK: - Main Editor Column

    private func editorColumn(item: BacklogItemRecord) -> some View {
        _ = item
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                labeledField(MacL10n.string("mac.backlog.field.title", locale: locale)) {
                    TextField("", text: $viewModel.titleDraft)
                        .textFieldStyle(.roundedBorder)
                        .font(.ghBody)
                }

                HStack(spacing: GuildTokens.Spacing.s3) {
                    labeledField(MacL10n.string("mac.backlog.field.column", locale: locale)) {
                        Picker("", selection: $viewModel.columnDraft) {
                            ForEach(BoardColumnCatalog.defaultColumns, id: \.self) { col in
                                Text(BoardColumnCatalog.label(for: col, locale: locale)).tag(col)
                            }
                        }
                        .labelsHidden()
                    }

                    labeledField(MacL10n.string("mac.backlog.field.priority", locale: locale)) {
                        Picker("", selection: $viewModel.priorityDraft) {
                            ForEach(Self.priorityOptions, id: \.id) { opt in
                                Text(MacL10n.string(opt.key, locale: locale)).tag(opt.id)
                            }
                        }
                        .labelsHidden()
                    }

                    labeledField(MacL10n.string("mac.backlog.field.assignee", locale: locale)) {
                        TextField("", text: $viewModel.assigneeDraft)
                            .textFieldStyle(.roundedBorder)
                            .font(.ghBodyCompact)
                    }
                }

                labeledField(MacL10n.string("mac.backlog.field.description", locale: locale)) {
                    TextEditor(text: $viewModel.descriptionDraft)
                        .font(.ghBodyCompact)
                        .frame(minHeight: 110)
                        .padding(GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                        )
                }

                HStack {
                    Spacer()
                    Button {
                        Task { await viewModel.saveChanges() }
                    } label: {
                        Text(MacL10n.string(viewModel.isSaving ? "mac.backlog.saving" : "mac.backlog.save", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s4)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(viewModel.isSaving)
                }
            }
            .guildCardStyle()

            // Structured Base fields card
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.backlog.structuredFields.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                if viewModel.customFields.isEmpty {
                    Text(MacL10n.string("mac.backlog.structuredFields.empty", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    ForEach($viewModel.customFields) { $field in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(field.key)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextSecondary)
                                .frame(width: 140, alignment: .leading)
                            TextField("", text: $field.value)
                                .textFieldStyle(.roundedBorder)
                                .font(.ghBodyCompact)
                            Button {
                                viewModel.removeCustomField(key: field.key)
                            } label: {
                                GuildIcon.killSwitch.swiftUIImage
                                    .foregroundStyle(Color.ghTextMuted)
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }

                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(
                        MacL10n.string("mac.backlog.structuredFields.addKey", locale: locale),
                        text: $viewModel.newFieldKey
                    )
                    .textFieldStyle(.roundedBorder)
                    .frame(width: 140)

                    TextField(
                        MacL10n.string("mac.backlog.structuredFields.addValue", locale: locale),
                        text: $viewModel.newFieldValue
                    )
                    .textFieldStyle(.roundedBorder)

                    Button(MacL10n.string("mac.backlog.structuredFields.add", locale: locale)) {
                        viewModel.addCustomField()
                    }
                    .disabled(viewModel.newFieldKey.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }
            }
            .guildCardStyle()
        }
    }

    // MARK: - Right Sidebar (Feishu sync, Linked Threads/PRs, History)

    private func sidebarColumn(item: BacklogItemRecord) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            // Feishu Base sync info
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.backlog.feishuSync.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                if let badge = viewModel.syncBadge(locale: locale) {
                    GuildStatusBadge(badge.label, tone: badge.tone, icon: badge.icon)
                }

                if item.feishuRecordID.isEmpty {
                    Text(MacL10n.string("mac.backlog.feishuSync.unlinked", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    HStack {
                        Text(MacL10n.string("mac.backlog.feishuSync.recordID", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        Spacer()
                        Text(item.feishuRecordID)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    if let url = viewModel.feishuRecordURL {
                        Link(MacL10n.string("mac.backlog.feishuSync.openRecord", locale: locale), destination: url)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()

            // Linked Threads & PRs
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.backlog.linked.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                if viewModel.linkedReferences.isEmpty {
                    Text(MacL10n.string("mac.backlog.linked.empty", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    ForEach(viewModel.linkedReferences) { ref in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge(
                                MacL10n.string(
                                    ref.kind == .thread ? "mac.backlog.linked.threadBadge" : "mac.backlog.linked.prBadge",
                                    locale: locale
                                ),
                                tone: ref.kind == .thread ? .info : .ai
                            )
                            if ref.kind == .thread {
                                Button(ref.title) {
                                    onNavigate(.thread(threadID: ref.targetID, scrollToSeq: nil))
                                }
                                .buttonStyle(.plain)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghBrandPrimary)
                                .lineLimit(1)
                            } else if let url = ref.externalURL {
                                Link(ref.title, destination: url)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghBrandPrimary)
                                    .lineLimit(1)
                            } else {
                                Text(ref.title)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .lineLimit(1)
                            }
                            Spacer()
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()

            // Edit & Sync History Timeline
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.backlog.history.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                if viewModel.historyEntries.isEmpty {
                    Text(MacL10n.string("mac.backlog.history.empty", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    ForEach(viewModel.historyEntries) { entry in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            HStack {
                                Text(entry.actor)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                                if entry.timestampMs > 0 {
                                    Text(GuildL10n.formatClockTime(unixMs: entry.timestampMs, locale: locale))
                                        .font(.ghMicro)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                            }
                            Text(entry.summary)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        .padding(.vertical, GuildTokens.Spacing.s1)
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()
        }
    }

    private func labeledField<Content: View>(_ label: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(label)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)
            content()
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}
