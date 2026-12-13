// GuildHallMacCore — P13 Library & P12 Prompt Statistics Panel ViewModel & SwiftUI view (WP-305).
// Features: Versioned prompt & workflow template catalog, search/tag/scope filters, CRUD with
// version history, instantiate into thread or automation, Agents & Skills tabs, and P12 prompt
// statistics strictly excluding private threads (D2 invariant).

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation
import SwiftUI

public enum LibraryTabKind: String, CaseIterable, Sendable, Identifiable {
    case templates
    case agents
    case skills

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .templates: return "mac.library.tab.templates"
        case .agents: return "mac.library.tab.agents"
        case .skills: return "mac.library.tab.skills"
        }
    }
}

@Observable
@MainActor
public final class LibraryViewModel {
    public let appStore: AppStore
    private let service: any LibraryServiceClient

    public private(set) var loadState: AdminTabLoadState = .idle
    public var selectedTab: LibraryTabKind = .templates
    public var templates: [LibraryTemplateItem] = []
    public var agents: [LibraryAgentItem] = []
    public var skills: [LibrarySkillItem] = []

    public var searchQuery: String = ""
    public var selectedTag: String?
    public var scopeFilter: String = "" // "" = all, "project", "org"
    public var selectedTemplateID: String?
    public private(set) var selectedPromptStats: PromptStatsDetail?

    // CRUD editor sheet
    public var isEditorPresented: Bool = false
    public var editingTemplateID: String?
    public var editorKind: LibraryTemplateKind = .prompt
    public var editorScopeKind: String = "project"
    public var editorName: String = ""
    public var editorDescription: String = ""
    public var editorTagsInput: String = ""
    public var editorBody: String = ""
    public var editorValidationError: String?

    public var templatePendingDelete: LibraryTemplateItem?
    public private(set) var isMutating: Bool = false
    public var actionError: String?
    public var actionNotice: String?

