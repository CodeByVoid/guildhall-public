// GuildHallMacCore — ViewModel for P18 Admin · Hub and operations (WP-145 + WP-187).
// Features:
// - 5 V6 tabs in exact order (Health & alerts, Queue & nodes, Storage/archive/backups, Walls, Diagnostics)
//   with per-member last-tab persistence in UserDefaults.
// - Always-visible Status Strip across ALL 5 tabs (neutral "8 GB baseline" chip, memory pressure,
//   disk % + class, UPS state, active alerts by severity, on-duty person or "No on-duty roster").
// - Live Alert Inbox synced with `hub` stream (< 1 s), filters, audited Ack/Assign/Add note/Resolve.
// - In-page Search (`⌘F`) across all 5 tabs grouped by tab with counts, "still loading" markers,
//   and Enter-to-jump.
// - All 4 mandatory states on every tab: Empty, Loading (skeleton after 150 ms), Error (Retry + Copy details),
//   Read-only (non-admins see values; controls disabled with "Admins only" tooltip).

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

/// Mandatory per-tab loading state supporting >150 ms skeleton transition (never blank!).
public enum AdminTabLoadState: Sendable, Equatable {
    case idle
    case loading(showSkeleton: Bool)
    case loaded
    case error(section: String, reason: String, details: String)

    public var isLoading: Bool {
        if case .loading = self { return true }
        return false
    }

    public var showsSkeleton: Bool {
        if case .loading(let show) = self { return show }
        return false
    }
}

/// Alert inbox state filter options (WP-187 step 3).
public enum AlertInboxStateFilter: String, CaseIterable, Sendable, Identifiable {
    case open
    case acknowledged
    case resolved
    case mine
    case all

    public var id: String { rawValue }
}

/// One searchable match surfaced by P18 `⌘F` in-page search.
public struct AdminSearchResultItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let tab: AdminHubTab
    public let title: String
    public let subtitle: String
    public let badge: String

    public init(id: String, tab: AdminHubTab, title: String, subtitle: String, badge: String) {
        self.id = id
        self.tab = tab
        self.title = title
        self.subtitle = subtitle
        self.badge = badge
    }
}

/// Grouped search results for one P18 tab (preserving "still loading" state while another tab loads).
public struct AdminSearchTabGroup: Sendable, Equatable, Identifiable {
    public var id: AdminHubTab { tab }
    public let tab: AdminHubTab
    public let items: [AdminSearchResultItem]
    public let isStillLoading: Bool

    public init(tab: AdminHubTab, items: [AdminSearchResultItem], isStillLoading: Bool) {
        self.tab = tab
        self.items = items
        self.isStillLoading = isStillLoading
    }
}

/// Pure presentation model for the always-visible P18 Status Strip (WP-187 step 2).
public struct AdminStatusStripSnapshot: Sendable, Equatable {
    public let profileLabel: String
    public let profileTone: GuildBadgeTone // ALWAYS .neutral per V6-13 / WP-145 / WP-187!
    public let memoryPressureLabel: String
    public let memoryPressureTone: GuildBadgeTone
    public let diskLabel: String
    public let diskTone: GuildBadgeTone
    public let upsLabel: String
    public let upsTone: GuildBadgeTone
    public let criticalAlerts: Int32
    public let warningAlerts: Int32
    public let infoAlerts: Int32
    public let onDutyLabel: String
    public let onDutyIsMissingRoster: Bool

    public var totalActiveAlerts: Int32 { criticalAlerts + warningAlerts + infoAlerts }
}

/// Pluggable view slots on P18 so WP-188, WP-189, WP-190, WP-191, and WP-320 drop cleanly into place
/// without rewriting the P18 shell or status strip.
public struct AdminHubSlotOverrides {
    public var exclusiveWindowSlot: (() -> AnyView)?
    public var addNodeWizardSlot: (() -> AnyView)?
    public var cloudRunnersSlot: (() -> AnyView)?
    public var archiveRemoteSlot: (() -> AnyView)?
    public var backupTargetsSlot: (() -> AnyView)?
    public var wallsPanelSlot: (() -> AnyView)?

    public init(
        exclusiveWindowSlot: (() -> AnyView)? = nil,
        addNodeWizardSlot: (() -> AnyView)? = nil,
        cloudRunnersSlot: (() -> AnyView)? = nil,
        archiveRemoteSlot: (() -> AnyView)? = nil,
        backupTargetsSlot: (() -> AnyView)? = nil,
        wallsPanelSlot: (() -> AnyView)? = nil
    ) {
        self.exclusiveWindowSlot = exclusiveWindowSlot
        self.addNodeWizardSlot = addNodeWizardSlot
        self.cloudRunnersSlot = cloudRunnersSlot
        self.archiveRemoteSlot = archiveRemoteSlot
        self.backupTargetsSlot = backupTargetsSlot
        self.wallsPanelSlot = wallsPanelSlot
    }
}

@Observable
@MainActor
public final class AdminHubViewModel {
    public static let lastTabDefaultsPrefix = "guildhall.mac.p18.lastTab."
    /// Swap wear warning threshold on 8 GB baseline hubs (20 GiB/day, Dev Plan §19 / Master Plan 21).
    public static let swapWearWarningBytesPerDay: Int64 = 20 * 1_073_741_824

    public let appStore: AppStore
    private let service: any AdminHubServiceClient
    private let userDefaults: UserDefaults?
    public let skeletonDelayNs: UInt64

    // Navigation & selection
    public var selectedTab: AdminHubTab
    public var highlightedItemID: String?
    public var searchQuery: String = ""
    public var isSearchBarPresented: Bool = false

    // Per-tab load states (mandatory Empty / Loading / Error / Read-only coverage)
    public private(set) var tabStates: [AdminHubTab: AdminTabLoadState] = [
        .health: .idle,
        .queue: .idle,
        .storage: .idle,
        .walls: .idle,
        .diagnostics: .idle,
    ]

    // Tab 1: Health & alerts
    public var hubDetail: AdminHubStatusDetail = AdminHubStatusDetail()
    public var fetchedAlerts: [AlertRecord] = []
    public var hermesProcesses: [AdminHermesProcessItem] = []
    public var hermesCap: Int32 = 1
    public var executors: [AdminExecutorItem] = []
    public var executorSlotsTotal: Int32 = 2
    public var locks: [AdminLockItem] = []
    public var missedJobs: [AdminMissedJobItem] = []
    public var watchdogEvents: [AdminWatchdogEventItem] = []
    public var assignableAdmins: [MemberRefState] = []
    public var alertStateFilter: AlertInboxStateFilter = .open
    public var alertSeverityFilter: String = "" // "" = all
    public var alertKindFilter: String = "" // "" = all

    // Tab 2: Queue & nodes
    public var queueJobs: [BuildJobRecord] = []
    public var queuePaused: Bool = false
    public var queuePausedBy: String = ""
    public var buildNodes: [BuildNodeRecord] = []
    public var nodeJobsRunByID: [String: Int] = [:]
    public var cloudRunners: [CloudRunnerRecord] = []
    public var latestNodeEnrolment: AdminNodeEnrolmentResult?

