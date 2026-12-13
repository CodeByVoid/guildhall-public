// GuildHallMacCore — P26 Stage Archive ViewModel & SwiftUI view (WP-305).
// Features: List archived & open project stages, "Close stage" producing SHA-256 verified snapshot,
// Git archive remote push/lag status (or "No archive remote configured"), Feishu Doc export trigger,
// and P6 release notes draft editor + explicit human publish confirmation.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation
import SwiftUI

@Observable
@MainActor
public final class StageArchiveViewModel {
    public let appStore: AppStore
    private let service: any ArchiveServiceClient

    public private(set) var loadState: AdminTabLoadState = .idle
    public var selectedProjectID: String
    public var stages: [StageItem] = []
    public var selectedStageName: String?
    public var remoteStatus: ArchiveRemoteReplicationStatus = ArchiveRemoteReplicationStatus(state: .noRemote)

    // Close stage confirmation
    public var stagePendingClose: StageItem?

    // P6 Release notes draft editor & human publish confirmation
    public var releaseNotesVersionInput: String = "v1.0.0"
    public var releaseNotesDraft: ReleaseNotesDraftItem?
    public var isPublishReleaseNotesConfirmPresented: Bool = false

    // Feishu export result
    public var lastFeishuExport: FeishuDocExportResult?

    public private(set) var isMutating: Bool = false
    public var actionError: String?
    public var actionNotice: String?

    public init(
        appStore: AppStore,
        projectID: String? = nil,
        service: (any ArchiveServiceClient)? = nil
    ) {
        self.appStore = appStore
        self.selectedProjectID = projectID ?? appStore.projectStore.selectedProjectID ?? appStore.projectStore.projects.first?.id ?? "prj_core"
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCArchiveServiceClient(rpc: rpc)
        } else {
            self.service = FakeArchiveServiceClient(actorName: appStore.currentMember?.name ?? "Lin")
        }
    }

    public var selectedStage: StageItem? {
        if let name = selectedStageName, let found = stages.first(where: { $0.stage == name }) {
            return found
        }
        return stages.first
    }

    public func remoteStatusLabel(locale: GuildLocale) -> String {
        switch remoteStatus.state {
        case .noRemote:
            return MacL10n.string("mac.archive.remote.none", locale: locale)
        case .pushed:
            return MacL10n.string("mac.archive.remote.pushed", locale: locale)
        case .lagging:
            return MacL10n.string("mac.archive.remote.lag", locale: locale, args: [String(remoteStatus.lagSeconds ?? 0)])
        case .localOnly:
            return MacL10n.string("mac.archive.remote.localOnly", locale: locale)
        }
    }

    public func load(locale: GuildLocale = .en) async {
        loadState = .loading(showSkeleton: true)
        do {
            let result = try await service.listStages(projectID: selectedProjectID)
            self.stages = result.stages
            self.remoteStatus = result.remoteStatus
            if selectedStageName == nil || !stages.contains(where: { $0.stage == selectedStageName }) {
                self.selectedStageName = stages.first?.stage
            }
            loadState = .loaded
        } catch {
            loadState = .error(
                section: MacL10n.string("page.p26.title", locale: locale),
                reason: error.localizedDescription,
                details: String(describing: error)
            )
        }
    }

    @discardableResult
    public func closeStage(_ stageName: String, locale: GuildLocale = .en) async -> StageSnapshotItem? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (updated, snapshot) = try await service.closeStage(projectID: selectedProjectID, stage: stageName)
            if let idx = stages.firstIndex(where: { $0.stage == updated.stage }) {
                stages[idx] = updated
            } else {
                stages.append(updated)
            }
            let refreshed = try? await service.listStages(projectID: selectedProjectID)
            if let refreshed {
                self.remoteStatus = refreshed.remoteStatus
            }
            stagePendingClose = nil
            selectedStageName = updated.stage
            actionNotice = "\(MacL10n.string("mac.archive.snapshot.verified", locale: locale)) · \(snapshot.tarSHA256.prefix(12))"
            return snapshot
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func reopenStage(_ stageName: String, reason: String) async -> StageItem? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.reopenStage(projectID: selectedProjectID, stage: stageName, reason: reason)
            if let idx = stages.firstIndex(where: { $0.stage == updated.stage }) {
                stages[idx] = updated
            }
            return updated
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func waiveDocument(documentID: String, reason: String) async -> StageDocumentItem? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updatedDoc = try await service.waiveDocument(documentID: documentID, reason: reason)
            for sIdx in stages.indices {
                if let dIdx = stages[sIdx].documents.firstIndex(where: { $0.id == updatedDoc.id }) {
                    stages[sIdx].documents[dIdx] = updatedDoc
                }
            }
            return updatedDoc
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func exportStageToFeishuDoc(_ stageName: String, locale: GuildLocale = .en) async -> FeishuDocExportResult? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let result = try await service.exportToFeishuDoc(projectID: selectedProjectID, stage: stageName)
            self.lastFeishuExport = result
            self.actionNotice = MacL10n.string("mac.archive.feishu.queued", locale: locale, args: [result.sideEffectID])
            return result
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func generateReleaseNotesDraft(stage: String) async -> ReleaseNotesDraftItem? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let draft = try await service.generateReleaseNotesDraft(
                projectID: selectedProjectID,
                stage: stage,
                versionLabel: releaseNotesVersionInput.isEmpty ? "v1.0.0" : releaseNotesVersionInput
            )
            self.releaseNotesDraft = draft
            return draft
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func confirmPublishReleaseNotes(locale: GuildLocale = .en) async -> ReleaseNotesDraftItem? {
        guard let draft = releaseNotesDraft else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (published, doc) = try await service.publishReleaseNotes(projectID: draft.projectID, stage: draft.stage, draft: draft)
            self.releaseNotesDraft = published
            if let sIdx = stages.firstIndex(where: { $0.stage == draft.stage }) {
                if let dIdx = stages[sIdx].documents.firstIndex(where: { $0.name == doc.name }) {
                    stages[sIdx].documents[dIdx] = doc
                } else {
                    stages[sIdx].documents.append(doc)
                }
            }
            isPublishReleaseNotesConfirmPresented = false
            actionNotice = MacL10n.string("mac.archive.p6.publishedBadge", locale: locale, args: [published.publishedBy ?? "Admin"])
            return published
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }
}

