// GuildHallIOSCore — Top-level @Observable @MainActor coordinator driving all 28 non-TV iOS/iPadOS pages,
// P01 auth & privacy gate, background lifecycle, crash reporting & My diagnostics sync,
// P05 thread actions, P22 board conflict handling, and P18 Level-E emergency actions.
// Spec: Dev Plan §9.1–§9.14, §14.1, WP-203..WP-207, WP-307.

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// Central state & action coordinator for the Guild Hall iOS/iPadOS app.
@Observable
@MainActor
public final class IOSAppCoordinator {
    // MARK: - Core infrastructure
    public let appStore: AppStore
    public let cacheDB: GuildCacheDatabase
    public let outboxStore: OutboxStore
    public let privacyGate: IOSPrivacyGateController
    public let crashReporter: IOSCrashReporter
    public let emergencyController: IOSEmergencyAdminController
    public let lifecycleManager: BackgroundLifecycleManager

    // MARK: - Navigation & preferences
    public var locale: GuildLocale = .en
    public var selectedTab: IOSTab = .home
    public var selectedRoute: IOSRoute = .home
    public var tabPaths: [IOSTab: [IOSRoute]] = [:]
    public var isSignedIn: Bool = false
    public var isOnline: Bool = true
    public var currentMemberID: String = "mem_owner"
    public var currentMemberName: String = "Taylor"
    public var roles: IOSMemberRoleSet = IOSMemberRoleSet(
        roleNames: [
            Guildhall_V1_Role.member.protoEnumName,
            Guildhall_V1_Role.developer.protoEnumName,
            Guildhall_V1_Role.lead.protoEnumName,
            Guildhall_V1_Role.releaseManager.protoEnumName,
            Guildhall_V1_Role.admin.protoEnumName,
            Guildhall_V1_Role.superAdmin.protoEnumName,
        ],
        isOwner: true,
        isOnDutyNow: true
    )

    // MARK: - Policy & privacy live settings
    public var mergeSameSenderEnabled: Bool = false
    public var activeTimeEnabled: Bool = true
    public var promptRetentionDays: Int32 = 180
    public var diagnosticsRetentionDays: Int32 = 90
    public var focusHoldActive: Bool = false

    // MARK: - Domain data across all 28 pages
    public var projects: [ProjectRecord] = []
    public var threadsByID: [String: ThreadRecord] = [:]
    public var messagesByThread: [String: [MessageRecord]] = [:]
    public var queuedMessagesByThread: [String: [MessageRecord]] = [:]
    public var streamingDeltaByThread: [String: String] = [:]
    public var runningTurnIDByThread: [String: String] = [:]
    public var interruptedByThread: [String: InterruptedState] = [:]
    public var buildJobs: [IOSBuildJobItem] = []
    public var runs: [IOSRunDetailItem] = []
    public var boardCards: [IOSBacklogCard] = []
    public var activeBoardConflict: IOSBoardMoveConflict?
    public var inboxItems: [IOSInboxItem] = []
    public var notifications: [IOSNotificationItem] = []
    public var teamToday: IOSTeamTodaySummary
    public var morningBrief: IOSMorningBrief
    public var ledger: IOSLedgerSummary
    public var dailyLogEntries: [IOSDailyLogEntry] = []
    public var dailyUpdateDraft: String = ""
    public var dailyUpdateConfirmed: Bool = false
    public var setupSteps: [IOSSetupStepProgress] = IOSSetupStepProgress.defaultV6Steps

    // MARK: - Admin P18 / P19 / P20 & Diagnostics (shared store so P17 delete syncs to P18!)
    public var alerts: [IOSAdminAlertItem] = []
    public var buildNodes: [IOSBuildNodeItem] = []
    public var cloudRunners: [IOSCloudRunnerItem] = []
    public var wallDevices: [IOSWallDeviceItem] = []
    public var allDiagnostics: [IOSDiagnosticReport] = []
    public var membersDirectory: [IOSMemberDirectoryRow] = []
    public var permissionMatrix: [IOSPermissionMatrixRow] = []
    public var auditLogs: [IOSAuditLogRow] = []
    public var developerAccounts: [IOSDeveloperAccountSummary] = []
    public var automationPolicies: [IOSAutomationPolicyRow] = []
    public var windowsSigningProvider: String = "none"
    public var isQueuePaused: Bool = false
    public var queuePausedBy: String = ""
    public var killSwitchOn: Bool = false
    public var killSwitchScope: String = "all"