    // WP-188 Exclusive window editor state
    public var exclusiveWindowDraft: ExclusiveWindowConfig = ExclusiveWindowConfig()
    public var lastWindowSaveResult: SaveExclusiveWindowResult?

    // WP-191 Cloud runner test results
    public var cloudRunnerTestResultByID: [String: AdminCloudRunnerTestResult] = [:]

    // Tab 3: Storage, archive & backups
    public var cleanupRuns: [AdminCleanupRunItem] = []
    public var cleanupPolicyYAML: String = ""
    public var largestFolders: [AdminStorageFolderUsage] = []
    public var unsavedWorktrees: [AdminUnsavedWorktreeItem] = []
    public var archiveRemote: AdminArchiveRemoteSummary?
    public var backupTargets: [AdminBackupTargetSummary] = []

    // WP-189 Storage, Archive & Backups detailed state
    public var archiveRemoteDetail: AdminArchiveRemoteDetail?
    public var archiveTestResult: AdminTestResultItem?
    public var pendingArchiveHostKeyFingerprint: String?
    public var backupTargetDetails: [AdminBackupTargetDetail] = []
    public var backupTestResultByTargetID: [String: AdminTestResultItem] = [:]
    public var restoreDrills: [AdminRestoreDrillItem] = []

    // Tab 4: Walls (WP-320)
    public var walls: [AdminWallDeviceItem] = []
    public var selectedWallID: String?
    public var isWallPreviewVisible: Bool = false
    public var wallPreviewSnapshot: WallPreviewSnapshot?
    public var wallPreviewFrameCounter: Int = 0
    /// Localized `wall.pair.onHub` guidance when pairing from an 8 GB hub (NEVER contains raw `wall_on_hub`!).
    public var wallPairOnHubGuidance: String?

    // Tab 5: Diagnostics
    public var diagnosticsPolicy: AdminDiagnosticsPolicyState = AdminDiagnosticsPolicyState()
    public var clientErrorGroups: [AdminClientErrorGroupItem] = []
    public var selectedClientErrorGroup: AdminClientErrorGroupItem?
    public var diagnosticsPlatformFilter: String = ""
    public var diagnosticsVersionFilter: String = ""
    public var diagnosticsKindFilter: String = ""
    public var lastHubLogsExport: AdminHubLogsExportResult?

    // Shared UI feedback
    public private(set) var isMutating: Bool = false
    public var actionError: String?
    public var actionNotice: String?

    public init(
        appStore: AppStore,
        initialTab: AdminHubTab? = nil,
        highlightedAlertID: String? = nil,
        service: (any AdminHubServiceClient)? = nil,
        userDefaults: UserDefaults? = .standard,
        skeletonDelayNs: UInt64 = 150_000_000
    ) {
        self.appStore = appStore
        self.userDefaults = userDefaults
        self.skeletonDelayNs = skeletonDelayNs
        self.highlightedItemID = highlightedAlertID

        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCAdminHubServiceClient(rpc: rpc)
        } else {
            self.service = FakeAdminHubServiceClient()
        }

        let memberID = appStore.currentMember?.id ?? "anonymous"
        if let initialTab {
            self.selectedTab = initialTab
        } else if let savedRaw = userDefaults?.string(forKey: Self.lastTabDefaultsPrefix + memberID),
                  let saved = AdminHubTab(rawValue: savedRaw)
        {
            self.selectedTab = saved
        } else {
            self.selectedTab = .health
        }