public struct StageArchiveView: View {
    @Bindable public var viewModel: StageArchiveViewModel
    public let locale: GuildLocale
    public let onOpenStorageSettings: () -> Void

    public init(
        viewModel: StageArchiveViewModel,
        locale: GuildLocale,
        onOpenStorageSettings: @escaping () -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onOpenStorageSettings = onOpenStorageSettings
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar
            archiveRemoteCard

            if let err = viewModel.actionError {
                GuildStatusBadge(err, tone: .critical, icon: .alertCritical)
            }
            if let notice = viewModel.actionNotice {
                GuildStatusBadge(notice, tone: .success, icon: .checkCircle)
            }

            switch viewModel.loadState {
            case .loading:
                AdminTabLoadingSkeletonView(locale: locale)
            case .error(let section, let reason, let details):
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [section, reason]),
                    details: details,
                    locale: locale,
                    onRetry: { Task { await viewModel.load(locale: locale) } }
                )
            case .idle, .loaded:
                if viewModel.stages.isEmpty {
                    GuildEmptyStateView(
                        icon: .archive,
                        title: MacL10n.string("page.p26.title", locale: locale),
                        detail: MacL10n.string("archive.empty", locale: locale)
                    )
                    .guildCardStyle()
                } else {
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                        stageListColumn
                            .frame(minWidth: 250, maxWidth: 290)
                        if let active = viewModel.selectedStage {
                            stageDetailColumn(active)
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("page.p26.stageArchive")
        .confirmationDialog(
            MacL10n.string("mac.archive.closeConfirmTitle", locale: locale, args: [viewModel.stagePendingClose?.stage ?? ""]),
            isPresented: Binding(
                get: { viewModel.stagePendingClose != nil },
                set: { if !$0 { viewModel.stagePendingClose = nil } }
            ),
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("mac.archive.closeStage", locale: locale)) {
                if let stage = viewModel.stagePendingClose?.stage {
                    Task { _ = await viewModel.closeStage(stage, locale: locale) }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {
                viewModel.stagePendingClose = nil
            }
        } message: {
            Text(MacL10n.string("mac.archive.closeConfirmBody", locale: locale))
        }
        .confirmationDialog(
            MacL10n.string("mac.archive.p6.publishConfirmTitle", locale: locale),
            isPresented: $viewModel.isPublishReleaseNotesConfirmPresented,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("mac.archive.p6.publishButton", locale: locale)) {
                Task { _ = await viewModel.confirmPublishReleaseNotes(locale: locale) }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string(
                "mac.archive.p6.publishConfirmBody",
                locale: locale,
                args: [viewModel.releaseNotesDraft?.stage ?? "", viewModel.releaseNotesDraft?.versionLabel ?? ""]
            ))
        }
        .task {
            if case .idle = viewModel.loadState {
                await viewModel.load(locale: locale)
            }
        }
    }

    private var headerBar: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p26.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.archive.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            if !viewModel.appStore.projectStore.projects.isEmpty {
                Picker(MacL10n.string("mac.archive.projectLabel", locale: locale), selection: $viewModel.selectedProjectID) {
                    ForEach(viewModel.appStore.projectStore.projects) { project in
                        Text(project.name).tag(project.id)
                    }
                }
                .frame(maxWidth: 220)
                .onChange(of: viewModel.selectedProjectID) { _, _ in
                    Task { await viewModel.load(locale: locale) }
                }
            }
        }
    }

    private var archiveRemoteCard: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.archive.swiftUIImage
                .foregroundStyle(viewModel.remoteStatus.state == .noRemote ? Color.ghStatusWarning : Color.ghBrandPrimary)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.archive.remote.title", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(viewModel.remoteStatusLabel(locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                    if let url = viewModel.remoteStatus.remoteURL, !url.isEmpty {
                        Text(url)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextMuted)
                    }
                }
            }
            Spacer()
            if let commit = viewModel.remoteStatus.lastCommit, !commit.isEmpty {
                GuildStatusBadge(String(commit.prefix(8)), tone: .success)
            }
            if viewModel.remoteStatus.state == .noRemote {
                Button(MacL10n.string("mac.archive.remote.configureLink", locale: locale)) {
                    onOpenStorageSettings()
                }
            }
        }
        .guildCardStyle()
        .accessibilityIdentifier("p26.archiveRemoteCard")
    }

    private var stageListColumn: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.stages) { st in
                    let isSelected = viewModel.selectedStage?.stage == st.stage
                    Button {
                        viewModel.selectedStageName = st.stage
                    } label: {
                        HStack {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(st.stage)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                if let snap = st.snapshot {
                                    Text(String(snap.tarSHA256.prefix(12)))
                                        .font(.ghMonoSmall)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                            }
                            Spacer()
                            GuildStatusBadge(
                                MacL10n.string(st.isClosed ? "mac.archive.state.closed" : "mac.archive.state.open", locale: locale),
                                tone: st.isClosed ? .success : .info
                            )
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("p26.stage.\(st.stage)")
                }
            }
        }
        .guildCardStyle()
    }

    private func stageDetailColumn(_ stage: StageItem) -> some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                // Header & actions
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(stage.stage)
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                    GuildStatusBadge(
                        MacL10n.string(stage.isClosed ? "mac.archive.state.closed" : "mac.archive.state.open", locale: locale),
                        tone: stage.isClosed ? .success : .info
                    )
                    Spacer()

                    Button(MacL10n.string("mac.archive.feishu.export", locale: locale)) {
                        Task { _ = await viewModel.exportStageToFeishuDoc(stage.stage, locale: locale) }
                    }
                    .disabled(viewModel.isMutating)
                    .accessibilityIdentifier("p26.exportFeishu")

                    if !stage.isClosed {
                        Button {
                            viewModel.stagePendingClose = stage
                        } label: {
                            Text(MacL10n.string("mac.archive.closeStage", locale: locale))
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghBrandOnPrimary)
                                .padding(.horizontal, GuildTokens.Spacing.s3)
                                .padding(.vertical, GuildTokens.Spacing.s2)
                                .background(Color.ghBrandPrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                        .disabled(viewModel.isMutating)
                        .accessibilityIdentifier("p26.closeStage")
                    }
                }
                .guildCardStyle()

                // Verified SHA-256 Snapshot card (when closed)
                if let snap = stage.snapshot {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(MacL10n.string("mac.archive.snapshot.title", locale: locale))
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            if snap.sha256Verified {
                                GuildStatusBadge(
                                    MacL10n.string("mac.archive.snapshot.verified", locale: locale),
                                    tone: .success,
                                    icon: .checkCircle
                                )
                            }
                        }
                        Text("SHA-256: \(snap.tarSHA256)")
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextSecondary)
                            .textSelection(.enabled)
                        if !snap.archiveCommit.isEmpty {
                            Text(MacL10n.string("mac.archive.snapshot.commit", locale: locale, args: [snap.archiveCommit]))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }
                    .guildCardStyle()
                    .accessibilityIdentifier("p26.snapshotCard")
                }

                // Required documents
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.archive.requiredDocs", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)

                    ForEach(stage.documents) { doc in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(doc.name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            if doc.required {
                                GuildStatusBadge(MacL10n.string("mac.archive.docRequired", locale: locale), tone: .neutral)
                            }
                            Spacer()
                            if let sha = doc.blobSHA256, !sha.isEmpty {
                                GuildStatusBadge(MacL10n.string("mac.archive.docUploaded", locale: locale), tone: .success)
                            } else if let waived = doc.waivedBy, !waived.isEmpty {
                                GuildStatusBadge(MacL10n.string("mac.archive.docWaived", locale: locale, args: [waived]), tone: .warning)
                            } else {
                                GuildStatusBadge(MacL10n.string("mac.archive.docMissing", locale: locale), tone: .warning)
                                Button(MacL10n.string("mac.archive.waiveDoc", locale: locale)) {
                                    Task { _ = await viewModel.waiveDocument(documentID: doc.id, reason: "Waived by lead") }
                                }
                                .disabled(viewModel.isMutating)
                            }
                        }
                        .padding(GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
                .guildCardStyle()

                // P6 Release notes draft editor & human publish confirmation
                p6ReleaseNotesCard(for: stage)
            }
        }
    }

    private func p6ReleaseNotesCard(for stage: StageItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.archive.p6.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.archive.p6.subtitle", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                if let draft = viewModel.releaseNotesDraft {
                    GuildStatusBadge(
                        draft.published
                            ? MacL10n.string("mac.archive.p6.publishedBadge", locale: locale, args: [draft.publishedBy ?? "Admin"])
                            : MacL10n.string("mac.archive.p6.draftBadge", locale: locale),
                        tone: draft.published ? .success : .warning
                    )
                }
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField("v1.0.0", text: $viewModel.releaseNotesVersionInput)
                    .textFieldStyle(.roundedBorder)
                    .frame(width: 140)
                Button(MacL10n.string("mac.archive.p6.generateDraft", locale: locale)) {
                    Task { _ = await viewModel.generateReleaseNotesDraft(stage: stage.stage) }
                }
                .disabled(viewModel.isMutating)
                .accessibilityIdentifier("p26.generateReleaseNotes")
            }

            if let draft = viewModel.releaseNotesDraft {
                TextEditor(text: Binding(
                    get: { draft.markdownBody },
                    set: { viewModel.releaseNotesDraft?.markdownBody = $0 }
                ))
                .font(.ghMonoSmall)
                .frame(minHeight: 140)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                HStack {
                    Spacer()
                    Button(MacL10n.string("mac.archive.p6.publishButton", locale: locale)) {
                        viewModel.isPublishReleaseNotesConfirmPresented = true
                    }
                    .disabled(viewModel.isMutating || draft.markdownBody.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    .accessibilityIdentifier("p26.publishReleaseNotes")
                }
            }
        }
        .guildCardStyle()
        .accessibilityIdentifier("p26.p6ReleaseNotesCard")
    }
}
