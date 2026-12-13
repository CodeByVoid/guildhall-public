// GuildHallMacCore — P03 Projects ViewModel: search, department grouping, repo/thread/build/PR badges.
// Spec: Dev Plan §7.4, §14.1, §22 WP-141; Master Plan 19.3, D2.

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitState
import Observation

/// Display layout toggle for P03 Projects.
public enum ProjectsLayoutMode: String, CaseIterable, Sendable, Identifiable {
    case grid
    case list

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .grid: return "mac.projects.viewMode.grid"
        case .list: return "mac.projects.viewMode.list"
        }
    }
}

/// Aggregated live metrics and metadata for a single project card/row in P03 Projects.
public struct ProjectListItemModel: Identifiable, Sendable, Equatable {
    public let id: String
    public let project: ProjectRecord
    public let departmentKey: String
    public let departmentLabel: String
    public let repositoryCount: Int
    public let primaryRepository: String?
    public let activeThreadCount: Int
    public let sharedThreadCount: Int
    public let myPrivateThreadCount: Int
    public let openBuildCount: Int
    public let openPRCount: Int
    public let openBacklogCount: Int
}

/// One department section in P03 Projects.
public struct ProjectDepartmentGroup: Identifiable, Sendable, Equatable {
    public let id: String
    public let title: String
    public let items: [ProjectListItemModel]
}

/// Main-actor observable ViewModel for P03 Projects.
@Observable
@MainActor
public final class ProjectsViewModel {
    public let appStore: AppStore
    public var searchQuery: String = ""
    public var selectedDepartmentID: String? = nil
    public var selectedStage: String? = nil
    public var onlyWithActiveBuilds: Bool = false
    public var groupByDepartment: Bool = true
    public var layoutMode: ProjectsLayoutMode = .grid
    public var isRefreshing: Bool = false
    public var lastError: String?

    public init(appStore: AppStore) {
        self.appStore = appStore
    }

    /// Distinct department identifiers across loaded projects (sorted deterministically).
    public var availableDepartments: [String] {
        var set = Set<String>()
        for project in appStore.projectStore.projects where !project.departmentID.isEmpty {
            set.insert(project.departmentID)
        }
        return set.sorted()
    }

    /// Distinct archive stages across loaded projects.
    public var availableStages: [String] {
        var set = Set<String>()
        for project in appStore.projectStore.projects where !project.stage.isEmpty {
            set.insert(project.stage)
        }
        return set.sorted()
    }

    public var hasActiveFilters: Bool {
        !searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || selectedDepartmentID != nil
            || selectedStage != nil
            || onlyWithActiveBuilds
    }

    public func clearFilters() {
        searchQuery = ""
        selectedDepartmentID = nil
        selectedStage = nil
        onlyWithActiveBuilds = false
    }

    /// Computes enriched `ProjectListItemModel` entries matching the active search & filter controls.
    public func filteredItems(locale: GuildLocale) -> [ProjectListItemModel] {
        let memberID = appStore.currentMember?.id ?? ""
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        let archived = Guildhall_V1_ThreadStatus.archived.protoEnumName
        let done = Guildhall_V1_ThreadStatus.done.protoEnumName

        let rawQuery = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let tokens = rawQuery.split(whereSeparator: { $0.isWhitespace }).map(String.init)

        let allJobs = combinedJobs()

        let models: [ProjectListItemModel] = appStore.projectStore.projects.compactMap { project in
            if let deptFilter = selectedDepartmentID, project.departmentID != deptFilter {
                return nil
            }
            if let stageFilter = selectedStage, project.stage != stageFilter {
                return nil
            }

            let threads = visibleThreads(for: project.id, memberID: memberID)
            let activeThreads = threads.filter { $0.status != archived && $0.status != done }
            let privateCount = activeThreads.filter { $0.visibility == privateVis }.count
            let sharedCount = activeThreads.count - privateCount

            let openBuilds = allJobs.filter {
                $0.projectID == project.id && BuildJobPresentation.isActiveState($0.state)
            }.count

            if onlyWithActiveBuilds && openBuilds == 0 {
                return nil
            }

            let openPRs = countOpenPRs(for: project.id, threadIDs: Set(threads.map(\.id)))
            let openBacklog = appStore.projectStore.projectStates[StreamTopic.project(project.id)]?.backlog.count ?? 0

            let deptKey = project.departmentID.isEmpty ? "_ungrouped" : project.departmentID
            let deptLabel = project.departmentID.isEmpty
                ? MacL10n.string("mac.projects.filter.ungrouped", locale: locale)
                : project.departmentID

            if !tokens.isEmpty {
                let haystack = ([
                    project.name,
                    project.id,
                    project.stage,
                    project.defaultBackend,
                    project.departmentID,
                    deptLabel,
                ] + project.repositoryIDs)
                    .joined(separator: " ")
                    .lowercased()
                guard tokens.allSatisfy({ haystack.contains($0) }) else {
                    return nil
                }
            }

            return ProjectListItemModel(
                id: project.id,
                project: project,
                departmentKey: deptKey,
                departmentLabel: deptLabel,
                repositoryCount: project.repositoryIDs.count,
                primaryRepository: project.repositoryIDs.first,
                activeThreadCount: activeThreads.count,
                sharedThreadCount: sharedCount,
                myPrivateThreadCount: privateCount,
                openBuildCount: openBuilds,
                openPRCount: openPRs,
                openBacklogCount: openBacklog
            )
        }

        return models.sorted { lhs, rhs in
            if lhs.activeThreadCount != rhs.activeThreadCount {
                return lhs.activeThreadCount > rhs.activeThreadCount
            }
            return lhs.project.name.localizedCaseInsensitiveCompare(rhs.project.name) == .orderedAscending
        }
    }