        if let streamStatus = appStore.hubStatusStore.hubState.status {
            self.hubDetail.status = streamStatus
        }
    }

    // MARK: - Role & read-only enforcement (WP-187 step 9)

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var isAdmin: Bool { roleSet.isAdmin }
    public var isSuperAdmin: Bool { roleSet.isSuperAdmin }
    public var isReadOnly: Bool { !isAdmin }

    public func readOnlyTooltip(locale: GuildLocale) -> String {
        MacL10n.string("mac.admin.readOnlyTooltip", locale: locale)
    }

    /// Selects a P18 tab and remembers it per member (WP-187 step 1).
    public func selectTab(_ tab: AdminHubTab) {
        selectedTab = tab
        let memberID = appStore.currentMember?.id ?? "anonymous"
        userDefaults?.set(tab.rawValue, forKey: Self.lastTabDefaultsPrefix + memberID)
    }

    /// Reads the remembered last P18 tab for `memberID`.
    public static func rememberedTab(for memberID: String, userDefaults: UserDefaults? = .standard) -> AdminHubTab {
        if let raw = userDefaults?.string(forKey: lastTabDefaultsPrefix + memberID),
           let tab = AdminHubTab(rawValue: raw)
        {
            return tab
        }
        return .health
    }

    // MARK: - Live merged state (combines RPC + live `hub` stream < 1 s!)

    public var effectiveHubStatus: HubStatusState {
        if let live = appStore.hubStatusStore.hubState.status, live.sentAt >= hubDetail.status.sentAt {
            return live
        }
        return hubDetail.status
    }

    public var isLean8GBHub: Bool {
        let profile = effectiveHubStatus.profile
        if let name = profile?.name, name == Guildhall_V1_ProfileName.lean.protoEnumName {
            return true
        }
        if let bytes = profile?.memoryBytes, bytes > 0, bytes <= 9_000_000_000 {
            return true
        }
        return false
    }

    /// Alerts merged from both `ListAlerts` RPC and live `hub` stream (`alert.raised/acked/assigned/resolved`).
    /// Stream updates appear instantaneously (< 1 s)!
    public var mergedAlerts: [AlertRecord] {
        var byID: [String: AlertRecord] = [:]
        for a in fetchedAlerts {
            byID[a.id] = a
        }
        for live in appStore.hubStatusStore.hubState.openAlerts {
            if let existing = byID[live.id] {
                if live.lastSeenAt >= existing.lastSeenAt || live.count >= existing.count {
                    byID[live.id] = live
                }
            } else {
                byID[live.id] = live
            }
        }
        return byID.values.sorted { lhs, rhs in
            let p1 = alertSeverityRank(lhs.severity)
            let p2 = alertSeverityRank(rhs.severity)
            if p1 != p2 { return p1 < p2 }
            if lhs.lastSeenAt != rhs.lastSeenAt { return lhs.lastSeenAt > rhs.lastSeenAt }
            return lhs.id < rhs.id
        }
    }

    /// Filtered alert list for P18 › Health and alerts › Alert Inbox.
    public var filteredAlerts: [AlertRecord] {
        let openState = Guildhall_V1_AlertState.open.protoEnumName
        let ackedState = Guildhall_V1_AlertState.acked.protoEnumName
        let resolvedState = Guildhall_V1_AlertState.resolved.protoEnumName
        let myID = appStore.currentMember?.id ?? ""

        return mergedAlerts.filter { alert in
            switch alertStateFilter {
            case .open:
                guard alert.state == openState else { return false }
            case .acknowledged:
                guard alert.state == ackedState else { return false }
            case .resolved:
                guard alert.state == resolvedState else { return false }
            case .mine:
                guard alert.assignedTo?.memberID == myID || alert.routedTo?.memberID == myID else { return false }
            case .all:
                break
            }
            if !alertSeverityFilter.isEmpty && alert.severity != alertSeverityFilter {
                return false
            }
            if !alertKindFilter.isEmpty && alert.kind != alertKindFilter {
                return false
            }
            return true
        }
    }

    /// Build nodes merged from `ListBuildNodes` RPC and live `hub` stream (`node.state`).
    public var mergedNodes: [BuildNodeRecord] {
        var byID: [String: BuildNodeRecord] = [:]
        for n in buildNodes { byID[n.id] = n }
        for live in appStore.hubStatusStore.hubState.nodes {
            if let existing = byID[live.id] {
                if live.versionRow >= existing.versionRow { byID[live.id] = live }
            } else {
                byID[live.id] = live
            }
        }
        return byID.values.sorted { $0.name.localizedCaseInsensitiveCompare($1.name) == .orderedAscending }
    }

    /// Filtered client error groups for P18 › Diagnostics.
    public var filteredClientErrors: [AdminClientErrorGroupItem] {
        clientErrorGroups.filter { group in
            if !diagnosticsPlatformFilter.isEmpty && !group.platforms.contains(diagnosticsPlatformFilter) {
                return false
            }
            if !diagnosticsVersionFilter.isEmpty && !group.appVersions.contains(diagnosticsVersionFilter) {
                return false
            }
            if !diagnosticsKindFilter.isEmpty && group.sample.kind != diagnosticsKindFilter {
                return false
            }
            return true
        }
    }

    public var isSwapWearWarningVisible: Bool {
        let writes = effectiveHubStatus.memory?.swapWritesTodayBytes ?? 0
        return writes >= Self.swapWearWarningBytesPerDay
    }

    // MARK: - Always-Visible Status Strip Projection (WP-187 step 2)

    public func statusStripSnapshot(locale: GuildLocale) -> AdminStatusStripSnapshot {
        let status = effectiveHubStatus

        // 1. Profile chip — ALWAYS neutral tone (V6-13 / WP-145 / WP-187)!
        let profileLabel: String
        if let profile = status.profile {
            if !profile.displayKey.isEmpty {
                profileLabel = MacL10n.string(profile.displayKey, locale: locale)
            } else if !profile.displayName.isEmpty {
                profileLabel = profile.displayName
            } else if profile.name == Guildhall_V1_ProfileName.lean.protoEnumName {
                profileLabel = MacL10n.string("hub.profile.chip.lean", locale: locale)
            } else if profile.name == Guildhall_V1_ProfileName.standard.protoEnumName {
                profileLabel = MacL10n.string("hub.profile.chip.standard", locale: locale)
            } else {
                profileLabel = MacL10n.string("hub.profile.chip.plus", locale: locale)
            }
        } else {
            profileLabel = MacL10n.string("hub.profile.chip.lean", locale: locale)
        }

        // 2. Memory pressure
        let pressureRaw = status.memory?.pressure ?? Guildhall_V1_MemoryPressure.normal.protoEnumName
        let (memLabel, memTone): (String, GuildBadgeTone) = switch pressureRaw {
        case Guildhall_V1_MemoryPressure.critical.protoEnumName:
            (MacL10n.string("mac.admin.strip.memory.critical", locale: locale), .critical)
        case Guildhall_V1_MemoryPressure.warn.protoEnumName:
            (MacL10n.string("mac.admin.strip.memory.warn", locale: locale), .warning)
        default:
            (MacL10n.string("mac.admin.strip.memory.normal", locale: locale), .success)
        }

        // 3. Disk used % + disk class
        let diskPct = status.disk?.usedPercent ?? 0
        let diskClass = status.profile?.diskClass ?? "small"
        let diskLabel = MacL10n.string("mac.admin.strip.disk", locale: locale, args: [String(diskPct), diskClass])
        let diskLevel = status.disk?.level ?? 0
        let diskTone: GuildBadgeTone = diskLevel >= 3 ? .critical : (diskLevel >= 2 ? .warning : .neutral)

        // 4. UPS state
        let upsState = status.ups?.state ?? Guildhall_V1_UpsState.none.protoEnumName
        let upsPct = status.ups?.percent ?? 0
        let (upsLabel, upsTone): (String, GuildBadgeTone) = switch upsState {
        case Guildhall_V1_UpsState.onBattery.protoEnumName:
            (MacL10n.string("admin.strip.ups.battery", locale: locale, args: [String(upsPct)]), .critical)
        case Guildhall_V1_UpsState.draining.protoEnumName, Guildhall_V1_UpsState.flushing.protoEnumName:
            (MacL10n.string("admin.strip.ups.draining", locale: locale), .critical)
        case Guildhall_V1_UpsState.normal.protoEnumName:
            (MacL10n.string("admin.strip.ups.mains", locale: locale), .success)
        default:
            (MacL10n.string("admin.strip.ups.none", locale: locale), .neutral)
        }

        // 5. Active alerts count by severity
        let resolvedState = Guildhall_V1_AlertState.resolved.protoEnumName
        let activeAlerts = mergedAlerts.filter { $0.state != resolvedState }
        let critCount = Int32(activeAlerts.filter { $0.severity == Guildhall_V1_AlertSeverity.critical.protoEnumName }.count)
        let warnCount = Int32(activeAlerts.filter { $0.severity == Guildhall_V1_AlertSeverity.warning.protoEnumName }.count)
        let infoCount = Int32(activeAlerts.filter { $0.severity == Guildhall_V1_AlertSeverity.info.protoEnumName }.count)

        let finalCrit = max(critCount, status.alerts?.critical ?? 0)
        let finalWarn = max(warnCount, status.alerts?.warning ?? 0)
        let finalInfo = max(infoCount, status.alerts?.info ?? 0)

        // 6. On-duty person or warning "No on-duty roster"
        let onDuty = appStore.hubStatusStore.hubState.onDuty ?? status.onDuty
        let onDutyLabel: String
        let missingRoster: Bool
        if let primary = onDuty?.primary, !primary.name.isEmpty {
            onDutyLabel = MacL10n.string("mac.admin.strip.onDutyName", locale: locale, args: [primary.name])
            missingRoster = false
        } else {
            onDutyLabel = MacL10n.string("admin.strip.noRoster", locale: locale)
            missingRoster = true
        }

        return AdminStatusStripSnapshot(
            profileLabel: profileLabel,
            profileTone: .neutral,
            memoryPressureLabel: memLabel,
            memoryPressureTone: memTone,
            diskLabel: diskLabel,
            diskTone: diskTone,
            upsLabel: upsLabel,
            upsTone: upsTone,
            criticalAlerts: finalCrit,
            warningAlerts: finalWarn,
            infoAlerts: finalInfo,
            onDutyLabel: onDutyLabel,
            onDutyIsMissingRoster: missingRoster
        )
    }

    // MARK: - Loading with 150 ms Skeleton State & Error State (WP-187 step 9)

    public func loadAllTabs(locale: GuildLocale = .en) async {
        async let h: Void = loadTab(.health, locale: locale)
        async let q: Void = loadTab(.queue, locale: locale)
        async let s: Void = loadTab(.storage, locale: locale)
        async let w: Void = loadTab(.walls, locale: locale)
        async let d: Void = loadTab(.diagnostics, locale: locale)
        _ = await (h, q, s, w, d)
    }

    public func loadTab(_ tab: AdminHubTab, locale: GuildLocale = .en) async {
        tabStates[tab] = .loading(showSkeleton: false)

        // Promote to visible skeleton rows after 150 ms (never blank!).
        let delay = skeletonDelayNs
        let skeletonTask = Task { @MainActor [weak self] in
            if delay > 0 {
                try? await Task.sleep(nanoseconds: delay)
            }
            guard !Task.isCancelled, let self else { return }
            if case .loading(false) = self.tabStates[tab] {
                self.tabStates[tab] = .loading(showSkeleton: true)
            }
        }
        defer { skeletonTask.cancel() }

        do {
            switch tab {
            case .health:
                let payload = try await service.loadHealthTab()
                self.hubDetail = payload.detail
                self.fetchedAlerts = payload.alerts
                self.hermesProcesses = payload.hermes
                self.hermesCap = payload.hermesCap
                self.executors = payload.executors
                self.executorSlotsTotal = payload.executorSlotsTotal
                self.locks = payload.locks
                self.missedJobs = payload.missedJobs
                self.watchdogEvents = payload.watchdogEvents
                self.assignableAdmins = payload.assignableAdmins

            case .queue:
                let payload = try await service.loadQueueTab()
                self.queueJobs = payload.jobs
                self.queuePaused = payload.queuePaused
                self.queuePausedBy = payload.pausedBy
                self.buildNodes = payload.nodes
                self.nodeJobsRunByID = payload.nodeJobsRunByID
                self.cloudRunners = payload.cloudRunners
                if let winCfg = try? await service.getExclusiveWindow() {
                    self.exclusiveWindowDraft = winCfg
                } else if let win = effectiveHubStatus.window {
                    self.exclusiveWindowDraft = ExclusiveWindowConfig.from(status: win)
                }

            case .storage:
                let payload = try await service.loadStorageTab()
                self.cleanupRuns = payload.cleanupRuns
                self.cleanupPolicyYAML = payload.cleanupPolicyYAML
                self.largestFolders = payload.largestFolders
                self.unsavedWorktrees = payload.unsavedWorktrees
                self.archiveRemote = payload.archiveRemote
                self.backupTargets = payload.backupTargets
                self.archiveRemoteDetail = try? await service.getArchiveRemoteDetail()
                if let details = try? await service.listBackupTargetDetails() {
                    self.backupTargetDetails = details
                }
                if let drills = try? await service.listRestoreDrills() {
                    self.restoreDrills = drills
                }

            case .walls:
                self.walls = try await service.loadWallsTab()

            case .diagnostics:
                let payload = try await service.loadDiagnosticsTab()
                self.diagnosticsPolicy = payload.policy
                self.clientErrorGroups = payload.groups
                appStore.crashReportsAdminEnabled = payload.policy.crashReportsEnabled
                appStore.diagnosticsRetentionDays = payload.policy.retentionDays
            }
            tabStates[tab] = .loaded
        } catch {
            let sectionName = MacL10n.string(tab.titleKey, locale: locale)
            let reason = error.localizedDescription
            let details = "section=\(tab.rawValue)\nerror=\(String(describing: error))"
            tabStates[tab] = .error(section: sectionName, reason: reason, details: details)
        }
    }

    public func formattedErrorMessage(for tab: AdminHubTab, locale: GuildLocale) -> String? {
        guard case .error(let section, let reason, _) = tabStates[tab] else { return nil }
        return MacL10n.string("mac.admin.error", locale: locale, args: [section, reason])
    }

    public func errorDetails(for tab: AdminHubTab) -> String? {
        guard case .error(_, _, let details) = tabStates[tab] else { return nil }
        return details
    }

    public func isTabEmpty(_ tab: AdminHubTab) -> Bool {
        switch tab {
        case .health:
            return mergedAlerts.isEmpty && executors.isEmpty && locks.isEmpty && missedJobs.isEmpty && watchdogEvents.isEmpty
        case .queue:
            return queueJobs.isEmpty && mergedNodes.isEmpty && cloudRunners.isEmpty
        case .storage:
            return cleanupRuns.isEmpty && largestFolders.isEmpty && unsavedWorktrees.isEmpty && archiveRemote == nil && backupTargets.isEmpty
        case .walls:
            return walls.isEmpty
        case .diagnostics:
            return clientErrorGroups.isEmpty
        }
    }

    // MARK: - In-page Search (`⌘F`, WP-187 step 8)

    public func activateSearch() {
        isSearchBarPresented = true
    }

    public func clearSearch() {
        searchQuery = ""
        isSearchBarPresented = false
    }

    /// Groups loaded matches across all 5 tabs, marking any tab currently loading as `isStillLoading == true`.
    public func searchResultsGrouped(locale: GuildLocale) -> [AdminSearchTabGroup] {
        let q = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !q.isEmpty else { return [] }

        return AdminHubTab.allCases.compactMap { tab in
            let stillLoading = tabStates[tab]?.isLoading == true
            var hits: [AdminSearchResultItem] = []

            switch tab {
            case .health:
                for alert in mergedAlerts {
                    let kindTitle = MacL10n.string("alert.kind.\(alert.kind)", locale: locale)
                    let hay = "\(alert.id) \(alert.kind) \(kindTitle) \(alert.subjectRef) \(alert.source) \(alert.note)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: alert.id,
                            tab: .health,
                            title: kindTitle,
                            subtitle: alert.subjectRef.isEmpty ? alert.source : alert.subjectRef,
                            badge: alert.severity
                        ))
                    }
                }
                for exec in executors {
                    let hay = "\(exec.id) \(exec.backend) \(exec.profile) \(exec.threadID)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: exec.id,
                            tab: .health,
                            title: "\(exec.backend) (slot \(exec.slot))",
                            subtitle: exec.threadID,
                            badge: "PID \(exec.pid)"
                        ))
                    }
                }
                for lock in locks {
                    let hay = "\(lock.resource) \(lock.holderMemberName) \(lock.holderThreadID)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: lock.id,
                            tab: .health,
                            title: lock.resource,
                            subtitle: lock.holderMemberName,
                            badge: lock.expired ? "expired" : "held"
                        ))
                    }
                }
                for missed in missedJobs {
                    let hay = "\(missed.job) \(missed.reason)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: missed.id,
                            tab: .health,
                            title: missed.job,
                            subtitle: missed.reason,
                            badge: missed.state
                        ))
                    }
                }

            case .queue:
                for job in queueJobs {
                    let routeText = [job.route?.kind, job.route?.nodeName, job.route?.label]
                        .compactMap { $0 }
                        .joined(separator: " ")
                    let hay = "\(job.id) \(job.kind) \(job.projectID) \(routeText) \(job.state)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: job.id,
                            tab: .queue,
                            title: "\(job.id) · \(job.kind)",
                            subtitle: job.projectID,
                            badge: job.state
                        ))
                    }
                }
                for node in mergedNodes {
                    let hay = "\(node.id) \(node.name) \(node.os) \(node.labels.joined(separator: " ")) \(node.capabilities.joined(separator: " "))".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: node.id,
                            tab: .queue,
                            title: node.name,
                            subtitle: "\(node.os) · \(node.capabilities.joined(separator: ", "))",
                            badge: node.state
                        ))
                    }
                }
                for runner in cloudRunners {
                    let hay = "\(runner.id) \(runner.name) \(runner.repository) \(runner.labels.joined(separator: " "))".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: runner.id,
                            tab: .queue,
                            title: runner.name,
                            subtitle: runner.repository,
                            badge: runner.enabled ? "enabled" : "disabled"
                        ))
                    }
                }

            case .storage:
                for run in cleanupRuns {
                    let hay = "\(run.id) \(run.trigger) level \(run.level)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: run.id,
                            tab: .storage,
                            title: "Clean-up L\(run.level) (\(run.trigger))",
                            subtitle: run.id,
                            badge: "\(run.items) items"
                        ))
                    }
                }
                if let archive = archiveRemote {
                    let hay = "\(archive.url) \(archive.status) archive".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: "archive_remote",
                            tab: .storage,
                            title: archive.url,
                            subtitle: "archive",
                            badge: archive.status
                        ))
                    }
                }
                for target in backupTargets {
                    let hay = "\(target.id) \(target.name) \(target.kind)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: target.id,
                            tab: .storage,
                            title: target.name,
                            subtitle: target.kind,
                            badge: target.enabled ? "enabled" : "disabled"
                        ))
                    }
                }

            case .walls:
                for wall in walls {
                    let hay = "\(wall.id) \(wall.name) \(wall.scope) \(wall.mode)".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: wall.id,
                            tab: .walls,
                            title: wall.name,
                            subtitle: wall.scope,
                            badge: wall.mode
                        ))
                    }
                }

            case .diagnostics:
                for group in clientErrorGroups {
                    let hay = "\(group.stackHash) \(group.sample.errorCode) \(group.sample.firstStackLine) \(group.platforms.joined(separator: " ")) \(group.appVersions.joined(separator: " "))".lowercased()
                    if hay.contains(q) {
                        hits.append(AdminSearchResultItem(
                            id: group.id,
                            tab: .diagnostics,
                            title: group.sample.errorCode.isEmpty ? String(group.stackHash.prefix(12)) : group.sample.errorCode,
                            subtitle: group.sample.firstStackLine,
                            badge: "×\(group.count)"
                        ))
                    }
                }
            }

            if !hits.isEmpty || stillLoading {
                return AdminSearchTabGroup(tab: tab, items: hits, isStillLoading: stillLoading)
            }
            return nil
        }
    }

    /// Pressing Enter jumps to the first matching result and switches to its tab (WP-187 step 8).
    @discardableResult
    public func jumpToFirstSearchResult(locale: GuildLocale = .en) -> AdminSearchResultItem? {
        let groups = searchResultsGrouped(locale: locale)
        for group in groups {
            if let first = group.items.first {
                selectTab(first.tab)
                highlightedItemID = first.id
                return first
            }
        }
        return nil
    }

    public func selectSearchResult(_ item: AdminSearchResultItem) {
        selectTab(item.tab)
        highlightedItemID = item.id
    }

    // MARK: - Tab 1 Actions (Health & alerts)

    public func acknowledgeAlert(alertID: String, note: String? = nil) async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.ackAlert(alertID: alertID, note: note)
            self.upsertAlertLocal(updated)
        }
    }

    public func assignAlert(alertID: String, toMemberID: String, note: String? = nil) async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.assignAlert(alertID: alertID, toMemberID: toMemberID, note: note)
            self.upsertAlertLocal(updated)
        }
    }

    public func addAlertNote(alertID: String, note: String) async {
        guard isAdmin else { return }
        let trimmed = note.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        await runMutation {
            let updated = try await self.service.addAlertNote(alertID: alertID, note: trimmed)
            self.upsertAlertLocal(updated)
        }
    }

    public func resolveAlert(alertID: String, note: String = "") async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.resolveAlert(alertID: alertID, note: note)
            self.upsertAlertLocal(updated)
        }
    }

    public func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.setHubProfile(name: name, reason: reason)
            self.hubDetail.status.profile = updated
        }
    }

    public func confirmRestartGuildd(reason: String) async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.requestGuilddRestart(reason: reason)
            self.hubDetail.status.profile?.restartNeeded = false
        }
    }

    public func stopExecutor(executorID: String, reason: String = "Stopped from P18") async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.stopExecutor(executorID: executorID, reason: reason)
            self.executors.removeAll { $0.id == executorID }
        }
    }

    public func releaseExpiredLock(_ lock: AdminLockItem) async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.releaseExpiredLock(resource: lock.resource, fencingToken: lock.fencingToken)
            self.locks.removeAll { $0.id == lock.id }
        }
    }

    public func runMissedJob(_ job: AdminMissedJobItem) async {
        guard isAdmin else { return }
        await runMutation {
            _ = try await self.service.runMissedJob(job: job.job, dueAtMs: job.dueAtMs)
            self.missedJobs.removeAll { $0.id == job.id }
        }
    }

    public func toggleKillSwitch(on: Bool, scope: String = "all", includeBuildIntake: Bool = false, reason: String) async {
        guard isAdmin else { return }
        await runMutation {
            let status = try await self.service.setKillSwitch(on: on, scope: scope, includeBuildIntake: includeBuildIntake, reason: reason)
            self.hubDetail.status.killSwitch = status
        }
    }

    // MARK: - Tab 2 Actions (Queue & nodes)

    public func pauseQueue(reason: String = "") async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.pauseQueue(reason: reason)
            self.queuePaused = true
            self.queuePausedBy = self.appStore.currentMember?.name ?? "Admin"
        }
    }

    public func resumeQueue() async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.resumeQueue()
            self.queuePaused = false
            self.queuePausedBy = ""
        }
    }

    public func reorderJob(jobID: String, priority: Guildhall_V1_JobPriority) async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.setJobPriority(jobID: jobID, priority: priority)
            if let idx = self.queueJobs.firstIndex(where: { $0.id == updated.id }) {
                self.queueJobs[idx] = updated
            }
        }
    }

    public func cancelJob(jobID: String, reason: String = "Cancelled from P18") async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.cancelJob(jobID: jobID, reason: reason)
            if let idx = self.queueJobs.firstIndex(where: { $0.id == jobID }) {
                self.queueJobs[idx].state = Guildhall_V1_JobState.cancelled.protoEnumName
            }
        }
    }

    public func runHeavyJobsNow(reason: String = "Manual trigger from P18") async {
        guard isAdmin else { return }
        await runMutation {
            let window = try await self.service.runHeavyJobsNow(reason: reason)
            self.hubDetail.status.window = window
        }
    }

    /// Formats `"Started by {name} at {time}"` / `"由 {name} 于 {time} 启动"` dynamically without hardcoded times!
    public func manualHeavyWindowLine(locale: GuildLocale) -> String? {
        guard let win = effectiveHubStatus.window, win.manual, !win.manualBy.isEmpty else {
            return nil
        }
        let startedTime: String
        if let atMs = win.manualAt, atMs > 0 {
            startedTime = GuildL10n.formatClockTime(unixMs: atMs, locale: locale, use24Hour: appStore.clock24h)
        } else {
            startedTime = "—"
        }
        if let endMs = win.nextEndAt, endMs > 0 {
            let endStr = GuildL10n.formatClockTime(unixMs: endMs, locale: locale, use24Hour: appStore.clock24h)
            return MacL10n.string("window.manual.startedBy", locale: locale, args: [win.manualBy, startedTime, endStr])
        }
        return MacL10n.string("mac.admin.window.startedBy", locale: locale, args: [win.manualBy, startedTime])
    }

    /// Formats dynamic exclusive window summary using ONLY `{start}`, `{end}`, `{countdown}` (NEVER hardcoded 01:00/05:00!).
    public func exclusiveWindowSummaryLine(locale: GuildLocale) -> String {
        guard let win = effectiveHubStatus.window else {
            return MacL10n.string("admin.window.state.notLean", locale: locale)
        }
        if !win.effective {
            return MacL10n.string("admin.window.notNeeded", locale: locale)
        }
        if !win.enabled {
            return MacL10n.string("admin.window.state.off", locale: locale)
        }
        let start = win.start
        let end = win.end
        if let secs = appStore.hubStatusStore.windowCountdownSeconds() {
            let countdown = GuildL10n.formatCountdown(remainingSeconds: secs, locale: locale)
            if win.active {
                return MacL10n.string("window.banner.coding", locale: locale, args: [end, countdown])
            }
            return MacL10n.string("window.banner.before", locale: locale, args: [start, countdown])
        }
        return MacL10n.string("wall.footer.window", locale: locale, args: [start, end])
    }

    @discardableResult
    public func createBuildNodeToken(name: String, os: Guildhall_V1_NodeOs, labels: [String]) async -> AdminNodeEnrolmentResult? {
        guard isAdmin else { return nil }
        var created: AdminNodeEnrolmentResult?
        await runMutation {
            let result = try await self.service.createBuildNodeToken(name: name, os: os, labels: labels)
            self.latestNodeEnrolment = result
            self.upsertNodeLocal(result.node)
            created = result
        }
        return created
    }

    public func toggleNodeOverflow(_ node: BuildNodeRecord, overflow: Bool) async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.setNodeOverflow(nodeID: node.id, expectedVersion: node.versionRow, overflow: overflow)
            self.upsertNodeLocal(updated)
        }
    }

    public func toggleNodeTrustedSigning(_ node: BuildNodeRecord, trustedSigning: Bool) async {
        guard isSuperAdmin else { return }
        await runMutation {
            let updated = try await self.service.setNodeTrustedSigning(nodeID: node.id, trustedSigning: trustedSigning)
            self.upsertNodeLocal(updated)
        }
    }

    public func drainOrEnableNode(_ node: BuildNodeRecord, enable: Bool) async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.drainBuildNode(nodeID: node.id, enable: enable)
            self.upsertNodeLocal(updated)
        }
    }

    public func revokeNode(_ node: BuildNodeRecord, reason: String = "Revoked from P18") async {
        guard isAdmin else { return }
        await runMutation {
            let updated = try await self.service.revokeBuildNode(nodeID: node.id, reason: reason)
            self.upsertNodeLocal(updated)
        }
    }

    // MARK: - Tab 3 Actions (Storage, archive & backups)

    public func runCleanupNow(level: Int32) async {
        guard isAdmin else { return }
        await runMutation {
            let run = try await self.service.runCleanupNow(level: level)
            self.cleanupRuns.insert(run, at: 0)
        }
    }

    // MARK: - WP-188 Exclusive Window Editor Actions & Computed Helpers

    public var exclusiveWindowValidation: ExclusiveWindowValidation {
        ExclusiveWindowLogic.validate(exclusiveWindowDraft)
    }

    /// Returns the execution target name when the exclusive window is NOT needed (heavy node online,
    /// cloud runner enabled, or non-8 GB hub); returns `nil` when the 8 GB hub needs the window.
    public func exclusiveWindowNotNeededTarget(locale: GuildLocale) -> String? {
        if let heavyNode = mergedNodes.first(where: { node in
            node.state == Guildhall_V1_NodeState.online.protoEnumName
                && node.enabled
                && (node.capabilities.contains("heavy:true") || node.labels.contains("heavy"))
        }) {
            return heavyNode.name
        }
        if let enabledCloud = cloudRunners.first(where: { $0.enabled }) {
            return enabledCloud.name
        }
        if !isLean8GBHub {
            return MacL10n.string("mac.window.thisHub", locale: locale)
        }
        return nil
    }

    public func toggleExclusiveWindowDay(_ dayToken: String) {
        guard isAdmin else { return }
        if exclusiveWindowDraft.days.contains(dayToken) {
            exclusiveWindowDraft.days.removeAll { $0 == dayToken }
        } else {
            exclusiveWindowDraft.days = ExclusiveWindowLogic.normalizeDays(exclusiveWindowDraft.days + [dayToken])
        }
    }

    @discardableResult
    public func saveExclusiveWindow(locale: GuildLocale) async -> SaveExclusiveWindowResult? {
        guard isAdmin else { return nil }
        let validation = ExclusiveWindowLogic.validate(exclusiveWindowDraft)
        guard validation.isValid else {
            actionError = MacL10n.string(validation.errorKey ?? "window.err.length", locale: locale)
            return nil
        }
        var saved: SaveExclusiveWindowResult?
        await runMutation {
            let res = try await self.service.saveExclusiveWindow(self.exclusiveWindowDraft)
            self.exclusiveWindowDraft = res.config
            self.lastWindowSaveResult = res
            self.hubDetail.status.window = res.windowStatus
            saved = res
        }
        return saved
    }

    /// Collects all rendered WP-188 window strings for zero-hardcoded-clock-time assertions.
    public func exclusiveWindowRenderedStrings(locale: GuildLocale) -> [String] {
        var lines: [String] = []
        lines.append(MacL10n.string("mac.window.useSwitch", locale: locale))
        lines.append(MacL10n.string("mac.window.hubLocalTime", locale: locale, args: [exclusiveWindowDraft.hubTimezoneName]))
        lines.append(ExclusiveWindowLogic.nextWindowPreview(config: exclusiveWindowDraft, locale: locale, use24Hour: appStore.clock24h))
        lines.append(ExclusiveWindowLogic.derivedJobsPreview(validation: exclusiveWindowValidation, locale: locale))
        lines.append(ExclusiveWindowLogic.confirmationText(config: exclusiveWindowDraft, locale: locale))
        lines.append(exclusiveWindowSummaryLine(locale: locale))
        if let errKey = exclusiveWindowValidation.errorKey {
            lines.append(MacL10n.string(errKey, locale: locale))
        }
        for warnKey in exclusiveWindowValidation.warningKeys {
            lines.append(MacL10n.string(warnKey, locale: locale))
        }
        if let target = exclusiveWindowNotNeededTarget(locale: locale) {
            lines.append(ExclusiveWindowLogic.notNeededText(whereLabel: target, locale: locale))
        }
        return lines
    }

    // MARK: - WP-189 Storage, Archive Remote & Backups Actions

    public var isDiskSmall: Bool {
        (effectiveHubStatus.profile?.diskClass ?? "small").lowercased() == "small"
    }

    public var retentionSummary: AdminRetentionSummary {
        AdminRetentionSummary(diskClass: effectiveHubStatus.profile?.diskClass ?? "small")
    }

    @discardableResult
    public func saveArchiveRemote(_ input: AdminArchiveRemoteSaveInput) async -> AdminArchiveRemoteDetail? {
        guard isAdmin else { return nil }
        var saved: AdminArchiveRemoteDetail?
        await runMutation {
            let detail = try await self.service.saveArchiveRemote(input)
            self.archiveRemoteDetail = detail
            self.archiveRemote = detail.summaryRecord
            if !detail.hostKeyFingerprint.isEmpty {
                self.pendingArchiveHostKeyFingerprint = nil
            }
            saved = detail
        }
        return saved
    }

    @discardableResult
    public func testArchiveRemote(useSaved: Bool, draft: AdminArchiveRemoteTestInput? = nil) async -> AdminTestResultItem? {
        guard isAdmin else { return nil }
        var result: AdminTestResultItem?
        await runMutation {
            let res = try await self.service.testArchiveRemote(useSaved: useSaved, draft: draft)
            self.archiveTestResult = res
            if let fp = res.hostKeyFingerprint, !fp.isEmpty {
                let alreadyPinned = self.archiveRemoteDetail?.hostKeyFingerprint ?? ""
                if alreadyPinned.isEmpty || alreadyPinned != fp {
                    self.pendingArchiveHostKeyFingerprint = fp
                }
            }
            if let refreshed = try? await self.service.getArchiveRemoteDetail() {
                self.archiveRemoteDetail = refreshed
                self.archiveRemote = refreshed.summaryRecord
            }
            result = res
        }
        return result
    }

    @discardableResult
    public func confirmArchiveHostKeyFingerprint(_ fingerprint: String) async -> AdminArchiveRemoteDetail? {
        guard isAdmin, let existing = archiveRemoteDetail else { return nil }
        let input = AdminArchiveRemoteSaveInput(
            url: existing.url,
            authKind: existing.authKind,
            token: nil,
            generateSSHKey: false,
            layout: existing.layout,
            urlTemplate: existing.urlTemplate,
            branchTemplate: existing.branchTemplate,
            confirmHostKey: fingerprint,
            expectedVersion: existing.version
        )
        return await saveArchiveRemote(input)
    }

    @discardableResult
    public func saveBackupTarget(_ input: AdminBackupTargetSaveInput) async -> AdminBackupTargetDetail? {
        guard isAdmin else { return nil }
        var saved: AdminBackupTargetDetail?
        await runMutation {
            let detail = try await self.service.saveBackupTarget(input)
            if let idx = self.backupTargetDetails.firstIndex(where: { $0.id == detail.id }) {
                self.backupTargetDetails[idx] = detail
            } else {
                self.backupTargetDetails.append(detail)
            }
            self.backupTargets = self.backupTargetDetails.map(\.summaryRecord)
            saved = detail
        }
        return saved
    }

    public func deleteBackupTarget(id: String, confirmName: String) async {
        guard isAdmin else { return }
        await runMutation {
            try await self.service.deleteBackupTarget(id: id, confirmName: confirmName)
            self.backupTargetDetails.removeAll { $0.id == id }
            self.backupTargets = self.backupTargetDetails.map(\.summaryRecord)
        }
    }

    @discardableResult
    public func testBackupTargetConnection(id: String?, draft: AdminBackupTargetSaveInput? = nil) async -> AdminTestResultItem? {
        guard isAdmin else { return nil }
        var result: AdminTestResultItem?
        await runMutation {
            let res = try await self.service.testBackupTarget(id: id, draft: draft)
            if let id {
                self.backupTestResultByTargetID[id] = res
                if let idx = self.backupTargetDetails.firstIndex(where: { $0.id == id }) {
                    self.backupTargetDetails[idx].lastTest = res
                }
            }
            result = res
        }
        return result
    }

    @discardableResult
    public func runBackupTestNow(targetID: String) async -> AdminTestResultItem? {
        guard isAdmin else { return nil }
        var result: AdminTestResultItem?
        await runMutation {
            let res = try await self.service.runBackupTest(targetID: targetID)
            self.backupTestResultByTargetID[targetID] = res
            if let details = try? await self.service.listBackupTargetDetails() {
                self.backupTargetDetails = details
                self.backupTargets = details.map(\.summaryRecord)
            }
            result = res
        }
        return result
    }

    @discardableResult
    public func runRestoreDrill(targetID: String, setID: String? = nil) async -> AdminRestoreDrillItem? {
        guard isAdmin else { return nil }
        var drill: AdminRestoreDrillItem?
        await runMutation {
            let res = try await self.service.runRestoreTest(targetID: targetID, setID: setID)
            self.restoreDrills.insert(res, at: 0)
            if let details = try? await self.service.listBackupTargetDetails() {
                self.backupTargetDetails = details
                self.backupTargets = details.map(\.summaryRecord)
            }
            drill = res
        }
        return drill
    }

    // MARK: - WP-190 4-Step Build Node Wizard Factory

    public func makeBuildNodeWizardViewModel(
        clockProvider: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970 * 1000) }
    ) -> BuildNodeWizardViewModel {
        BuildNodeWizardViewModel(
            service: service,
            isSuperAdmin: isSuperAdmin,
            clockProvider: clockProvider
        )
    }

    public func registerNodeFromWizard(_ node: BuildNodeRecord) {
        upsertNodeLocal(node)
    }

    // MARK: - WP-191 Cloud Runners Actions

    @discardableResult
    public func saveCloudRunner(_ input: AdminCloudRunnerSaveInput) async -> CloudRunnerRecord? {
        guard isAdmin else { return nil }
        var saved: CloudRunnerRecord?
        await runMutation {
            let runner = try await self.service.saveCloudRunner(input)
            if let idx = self.cloudRunners.firstIndex(where: { $0.id == runner.id }) {
                self.cloudRunners[idx] = runner
            } else {
                self.cloudRunners.append(runner)
            }
            saved = runner
        }
        return saved
    }

    @discardableResult
    public func setCloudRunnerEnabled(id: String, enabled: Bool) async -> CloudRunnerRecord? {
        guard isAdmin else { return nil }
        var updated: CloudRunnerRecord?
        await runMutation {
            let runner = try await self.service.setCloudRunnerEnabled(id: id, enabled: enabled)
            if let idx = self.cloudRunners.firstIndex(where: { $0.id == runner.id }) {
                self.cloudRunners[idx] = runner
            }
            updated = runner
        }
        return updated
    }

    @discardableResult
    public func testCloudRunner(id: String) async -> AdminCloudRunnerTestResult? {
        guard isAdmin else { return nil }
        var testRes: AdminCloudRunnerTestResult?
        await runMutation {
            let res = try await self.service.testCloudRunner(id: id)
            self.cloudRunnerTestResultByID[id] = res
            let refreshed = try await self.service.loadQueueTab()
            self.cloudRunners = refreshed.cloudRunners
            testRes = res
        }
        return testRes
    }

    @discardableResult
    public func deleteCloudRunner(id: String, confirmName: String) async -> Bool {
        guard isAdmin else { return false }
        var deleted = false
        await runMutation {
            try await self.service.deleteCloudRunner(id: id, confirmName: confirmName)
            self.cloudRunners.removeAll { $0.id == id }
            self.cloudRunnerTestResultByID.removeValue(forKey: id)
            deleted = true
        }
        return deleted
    }

    // MARK: - Tab 4 Actions (WP-320 Wall Devices & 1 fps P27 Live Preview)

    public var webWallURL: String {
        let base = appStore.hubURLString.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        return "\(base)/wall/"
    }

    public var chromeKioskCommand: String {
        "google-chrome --kiosk --app=\"\(webWallURL)\" --noerrdialogs --disable-infobars --disable-session-crashed-bubble"
    }

    /// Wall devices visible in P18 › Walls (includes active devices + revoked rows within 30 days for audit trail).
    public var visibleWalls: [AdminWallDeviceItem] {
        let nowMs = appStore.clock.nowMs()
        return walls.filter { $0.isVisible(at: nowMs) }
    }

    public var selectedWall: AdminWallDeviceItem? {
        if let id = selectedWallID, let found = visibleWalls.first(where: { $0.id == id }) {
            return found
        }
        return visibleWalls.first
    }

    @discardableResult
    public func pairWallDevice(_ input: WallPairInput, locale: GuildLocale = .en) async -> AdminWallDeviceItem? {
        guard isAdmin else { return nil }
        wallPairOnHubGuidance = nil
        actionError = nil

        // WP-320 step 4: On an 8 GB baseline hub, hub-local pairing NEVER shows raw `wall_on_hub`.
        if input.isHubLocalSession && isLean8GBHub {
            let base = MacL10n.string("wall.pair.onHub", locale: locale, args: [webWallURL])
            wallPairOnHubGuidance = base.contains(webWallURL) ? base : "\(base) \(webWallURL)"
            return nil
        }

        isMutating = true
        defer { isMutating = false }
        do {
            let paired = try await service.pairWallDevice(input)
            walls.removeAll { $0.id == paired.id }
            walls.insert(paired, at: 0)
            selectedWallID = paired.id
            if isWallPreviewVisible {
                _ = await refreshWallPreview(for: paired.id)
            }
            return paired
        } catch let err as GuildError where err.reason == .wallOnHub {
            // Translate canonical wall_on_hub into localized wall.pair.onHub guidance (ZERO raw error code!).
            let base = MacL10n.string("wall.pair.onHub", locale: locale, args: [webWallURL])
            wallPairOnHubGuidance = base.contains(webWallURL) ? base : "\(base) \(webWallURL)"
            actionError = nil
            return nil
        } catch {
            actionError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func updateWallDevice(
        id: String,
        name: String? = nil,
        scope: String? = nil,
        mode: Guildhall_V1_WallMode? = nil,
        ambientStart: String? = nil,
        clearAmbientStart: Bool = false
    ) async -> AdminWallDeviceItem? {
        guard isAdmin, let existing = walls.first(where: { $0.id == id }) else { return nil }
        var updated: AdminWallDeviceItem?
        await runMutation {
            let result = try await self.service.updateWallDevice(
                id: id,
                name: name,
                scope: scope,
                mode: mode,
                ambientStart: ambientStart,
                clearAmbientStart: clearAmbientStart,
                expectedVersion: existing.version
            )
            if let idx = self.walls.firstIndex(where: { $0.id == result.id }) {
                self.walls[idx] = result
            }
            updated = result
        }
        if let updated, (selectedWallID == id || selectedWall?.id == id) {
            _ = await refreshWallPreview(for: updated.id)
        }
        return updated
    }

    @discardableResult
    public func revokeWallDevice(id: String) async -> AdminWallDeviceItem? {
        guard isAdmin else { return nil }
        var revoked: AdminWallDeviceItem?
        await runMutation {
            let result = try await self.service.revokeWallDevice(id: id)
            if let idx = self.walls.firstIndex(where: { $0.id == result.id }) {
                self.walls[idx] = result
            }
            revoked = result
        }
        return revoked
    }

    @discardableResult
    public func refreshWallPreview(for wallID: String? = nil) async -> WallPreviewSnapshot? {
        let targetID = wallID ?? selectedWall?.id
        guard let targetID else {
            wallPreviewSnapshot = nil
            return nil
        }
        selectedWallID = targetID
        wallPreviewFrameCounter += 1
        do {
            let snap = try await service.getWallPreview(wallID: targetID, frameNumber: wallPreviewFrameCounter)
            self.wallPreviewSnapshot = snap
            return snap
        } catch {
            return nil
        }
    }

    // MARK: - Tab 5 Actions (Diagnostics)

    public func saveDiagnosticsPolicy(crashReportsEnabled: Bool, retentionDays: Int32) async {
        guard isAdmin else { return }
        guard (7...365).contains(retentionDays) else {
            actionError = "Retention days must be between 7 and 365."
            return
        }
        await runMutation {
            let updated = try await self.service.setDiagnosticsPolicy(
                crashReportsEnabled: crashReportsEnabled,
                retentionDays: retentionDays,
                expectedVersion: self.diagnosticsPolicy.version
            )
            self.diagnosticsPolicy = updated
            self.appStore.crashReportsAdminEnabled = updated.crashReportsEnabled
            self.appStore.diagnosticsRetentionDays = updated.retentionDays
        }
    }

    @discardableResult
    public func exportHubLogs() async -> AdminHubLogsExportResult? {
        guard isAdmin else { return nil }
        var result: AdminHubLogsExportResult?
        await runMutation {
            let exported = try await self.service.exportHubLogs()
            self.lastHubLogsExport = exported
            result = exported
        }
        return result
    }

    // MARK: - Internal helpers

    private func runMutation(_ work: () async throws -> Void) async {
        isMutating = true
        actionError = nil
        defer { isMutating = false }
        do {
            try await work()
        } catch {
            actionError = error.localizedDescription
        }
    }

    private func upsertAlertLocal(_ alert: AlertRecord) {
        if let idx = fetchedAlerts.firstIndex(where: { $0.id == alert.id }) {
            fetchedAlerts[idx] = alert
        } else {
            fetchedAlerts.insert(alert, at: 0)
        }
    }

    private func upsertNodeLocal(_ node: BuildNodeRecord) {
        if let idx = buildNodes.firstIndex(where: { $0.id == node.id }) {
            buildNodes[idx] = node
        } else {
            buildNodes.append(node)
        }
    }

    private func alertSeverityRank(_ severity: String) -> Int {
        switch severity {
        case Guildhall_V1_AlertSeverity.critical.protoEnumName: return 0
        case Guildhall_V1_AlertSeverity.warning.protoEnumName: return 1
        case Guildhall_V1_AlertSeverity.info.protoEnumName: return 2
        default: return 3
        }
    }
}
