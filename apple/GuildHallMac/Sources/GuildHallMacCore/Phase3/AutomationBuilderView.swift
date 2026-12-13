// GuildHallMacCore — P11 Automation Builder ViewModel & SwiftUI view (WP-305).
// Features: Full step/trigger/autonomy (L0–L2) editor, nullable Unlimited budget cap,
// Draft -> Testing (TestRun) -> Published lifecycle transitions, audited save confirmation,
// and P8 meeting-notes proposal confirmation drawer (human confirmation required).

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation
import SwiftUI

@Observable
@MainActor
public final class AutomationBuilderViewModel {
    public let appStore: AppStore
    private let service: any AutomationServiceClient

    public var automationID: String?
    public var projectID: String
    public var name: String = ""
    public var descriptionText: String = ""
    public var autonomy: AutomationAutonomyLevel = .l0
    public var budgetInputUSD: String = ""
    public var triggers: [AutomationTriggerSpec] = [AutomationTriggerSpec(kind: .manual)]
    public var steps: [AutomationStepSpec] = [
        AutomationStepSpec(name: "Synthesize shared update", kind: .hermes, profile: "coordinator", prompt: "Summarize today's shared changes."),
    ]
    public var tags: [String] = []

    public private(set) var version: Int64 = 0
    public private(set) var testedVersion: Int64 = 0
    public private(set) var lifecycleState: AutomationLifecycleState = .draft
    public private(set) var runs: [AutomationRunItem] = []
    public private(set) var templates: [AutomationTemplateItem] = []

    // P8 Meeting-notes proposal confirmation drawer
    public var pendingProposalBatch: MeetingNotesProposalBatch?
    public var isProposalDrawerPresented: Bool = false

    // Confirmation & UI feedback
    public var isSaveConfirmPresented: Bool = false
    public var isPublishConfirmPresented: Bool = false
    public private(set) var isLoading: Bool = false
    public private(set) var isMutating: Bool = false
    public var validationError: String?
    public var actionError: String?
    public var actionNotice: String?