    public init(appStore: AppStore, service: (any LibraryServiceClient)? = nil) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCLibraryServiceClient(rpc: rpc)
        } else {
            self.service = FakeLibraryServiceClient(actorName: appStore.currentMember?.name ?? "Lin")
        }
    }

    public var allTags: [String] {
        var set = Set<String>()
        for tpl in templates {
            for t in tpl.tags where !t.isEmpty { set.insert(t) }
        }
        return set.sorted()
    }

    public var filteredTemplates: [LibraryTemplateItem] {
        let q = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return templates.filter { tpl in
            if !scopeFilter.isEmpty && tpl.scopeKind != scopeFilter { return false }
            if let tag = selectedTag, !tpl.tags.contains(tag) { return false }
            if !q.isEmpty {
                let hay = "\(tpl.name) \(tpl.description) \(tpl.body) \(tpl.tags.joined(separator: " "))".lowercased()
                if !hay.contains(q) { return false }
            }
            return true
        }
    }

    public var selectedTemplate: LibraryTemplateItem? {
        if let id = selectedTemplateID, let found = templates.first(where: { $0.id == id }) {
            return found
        }
        return filteredTemplates.first
    }

    public func load(locale: GuildLocale = .en) async {
        loadState = .loading(showSkeleton: true)
        do {
            let catalog = try await service.loadCatalog(projectID: appStore.projectStore.selectedProjectID)
            self.templates = catalog.templates
            self.agents = catalog.agents
            self.skills = catalog.skills
            loadState = .loaded
            if let first = templates.first {
                await selectTemplate(first.id)
            }
        } catch {
            loadState = .error(
                section: MacL10n.string("page.p13.title", locale: locale),
                reason: error.localizedDescription,
                details: String(describing: error)
            )
        }
    }

    public func selectTemplate(_ id: String) async {
        selectedTemplateID = id
        do {
            selectedPromptStats = try await service.getPromptStats(templateID: id)
        } catch {
            selectedPromptStats = nil
        }
    }

    public func beginCreateTemplate() {
        editingTemplateID = nil
        editorKind = .prompt
        editorScopeKind = "project"
        editorName = ""
        editorDescription = ""
        editorTagsInput = ""
        editorBody = ""
        editorValidationError = nil
        isEditorPresented = true
    }

    public func beginEditTemplate(_ tpl: LibraryTemplateItem) {
        editingTemplateID = tpl.id
        editorKind = tpl.kind
        editorScopeKind = tpl.scopeKind
        editorName = tpl.name
        editorDescription = tpl.description
        editorTagsInput = tpl.tags.joined(separator: ", ")
        editorBody = tpl.body
        editorValidationError = nil
        isEditorPresented = true
    }

    @discardableResult
    public func saveEditor(locale: GuildLocale = .en) async -> LibraryTemplateItem? {
        let cleanName = editorName.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanBody = editorBody.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !cleanName.isEmpty, !cleanBody.isEmpty else {
            editorValidationError = MacL10n.string("mac.library.editor.validation", locale: locale)
            return nil
        }
        let parsedTags = editorTagsInput
            .split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }

        isMutating = true
        actionError = nil
        editorValidationError = nil
        defer { isMutating = false }

        do {
            let saved: LibraryTemplateItem
            if let existingID = editingTemplateID {
                saved = try await service.updateTemplate(
                    id: existingID,
                    name: cleanName,
                    description: editorDescription.trimmingCharacters(in: .whitespacesAndNewlines),
                    body: cleanBody,
                    tags: parsedTags
                )
            } else {
                let scopeID = editorScopeKind == "org" ? "org_main" : (appStore.projectStore.selectedProjectID ?? "prj_core")
                saved = try await service.createTemplate(
                    kind: editorKind,
                    scopeKind: editorScopeKind,
                    scopeID: scopeID,
                    name: cleanName,
                    description: editorDescription.trimmingCharacters(in: .whitespacesAndNewlines),
                    body: cleanBody,
                    tags: parsedTags
                )
            }
            if let idx = templates.firstIndex(where: { $0.id == saved.id }) {
                templates[idx] = saved
            } else {
                templates.insert(saved, at: 0)
            }
            isEditorPresented = false
            await selectTemplate(saved.id)
            return saved
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func confirmDeleteTemplate(_ tpl: LibraryTemplateItem) async {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            try await service.deleteTemplate(id: tpl.id)
            templates.removeAll { $0.id == tpl.id }
            templatePendingDelete = nil
            if selectedTemplateID == tpl.id {
                selectedTemplateID = templates.first?.id
                if let next = selectedTemplateID {
                    await selectTemplate(next)
                } else {
                    selectedPromptStats = nil
                }
            }
        } catch {
            actionError = error.localizedDescription
        }
    }

    @discardableResult
    public func instantiate(template: LibraryTemplateItem, targetKind: String, targetID: String) async -> LibraryTemplateItem? {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.recordInstantiation(templateID: template.id, targetKind: targetKind, targetID: targetID)
            if let idx = templates.firstIndex(where: { $0.id == updated.id }) {
                templates[idx] = updated
            }
            if selectedTemplateID == updated.id {
                await selectTemplate(updated.id)
            }
            return updated
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }
}

public struct LibraryView: View {
    @Bindable public var viewModel: LibraryViewModel
    public let locale: GuildLocale
    public let onUseInThread: (LibraryTemplateItem) -> Void
    public let onUseInAutomation: (LibraryTemplateItem) -> Void

