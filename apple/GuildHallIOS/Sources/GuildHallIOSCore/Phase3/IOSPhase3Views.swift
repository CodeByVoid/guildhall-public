// GuildHallIOSCore — WP-307 Phase 3 Views:
// P10 Automations, P11 Automation builder (R), P13 Library, P26 Stage archive.
// (P19 (R) automation policy rows live in IOSAdminPeopleReadOnlyView › Policies tab.)
// Spec: Dev Plan §14.1, WP-307; Master Plan Part 11.7, R50.

import Foundation
import GuildKitDesign
import GuildKitL10n
import SwiftUI

// MARK: - P10 Automations

public struct IOSAutomationsView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                ForEach(coordinator.automations) { automation in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            GuildIcon.automation.swiftUIImage.foregroundStyle(Color.ghBrandPrimary)
                            Text(automation.name).font(.ghHeadline).foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(automation.autonomyLevel, tone: .info)
                            GuildStatusBadge(automation.paused ? "Paused" : "Active", tone: automation.paused ? .warning : .success)
                        }
                        Text(automation.triggerSummary)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        HStack {
                            Text(locale == .zhHans ? "预算" : "Budget").font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                            UnlimitedValueView(microAmount: automation.budgetCapMicro, locale: locale)
                            Spacer()
                            Button {
                                if let idx = coordinator.automations.firstIndex(where: { $0.id == automation.id }) {
                                    coordinator.automations[idx].paused.toggle()
                                }
                            } label: {
                                Text(
                                    IOSL10n.string(
                                        automation.paused ? "ios.p10.resume" : "ios.p10.pause",
                                        locale: locale
                                    )
                                )
                                .font(.ghLabel)
                            }
                            Button {
                                onNavigate(.automationBuilder(automationID: automation.id))
                            } label: {
                                Text(IOSL10n.string("page.p11.title", locale: locale))
                                    .font(.ghLabel)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p10.title", locale: locale))
    }
}

// MARK: - P11 Automation Builder (R — Read-only with "Continue on desktop")

public struct IOSAutomationBuilderReadOnlyView: View {
    public let automationID: String?
    public let coordinator: IOSAppCoordinator

    public init(automationID: String?, coordinator: IOSAppCoordinator) {
        self.automationID = automationID
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var automation: IOSAutomationItem? {
        if let automationID, let match = coordinator.automations.first(where: { $0.id == automationID }) {
            return match
        }
        return coordinator.automations.first
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                IOSContinueOnDesktopBanner(
                    detail: IOSL10n.string("ios.p11.readOnlyDetail", locale: locale),
                    locale: locale
                )

                if let automation {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(automation.name).font(.ghTitle)
                            Spacer()
                            GuildStatusBadge(automation.autonomyLevel, tone: .info)
                        }
                        Text(automation.triggerSummary).font(.ghCaption).foregroundStyle(Color.ghTextSecondary)
                        ForEach(Array(automation.steps.enumerated()), id: \.offset) { idx, step in
                            Text("\(idx + 1). \(step)").font(.ghBodyCompact)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p11.title", locale: locale))
    }
}

// MARK: - P13 Library (Agents / Skills / Prompts)

public struct IOSLibraryView: View {
    public let coordinator: IOSAppCoordinator
    @State private var selectedKind: IOSLibraryItem.Kind = .agent

    public init(coordinator: IOSAppCoordinator) {
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Picker("Kind", selection: $selectedKind) {
                    Text(IOSL10n.string("ios.p13.tab.agents", locale: locale)).tag(IOSLibraryItem.Kind.agent)
                    Text(IOSL10n.string("ios.p13.tab.skills", locale: locale)).tag(IOSLibraryItem.Kind.skill)
                    Text(IOSL10n.string("ios.p13.tab.prompts", locale: locale)).tag(IOSLibraryItem.Kind.prompt)
                }
                .pickerStyle(.segmented)

                ForEach(coordinator.libraryItems.filter { $0.kind == selectedKind }) { item in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack {
                            Text(item.name).font(.ghHeadline).foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge("\(item.usageCount)x", tone: .neutral)
                        }
                        Text(item.summary).font(.ghBodyCompact).foregroundStyle(Color.ghTextSecondary)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p13.title", locale: locale))
    }
}

// MARK: - P26 Stage Archive

public struct IOSStageArchiveView: View {
    public let projectID: String?
    public let coordinator: IOSAppCoordinator

    public init(projectID: String? = nil, coordinator: IOSAppCoordinator) {
        self.projectID = projectID
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.archive.swiftUIImage.foregroundStyle(Color.ghStatusSuccess)
                    Text(IOSL10n.string("ios.p26.foreverRetention", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .guildCardStyle()

                let filtered = coordinator.stageArchives.filter { projectID == nil || $0.projectID == projectID }
                ForEach(filtered) { stage in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(stage.stageName).font(.ghHeadline)
                            Spacer()
                            GuildStatusBadge(stage.closed ? "Closed" : "Open", tone: stage.closed ? .success : .info)
                        }
                        ForEach(stage.documents, id: \.name) { doc in
                            HStack {
                                Text(doc.name).font(.ghBodyCompact)
                                Spacer()
                                GuildStatusBadge(doc.status, tone: doc.status == "present" ? .success : .warning)
                            }
                        }
                        Text("Snapshot: \(stage.snapshotID)")
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextMuted)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p26.title", locale: locale))
    }
}
