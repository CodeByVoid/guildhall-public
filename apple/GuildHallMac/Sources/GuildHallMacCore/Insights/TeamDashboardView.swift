// GuildHallMacCore — WP-220 P15 Team Dashboard (`TeamDashboardView`, `TeamDashboardViewModel`, `TeamDashboardServiceClient`).
// Features:
// - Powered by `TeamService.GetToday` & `TeamService.GetDrilldown`
// - Role-scoped (`lead`, `dept_lead`, `executive`, `admin`, `super_admin`)
// - Active time ON by default (`privacy.active_time.enabled == true`); replaced cleanly with
//   `"Active time is not recorded on this hub"` / `"本中枢未记录活跃时间"` when disabled
// - Strict D2 private-thread isolation (zero private thread IDs or text)

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

// MARK: - DTOs

public struct TeamMemberTodayItem: Sendable, Equatable, Identifiable {
    public var id: String { memberID }
    public let memberID: String
    public let name: String
    public let activeMinutes: Int32
    public let prompts: Int32
    public let turns: Int32
    public let jobs: Int32
    public let projectIDs: [String]
    public let focusUntilMs: Int64?

    public init(
        memberID: String,
        name: String,
        activeMinutes: Int32,
        prompts: Int32,
        turns: Int32,
        jobs: Int32,
        projectIDs: [String] = [],
        focusUntilMs: Int64? = nil
    ) {
        self.memberID = memberID
        self.name = name
        self.activeMinutes = activeMinutes
        self.prompts = prompts
        self.turns = turns
        self.jobs = jobs
        self.projectIDs = projectIDs
        self.focusUntilMs = focusUntilMs
    }

    public static func from(_ m: Guildhall_V1_TeamMemberToday) -> TeamMemberTodayItem {
        TeamMemberTodayItem(
            memberID: m.member.memberID,
            name: m.member.name,
            activeMinutes: m.activeMinutes,
            prompts: m.prompts,
            turns: m.turns,
            jobs: m.jobs,
            projectIDs: m.projectIds,
            focusUntilMs: m.hasFocusUntil ? m.focusUntil : nil
        )
    }
}

public struct TeamProjectTodayItem: Sendable, Equatable, Identifiable {
    public var id: String { projectID }
    public let projectID: String
    public let name: String
    public let turns: Int32
    public let jobs: Int32
    public let failedJobs: Int32
    public let spendMicro: Int64

    public init(
        projectID: String,
        name: String,
        turns: Int32,
        jobs: Int32,
        failedJobs: Int32,
        spendMicro: Int64
    ) {
        self.projectID = projectID
        self.name = name
        self.turns = turns
        self.jobs = jobs
        self.failedJobs = failedJobs
        self.spendMicro = spendMicro
    }

    public static func from(_ p: Guildhall_V1_TeamProjectToday) -> TeamProjectTodayItem {
        TeamProjectTodayItem(
            projectID: p.projectID,
            name: p.name,
            turns: p.turns,
            jobs: p.jobs,
            failedJobs: p.failedJobs,
            spendMicro: p.spendMicro
        )
    }
}

public struct TeamTodayResult: Sendable, Equatable {
    public let date: String
    public let members: [TeamMemberTodayItem]
    public let projects: [TeamProjectTodayItem]

    public init(date: String = "", members: [TeamMemberTodayItem] = [], projects: [TeamProjectTodayItem] = []) {
        self.date = date
        self.members = members
        self.projects = projects
    }
}

public struct TeamDrilldownDayItem: Sendable, Equatable, Identifiable {
    public var id: String { date }
    public let date: String
    public let activeMinutes: Int32
    public let prompts: Int32
    public let turns: Int32
    public let jobs: Int32
    public let spendMicro: Int64

    public init(date: String, activeMinutes: Int32, prompts: Int32, turns: Int32, jobs: Int32, spendMicro: Int64) {
        self.date = date
        self.activeMinutes = activeMinutes
        self.prompts = prompts
        self.turns = turns
        self.jobs = jobs
        self.spendMicro = spendMicro
    }

    public static func from(_ d: Guildhall_V1_DrilldownDay) -> TeamDrilldownDayItem {
        TeamDrilldownDayItem(
            date: d.date,
            activeMinutes: d.activeMinutes,
            prompts: d.prompts,
            turns: d.turns,
            jobs: d.jobs,
            spendMicro: d.spendMicro
        )
    }
}

public struct TeamDrilldownResult: Sendable, Equatable {
    public let subjectKind: String // "person" | "project"
    public let subjectID: String
    public let subjectLabel: String
    public let days: [TeamDrilldownDayItem]
    /// Strictly shared thread IDs only (D2 private-thread isolation).
    public let sharedThreadIDs: [String]

