// GuildHallMacCore — P04 Project overview ViewModel: project header, guild.yaml summary, role badge,
// filterable threads (All / Active / Shared / My Private / Archived), branch locks, recent builds & PRs.
// Spec: Dev Plan §7.4, §14.1, §22 WP-141; Master Plan 19.3, R25, R29, R50, D2.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// Filter tabs for the P04 Project overview thread list.
public enum ProjectThreadFilter: String, CaseIterable, Sendable, Identifiable {
    case all
    case active
    case shared
    case myPrivate
    case archived

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.project.threads.filter.all"
        case .active: return "mac.project.threads.filter.active"
        case .shared: return "mac.project.threads.filter.shared"
        case .myPrivate: return "mac.project.threads.filter.myPrivate"
        case .archived: return "mac.project.threads.filter.archived"
        }
    }
}

/// Summary of `guild.yaml` and repo metadata shown on P04 Project overview (R25).
public struct ProjectGuildYamlSummary: Sendable, Equatable {
    public let defaultBranch: String
    public let defaultBackend: String
    public let stage: String
    public let repositoryIDs: [String]
    public let feishuSyncEnabled: Bool
    public let departmentID: String
}

/// Active branch lock item shown on P04 Project overview.
public struct ProjectBranchLockItem: Identifiable, Sendable, Equatable {
    public let id: String
    public let resource: String
    public let holderTurnID: String
    public let holderThreadID: String
    public let holderMemberName: String
    public let fencingToken: Int64
    public let expired: Bool
}

/// Recent pull-request side effect shown on P04 Project overview.
public struct ProjectPullRequestItem: Identifiable, Sendable, Equatable {
    public let id: String
    public let threadID: String
    public let target: String
    public let state: String
    public let result: String
    public let updatedAt: Int64
}

/// Snapshot payload returned by `ProjectService.GetOverview` for P04 KPI counters and nullable budget (R50).
public struct ProjectOverviewMetrics: Sendable, Equatable {
    public let openThreads: Int32
    public let runningTurns: Int32
    public let queuedJobs: Int32
    public let openBacklogItems: Int32
    public let missingDocuments: Int32
    public let spendMicro: Int64
    public let capMicro: Int64?   // nil = Unlimited (R50)
    public let memberCount: Int
}

/// Injectable RPC service protocol for P04 Project overview loading (enables deterministic unit tests).
public protocol ProjectOverviewServiceClient: Sendable {
    func getOverview(projectID: String) async throws -> Guildhall_V1_GetOverviewResponse
    func listLocks() async throws -> [Guildhall_V1_Lock]
}

public struct RPCProjectOverviewServiceClient: ProjectOverviewServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getOverview(projectID: String) async throws -> Guildhall_V1_GetOverviewResponse {
        try await rpc.getProjectOverview(projectID: projectID)
    }

    public func listLocks() async throws -> [Guildhall_V1_Lock] {
        let resp = try await rpc.listLocks()
        return resp.locks
    }
}

/// Main-actor observable ViewModel for P04 Project overview.
@Observable
@MainActor
public final class ProjectOverviewViewModel {
    public let projectID: String
    public let appStore: AppStore
    public let timeZone: TimeZone
    private let service: (any ProjectOverviewServiceClient)?

    public var selectedFilter: ProjectThreadFilter = .all
    public var searchQuery: String = ""
    public var isLoading: Bool = false
    public var errorMessage: String?

    public private(set) var overviewMetrics: ProjectOverviewMetrics?
    public private(set) var rpcLocks: [ProjectBranchLockItem] = []
    public private(set) var rpcPullRequests: [ProjectPullRequestItem] = []