    public init(
        viewModel: LibraryViewModel,
        locale: GuildLocale,
        onUseInThread: @escaping (LibraryTemplateItem) -> Void,
        onUseInAutomation: @escaping (LibraryTemplateItem) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onUseInThread = onUseInThread
        self.onUseInAutomation = onUseInAutomation
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            Picker("", selection: $viewModel.selectedTab) {
                ForEach(LibraryTabKind.allCases) { tab in
                    Text(MacL10n.string(tab.titleKey, locale: locale)).tag(tab)
                }
            }
            .pickerStyle(.segmented)
            .frame(maxWidth: 360)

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
                switch viewModel.selectedTab {
                case .templates:
                    templatesContent
                case .agents:
                    agentsContent
                case .skills:
                    skillsContent
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("page.p13.library")
        .sheet(isPresented: $viewModel.isEditorPresented) {
            templateEditorSheet
        }
        .confirmationDialog(
            MacL10n.string("mac.library.deleteConfirmTitle", locale: locale, args: [viewModel.templatePendingDelete?.name ?? ""]),
            isPresented: Binding(
                get: { viewModel.templatePendingDelete != nil },
                set: { if !$0 { viewModel.templatePendingDelete = nil } }
            ),
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                if let tpl = viewModel.templatePendingDelete {
                    Task { await viewModel.confirmDeleteTemplate(tpl) }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {
                viewModel.templatePendingDelete = nil
            }
        } message: {
            Text(MacL10n.string("mac.library.deleteConfirmBody", locale: locale))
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
                Text(MacL10n.string("page.p13.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.library.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            Button {
                viewModel.beginCreateTemplate()
            } label: {
                Text(MacL10n.string("mac.library.newTemplate", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghBrandPrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("p13.newTemplate")
        }
    }

    private var templatesContent: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.library.searchPlaceholder", locale: locale),
                    text: $viewModel.searchQuery
                )
                .textFieldStyle(.roundedBorder)
                .frame(maxWidth: 320)

                Picker("", selection: $viewModel.scopeFilter) {
                    Text(MacL10n.string("mac.library.scope.all", locale: locale)).tag("")
                    Text(MacL10n.string("mac.library.scope.project", locale: locale)).tag("project")
                    Text(MacL10n.string("mac.library.scope.org", locale: locale)).tag("org")
                }
                .frame(width: 150)

                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        ForEach(viewModel.allTags, id: \.self) { tag in
                            let isSelected = viewModel.selectedTag == tag
                            Button {
                                viewModel.selectedTag = isSelected ? nil : tag
                            } label: {
                                GuildStatusBadge("#\(tag)", tone: isSelected ? .info : .neutral)
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }
            }

            if viewModel.filteredTemplates.isEmpty {
                GuildEmptyStateView(
                    icon: .library,
                    title: MacL10n.string("page.p13.title", locale: locale),
                    detail: MacL10n.string("library.empty", locale: locale)
                )
                .guildCardStyle()
            } else {
                HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            ForEach(viewModel.filteredTemplates) { tpl in
                                templateRow(tpl)
                            }
                        }
                    }
                    .frame(minWidth: 340, maxWidth: .infinity)

                    if let active = viewModel.selectedTemplate {
                        detailAndStatsPanel(active)
                            .frame(minWidth: 340, maxWidth: 420)
                    }
                }
            }
        }
    }

