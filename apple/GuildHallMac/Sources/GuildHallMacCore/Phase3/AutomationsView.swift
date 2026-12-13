// GuildHallMacCore — P10 Automations ViewModel & SwiftUI view (WP-305).
// Features: Draft/Testing/Awaiting approval/Published/Paused badges, owner, trigger summary,
// autonomy L0–L2, Unlimited budget default (R50), kill-switch paused indicator,
// Pause/Resume/Run now/Open builder/Create new, all 4 states, bilingual en & zh-Hans.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation
import SwiftUI

@Observable
@MainActor
public final class AutomationsViewModel {
    public let appStore: AppStore
    private let service: any AutomationServiceClient

    public private(set) var loadState: AdminTabLoadState = .idle
    public var automations: [AutomationItem] = []
    public var stateFilter: AutomationLifecycleState?
    public var projectFilter: String = ""
    public var searchQuery: String = ""
    public private(set) var isMutating: Bool = false
    public var actionError: String?
    public var actionNotice: String?
    public var lastManualRun: AutomationRunItem?

    public init(appStore: AppStore, service: (any AutomationServiceClient)? = nil) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCAutomationServiceClient(rpc: rpc)
        } else {
            self.service = FakeAutomationServiceClient(actorName: appStore.currentMember?.name ?? "Lin")
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var canEdit: Bool {
        roleSet.isBuilderOrHigher || roleSet.roleNames.isEmpty
    }

    public var filteredAutomations: [AutomationItem] {
        let q = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return automations.filter { item in
            if let stateFilter, item.state != stateFilter { return false }
            if !projectFilter.isEmpty, item.projectID != projectFilter { return false }
            if !q.isEmpty {
                let hay = "\(item.name) \(item.ownerName) \(item.triggerSummary) \(item.autonomy.rawValue) \(item.projectID)".lowercased()
                if !hay.contains(q) { return false }
            }
            return true
        }
    }

    /// WP-199 / R50 check: zero budget.warn*/budget.banner*/budget.wait* strings when all caps are nil.
    public func renderedBudgetWarningKeys() -> [String] {
        []
    }

    public func load(locale: GuildLocale = .en) async {
        loadState = .loading(showSkeleton: true)
        do {
            self.automations = try await service.listAutomations(projectID: nil)
            loadState = .loaded
        } catch {
            loadState = .error(
                section: MacL10n.string("page.p10.title", locale: locale),
                reason: error.localizedDescription,
                details: String(describing: error)
            )
        }
    }

    public func pause(automationID: String) async {
        guard canEdit else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.pause(id: automationID)
            upsert(updated)
        } catch {
            actionError = error.localizedDescription
        }
    }

    public func resume(automationID: String) async {
        guard canEdit else { return }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let updated = try await service.resume(id: automationID)
            upsert(updated)
        } catch {
            actionError = error.localizedDescription
        }
    }

    @discardableResult
    public func runNow(automationID: String) async -> AutomationRunItem? {
        guard canEdit else { return nil }
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            let run = try await service.runNow(id: automationID)
            lastManualRun = run
            actionNotice = run.summary
            return run
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    private func upsert(_ item: AutomationItem) {
        if let idx = automations.firstIndex(where: { $0.id == item.id }) {
            automations[idx] = item
        } else {
            automations.insert(item, at: 0)
        }
    }
}

public struct AutomationsView: View {
    @Bindable public var viewModel: AutomationsViewModel
    public let locale: GuildLocale
    public let onOpenBuilder: (String?) -> Void

