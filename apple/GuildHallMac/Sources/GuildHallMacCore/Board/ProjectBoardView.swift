// GuildHallMacCore — P22 Project Board View (Kanban columns, drag-and-drop & keyboard card moves
// with optimistic `expected_version`, Feishu sync state badges including amber
// "Changed in Feishu, review", one-click Feishu review sheet, and side-by-side Conflict Resolution).
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan Part 7.7, Part 7.9, C25.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ProjectBoardView: View {
    @Bindable public var viewModel: ProjectBoardViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    @State private var targetedDropColumn: String?

    public init(
        viewModel: ProjectBoardViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerSection
            toolbarSection

            if let errorMessage = viewModel.errorMessage, !errorMessage.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(errorMessage)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghStatusCritical)
                    Spacer()
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                        .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
                )
            }

            if viewModel.isLoading && viewModel.effectiveItems.isEmpty {
                ProgressView()
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            } else {
                ScrollView(.horizontal) {
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                        ForEach(viewModel.columns, id: \.self) { column in
                            boardColumnView(column: column)
                        }
                    }
                    .padding(.bottom, GuildTokens.Spacing.s4)
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .task(id: viewModel.projectID) {
            await viewModel.load()
        }
        .onKeyPress(.leftArrow) {
            guard viewModel.selectedItemID != nil else { return .ignored }
            Task { await viewModel.moveSelectedCardLeft() }
            return .handled
        }
        .onKeyPress(.rightArrow) {
            guard viewModel.selectedItemID != nil else { return .ignored }
            Task { await viewModel.moveSelectedCardRight() }
            return .handled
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
        .sheet(item: $viewModel.reviewingFeishuItem) { item in
            feishuReviewSheet(item: item)
        }
    }

    // MARK: - Header & Toolbar

    private var headerSection: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.board.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("page.p22.title", locale: locale))
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)
                    GuildStatusBadge(viewModel.projectName, tone: .info, icon: .projects)
                }
                Text(MacL10n.string("mac.board.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button {
                    onNavigate(.projectOverview(projectID: viewModel.projectID))
                } label: {
                    Text(MacL10n.string("mac.projects.openOverview", locale: locale))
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
                    Task { await viewModel.load() }
                } label: {
                    Text(MacL10n.string("mac.inbox.refresh", locale: locale))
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
            }
        }
    }

    private var toolbarSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s3) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.search.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    TextField(
                        MacL10n.string("mac.board.searchPlaceholder", locale: locale),
                        text: $viewModel.searchQuery
                    )
                    .textFieldStyle(.plain)
                    .font(.ghBodyCompact)
                }
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghSurfacePrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )

                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(BoardFilterMode.allCases) { mode in
                        let selected = viewModel.filterMode == mode
                        let badgeCount: Int? = switch mode {
                        case .all: nil
                        case .feishuChanged: viewModel.feishuChangedCount > 0 ? viewModel.feishuChangedCount : nil
                        case .conflicts: viewModel.conflictCount > 0 ? viewModel.conflictCount : nil
                        }
                        Button {
                            viewModel.filterMode = mode
                        } label: {
                            HStack(spacing: GuildTokens.Spacing.s1) {
                                Text(MacL10n.string(mode.titleKey, locale: locale))
                                    .font(.ghLabel)
                                if let badgeCount {
                                    Text(String(badgeCount))
                                        .font(.ghMicro)
                                }
                            }
                            .foregroundStyle(selected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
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

            // Quick add card bar
            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.board.newCardPlaceholder", locale: locale),
                    text: $viewModel.newCardTitle
                )
                .textFieldStyle(.roundedBorder)
                .font(.ghBodyCompact)
                .onSubmit {
                    Task { await viewModel.createCard() }
                }

                Picker("", selection: $viewModel.newCardColumn) {
                    ForEach(viewModel.columns, id: \.self) { col in
                        Text(BoardColumnCatalog.label(for: col, locale: locale)).tag(col)
                    }
                }
                .frame(width: 150)

                Button {
                    Task { await viewModel.createCard() }
                } label: {
                    Text(MacL10n.string("mac.board.addCard", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .disabled(viewModel.newCardTitle.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || viewModel.isCreating)
            }
        }
    }

    // MARK: - Kanban Column & Card

    private func boardColumnView(column: String) -> some View {
        let columnItems = viewModel.items(in: column)
        let isDropTargeted = targetedDropColumn == column

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(BoardColumnCatalog.label(for: column, locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    MacL10n.string("mac.board.columnCount", locale: locale, args: [String(columnItems.count)]),
                    tone: .neutral
                )
            }

            ScrollView {
                LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    if columnItems.isEmpty {
                        Text(MacL10n.string("mac.board.emptyColumn", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextMuted)
                            .frame(maxWidth: .infinity, minHeight: 80)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    } else {
                        ForEach(columnItems) { item in
                            boardCardView(item: item, column: column)
                                .draggable(item.id)
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .frame(width: 300, alignment: .topLeading)
        .frame(minHeight: 420, maxHeight: .infinity, alignment: .topLeading)
        .background(isDropTargeted ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(isDropTargeted ? Color.ghBrandPrimary : Color.ghBorderDefault, lineWidth: 1)
        )
        .dropDestination(for: String.self) { droppedIDs, _ in
            guard let itemID = droppedIDs.first else { return false }
            Task { await viewModel.moveCard(itemID: itemID, toColumn: column) }
            return true
        } isTargeted: { targeted in
            targetedDropColumn = targeted ? column : (targetedDropColumn == column ? nil : targetedDropColumn)
        }
    }

    private func boardCardView(item: BacklogItemRecord, column: String) -> some View {
        let parsed = BacklogFieldsCodec.parse(item)
        let badge = viewModel.syncBadge(for: item, locale: locale)
        let isSelected = viewModel.selectedItemID == item.id
        let colIndex = viewModel.columns.firstIndex(of: column) ?? 0
        let canMoveLeft = colIndex > 0
        let canMoveRight = colIndex + 1 < viewModel.columns.count

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(item.key.isEmpty ? item.id : item.key)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)

                GuildStatusBadge(
                    MacL10n.string("mac.board.versionChip", locale: locale, args: [String(item.card?.version ?? item.version)]),
                    tone: .neutral
                )

                Spacer()

                if !parsed.priority.isEmpty {
                    GuildStatusBadge(parsed.priority, tone: priorityTone(parsed.priority))
                }
            }

            Text(item.title.isEmpty ? item.id : item.title)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
                .lineLimit(3)

            if !parsed.assignee.isEmpty {
                Text(parsed.assignee)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            // Sync state badge (Synced / Pending / Amber "Changed in Feishu, review" / Red Conflict)
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(badge.label, tone: badge.tone, icon: badge.icon)
                Spacer()
            }

            // Contextual Feishu review / Conflict resolution CTA
            if badge.kind == .changedInFeishu {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Button(MacL10n.string("mac.board.reviewFeishu", locale: locale)) {
                        viewModel.openFeishuReview(for: item)
                    }
                    .font(.ghCaption)
                    .buttonStyle(.bordered)

                    Button(MacL10n.string("mac.board.markReviewed", locale: locale)) {
                        Task { await viewModel.markFeishuChangeReviewed(itemID: item.id) }
                    }
                    .font(.ghCaption)
                    .buttonStyle(.borderedProminent)
                }
            } else if badge.kind == .conflict {
                Button(MacL10n.string("mac.board.resolveConflict", locale: locale)) {
                    viewModel.openConflictModal(for: item)
                }
                .font(.ghCaption)
                .buttonStyle(.borderedProminent)
            }

            Divider()

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button {
                    guard canMoveLeft else { return }
                    let target = viewModel.columns[colIndex - 1]
                    Task { await viewModel.moveCard(itemID: item.id, toColumn: target) }
                } label: {
                    Text("←")
                        .font(.ghCaption)
                }
                .buttonStyle(.bordered)
                .disabled(!canMoveLeft || viewModel.movingItemID == item.id)
                .help(MacL10n.string("mac.board.moveLeft", locale: locale))

                Button {
                    guard canMoveRight else { return }
                    let target = viewModel.columns[colIndex + 1]
                    Task { await viewModel.moveCard(itemID: item.id, toColumn: target) }
                } label: {
                    Text("→")
                        .font(.ghCaption)
                }
                .buttonStyle(.bordered)
                .disabled(!canMoveRight || viewModel.movingItemID == item.id)
                .help(MacL10n.string("mac.board.moveRight", locale: locale))

                Spacer()

                Button {
                    onNavigate(.backlogItem(itemID: item.id))
                } label: {
                    Text(MacL10n.string("mac.board.openDetail", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(
                    isSelected ? Color.ghBrandPrimary : cardBorderColor(badgeKind: badge.kind),
                    lineWidth: isSelected ? 2 : 1
                )
        )
        .contentShape(Rectangle())
        .onTapGesture {
            viewModel.selectedItemID = item.id
        }
    }

    private func feishuReviewSheet(item: BacklogItemRecord) -> some View {
        let parsed = BacklogFieldsCodec.parse(item)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.alertWarning.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghStatusWarning)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.board.feishuReviewSheet.title", locale: locale))
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                    GuildStatusBadge(
                        MacL10n.string("mac.board.sync.changedInFeishu", locale: locale),
                        tone: .warning,
                        icon: .alertWarning
                    )
                }
            }

            Text(MacL10n.string("mac.board.feishuReviewSheet.body", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            if !parsed.feishuChangedFields.isEmpty {
                Text(MacL10n.string(
                    "mac.board.feishuReviewSheet.changedFields",
                    locale: locale,
                    args: [parsed.feishuChangedFields.joined(separator: ", ")]
                ))
                .font(.ghLabel)
                .foregroundStyle(Color.ghStatusWarning)
            }

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text("\(item.key.isEmpty ? item.id : item.key) · \(item.title)")
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                if !parsed.priority.isEmpty {
                    Text("\(MacL10n.string("mac.backlog.field.priority", locale: locale)): \(parsed.priority)")
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                if !parsed.assignee.isEmpty {
                    Text("\(MacL10n.string("mac.backlog.field.assignee", locale: locale)): \(parsed.assignee)")
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                if !parsed.description.isEmpty {
                    Text(parsed.description)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()

            HStack {
                Button(MacL10n.string("mac.board.openDetail", locale: locale)) {
                    let targetID = item.id
                    viewModel.reviewingFeishuItem = nil
                    onNavigate(.backlogItem(itemID: targetID))
                }
                Spacer()
                Button(MacL10n.string("common.close", locale: locale)) {
                    viewModel.reviewingFeishuItem = nil
                }
                Button(MacL10n.string("mac.board.markReviewed", locale: locale)) {
                    Task { await viewModel.markFeishuChangeReviewed(itemID: item.id) }
                }
                .buttonStyle(.borderedProminent)
            }
        }
        .padding(GuildTokens.Spacing.s5)
        .frame(minWidth: 480, idealWidth: 540)
        .background(Color.ghSurfaceElevated)
    }

    private func cardBorderColor(badgeKind: BacklogSyncBadgeKind) -> Color {
        switch badgeKind {
        case .conflict: return Color.ghStatusCriticalBorder
        case .changedInFeishu: return Color.ghStatusWarningBorder
        default: return Color.ghBorderDefault
        }
    }

    private func priorityTone(_ priority: String) -> GuildBadgeTone {
        switch priority.uppercased() {
        case "P0": return .critical
        case "P1": return .warning
        case "P2": return .info
        default: return .neutral
        }
    }
}