    // MARK: - Phase 3 (WP-307): P10, P11, P13, P26
    public var automations: [IOSAutomationItem] = []
    public var libraryItems: [IOSLibraryItem] = []
    public var stageArchives: [IOSStageArchiveItem] = []

    /// Diagnostic reports belonging to the signed-in member (P17 › My diagnostics).
    public var myDiagnostics: [IOSDiagnosticReport] {
        allDiagnostics.filter { $0.memberID == currentMemberID }
    }

    public var whatIsRecordedSnapshot: WhatIsRecordedSnapshot {
        WhatIsRecordedSnapshot(
            noticeVersion: privacyGate.currentVersion,
            ackedVersion: privacyGate.ackedVersion,
            ackedAtMs: privacyGate.ackedAtMs,
            noticeTextEn: privacyGate.noticeTextEn,
            noticeTextZh: privacyGate.noticeTextZh,
            promptRetentionDays: promptRetentionDays,
            activeTimeEnabled: activeTimeEnabled,
            memberCrashReportsEnabled: crashReporter.memberEnabled,
            adminCrashReportsEnabled: crashReporter.adminEnabled,
            diagnosticsRetentionDays: diagnosticsRetentionDays
        )
    }

    public init(
        appStore: AppStore = AppStore(),
        cacheDB: GuildCacheDatabase? = nil,
        privacyGate: IOSPrivacyGateController? = nil,
        crashReporter: IOSCrashReporter? = nil,
        emergencyController: IOSEmergencyAdminController? = nil,
        lifecycleManager: BackgroundLifecycleManager? = nil,
        seedSampleData: Bool = true
    ) {
        self.appStore = appStore
        let resolvedDB = cacheDB ?? (try! GuildCacheDatabase(inMemory: true))
        self.cacheDB = resolvedDB
        self.outboxStore = OutboxStore(database: resolvedDB)
        self.privacyGate = privacyGate ?? IOSPrivacyGateController()
        self.crashReporter = crashReporter ?? IOSCrashReporter()
        self.emergencyController = emergencyController ?? IOSEmergencyAdminController()
        self.lifecycleManager = lifecycleManager ?? BackgroundLifecycleManager(
            socketController: NoopSocketLifecycleController()
        )
        self.teamToday = IOSTeamTodaySummary(
            date: "2026-12-13",
            activeMembers: 6,
            sharedThreadsActive: 4,
            buildsSucceededToday: 11,
            openBlockers: [],
            memberDrilldowns: []
        )
        self.morningBrief = IOSMorningBrief(
            date: "2026-12-13",
            highlights: [],
            blockers: [],
            buildSummary: "",
            missedSchedule: false
        )
        self.ledger = IOSLedgerSummary(
            activeMinutesMonth: 1_840,
            tokensInMonth: 420_000,
            tokensOutMonth: 185_000,
            spendMicroMonth: 12_400_000,
            organizationBudgetCapMicro: nil,
            projectBudgetCapMicro: nil,
            memberBudgetCapMicro: nil
        )
        if seedSampleData {
            populateInitialWorkspace()
        }
    }

    // MARK: - Navigation & Deep Links (All 28 Pages)

    public func navigate(to route: IOSRoute) {
        selectedRoute = route
        selectedTab = route.compactTab
    }

    @discardableResult
    public func handleDeepLink(_ url: URL) -> IOSRoute? {
        guard let route = IOSRoute.from(url: url) else { return nil }
        navigate(to: route)
        return route
    }

    // MARK: - P01 Sign In & Outbox Flush

    public func completeLocalSignIn(memberID: String = "mem_owner", memberName: String = "Taylor", roles: IOSMemberRoleSet? = nil) {
        currentMemberID = memberID
        currentMemberName = memberName
        if let roles { self.roles = roles }
        isSignedIn = true
    }

    public func signOut() async {
        await appStore.signOut()
        isSignedIn = false
        selectedRoute = .signIn
    }

    // MARK: - P05 Thread Respond Actions (§9.1, WP-204)

    public func sendMessage(threadID: String, text: String, mode: String = "MESSAGE_MODE_QUEUE") {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)

        if !isOnline {
            // Queue offline in outbox (marked "Not sent" until reconnect/next launch, §9.7).
            let pending = PendingMessageRecord(
                threadID: threadID,
                mode: mode,
                text: trimmed,
                createdAt: nowMs
            )
            _ = try? outboxStore.enqueue(pending, kind: .message)
            return
        }