    public init(
        subjectKind: String,
        subjectID: String,
        subjectLabel: String,
        days: [TeamDrilldownDayItem],
        sharedThreadIDs: [String]
    ) {
        self.subjectKind = subjectKind
        self.subjectID = subjectID
        self.subjectLabel = subjectLabel
        self.days = days
        self.sharedThreadIDs = sharedThreadIDs
    }
}

// MARK: - Service Protocol, Live RPC & Fake

public protocol TeamDashboardServiceClient: Sendable {
    func getToday(date: String, departmentID: String) async throws -> TeamTodayResult
    func getDrilldown(personID: String, projectID: String) async throws -> TeamDrilldownResult
}

public final class RPCTeamDashboardServiceClient: TeamDashboardServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getToday(date: String, departmentID: String) async throws -> TeamTodayResult {
        let resp = try await rpc.getTeamToday(date: date, departmentID: departmentID)
        return TeamTodayResult(
            date: resp.date,
            members: resp.members.map(TeamMemberTodayItem.from),
            projects: resp.projects.map(TeamProjectTodayItem.from)
        )
    }

    public func getDrilldown(personID: String, projectID: String) async throws -> TeamDrilldownResult {
        let resp = try await rpc.getTeamDrilldown(person: personID, project: projectID)
        let isPerson = !personID.isEmpty
        return TeamDrilldownResult(
            subjectKind: isPerson ? "person" : "project",
            subjectID: isPerson ? personID : projectID,
            subjectLabel: isPerson ? personID : projectID,
            days: resp.days.map(TeamDrilldownDayItem.from),
            sharedThreadIDs: resp.threadIds
        )
    }
}

public actor FakeTeamDashboardServiceClient: TeamDashboardServiceClient {
    public var todayResult: TeamTodayResult
    public var drilldownsBySubject: [String: TeamDrilldownResult]
    public var shouldFail: Bool = false

    public init(date: String = DailyLogViewModel.todayDateString()) {
        self.todayResult = TeamTodayResult(
            date: date,
            members: [
                TeamMemberTodayItem(memberID: "mem_alice", name: "Alice", activeMinutes: 195, prompts: 34, turns: 28, jobs: 6, projectIDs: ["prj_core"]),
                TeamMemberTodayItem(memberID: "mem_bob", name: "Bob", activeMinutes: 140, prompts: 21, turns: 18, jobs: 4, projectIDs: ["prj_mobile"], focusUntilMs: 1_797_130_800_000),
            ],
            projects: [
                TeamProjectTodayItem(projectID: "prj_core", name: "Guild Hall Core", turns: 28, jobs: 6, failedJobs: 0, spendMicro: 12_400_000),
                TeamProjectTodayItem(projectID: "prj_mobile", name: "Mobile Apps", turns: 18, jobs: 4, failedJobs: 1, spendMicro: 8_100_000),
            ]
        )
        self.drilldownsBySubject = [
            "mem_alice": TeamDrilldownResult(
                subjectKind: "person",
                subjectID: "mem_alice",
                subjectLabel: "Alice",
                days: [
                    TeamDrilldownDayItem(date: date, activeMinutes: 195, prompts: 34, turns: 28, jobs: 6, spendMicro: 12_400_000),
                ],
                sharedThreadIDs: ["thr_shared_1", "thr_shared_2"]
            ),
            "prj_core": TeamDrilldownResult(
                subjectKind: "project",
                subjectID: "prj_core",
                subjectLabel: "Guild Hall Core",
                days: [
                    TeamDrilldownDayItem(date: date, activeMinutes: 195, prompts: 34, turns: 28, jobs: 6, spendMicro: 12_400_000),
                ],
                sharedThreadIDs: ["thr_shared_1"]
            ),
        ]
    }

    public func getToday(date: String, departmentID: String) async throws -> TeamTodayResult {
        _ = departmentID
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Team dashboard unavailable")
        }
        return TeamTodayResult(
            date: date.isEmpty ? todayResult.date : date,
            members: todayResult.members,
            projects: todayResult.projects
        )
    }

    public func getDrilldown(personID: String, projectID: String) async throws -> TeamDrilldownResult {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Drilldown unavailable")
        }
        let key = !personID.isEmpty ? personID : projectID
        if let found = drilldownsBySubject[key] {
            return found
        }
        return TeamDrilldownResult(
            subjectKind: !personID.isEmpty ? "person" : "project",
            subjectID: key,
            subjectLabel: key,
            days: [TeamDrilldownDayItem(date: todayResult.date, activeMinutes: 120, prompts: 15, turns: 12, jobs: 3, spendMicro: 5_000_000)],
            sharedThreadIDs: ["thr_shared_1"]
        )
    }
}