    /// Groups filtered projects by department (or returns a single ungrouped section when `groupByDepartment == false`).
    public func groupedItems(locale: GuildLocale) -> [ProjectDepartmentGroup] {
        let items = filteredItems(locale: locale)
        guard !items.isEmpty else { return [] }
        guard groupByDepartment else {
            return [ProjectDepartmentGroup(
                id: "_all",
                title: MacL10n.string("page.p03.title", locale: locale),
                items: items
            )]
        }

        var buckets: [String: (title: String, items: [ProjectListItemModel])] = [:]
        for item in items {
            if var existing = buckets[item.departmentKey] {
                existing.items.append(item)
                buckets[item.departmentKey] = existing
            } else {
                buckets[item.departmentKey] = (item.departmentLabel, [item])
            }
        }

        return buckets
            .sorted { lhs, rhs in
                if lhs.key == "_ungrouped" { return false }
                if rhs.key == "_ungrouped" { return true }
                return lhs.value.title.localizedCaseInsensitiveCompare(rhs.value.title) == .orderedAscending
            }
            .map { ProjectDepartmentGroup(id: $0.key, title: $0.value.title, items: $0.value.items) }
    }

    public func refresh() async {
        guard let rpc = appStore.rpcClient else { return }
        isRefreshing = true
        lastError = nil
        defer { isRefreshing = false }
        await appStore.projectStore.loadProjects(rpc: rpc)
        for project in appStore.projectStore.projects {
            await appStore.projectStore.loadThreads(projectID: project.id, rpc: rpc)
        }
        lastError = appStore.projectStore.errorMessage
    }

    private func visibleThreads(for projectID: String, memberID: String) -> [ThreadRecord] {
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        var byID: [String: ThreadRecord] = [:]
        for t in appStore.projectStore.threadsByProject[projectID] ?? [] {
            byID[t.id] = t
        }
        if let live = appStore.projectStore.projectStates[StreamTopic.project(projectID)], live.base.hasSnapshot {
            for t in live.threads {
                byID[t.id] = t
            }
        }
        for t in appStore.inboxStore.state.myThreads where t.projectID == projectID {
            byID[t.id] = t
        }
        return byID.values.filter { thread in
            if thread.visibility == privateVis {
                return memberID.isEmpty || thread.creatorID.isEmpty || thread.creatorID == memberID
            }
            return true
        }
    }

    private func combinedJobs() -> [BuildJobRecord] {
        var byID: [String: BuildJobRecord] = [:]
        for job in appStore.inboxStore.state.myJobs { byID[job.id] = job }
        for job in appStore.buildQueueStore.state.jobs { byID[job.id] = job }
        return Array(byID.values)
    }

    private func countOpenPRs(for projectID: String, threadIDs: Set<String>) -> Int {
        var seen = Set<String>()
        for (tid, st) in appStore.threadStore.statesByThreadID {
            guard threadIDs.contains(tid) || st.thread?.projectID == projectID else { continue }
            for effect in st.sideEffects where effect.kind == "github.pr" {
                let discarded = Guildhall_V1_SideEffectState.discarded.protoEnumName
                if effect.state != discarded {
                    seen.insert(effect.id)
                }
            }
        }
        return seen.count
    }
}