        let existing = messagesByThread[threadID] ?? []
        let nextSeq = (existing.map(\.seq).max() ?? 0) + 1
        let msg = MessageRecord(
            id: GuildULID.generate(prefix: "msg_"),
            threadID: threadID,
            seq: nextSeq,
            senderID: currentMemberID,
            clientMsgID: GuildUUIDv7.generate(),
            kind: mode == "MESSAGE_MODE_COMMENT" ? "MESSAGE_KIND_COMMENT" : "MESSAGE_KIND_USER",
            mode: mode,
            state: mode == "MESSAGE_MODE_QUEUE" ? "MESSAGE_STATE_QUEUED" : "MESSAGE_STATE_COMMITTED",
            text: trimmed,
            createdAt: nowMs
        )
        if mode == "MESSAGE_MODE_QUEUE" && runningTurnIDByThread[threadID] != nil {
            var q = queuedMessagesByThread[threadID] ?? []
            q.append(msg)
            queuedMessagesByThread[threadID] = q
        } else {
            var list = existing
            list.append(msg)
            messagesByThread[threadID] = list
        }
    }

    public func editQueuedMessage(threadID: String, messageID: String, newText: String) {
        guard var queue = queuedMessagesByThread[threadID],
              let idx = queue.firstIndex(where: { $0.id == messageID })
        else { return }
        queue[idx].text = newText
        queuedMessagesByThread[threadID] = queue
    }

    public func withdrawQueuedMessage(threadID: String, messageID: String) {
        guard var queue = queuedMessagesByThread[threadID] else { return }
        queue.removeAll { $0.id == messageID }
        queuedMessagesByThread[threadID] = queue
    }

    public func stopRunningTurn(threadID: String) {
        runningTurnIDByThread.removeValue(forKey: threadID)
        streamingDeltaByThread.removeValue(forKey: threadID)
    }

    public func continueInterruptedThread(threadID: String) {
        interruptedByThread.removeValue(forKey: threadID)
        runningTurnIDByThread[threadID] = GuildULID.generate(prefix: "trn_")
    }

    public func restartInterruptedThread(threadID: String) {
        interruptedByThread.removeValue(forKey: threadID)
        runningTurnIDByThread.removeValue(forKey: threadID)
    }

    public func resolveSideEffect(threadID: String, effectID: String, resolution: String) {
        guard var interrupted = interruptedByThread[threadID] else { return }
        interrupted.uncertain.removeAll { $0 == effectID }
        if resolution == "done" {
            interrupted.confirmed.append(effectID)
        }
        interruptedByThread[threadID] = interrupted
    }

    @discardableResult
    public func createThread(
        projectID: String,
        title: String,
        isPrivate: Bool,
        backend: String,
        budgetCapMicro: Int64? = nil,
        initialPrompt: String = ""
    ) -> ThreadRecord {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let id = GuildULID.generate(prefix: "thr_")
        let record = ThreadRecord(
            id: id,
            projectID: projectID,
            visibility: isPrivate ? Guildhall_V1_ThreadVisibility.private.protoEnumName : Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: currentMemberID,
            title: title,
            status: "THREAD_STATUS_ACTIVE",
            backendOverride: backend,
            budgetCapMicro: budgetCapMicro,
            lastSeq: 0,
            createdAt: nowMs,
            updatedAt: nowMs
        )
        threadsByID[id] = record
        messagesByThread[id] = []
        if !initialPrompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            sendMessage(threadID: id, text: initialPrompt, mode: "MESSAGE_MODE_QUEUE")
        }
        return record
    }

    // MARK: - P12 / P07 Build Queue Actions (WP-205)

    /// Cancels a build job when owned by the current member (or when admin/lead).
    @discardableResult
    public func cancelBuildJob(jobID: String) -> Bool {
        guard let idx = buildJobs.firstIndex(where: { $0.id == jobID }) else { return false }
        let job = buildJobs[idx]
        guard job.ownerMemberID == currentMemberID || roles.isLeadOrHigher else {
            return false
        }
        buildJobs[idx].state = "cancelled"
        return true
    }

    // MARK: - P22 Project Board Move with Optimistic Concurrency (WP-205)

    /// Moves a board card using optimistic locking (`expectedVersion`).
    /// If the server's current version differs, surfaces `activeBoardConflict` without overwriting.
    @discardableResult
    public func moveBoardCard(
        cardID: String,
        to column: IOSBoardColumn,
        expectedVersion: Int64
    ) -> Bool {
        guard let idx = boardCards.firstIndex(where: { $0.id == cardID }) else { return false }
        let current = boardCards[idx]
        if current.version != expectedVersion {
            activeBoardConflict = IOSBoardMoveConflict(
                cardID: cardID,
                attemptedColumn: column,
                expectedVersion: expectedVersion,
                serverCard: current
            )
            return false
        }
        boardCards[idx].column = column
        boardCards[idx].version += 1
        activeBoardConflict = nil
        return true
    }

    public func resolveBoardConflict(keepMine: Bool) {
        guard let conflict = activeBoardConflict,
              let idx = boardCards.firstIndex(where: { $0.id == conflict.cardID })
        else {
            activeBoardConflict = nil
            return
        }
        if keepMine {
            boardCards[idx].column = conflict.attemptedColumn
            boardCards[idx].version += 1
        }
        activeBoardConflict = nil
    }

    // MARK: - P17 Privacy & Diagnostics Sync (WP-206, WP-186)

    public func setMyCrashReporting(enabled: Bool) async {
        crashReporter.updatePolicy(memberEnabled: enabled)
        appStore.crashReportsMemberEnabled = enabled
        if let rpc = appStore.rpcClient {
            _ = try? await rpc.setMyCrashReporting(enabled: enabled)
        }
        auditLogs.insert(
            IOSAuditLogRow(
                id: GuildULID.generate(prefix: "aud_"),
                action: "setting.changed",
                actorName: currentMemberName,
                target: "me.crash_reports",
                client: crashReporter.platformKind,
                deviceID: emergencyController.deviceID,
                detail: "me.crash_reports=\(enabled)",
                timestampMs: Int64(Date().timeIntervalSince1970 * 1000)
            ),
            at: 0
        )
    }

    /// Deletes one diagnostic from BOTH P17 › My diagnostics and P18 › Diagnostics (WP-206 acceptance!).
    public func deleteMyDiagnostic(id: String) async {
        allDiagnostics.removeAll { $0.id == id && $0.memberID == currentMemberID }
        if let rpc = appStore.rpcClient {
            _ = try? await rpc.deleteMyDiagnostic(id: id)
        }
    }

    /// Deletes all of the current member's diagnostics from BOTH P17 and P18.
    public func deleteAllMyDiagnostics() async {
        allDiagnostics.removeAll { $0.memberID == currentMemberID }
        if let rpc = appStore.rpcClient {
            _ = try? await rpc.deleteAllMyDiagnostics(confirm: true)
        }
    }

    // MARK: - P18 Level-E Emergency Action State Commit (WP-206, WP-195)

    public func applyCommittedEmergencyAction(_ action: IOSEmergencyAction, audit: IOSEmergencyAuditRecord) {
        switch action {
        case .ackAlert(let alertID, _, _):
            if let idx = alerts.firstIndex(where: { $0.id == alertID }) {
                alerts[idx].state = "acked"
                alerts[idx].ackedBy = audit.actorName
            }
        case .assignAlert(let alertID, _, _, let toMemberName, _):
            if let idx = alerts.firstIndex(where: { $0.id == alertID }) {
                alerts[idx].state = "assigned"
                alerts[idx].assignedTo = toMemberName
            }
        case .pauseQueue:
            isQueuePaused = true
            queuePausedBy = audit.actorName
        case .resumeQueue:
            isQueuePaused = false
            queuePausedBy = ""
        case .runHeavyJobsNow:
            var hubState = appStore.hubStatusStore.hubState
            var status = hubState.status ?? HubStatusState()
            var win = status.window ?? WindowStatusState(enabled: true, effective: true, active: true, start: "02:00", end: "06:00")
            win.active = true
            win.manual = true
            win.manualBy = audit.actorName
            win.manualAt = audit.timestampMs
            status.window = win
            hubState.status = status
            appStore.hubStatusStore.apply(hubState)
        case .drainNode(let nodeID, _):
            if let idx = buildNodes.firstIndex(where: { $0.id == nodeID }) {
                buildNodes[idx].state = "draining"
                buildNodes[idx].enabled = false
            }
        case .enableNode(let nodeID, _):
            if let idx = buildNodes.firstIndex(where: { $0.id == nodeID }) {
                buildNodes[idx].state = "online"
                buildNodes[idx].enabled = true
            }
        case .killSwitch(let on, let scope, _):
            killSwitchOn = on
            killSwitchScope = scope
        }

        auditLogs.insert(
            IOSAuditLogRow(
                id: audit.id,
                action: audit.action,
                actorName: audit.actorName,
                target: audit.target,
                client: audit.client,
                deviceID: audit.deviceID,
                detail: "reauth=\(audit.reauthKind.rawValue)",
                timestampMs: audit.timestampMs
            ),
            at: 0
        )
    }

    // MARK: - Initial Workspace Seeding

    private func populateInitialWorkspace() {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)

        projects = [
            ProjectRecord(
                id: "prj_demo",
                name: "Guild Hall Core",
                stage: "Phase 2",
                defaultBackend: "claude_code",
                departmentID: "dept_eng"
            ),
            ProjectRecord(
                id: "prj_mobile",
                name: "Mobile Apps",
                stage: "Phase 2",
                defaultBackend: "codex",
                departmentID: "dept_eng"
            ),
        ]

        let sharedThread = ThreadRecord(
            id: "thr_demo",
            projectID: "prj_demo",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: currentMemberID,
            title: "Ship iOS/iPadOS adaptive client",
            status: "THREAD_STATUS_ACTIVE",
            backendOverride: "claude_code",
            branch: "wp/203-207-307-ios",
            budgetCapMicro: nil,
            lastSeq: 2,
            createdAt: nowMs - 3_600_000,
            updatedAt: nowMs - 60_000,
            queuedMessages: 1
        )
        let privateThread = ThreadRecord(
            id: "thr_priv",
            projectID: "prj_demo",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: currentMemberID,
            title: "Private architecture scratchpad",
            status: "THREAD_STATUS_ACTIVE",
            backendOverride: "hermes",
            budgetCapMicro: nil,
            lastSeq: 1,
            createdAt: nowMs - 7_200_000,
            updatedAt: nowMs - 120_000
        )
        threadsByID[sharedThread.id] = sharedThread
        threadsByID[privateThread.id] = privateThread
        messagesByThread[sharedThread.id] = [
            MessageRecord(
                id: "msg_1",
                threadID: sharedThread.id,
                seq: 1,
                senderID: currentMemberID,
                kind: "MESSAGE_KIND_USER",
                state: "MESSAGE_STATE_COMMITTED",
                text: "Verify queue ETA and Level-E emergency actions on iPhone.",
                createdAt: nowMs - 600_000
            ),
            MessageRecord(
                id: "msg_2",
                threadID: sharedThread.id,
                seq: 2,
                senderID: "agent_claude",
                kind: "MESSAGE_KIND_AGENT",
                state: "MESSAGE_STATE_COMMITTED",
                text: "All five Level-E emergency actions require confirmation and Face ID / Touch ID / passcode.",
                createdAt: nowMs - 300_000
            ),
        ]
        messagesByThread[privateThread.id] = [
            MessageRecord(
                id: "msg_priv_1",
                threadID: privateThread.id,
                seq: 1,
                senderID: currentMemberID,
                kind: "MESSAGE_KIND_USER",
                state: "MESSAGE_STATE_COMMITTED",
                text: "Private notes never visible to anyone else or on TV walls.",
                createdAt: nowMs - 400_000
            ),
        ]

        buildJobs = [
            IOSBuildJobItem(
                id: "job_demo",
                projectID: "prj_demo",
                threadID: "thr_demo",
                title: "iOS Archive & UI Tests",
                kind: "ui_test",
                state: "queued",
                ownerMemberID: currentMemberID,
                ownerName: currentMemberName,
                position: 1,
                etaAtMs: nowMs + 600_000,
                etaSampleCount: 12,
                routeKind: "cloud",
                cloudRunnerName: "gh-ios-runner",
                signedWithSummary: "guildhall-ios · appstore · devinfo 78b1d67",
                artifactNames: ["GuildHallIOS.ipa"],
                logText: "[build] swift build --package-path apple/GuildHallIOS\n[test] 42 passed, 0 failed",
                diffSummary: "+240 / -12 across 4 files",
                changedFiles: ["apple/GuildHallIOS/Package.swift", "apple/GuildHallIOS/Sources/GuildHallIOSCore/Shell/IOSRoute.swift"]
            ),
            IOSBuildJobItem(
                id: "job_win_unsigned",
                projectID: "prj_demo",
                threadID: "thr_demo",
                title: "Windows x64 MSIX",
                kind: "windows",
                state: "succeeded",
                ownerMemberID: "mem_alice",
                ownerName: "Alice",
                position: 2,
                etaAtMs: nil,
                etaSampleCount: 2,
                routeKind: "node",
                nodeName: "win-node-01",
                windowsSigningProvider: "none",
                artifactNames: ["GuildHall-x64.msix"]
            ),
        ]

        runs = [
            IOSRunDetailItem(
                id: "run_demo",
                projectID: "prj_demo",
                threadID: "thr_demo",
                title: "Implement iOS client & packaging",
                kind: "turn",
                state: "succeeded",
                initiatorName: currentMemberName,
                backendModel: "Claude Code · Sonnet",
                durationSeconds: 118,
                steps: ["Read Dev Plan §9.1–§9.14", "Build GuildHallIOS", "Run Swift Testing suite"],
                jobs: buildJobs,
                testsPassed: 42,
                testsFailed: 0
            ),
        ]

        boardCards = [
            IOSBacklogCard(id: "itm_demo", projectID: "prj_demo", title: "Verify TestFlight precheck gate", notes: "Reject developer_account_unconfirmed <5s", column: .inProgress, assigneeName: currentMemberName, priority: "P0", version: 3, linkedThreadID: "thr_demo"),
            IOSBacklogCard(id: "itm_2", projectID: "prj_demo", title: "Audit zh-Hans strings on iPhone SE", column: .todo, assigneeName: "Alice", priority: "P1", version: 1),
            IOSBacklogCard(id: "itm_3", projectID: "prj_demo", title: "Verify 30s background socket close", column: .done, assigneeName: currentMemberName, priority: "P1", version: 2),
        ]

        inboxItems = [
            IOSInboxItem(id: "inb_1", kind: .releaseSignOff, title: "Sign off iOS TestFlight build #42", subtitle: "Guild Hall Core · match appstore", targetRoute: .thread(threadID: "thr_demo", scrollToSeq: nil)),
            IOSInboxItem(id: "inb_2", kind: .question, title: "Confirm exclusive window days", subtitle: "Ship iOS/iPadOS adaptive client", targetRoute: .thread(threadID: "thr_demo", scrollToSeq: 2)),
        ]

        notifications = [
            IOSNotificationItem(id: "ntf_1", category: "release", title: "Release sign-off requested", body: "iOS build #42 is Held awaiting release manager sign-off.", unread: true, targetRoute: .runDetail(runID: "run_demo")),
            IOSNotificationItem(id: "ntf_2", category: "build", title: "Windows MSIX finished", body: "Completed on node: win-node-01 (Unsigned).", unread: false, targetRoute: .runsHistory),
        ]

        teamToday = IOSTeamTodaySummary(
            date: "2026-12-13",
            activeMembers: 6,
            sharedThreadsActive: 4,
            buildsSucceededToday: 11,
            openBlockers: ["Confirm Apple Developer account in P19 › Developer info and signing"],
            memberDrilldowns: [
                IOSTeamMemberDrilldown(id: "mem_demo", name: "Alice Chen", department: "Engineering", sharedThreadsCount: 3, completedRunsCount: 8, activeMinutesToday: 215),
                IOSTeamMemberDrilldown(id: "mem_owner", name: currentMemberName, department: "Engineering", sharedThreadsCount: 4, completedRunsCount: 12, activeMinutesToday: 260),
            ]
        )

        morningBrief = IOSMorningBrief(
            date: "2026-12-13",
            highlights: ["macOS & Android Phase 2/3 suites green", "iOS adaptive client ready for pilot"],
            blockers: ["Apple developer account awaiting final confirmation"],
            buildSummary: "11 builds succeeded · p95 queue wait 1m 40s · cloud: gh-ios-runner used 2x",
            missedSchedule: false
        )

        dailyLogEntries = [
            IOSDailyLogEntry(id: "log_1", timeLabel: "09:15", summary: "Reviewed P18 Level-E emergency biometric flow", projectName: "Guild Hall Core"),
            IOSDailyLogEntry(id: "log_2", timeLabel: "11:00", summary: "Validated queue ETA and cloud runner route badges", projectName: "Mobile Apps"),
        ]
        dailyUpdateDraft = "- Completed iOS P01–P30 adaptive layouts\n- Verified biometric Level-E actions and crash report opt-out"

        alerts = [
            IOSAdminAlertItem(id: "alt_1", kind: "hub_memory_pressure", severity: "warning", title: "Hub memory pressure warning", source: "guards", state: "new", routedTo: currentMemberName),
            IOSAdminAlertItem(id: "alt_2", kind: "node_unhealthy", severity: "critical", title: "win-node-01 disk low (12% free)", source: "nodes", state: "new", routedTo: currentMemberName),
        ]

        buildNodes = [
            IOSBuildNodeItem(id: "nod_mac1", name: "mac-studio-node", platform: "macOS", state: "online", enabled: true, trustedSigning: true, diskFreePercent: 74),
            IOSBuildNodeItem(id: "nod_win1", name: "win-node-01", platform: "Windows", state: "online", enabled: true, trustedSigning: false, diskFreePercent: 12),
        ]

        cloudRunners = [
            IOSCloudRunnerItem(id: "clr_1", name: "gh-ios-runner", provider: "GitHub Actions", repository: "CodeByVoid/guildhall", enabled: true, spendCapMicro: nil, spendMonthMicro: 3_500_000),
        ]

        wallDevices = [
            IOSWallDeviceItem(id: "wal_1", name: "Studio Wall Apple TV", mode: "full", scope: "all_shared", appVersion: "1.0.0"),
        ]

        allDiagnostics = [
            IOSDiagnosticReport(id: "err_1", memberID: currentMemberID, platform: "ios", appVersion: "0.1.0", build: "42", osVersion: "iOS 18.2", deviceClass: "iPhone", errorCode: "EXC_BAD_ACCESS", stackHash: "sha_1001", stackTrace: "0 GuildHallIOSCore IOSThreadTimelineView.update()\n1 SwiftUI", createdAtMs: nowMs - 86_400_000),
            IOSDiagnosticReport(id: "err_2", memberID: currentMemberID, platform: "ipados", appVersion: "0.1.0", build: "42", osVersion: "iPadOS 18.2", deviceClass: "iPad", errorCode: "MXHangDiagnostic", stackHash: "sha_1002", stackTrace: "0 GuildHallIOSCore IOSBoardView.layout()\n1 UIKit", createdAtMs: nowMs - 43_200_000),
            IOSDiagnosticReport(id: "err_other", memberID: "mem_alice", platform: "ios", appVersion: "0.1.0", build: "41", osVersion: "iOS 18.2", deviceClass: "iPhone", errorCode: "NSException", stackHash: "sha_1003", stackTrace: "0 GuildKitNet StreamClient.receive()", createdAtMs: nowMs - 20_000_000),
        ]

        membersDirectory = [
            IOSMemberDirectoryRow(id: currentMemberID, name: currentMemberName, feishuEmail: "taylor@team.local", department: "Engineering", roles: ["super_admin", "admin", "release_manager", "lead"], status: "active", isOwner: true),
            IOSMemberDirectoryRow(id: "mem_alice", name: "Alice Chen", feishuEmail: "alice@team.local", department: "Engineering", roles: ["developer", "admin"], status: "active", isOwner: false),
            IOSMemberDirectoryRow(id: "mem_cto", name: "CTO", feishuEmail: "cto@team.local", department: "Executive", roles: ["executive"], status: "active", isOwner: false),
        ]

        permissionMatrix = [
            IOSPermissionMatrixRow(id: "perm_1", area: "Threads", permission: "Create & steer shared threads", allowed: true, grantSource: "developer on Guild Hall Core"),
            IOSPermissionMatrixRow(id: "perm_2", area: "Build", permission: "Run heavy jobs now", allowed: true, grantSource: "lead / admin"),
            IOSPermissionMatrixRow(id: "perm_3", area: "Signing", permission: "Sign off release (R6)", allowed: true, grantSource: "release_manager"),
            IOSPermissionMatrixRow(id: "perm_4", area: "Admin", permission: "Release kill switch (scope: all)", allowed: true, grantSource: "super_admin"),
            IOSPermissionMatrixRow(id: "perm_5", area: "Privacy", permission: "Read other members' private threads", allowed: false, grantSource: "Forbidden by spec (D2 / R29)"),
        ]

        auditLogs = [
            IOSAuditLogRow(id: "aud_seed_1", action: "privacy.acked", actorName: currentMemberName, target: "privacy_notice:v1", client: "ios", deviceID: emergencyController.deviceID, detail: "version=1", timestampMs: nowMs - 500_000),
            IOSAuditLogRow(id: "aud_seed_2", action: "setting.changed", actorName: currentMemberName, target: "turn.queue.merge_same_sender", client: "macos", deviceID: "dev_mac_1", detail: "false -> false", timestampMs: nowMs - 400_000),
        ]

        developerAccounts = [
            IOSDeveloperAccountSummary(id: "dev_apple", platform: "Apple", status: .configured, accountLabel: "Organization · TEAM123456", detail: "devinfo: apple/asc-api-key.sops"),
            IOSDeveloperAccountSummary(id: "dev_play", platform: "Google Play", status: .unconfigured, accountLabel: "Pilot APK outside Play (Q39)", detail: "distribution.android.play_internal=false"),
            IOSDeveloperAccountSummary(id: "dev_win", platform: "Windows", status: .confirmed, accountLabel: "Provider: none (Unsigned)", detail: "No production certificate configured (informational)"),
        ]

        automationPolicies = [
            IOSAutomationPolicyRow(id: "apol_1", key: "automation.l0_l2.approver", titleEn: "L0–L2 automation approver", titleZh: "L0–L2 自动化审批角色", valueSummary: "dept_lead / admin"),
            IOSAutomationPolicyRow(id: "apol_2", key: "automation.l3.batch_enabled", titleEn: "L3 autonomous batches", titleZh: "L3 自主批处理", valueSummary: "Disabled (Phase 4 trigger)"),
            IOSAutomationPolicyRow(id: "apol_3", key: "automation.default_budget", titleEn: "Default automation budget cap", titleZh: "默认自动化预算上限", valueSummary: "Unlimited"),
        ]

        automations = [
            IOSAutomationItem(id: "aut_demo", name: "Nightly PR Hygiene", projectID: "prj_demo", autonomyLevel: "L1", triggerSummary: "Workdays 07:45", paused: false, steps: ["Scan stale branches", "Draft summary card", "Post to project thread"], budgetCapMicro: nil),
            IOSAutomationItem(id: "aut_2", name: "Release Notes Draft", projectID: "prj_mobile", autonomyLevel: "L2", triggerSummary: "On stage archive close", paused: true, steps: ["Collect merged PR trailers", "Generate bilingual changelog"], budgetCapMicro: nil),
        ]

        libraryItems = [
            IOSLibraryItem(id: "lib_ag_1", kind: .agent, name: "Hermes Coordinator", summary: "Default control-plane agent for triage, briefs, and work orders.", usageCount: 148),
            IOSLibraryItem(id: "lib_sk_1", kind: .skill, name: "iOS Token Audit", summary: "Checks SwiftUI views against GuildKitDesign tokens.", usageCount: 34),
            IOSLibraryItem(id: "lib_pr_1", kind: .prompt, name: "Release Readiness Checklist", summary: "Structured pre-TestFlight verification prompt.", usageCount: 27),
        ]

        stageArchives = [
            IOSStageArchiveItem(
                id: "stg_1",
                projectID: "prj_demo",
                stageName: "Phase 2 · Mobile Pilot",
                closed: false,
                documents: [
                    ("Design Sign-off.md", "present"),
                    ("QA Acceptance Report.md", "present"),
                    ("TestFlight Release Notes.md", "missing"),
                ],
                snapshotID: "snap_phase2_01"
            ),
        ]

        // Seed healthy default 8 GB baseline HubStatus so P18 status strip works immediately.
        var hubState = HubState()
        hubState.status = HubStatusState(
            degraded: [],
            affectsMe: [],
            memory: MemoryStatusState(pressure: "normal", usedBytes: 4_800_000_000, totalBytes: 8_589_934_592, swapBytes: 256_000_000),
            disk: DiskStatusState(usedPercent: 48, level: 0, freeBytes: 260_000_000_000),
            queue: HubQueueStatusState(paused: false, length: 2, runningJobID: "job_demo", runningRoute: "cloud: gh-ios-runner"),
            profile: HubProfileState(
                name: Guildhall_V1_ProfileName.lean.protoEnumName,
                memoryBytes: 8 * 1024 * 1024 * 1024,
                diskClass: "512GB",
                displayName: "8 GB baseline",
                displayKey: "hub.profile.lean"
            ),
            window: WindowStatusState(enabled: true, effective: true, active: false, start: "02:00", end: "06:00", days: ["mon", "tue", "wed", "thu", "fri", "sat", "sun"]),
            ups: UpsStatusState(present: true, onBattery: false, percent: 100, minutesLeft: 45, state: "mains"),
            killSwitch: KillSwitchStatusState(on: false, scope: "all"),
            alerts: AlertCountsState(open: 2, critical: 1, warning: 1, info: 0, unacknowledged: 2),
            onDuty: OnDutyNowState(
                primary: OnDutyPersonState(memberID: currentMemberID, name: currentMemberName, until: nowMs + 28_800_000),
                rosterConfigured: true
            )
        )
        appStore.hubStatusStore.apply(hubState)
        appStore.hubStatusStore.updateConnectionState(.connected(bootID: "boot_local", serverTimeMs: nowMs))
    }
}

private final class NoopSocketLifecycleController: SocketLifecycleController, Sendable {
    func connectAndReplay() async {}
    func closeForBackground() async {}
}