    public init(
        projectID: String,
        appStore: AppStore,
        service: (any ProjectOverviewServiceClient)? = nil,
        timeZone: TimeZone = .current
    ) {
        self.projectID = projectID
        self.appStore = appStore
        self.timeZone = timeZone
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCProjectOverviewServiceClient(rpc: rpc)
        } else {
            self.service = nil
        }
    }

    public var project: ProjectRecord? {
        if let live = appStore.projectStore.projectStates[StreamTopic.project(projectID)]?.project {
            return live
        }
        return appStore.projectStore.projects.first(where: { $0.id == projectID })
    }

    public var guildYamlSummary: ProjectGuildYamlSummary {
        let proj = project
        let inferredBranch = allProjectThreads.first(where: { !$0.branch.isEmpty })?.branch ?? "main"
        return ProjectGuildYamlSummary(
            defaultBranch: inferredBranch,
            defaultBackend: proj?.defaultBackend.isEmpty == false ? proj!.defaultBackend : "hermes",
            stage: proj?.stage ?? "",
            repositoryIDs: proj?.repositoryIDs ?? [],
            feishuSyncEnabled: !(proj?.feishuGroupID.isEmpty ?? true) || !(proj?.feishuBaseApp.isEmpty ?? true),
            departmentID: proj?.departmentID ?? ""
        )
    }

    /// Computes the highest effective V6 role badge for the signed-in member in this project (R29).
    public func effectiveRoleBadge(locale: GuildLocale) -> (label: String, roleKey: String) {
        let member = appStore.currentMember
        if appStore.isOwner || (member?.isOwner ?? false) {
            return (MacL10n.string("role.owner", locale: locale), "owner")
        }

        let projectScope = "project:\(projectID)"
        let deptScope = project.flatMap { $0.departmentID.isEmpty ? nil : "department:\($0.departmentID)" }

        var applicableRoles = appStore.effectiveRoleNames
        if let grants = member?.roles {
            for grant in grants {
                if grant.scope.isEmpty
                    || grant.scope == "all"
                    || grant.scope == projectScope
                    || (deptScope != nil && grant.scope == deptScope)
                {
                    applicableRoles.insert(grant.role)
                }
            }
        }

        let precedence: [(Guildhall_V1_Role, String)] = [
            (.superAdmin, "super_admin"),
            (.admin, "admin"),
            (.deptLead, "dept_lead"),
            (.lead, "lead"),
            (.releaseManager, "release_manager"),
            (.executive, "executive"),
            (.developer, "developer"),
            (.builder, "builder"),
            (.member, "member"),
        ]
        for (protoRole, slug) in precedence {
            if applicableRoles.contains(protoRole.protoEnumName) || applicableRoles.contains(slug) {
                return (MacL10n.string("role.\(slug)", locale: locale), slug)
            }
        }
        return (MacL10n.string("role.member", locale: locale), "member")
    }

    // MARK: - Filterable Threads (All / Active / Shared / My Private / Archived)

    /// All threads in this project visible to the signed-in member (enforcing D2 private-thread isolation).
    public var allProjectThreads: [ThreadRecord] {
        let memberID = appStore.currentMember?.id ?? ""
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        var byID: [String: ThreadRecord] = [:]

        for thread in appStore.projectStore.threadsByProject[projectID] ?? [] {
            byID[thread.id] = thread
        }
        if let live = appStore.projectStore.projectStates[StreamTopic.project(projectID)], live.base.hasSnapshot {
            for thread in live.threads {
                byID[thread.id] = thread
            }
        }
        for thread in appStore.inboxStore.state.myThreads where thread.projectID == projectID {
            byID[thread.id] = thread
        }

        return byID.values
            .filter { thread in
                if thread.visibility == privateVis {
                    return memberID.isEmpty || thread.creatorID.isEmpty || thread.creatorID == memberID
                }
                return true
            }
            .sorted { lhs, rhs in
                if lhs.updatedAt != rhs.updatedAt {
                    return lhs.updatedAt > rhs.updatedAt
                }
                return lhs.id < rhs.id
            }
    }

    public var filteredThreads: [ThreadRecord] {
        let archived = Guildhall_V1_ThreadStatus.archived.protoEnumName
        let done = Guildhall_V1_ThreadStatus.done.protoEnumName
        let sharedVis = Guildhall_V1_ThreadVisibility.shared.protoEnumName
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName

        let q = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()

        return allProjectThreads.filter { thread in
            let matchesFilter: Bool
            switch selectedFilter {
            case .all:
                matchesFilter = true
            case .active:
                matchesFilter = thread.status != archived && thread.status != done
            case .shared:
                matchesFilter = thread.visibility == sharedVis || thread.visibility.isEmpty
            case .myPrivate:
                matchesFilter = thread.visibility == privateVis
            case .archived:
                matchesFilter = thread.status == archived || thread.status == done
            }
            guard matchesFilter else { return false }

            if !q.isEmpty {
                let haystack = "\(thread.title) \(thread.branch) \(thread.id)".lowercased()
                return haystack.contains(q)
            }
            return true
        }
    }

    public func threadCount(for filter: ProjectThreadFilter) -> Int {
        let archived = Guildhall_V1_ThreadStatus.archived.protoEnumName
        let done = Guildhall_V1_ThreadStatus.done.protoEnumName
        let sharedVis = Guildhall_V1_ThreadVisibility.shared.protoEnumName
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        switch filter {
        case .all:
            return allProjectThreads.count
        case .active:
            return allProjectThreads.filter { $0.status != archived && $0.status != done }.count
        case .shared:
            return allProjectThreads.filter { $0.visibility == sharedVis || $0.visibility.isEmpty }.count
        case .myPrivate:
            return allProjectThreads.filter { $0.visibility == privateVis }.count
        case .archived:
            return allProjectThreads.filter { $0.status == archived || $0.status == done }.count
        }
    }

    // MARK: - Active Branch Locks, Recent Build Jobs & PRs

    public var activeBranchLocks: [ProjectBranchLockItem] {
        let projectThreadIDs = Set(allProjectThreads.map(\.id))
        let repoIDs = Set(project?.repositoryIDs ?? [])
        var byResource: [String: ProjectBranchLockItem] = [:]

        for lock in rpcLocks {
            let belongsToProject = projectThreadIDs.contains(lock.holderThreadID)
                || repoIDs.contains(where: { lock.resource.contains($0) })
                || lock.resource.contains(projectID)
            if belongsToProject {
                byResource[lock.resource] = lock
            }
        }

        for (tid, tState) in appStore.threadStore.statesByThreadID {
            guard projectThreadIDs.contains(tid) || tState.thread?.projectID == projectID else { continue }
            for lock in tState.locks where lock.state != "released" {
                byResource[lock.resource] = ProjectBranchLockItem(
                    id: "\(lock.resource):\(lock.fencingToken)",
                    resource: lock.resource,
                    holderTurnID: lock.holderTurnID,
                    holderThreadID: tid,
                    holderMemberName: "",
                    fencingToken: lock.fencingToken,
                    expired: lock.state == "expired"
                )
            }
        }

        return byResource.values.sorted { $0.resource < $1.resource }
    }

    public func recentBuildJobs(locale: GuildLocale, nowMs: Int64? = nil) -> [HomeJobRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let window = appStore.hubStatusStore.hubState.status?.window
        let queueManual = appStore.buildQueueStore.state.status?.manualWindow
        let projName = project?.name ?? projectID

        var byID: [String: BuildJobRecord] = [:]
        for job in appStore.inboxStore.state.myJobs where job.projectID == projectID {
            byID[job.id] = job
        }
        for job in appStore.buildQueueStore.state.jobs where job.projectID == projectID {
            byID[job.id] = job
        }
        for (_, tState) in appStore.threadStore.statesByThreadID {
            for job in tState.jobs where job.projectID == projectID {
                if byID[job.id] == nil {
                    byID[job.id] = job
                }
            }
        }

        return byID.values
            .sorted { lhs, rhs in
                let lActive = BuildJobPresentation.isActiveState(lhs.state)
                let rActive = BuildJobPresentation.isActiveState(rhs.state)
                if lActive != rActive { return lActive }
                let lTime = lhs.endedAt ?? lhs.startedAt ?? lhs.enqueuedAt
                let rTime = rhs.endedAt ?? rhs.startedAt ?? rhs.enqueuedAt
                return lTime > rTime
            }
            .prefix(8)
            .map { job in
                BuildJobPresentation.makeRow(
                    job: job,
                    projectName: projName,
                    window: window,
                    queueManualWindow: queueManual,
                    locale: locale,
                    nowMs: now,
                    timeZone: timeZone
                )
            }
    }

    public var recentPullRequests: [ProjectPullRequestItem] {
        let projectThreadIDs = Set(allProjectThreads.map(\.id))
        var byID: [String: ProjectPullRequestItem] = [:]

        for pr in rpcPullRequests {
            byID[pr.id] = pr
        }
        for (tid, tState) in appStore.threadStore.statesByThreadID {
            guard projectThreadIDs.contains(tid) || tState.thread?.projectID == projectID else { continue }
            for effect in tState.sideEffects where effect.kind == "github.pr" {
                byID[effect.id] = ProjectPullRequestItem(
                    id: effect.id,
                    threadID: effect.threadID.isEmpty ? tid : effect.threadID,
                    target: effect.target,
                    state: effect.state,
                    result: effect.result,
                    updatedAt: effect.updatedAt
                )
            }
        }

        return byID.values.sorted { $0.updatedAt > $1.updatedAt }
    }

    public var effectiveOpenThreadsCount: Int32 {
        overviewMetrics?.openThreads ?? Int32(threadCount(for: .active))
    }

    public var effectiveQueuedJobsCount: Int32 {
        if let m = overviewMetrics { return m.queuedJobs }
        let jobs = appStore.buildQueueStore.state.jobs.filter {
            $0.projectID == projectID && BuildJobPresentation.isActiveState($0.state)
        }
        return Int32(jobs.count)
    }

    public var effectiveBacklogCount: Int32 {
        overviewMetrics?.openBacklogItems
            ?? Int32(appStore.projectStore.projectStates[StreamTopic.project(projectID)]?.backlog.count ?? 0)
    }

    /// Loads live overview KPIs, project threads, and branch locks from the hub when connected.
    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }

        await appStore.openProject(projectID)

        if let service {
            do {
                let resp = try await service.getOverview(projectID: projectID)
                self.overviewMetrics = ProjectOverviewMetrics(
                    openThreads: resp.openThreads,
                    runningTurns: resp.runningTurns,
                    queuedJobs: resp.queuedJobs,
                    openBacklogItems: resp.openBacklogItems,
                    missingDocuments: resp.missingDocuments,
                    spendMicro: resp.spendMicro,
                    capMicro: resp.hasCapMicro ? resp.capMicro : nil,
                    memberCount: resp.members.count
                )
                if resp.hasProject {
                    var projects = appStore.projectStore.projects
                    let updated = ProjectRecord.from(resp.project)
                    if let idx = projects.firstIndex(where: { $0.id == updated.id }) {
                        projects[idx] = updated
                    } else {
                        projects.append(updated)
                    }
                    appStore.projectStore.replaceProjects(projects)
                }
            } catch {
                self.errorMessage = error.localizedDescription
            }

            if let locks = try? await service.listLocks() {
                self.rpcLocks = locks.map { lock in
                    ProjectBranchLockItem(
                        id: "\(lock.resource):\(lock.fencingToken)",
                        resource: lock.resource,
                        holderTurnID: lock.holderTurnID,
                        holderThreadID: lock.holderThreadID,
                        holderMemberName: lock.hasHolderMember ? lock.holderMember.name : "",
                        fencingToken: lock.fencingToken,
                        expired: lock.expired
                    )
                }
            }
        }
    }
}