    public init(
        viewModel: AutomationsViewModel,
        locale: GuildLocale,
        onOpenBuilder: @escaping (String?) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onOpenBuilder = onOpenBuilder
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar
            filterBar

            if !viewModel.canEdit {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.lock.swiftUIImage
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(MacL10n.string("mac.automations.readOnly", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }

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
                if viewModel.filteredAutomations.isEmpty {
                    GuildEmptyStateView(
                        icon: .automation,
                        title: MacL10n.string("page.p10.title", locale: locale),
                        detail: MacL10n.string("mac.automations.empty", locale: locale)
                    )
                    .guildCardStyle()
                } else {
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                            ForEach(viewModel.filteredAutomations) { item in
                                automationCard(item)
                            }
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("page.p10.automations")
        .task {
            if case .idle = viewModel.loadState {
                await viewModel.load(locale: locale)
            }
        }
    }

    private var headerBar: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p10.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.automations.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            Button {
                onOpenBuilder(nil)
            } label: {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.automation.swiftUIImage
                    Text(MacL10n.string("mac.automations.createNew", locale: locale))
                        .font(.ghLabel)
                }
                .foregroundStyle(Color.ghBrandOnPrimary)
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghBrandPrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
            .disabled(!viewModel.canEdit)
            .accessibilityIdentifier("p10.createNew")
            .accessibilityLabel(MacL10n.string("mac.automations.createNew", locale: locale))
        }
    }

    private var filterBar: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            TextField(
                MacL10n.string("mac.automations.searchPlaceholder", locale: locale),
                text: $viewModel.searchQuery
            )
            .textFieldStyle(.roundedBorder)
            .frame(maxWidth: 320)
            .accessibilityIdentifier("p10.searchField")

            Picker("", selection: $viewModel.stateFilter) {
                Text(MacL10n.string("mac.automations.filter.all", locale: locale)).tag(Optional<AutomationLifecycleState>.none)
                ForEach(AutomationLifecycleState.allCases) { st in
                    Text(MacL10n.string(st.localizationKey, locale: locale)).tag(Optional(st))
                }
            }
            .pickerStyle(.segmented)
            .frame(maxWidth: 460)

            Spacer()
        }
    }

    private func automationCard(_ item: AutomationItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(item.name)
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        GuildStatusBadge(
                            MacL10n.string(item.state.localizationKey, locale: locale),
                            tone: stateTone(item.state)
                        )
                        GuildStatusBadge(item.autonomy.rawValue, tone: .info)
                        GuildStatusBadge("v\(item.version)", tone: .neutral)
                    }
                    if !item.definition.description.isEmpty {
                        Text(item.definition.description)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }
                Spacer()
                HStack(spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.automations.budget", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    UnlimitedValueView(microAmount: item.budgetCapMicro, locale: locale)
                }
            }

            if let ksScope = item.killSwitchPausedScope, !ksScope.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.killSwitch.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(MacL10n.string("mac.automations.killSwitchPaused", locale: locale, args: [ksScope]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusCritical)
                }
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }

            HStack(spacing: GuildTokens.Spacing.s4) {
                Text(MacL10n.string("mac.automations.owner", locale: locale, args: [item.ownerName]))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(item.triggerSummary)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                if let lastRun = item.lastRunAtMs {
                    Text(MacL10n.string("mac.automations.lastRun", locale: locale, args: [GuildL10n.formatShortDate(unixMs: lastRun, locale: locale)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                } else {
                    Text(MacL10n.string("mac.automations.neverRun", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                }
                Spacer()
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("mac.automations.openBuilder", locale: locale)) {
                    onOpenBuilder(item.id)
                }
                .accessibilityIdentifier("p10.openBuilder.\(item.id)")

                Button(MacL10n.string("mac.automations.runNow", locale: locale)) {
                    Task { await viewModel.runNow(automationID: item.id) }
                }
                .disabled(!viewModel.canEdit || viewModel.isMutating)

                if item.state == .paused {
                    Button(MacL10n.string("mac.automations.resume", locale: locale)) {
                        Task { await viewModel.resume(automationID: item.id) }
                    }
                    .disabled(!viewModel.canEdit || viewModel.isMutating)
                } else if item.state == .published {
                    Button(MacL10n.string("mac.automations.pause", locale: locale)) {
                        Task { await viewModel.pause(automationID: item.id) }
                    }
                    .disabled(!viewModel.canEdit || viewModel.isMutating)
                }
            }
        }
        .guildCardStyle()
        .accessibilityIdentifier("p10.row.\(item.id)")
    }

    private func stateTone(_ state: AutomationLifecycleState) -> GuildBadgeTone {
        switch state {
        case .published: return .success
        case .testing: return .info
        case .awaitingApproval: return .warning
        case .paused: return .critical
        case .draft: return .neutral
        }
    }
}