// MARK: - ViewModel

@Observable
@MainActor
public final class TeamDashboardViewModel {
    public let appStore: AppStore
    private let service: any TeamDashboardServiceClient

    public var selectedDate: String
    public var departmentFilter: String = ""
    public var today: TeamTodayResult = TeamTodayResult()
    public var selectedDrilldown: TeamDrilldownResult?
    public private(set) var isLoading: Bool = false
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        initialSubjectID: String? = nil,
        date: String? = nil,
        service: (any TeamDashboardServiceClient)? = nil
    ) {
        let resolvedDate = date ?? DailyLogViewModel.todayDateString()
        self.appStore = appStore
        self.selectedDate = resolvedDate
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCTeamDashboardServiceClient(rpc: rpc)
        } else {
            self.service = FakeTeamDashboardServiceClient(date: resolvedDate)
        }
        if let subject = initialSubjectID, !subject.isEmpty {
            let isProject = subject.hasPrefix("prj_")
            self.selectedDrilldown = TeamDrilldownResult(
                subjectKind: isProject ? "project" : "person",
                subjectID: subject,
                subjectLabel: subject,
                days: [],
                sharedThreadIDs: []
            )
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var canViewTeamDashboard: Bool {
        roleSet.canViewTeamDashboard
    }

    /// Live `privacy.active_time.enabled` state (ON by default per V6 / WP-185 / WP-220).
    public var isActiveTimeEnabled: Bool {
        appStore.activeTimeEnabled
    }

    public func load() async {
        guard canViewTeamDashboard else { return }
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            self.today = try await service.getToday(date: selectedDate, departmentID: departmentFilter)
            if let existing = selectedDrilldown, !existing.subjectID.isEmpty {
                await openDrilldown(subjectID: existing.subjectID, isProject: existing.subjectKind == "project")
            }
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    public func openDrilldown(subjectID: String, isProject: Bool) async {
        guard canViewTeamDashboard else { return }
        do {
            let raw = try await service.getDrilldown(
                personID: isProject ? "" : subjectID,
                projectID: isProject ? subjectID : ""
            )
            // Enforce D2 private-thread exclusion client-side as defense-in-depth.
            let privateIDs = Set(
                appStore.projectStore.threadsByProject.values
                    .flatMap { $0 }
                    .filter { $0.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName }
                    .map(\.id)
            )
            let filteredThreads = raw.sharedThreadIDs.filter { !privateIDs.contains($0) }
            let friendlyLabel: String
            if isProject {
                friendlyLabel = today.projects.first(where: { $0.projectID == subjectID })?.name ?? raw.subjectLabel
            } else {
                friendlyLabel = today.members.first(where: { $0.memberID == subjectID })?.name ?? raw.subjectLabel
            }
            self.selectedDrilldown = TeamDrilldownResult(
                subjectKind: raw.subjectKind,
                subjectID: raw.subjectID,
                subjectLabel: friendlyLabel,
                days: raw.days,
                sharedThreadIDs: filteredThreads
            )
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    public func shiftDay(by offsetDays: Int) async {
        let fmt = DateFormatter()
        fmt.calendar = Calendar(identifier: .gregorian)
        fmt.locale = Locale(identifier: "en_US_POSIX")
        fmt.dateFormat = "yyyy-MM-dd"
        guard let current = fmt.date(from: selectedDate),
              let shifted = Calendar(identifier: .gregorian).date(byAdding: .day, value: offsetDays, to: current)
        else { return }
        selectedDate = fmt.string(from: shifted)
        await load()
    }

    /// Testable rendered copy inventory for active-time on/off, bilingual & D2 assertions.
    public func renderedAuditStrings(locale: GuildLocale) -> [String] {
        var lines: [String] = [
            MacL10n.string("page.p15.title", locale: locale),
            MacL10n.string("mac.analytics.privateExcluded", locale: locale),
        ]
        if isActiveTimeEnabled {
            lines.append(MacL10n.string("ledger.activeTime", locale: locale))
            for m in today.members {
                lines.append("\(m.name): \(m.activeMinutes) min")
            }
        } else {
            lines.append(MacL10n.string("mac.privacy.activeTimeNotRecorded", locale: locale))
        }
        if let drill = selectedDrilldown {
            lines.append(drill.subjectLabel)
            lines.append(contentsOf: drill.sharedThreadIDs)
        }
        return lines
    }
}

// MARK: - SwiftUI View (P15 Team Dashboard)

public struct TeamDashboardView: View {
    @Bindable public var viewModel: TeamDashboardViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: TeamDashboardViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void = { _ in }
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            if !viewModel.canViewTeamDashboard {
                GuildEmptyStateView(
                    icon: .lock,
                    title: MacL10n.string("page.p15.title", locale: locale),
                    detail: MacL10n.string("mac.team.accessDenied", locale: locale)
                )
            } else if let err = viewModel.errorMessage {
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [MacL10n.string("page.p15.title", locale: locale), err]),
                    details: err,
                    locale: locale,
                    onRetry: { Task { await viewModel.load() } }
                )
            } else if viewModel.isLoading && viewModel.today.members.isEmpty && viewModel.today.projects.isEmpty {
                AdminTabLoadingSkeletonView(locale: locale)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        if !viewModel.isActiveTimeEnabled {
                            activeTimeDisabledBanner
                        }
                        membersCard
                        projectsCard
                        if let drill = viewModel.selectedDrilldown {
                            drilldownCard(drill)
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.load()
        }
    }

    private var headerBar: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p15.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.team.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            HStack(spacing: GuildTokens.Spacing.s1) {
                Button("←") { Task { await viewModel.shiftDay(by: -1) } }
                Text(viewModel.selectedDate)
                    .font(.ghMonoSmall)
                    .padding(.horizontal, GuildTokens.Spacing.s2)
                Button("→") { Task { await viewModel.shiftDay(by: 1) } }
            }
            Button(MacL10n.string("common.refresh", locale: locale)) {
                Task { await viewModel.load() }
            }
            .disabled(viewModel.isLoading)
        }
    }

    private var activeTimeDisabledBanner: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.privacy.swiftUIImage
                .foregroundStyle(Color.ghTextSecondary)
            Text(MacL10n.string("mac.privacy.activeTimeNotRecorded", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var membersCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.team.membersHeading", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.today.members.isEmpty {
                Text(MacL10n.string("mac.team.emptyMembers", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.today.members) { member in
                    Button {
                        Task { await viewModel.openDrilldown(subjectID: member.memberID, isProject: false) }
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s3) {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    Text(member.name)
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    if let focusUntil = member.focusUntilMs, focusUntil > 0 {
                                        GuildStatusBadge(MacL10n.string("mac.team.focusHold", locale: locale), tone: .info)
                                    }
                                }
                                Text(MacL10n.string(
                                    "mac.team.memberStats",
                                    locale: locale,
                                    args: [String(member.prompts), String(member.turns), String(member.jobs)]
                                ))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            }
                            Spacer()
                            if viewModel.isActiveTimeEnabled {
                                GuildStatusBadge(
                                    MacL10n.string("mac.ledger.activeMinutes", locale: locale, args: [String(member.activeMinutes)]),
                                    tone: .success
                                )
                            }
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(viewModel.selectedDrilldown?.subjectID == member.memberID ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .guildCardStyle()
    }

    private var projectsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.team.projectsHeading", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(viewModel.today.projects) { project in
                Button {
                    Task { await viewModel.openDrilldown(subjectID: project.projectID, isProject: true) }
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s3) {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(project.name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(MacL10n.string(
                                "mac.team.projectStats",
                                locale: locale,
                                args: [String(project.turns), String(project.jobs), String(project.failedJobs)]
                            ))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        Text(String(format: "$%.2f", Double(project.spendMicro) / 1_000_000.0))
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(viewModel.selectedDrilldown?.subjectID == project.projectID ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
            }
        }
        .guildCardStyle()
    }

    private func drilldownCard(_ drill: TeamDrilldownResult) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.team.drilldownTitle", locale: locale, args: [drill.subjectLabel]))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("common.close", locale: locale)) {
                    viewModel.selectedDrilldown = nil
                }
            }

            if !viewModel.isActiveTimeEnabled {
                Text(MacL10n.string("mac.privacy.activeTimeNotRecorded", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            ForEach(drill.days) { day in
                HStack(spacing: GuildTokens.Spacing.s3) {
                    Text(day.date)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextPrimary)
                    if viewModel.isActiveTimeEnabled {
                        GuildStatusBadge(
                            MacL10n.string("mac.ledger.activeMinutes", locale: locale, args: [String(day.activeMinutes)]),
                            tone: .success
                        )
                    }
                    Text(MacL10n.string("mac.team.memberStats", locale: locale, args: [String(day.prompts), String(day.turns), String(day.jobs)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                    Text(String(format: "$%.2f", Double(day.spendMicro) / 1_000_000.0))
                        .font(.ghMonoSmall)
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }

            if !drill.sharedThreadIDs.isEmpty {
                Text(MacL10n.string("mac.team.sharedThreadsHeading", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(drill.sharedThreadIDs, id: \.self) { thrID in
                        Button(thrID) {
                            onNavigate(.thread(threadID: thrID, scrollToSeq: nil))
                        }
                    }
                }
            }
        }
        .guildCardStyle(elevated: true)
    }
}