    private func templateRow(_ tpl: LibraryTemplateItem) -> some View {
        let isSelected = viewModel.selectedTemplate?.id == tpl.id
        return Button {
            Task { await viewModel.selectTemplate(tpl.id) }
        } label: {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(tpl.name)
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    GuildStatusBadge(MacL10n.string(tpl.kind.localizationKey, locale: locale), tone: tpl.kind == .workflow ? .ai : .info)
                    GuildStatusBadge("v\(tpl.version)", tone: .neutral)
                    Spacer()
                }
                if !tpl.description.isEmpty {
                    Text(tpl.description)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                        .lineLimit(2)
                }
                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(tpl.tags, id: \.self) { tag in
                        GuildStatusBadge("#\(tag)", tone: .neutral)
                    }
                    Spacer()
                    Text("\(tpl.reuseCount) reuses")
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                }
            }
            .padding(GuildTokens.Spacing.s3)
            .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                    .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
            )
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("p13.template.\(tpl.id)")
    }

    private func detailAndStatsPanel(_ tpl: LibraryTemplateItem) -> some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        Text(tpl.name)
                            .font(.ghTitle)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge("v\(tpl.version)", tone: .info)
                    }
                    Text(tpl.body)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextPrimary)
                        .padding(GuildTokens.Spacing.s3)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Button(MacL10n.string("mac.library.useInThread", locale: locale)) {
                            onUseInThread(tpl)
                        }
                        Button(MacL10n.string("mac.library.useInAutomation", locale: locale)) {
                            onUseInAutomation(tpl)
                        }
                    }

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Button(MacL10n.string("mac.library.editTemplate", locale: locale)) {
                            viewModel.beginEditTemplate(tpl)
                        }
                        Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                            viewModel.templatePendingDelete = tpl
                        }
                    }
                }
                .guildCardStyle()

                // P12 Prompt statistics panel (strictly D2 private-excluded!)
                p12StatsCard(for: tpl)

                // Version history
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.library.versionHistory", locale: locale, args: [String(tpl.history.count)]))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    ForEach(tpl.history) { ver in
                        HStack {
                            GuildStatusBadge("v\(ver.version)", tone: .neutral)
                            Text(ver.updatedBy)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            Spacer()
                            Text(GuildL10n.formatShortDate(unixMs: ver.updatedAtMs, locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextMuted)
                        }
                    }
                }
                .guildCardStyle()
            }
        }
    }

    private func p12StatsCard(for tpl: LibraryTemplateItem) -> some View {
        let stats = viewModel.selectedPromptStats
        let reuses = stats?.reuseCount ?? tpl.reuseCount
        let ratePct = Int(((stats?.successRate ?? tpl.successRate) * 100.0).rounded())
        let stars = stats?.starredCount ?? tpl.starredBy.count
        let recentThreads = stats?.recentSharedThreadIDs ?? []

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.library.p12.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge("D2", tone: .info, icon: .privacy)
            }

            Text(MacL10n.string("mac.library.p12.privateExcluded", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s3) {
                statTile(label: MacL10n.string("mac.library.p12.reuseCount", locale: locale), value: "\(reuses)")
                statTile(label: MacL10n.string("mac.library.p12.successRate", locale: locale), value: "\(ratePct)%")
                statTile(label: MacL10n.string("mac.library.p12.starredBy", locale: locale), value: "\(stars)")
            }

            Text(MacL10n.string("mac.library.p12.recentThreads", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            if recentThreads.isEmpty {
                Text(MacL10n.string("mac.library.p12.noRecentThreads", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextMuted)
            } else {
                ForEach(recentThreads, id: \.self) { tid in
                    Text(tid)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
        }
        .guildCardStyle()
        .accessibilityIdentifier("p13.p12StatsPanel")
    }

    private func statTile(label: String, value: String) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(label)
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Text(value)
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)
        }
        .padding(GuildTokens.Spacing.s2)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var agentsContent: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.agents) { agent in
                    HStack {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(agent.name)
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(agent.description)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        GuildStatusBadge(agent.backend, tone: .info)
                        GuildStatusBadge(agent.role, tone: .neutral)
                    }
                    .guildCardStyle()
                }
            }
        }
    }

    private var skillsContent: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.skills) { skill in
                    HStack {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(skill.name)
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(skill.description)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        GuildStatusBadge(skill.source, tone: .neutral)
                    }
                    .guildCardStyle()
                }
            }
        }
    }

    private var templateEditorSheet: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string(
                viewModel.editingTemplateID == nil ? "mac.library.newTemplate" : "mac.library.editTemplate",
                locale: locale
            ))
            .font(.ghTitle)
            .foregroundStyle(Color.ghTextPrimary)

            Picker("", selection: $viewModel.editorKind) {
                ForEach(LibraryTemplateKind.allCases) { kind in
                    Text(MacL10n.string(kind.localizationKey, locale: locale)).tag(kind)
                }
            }
            .pickerStyle(.segmented)

            TextField(MacL10n.string("mac.library.editor.name", locale: locale), text: $viewModel.editorName)
                .textFieldStyle(.roundedBorder)

            TextField(MacL10n.string("mac.library.editor.description", locale: locale), text: $viewModel.editorDescription)
                .textFieldStyle(.roundedBorder)

            TextField(MacL10n.string("mac.library.editor.tags", locale: locale), text: $viewModel.editorTagsInput)
                .textFieldStyle(.roundedBorder)

            Text(MacL10n.string("mac.library.editor.body", locale: locale))
                .font(.ghLabel)
            TextEditor(text: $viewModel.editorBody)
                .font(.ghMonoSmall)
                .frame(minHeight: 130)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

            if let err = viewModel.editorValidationError {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.isEditorPresented = false
                }
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { _ = await viewModel.saveEditor(locale: locale) }
                }
                .disabled(viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 520)
        .background(Color.ghSurfacePrimary)
    }
}