    public init(
        automationID: String? = nil,
        appStore: AppStore,
        service: (any AutomationServiceClient)? = nil
    ) {
        self.automationID = automationID
        self.appStore = appStore
        self.projectID = appStore.projectStore.selectedProjectID ?? appStore.projectStore.projects.first?.id ?? "prj_core"
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCAutomationServiceClient(rpc: rpc)
        } else {
            self.service = FakeAutomationServiceClient(actorName: appStore.currentMember?.name ?? "Lin")
        }
    }

    public var canPublish: Bool {
        automationID != nil && version > 0 && testedVersion >= version && lifecycleState == .testing
    }

    public var parsedBudgetCapMicro: Int64? {
        let trimmed = budgetInputUSD.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let dollars = Double(trimmed), dollars > 0 else { return nil }
        return Int64((dollars * 1_000_000.0).rounded())
    }

    public func load() async {
        isLoading = true
        defer { isLoading = false }
        if let tpls = try? await service.listTemplates() {
            self.templates = tpls
        }
        guard let id = automationID, !id.isEmpty else { return }
        do {
            let (aut, loadedRuns) = try await service.getAutomation(id: id)
            applyLoaded(aut)
            self.runs = loadedRuns
            if let batch = loadedRuns.first?.proposalBatch, batch.confirmedAtMs == nil {
                self.pendingProposalBatch = batch
            }
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func applyTemplate(_ template: AutomationTemplateItem) {
        if name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            name = template.name
        }
        descriptionText = template.definition.description
        triggers = template.definition.triggers
        steps = template.definition.steps
        tags = template.definition.tags
    }

    public func addTrigger(kind: AutomationTriggerKind = .schedule) {
        let spec = AutomationTriggerSpec(
            kind: kind,
            cron: kind == .schedule ? "0 18 * * 1-5" : "",
            eventType: kind == .feishuEvent ? "feishu.minutes.ready" : ""
        )
        triggers.append(spec)
    }

    public func removeTrigger(id: String) {
        triggers.removeAll { $0.id == id }
    }

    public func addStep(kind: AutomationStepKind = .hermes) {
        let defaultName: String = switch kind {
        case .hermes: "Hermes step"
        case .build: "Build verification"
        case .sideEffect: "Notify Feishu"
        case .meetingNotes: "Extract P8 meeting proposals"
        }
        steps.append(AutomationStepSpec(name: defaultName, kind: kind))
    }

    public func removeStep(id: String) {
        steps.removeAll { $0.id == id }
    }

    public func moveStep(from index: Int, offset: Int) {
        let target = index + offset
        guard steps.indices.contains(index), steps.indices.contains(target) else { return }
        steps.swapAt(index, target)
    }

    public func validateDraft(locale: GuildLocale) -> Bool {
        if name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            validationError = MacL10n.string("mac.builder.validationName", locale: locale)
            return false
        }
        if steps.isEmpty {
            validationError = MacL10n.string("mac.builder.validationSteps", locale: locale)
            return false
        }
        validationError = nil
        return true
    }

    @discardableResult
    public func saveDraft(locale: GuildLocale = .en) async -> AutomationItem? {
        guard validateDraft(locale: locale) else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let def = AutomationDefinition(
                description: descriptionText.trimmingCharacters(in: .whitespacesAndNewlines),
                triggers: triggers.isEmpty ? [AutomationTriggerSpec(kind: .manual)] : triggers,
                steps: steps,
                tags: tags
            )
            let saved = try await service.saveDraft(
                id: automationID,
                projectID: projectID,
                name: name.trimmingCharacters(in: .whitespacesAndNewlines),
                autonomy: autonomy,
                definition: def,
                expectedVersion: version,
                budgetCapMicro: parsedBudgetCapMicro
            )
            applyLoaded(saved)
            actionNotice = MacL10n.string("mac.p19.auditedSaved", locale: locale, args: ["automation.draft_saved"])
            return saved
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    /// Transitions Draft -> Testing by saving (if needed) and executing `TestRun`.
    @discardableResult
    public func runTest(locale: GuildLocale = .en) async -> AutomationRunItem? {
        if automationID == nil {
            guard await saveDraft(locale: locale) != nil else { return nil }
        }
        guard let id = automationID else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let (updated, run) = try await service.testRun(id: id)
            applyLoaded(updated)
            runs.insert(run, at: 0)
            if let batch = run.proposalBatch {
                pendingProposalBatch = batch
                isProposalDrawerPresented = true
            }
            actionNotice = run.summary
            return run
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    /// Transitions Testing -> Published (audited `automation.published`).
    @discardableResult
    public func publish(locale: GuildLocale = .en) async -> AutomationItem? {
        guard let id = automationID else { return nil }
        guard canPublish else {
            validationError = MacL10n.string("mac.builder.publishNeedsTest", locale: locale)
            return nil
        }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let published = try await service.publish(id: id, expectedVersion: version)
            applyLoaded(published)
            actionNotice = MacL10n.string("mac.p19.auditedSaved", locale: locale, args: ["automation.published"])
            return published
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func toggleProposalSelection(proposalID: String) {
        guard var batch = pendingProposalBatch,
              let idx = batch.proposals.firstIndex(where: { $0.id == proposalID })
        else { return }
        batch.proposals[idx].selected.toggle()
        pendingProposalBatch = batch
    }

    @discardableResult
    public func confirmSelectedProposals(locale: GuildLocale = .en) async -> MeetingNotesProposalBatch? {
        guard let batch = pendingProposalBatch else { return nil }
        let acceptedIDs = batch.proposals.filter(\.selected).map(\.id)
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let confirmed = try await service.confirmMeetingNotesProposals(batchID: batch.id, acceptedProposalIDs: acceptedIDs)
            pendingProposalBatch = confirmed
            isProposalDrawerPresented = false
            actionNotice = MacL10n.string("mac.builder.p8.appliedNotice", locale: locale, args: [String(acceptedIDs.count)])
            return confirmed
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    public func dismissProposals() {
        isProposalDrawerPresented = false
    }

    private func applyLoaded(_ aut: AutomationItem) {
        self.automationID = aut.id
        self.projectID = aut.projectID
        self.name = aut.name
        self.descriptionText = aut.definition.description
        self.autonomy = aut.autonomy
        self.triggers = aut.definition.triggers
        self.steps = aut.definition.steps
        self.tags = aut.definition.tags
        self.version = aut.version
        self.testedVersion = aut.testedVersion
        self.lifecycleState = aut.state
        if let cap = aut.budgetCapMicro {
            self.budgetInputUSD = String(format: "%.2f", Double(cap) / 1_000_000.0)
        } else {
            self.budgetInputUSD = ""
        }
    }
}

public struct AutomationBuilderView: View {
    @Bindable public var viewModel: AutomationBuilderViewModel
    public let locale: GuildLocale
    public let onBack: () -> Void

    public init(
        viewModel: AutomationBuilderViewModel,
        locale: GuildLocale,
        onBack: @escaping () -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onBack = onBack
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                headerBar
                lifecycleBar

                if let validationErr = viewModel.validationError {
                    GuildStatusBadge(validationErr, tone: .critical, icon: .alertCritical)
                }
                if let actionErr = viewModel.actionError {
                    GuildStatusBadge(actionErr, tone: .critical, icon: .alertCritical)
                }
                if let notice = viewModel.actionNotice {
                    GuildStatusBadge(notice, tone: .success, icon: .checkCircle)
                }

                if !viewModel.templates.isEmpty && viewModel.automationID == nil {
                    templatesSection
                }

                basicsCard
                triggersCard
                stepsCard
                recentRunsCard
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("page.p11.automationBuilder")
        .confirmationDialog(
            MacL10n.string("mac.builder.confirmSaveTitle", locale: locale),
            isPresented: $viewModel.isSaveConfirmPresented,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("common.save", locale: locale)) {
                Task { _ = await viewModel.saveDraft(locale: locale) }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string(
                "mac.builder.confirmSaveBody",
                locale: locale,
                args: [viewModel.name, viewModel.autonomy.rawValue, String(viewModel.steps.count)]
            ))
        }
        .confirmationDialog(
            MacL10n.string("mac.builder.confirmPublishTitle", locale: locale),
            isPresented: $viewModel.isPublishConfirmPresented,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("mac.builder.publish", locale: locale)) {
                Task { _ = await viewModel.publish(locale: locale) }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(MacL10n.string(
                "mac.builder.confirmPublishBody",
                locale: locale,
                args: [viewModel.name, String(viewModel.version), viewModel.autonomy.rawValue]
            ))
        }
        .sheet(isPresented: $viewModel.isProposalDrawerPresented) {
            p8ProposalDrawer
        }
        .task {
            await viewModel.load()
        }
    }

    private var headerBar: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            Button(MacL10n.string("mac.builder.backToList", locale: locale)) {
                onBack()
            }
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p11.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.builder.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            if let batch = viewModel.pendingProposalBatch {
                Button(MacL10n.string("mac.builder.p8.openDrawer", locale: locale, args: [String(batch.proposals.count)])) {
                    viewModel.isProposalDrawerPresented = true
                }
                .accessibilityIdentifier("p11.openP8Drawer")
            }
        }
    }

    private var lifecycleBar: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildStatusBadge(
                MacL10n.string(viewModel.lifecycleState.localizationKey, locale: locale),
                tone: viewModel.lifecycleState == .published ? .success : (viewModel.lifecycleState == .testing ? .info : .neutral)
            )
            if viewModel.version > 0 {
                GuildStatusBadge("v\(viewModel.version)", tone: .neutral)
            }
            Spacer()

            Button(MacL10n.string("mac.builder.saveDraft", locale: locale)) {
                if viewModel.validateDraft(locale: locale) {
                    viewModel.isSaveConfirmPresented = true
                }
            }
            .disabled(viewModel.isMutating)
            .accessibilityIdentifier("p11.saveDraft")

            Button(MacL10n.string("mac.builder.runTest", locale: locale)) {
                Task { _ = await viewModel.runTest(locale: locale) }
            }
            .disabled(viewModel.isMutating)
            .accessibilityIdentifier("p11.runTest")

            Button {
                viewModel.isPublishConfirmPresented = true
            } label: {
                Text(MacL10n.string("mac.builder.publish", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(viewModel.canPublish ? Color.ghBrandPrimary : Color.ghTextMuted)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
            .disabled(!viewModel.canPublish || viewModel.isMutating)
            .accessibilityIdentifier("p11.publish")
        }
        .guildCardStyle()
    }

    private var templatesSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.builder.templatesTitle", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(viewModel.templates) { tpl in
                    Button {
                        viewModel.applyTemplate(tpl)
                    } label: {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(tpl.name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(tpl.description)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                                .lineLimit(2)
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .guildCardStyle()
    }

    private var basicsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.builder.nameLabel", locale: locale))
                .font(.ghLabel)
            TextField(
                MacL10n.string("mac.builder.namePlaceholder", locale: locale),
                text: $viewModel.name
            )
            .textFieldStyle(.roundedBorder)
            .accessibilityIdentifier("p11.nameField")

            Text(MacL10n.string("mac.builder.descriptionLabel", locale: locale))
                .font(.ghLabel)
            TextField("", text: $viewModel.descriptionText)
                .textFieldStyle(.roundedBorder)

            HStack(spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.builder.autonomyLabel", locale: locale))
                        .font(.ghLabel)
                    Picker("", selection: $viewModel.autonomy) {
                        ForEach(AutomationAutonomyLevel.allCases) { lvl in
                            Text(MacL10n.string(lvl.localizationKey, locale: locale)).tag(lvl)
                        }
                    }
                    .frame(maxWidth: 420)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.builder.budgetLabel", locale: locale))
                        .font(.ghLabel)
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        TextField("", text: $viewModel.budgetInputUSD)
                            .textFieldStyle(.roundedBorder)
                            .frame(width: 120)
                        UnlimitedValueView(microAmount: viewModel.parsedBudgetCapMicro, locale: locale)
                    }
                }
            }
        }
        .guildCardStyle()
    }

    private var triggersCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.builder.triggersTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("mac.builder.addTrigger", locale: locale)) {
                    viewModel.addTrigger(kind: .schedule)
                }
            }

            ForEach($viewModel.triggers) { $trigger in
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Picker("", selection: $trigger.kind) {
                        ForEach(AutomationTriggerKind.allCases) { k in
                            Text(MacL10n.string(k.localizationKey, locale: locale)).tag(k)
                        }
                    }
                    .frame(width: 180)

                    if trigger.kind == .schedule {
                        TextField("0 18 * * 1-5", text: $trigger.cron)
                            .textFieldStyle(.roundedBorder)
                            .font(.ghMonoSmall)
                    } else if trigger.kind != .manual {
                        TextField("feishu.minutes.ready", text: $trigger.eventType)
                            .textFieldStyle(.roundedBorder)
                            .font(.ghMonoSmall)
                    }

                    Spacer()
                    if viewModel.triggers.count > 1 {
                        Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                            viewModel.removeTrigger(id: trigger.id)
                        }
                    }
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
        }
        .guildCardStyle()
    }

    private var stepsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.builder.stepsTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Menu(MacL10n.string("mac.builder.addStep", locale: locale)) {
                    ForEach(AutomationStepKind.allCases) { kind in
                        Button(MacL10n.string(kind.localizationKey, locale: locale)) {
                            viewModel.addStep(kind: kind)
                        }
                    }
                }
            }

            ForEach(Array(viewModel.steps.indices), id: \.self) { idx in
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildStatusBadge("#\(idx + 1)", tone: .neutral)
                        TextField(
                            MacL10n.string("mac.builder.stepNamePlaceholder", locale: locale),
                            text: $viewModel.steps[idx].name
                        )
                        .textFieldStyle(.roundedBorder)

                        Picker("", selection: $viewModel.steps[idx].kind) {
                            ForEach(AutomationStepKind.allCases) { kind in
                                Text(MacL10n.string(kind.localizationKey, locale: locale)).tag(kind)
                            }
                        }
                        .frame(width: 220)

                        Button(MacL10n.string("common.delete", locale: locale), role: .destructive) {
                            viewModel.removeStep(id: viewModel.steps[idx].id)
                        }
                    }
                    TextField(
                        MacL10n.string("mac.builder.stepPromptPlaceholder", locale: locale),
                        text: $viewModel.steps[idx].prompt
                    )
                    .textFieldStyle(.roundedBorder)
                    .font(.ghBodyCompact)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
        }
        .guildCardStyle()
    }

    private var recentRunsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("page.p12.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            if viewModel.runs.isEmpty {
                Text(MacL10n.string("mac.automations.neverRun", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.runs) { run in
                    HStack {
                        GuildStatusBadge(run.isTest ? "TEST" : "LIVE", tone: run.isTest ? .info : .success)
                        Text("v\(run.version) · \(run.summary)")
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge(run.state, tone: run.state == "completed" ? .success : .warning)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var p8ProposalDrawer: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.builder.p8.drawerTitle", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.builder.p8.drawerSubtitle", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            if let batch = viewModel.pendingProposalBatch {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        ForEach(batch.proposals) { prop in
                            HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                                Toggle(
                                    "",
                                    isOn: Binding(
                                        get: { prop.selected },
                                        set: { _ in viewModel.toggleProposalSelection(proposalID: prop.id) }
                                    )
                                )
                                .labelsHidden()

                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                    HStack(spacing: GuildTokens.Spacing.s2) {
                                        GuildStatusBadge(prop.kind, tone: .info)
                                        Text(prop.title)
                                            .font(.ghLabel)
                                            .foregroundStyle(Color.ghTextPrimary)
                                    }
                                    Text(prop.summary)
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                }
                                Spacer()
                            }
                            .padding(GuildTokens.Spacing.s3)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                    }
                }
                .frame(maxHeight: 280)

                let selectedCount = batch.proposals.filter(\.selected).count
                HStack {
                    Button(MacL10n.string("mac.builder.p8.dismissAll", locale: locale)) {
                        viewModel.dismissProposals()
                    }
                    Spacer()
                    Button(MacL10n.string("mac.builder.p8.confirmSelected", locale: locale, args: [String(selectedCount)])) {
                        Task { _ = await viewModel.confirmSelectedProposals(locale: locale) }
                    }
                    .disabled(selectedCount == 0 || viewModel.isMutating)
                    .accessibilityIdentifier("p11.p8.confirmSelected")
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 520)
        .background(Color.ghSurfacePrimary)
    }
}
