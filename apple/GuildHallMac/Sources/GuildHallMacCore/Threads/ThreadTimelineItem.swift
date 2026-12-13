// GuildHallMacCore — Normalized P05 Thread timeline items, incremental diffing, inspector models,
// and dynamic wait/window presentation helpers (zero hardcoded 01:00 / 05:00).
// Spec: Dev Plan §7.4, §7.8, §16.7, §22 WP-142; Master Plan 7.1, 7.6, 7.9, R6, R13, R48, R50.

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitState

/// Composer send mode selector (P05: Queue vs Steer, plus inline Team Comment).
public enum ThreadComposerMode: String, CaseIterable, Sendable, Hashable, Identifiable {
    case queue
    case steer
    case comment

    public var id: String { rawValue }

    public var protoMessageMode: Guildhall_V1_MessageMode {
        switch self {
        case .queue, .comment: return .queue
        case .steer: return .steer
        }
    }

    public func title(locale: GuildLocale) -> String {
        switch self {
        case .queue: return MacL10n.string("mac.thread.composer.mode.queue", locale: locale)
        case .steer: return MacL10n.string("mac.thread.composer.mode.steer", locale: locale)
        case .comment: return MacL10n.string("mac.thread.composer.mode.comment", locale: locale)
        }
    }
}

/// All 6 right-panel inspector tabs required by Dev Plan §7.4 and WP-142.
public enum ThreadInspectorTab: String, CaseIterable, Sendable, Hashable, Identifiable {
    case liveRun
    case branchLock
    case files
    case testsQueue
    case workOrder
    case feishuSync

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .liveRun: return "mac.thread.inspector.tab.liveRun"
        case .branchLock: return "mac.thread.inspector.tab.branchLock"
        case .files: return "mac.thread.inspector.tab.files"
        case .testsQueue: return "mac.thread.inspector.tab.testsQueue"
        case .workOrder: return "mac.thread.inspector.tab.workOrder"
        case .feishuSync: return "mac.thread.inspector.tab.feishuSync"
        }
    }

    public var icon: GuildIcon {
        switch self {
        case .liveRun: return .runs
        case .branchLock: return .lock
        case .files: return .library
        case .testsQueue: return .buildQueue
        case .workOrder: return .board
        case .feishuSync: return .thread
        }
    }
}

/// Active collaboration modal/sheet presented from P05 (dismissible with Esc per §7.4).
public enum ThreadSheetAction: Identifiable, Sendable, Equatable {
    case pinDecision(messageID: String, suggestedWhat: String)
    case tagMembers(messageID: String)
    case branchThread(fromSeq: Int64)
    case addComment(replyToID: String, replyToSeq: Int64?)
    case editCatchUp

    public var id: String {
        switch self {
        case .pinDecision(let mid, _): return "pin:\(mid)"
        case .tagMembers(let mid): return "tag:\(mid)"
        case .branchThread(let seq): return "branch:\(seq)"
        case .addComment(let rid, _): return "comment:\(rid)"
        case .editCatchUp: return "catchup:edit"
        }
    }
}

/// Structured PR / Commit metadata shown in timeline cards and the Branch & Lock inspector tab.
public struct ThreadPRCommitCardModel: Sendable, Equatable, Hashable {
    public let id: String
    public let seq: Int64
    public let title: String
    public let branch: String
    public let commitSHA: String
    public let prURL: String?
    public let reviewCheckStatus: String
    public let createdAt: Int64

    public init(
        id: String,
        seq: Int64,
        title: String,
        branch: String,
        commitSHA: String,
        prURL: String? = nil,
        reviewCheckStatus: String = "pending",
        createdAt: Int64 = 0
    ) {
        self.id = id
        self.seq = seq
        self.title = title
        self.branch = branch
        self.commitSHA = commitSHA
        self.prURL = prURL
        self.reviewCheckStatus = reviewCheckStatus
        self.createdAt = createdAt
    }
}

/// Work Order entry displayed in the Inspector Work Order tab (Hermes Kanban / Coder dispatches).
public struct ThreadWorkOrderModel: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let key: String
    public let title: String
    public let column: String
    public let syncState: String
    public let backendLabel: String
    public let isCoderDispatch: Bool
    public let updatedAt: Int64

    public init(
        id: String,
        key: String,
        title: String,
        column: String,
        syncState: String = "",
        backendLabel: String = "",
        isCoderDispatch: Bool = false,
        updatedAt: Int64 = 0
    ) {
        self.id = id
        self.key = key
        self.title = title
        self.column = column
        self.syncState = syncState
        self.backendLabel = backendLabel
        self.isCoderDispatch = isCoderDispatch
        self.updatedAt = updatedAt
    }
}

/// Linked Feishu thread / topic sync model displayed in the Inspector Feishu sync tab.
public struct ThreadFeishuSyncModel: Sendable, Equatable, Hashable {
    public enum Status: String, Sendable, Equatable, Hashable {
        case synced
        case pending
        case conflict
        case error
        case unlinked
        case privateExcluded
    }

    public let status: Status
    public let feishuGroupID: String
    public let feishuTopicID: String
    public let lastSyncedAt: Int64?
    public let errorDetail: String

    public init(
        status: Status,
        feishuGroupID: String = "",
        feishuTopicID: String = "",
        lastSyncedAt: Int64? = nil,
        errorDetail: String = ""
    ) {
        self.status = status
        self.feishuGroupID = feishuGroupID
        self.feishuTopicID = feishuTopicID
        self.lastSyncedAt = lastSyncedAt
        self.errorDetail = errorDetail
    }
}

/// Parsed Catch-up card sections (Summary / Next steps / Blockers) from reporter runs.
public struct CatchUpSectionsModel: Sendable, Equatable {
    public let summaryLines: [String]
    public let nextStepLines: [String]
    public let blockerLines: [String]
    public let rawText: String

    public static func parse(_ text: String) -> CatchUpSectionsModel {
        enum Bucket { case summary, nextSteps, blockers }
        var current: Bucket = .summary
        var summary: [String] = []
        var nextSteps: [String] = []
        var blockers: [String] = []

        for rawLine in text.split(separator: "\n", omittingEmptySubsequences: false) {
            let trimmed = rawLine.trimmingCharacters(in: .whitespaces)
            if trimmed.isEmpty { continue }
            let lower = trimmed.lowercased()
            if lower.hasPrefix("## summary") || lower.hasPrefix("summary:") || lower.hasPrefix("摘要:") || lower.hasPrefix("摘要：") {
                current = .summary
                let remainder = trimmed.drop(while: { $0 != ":" && $0 != "：" }).dropFirst().trimmingCharacters(in: .whitespaces)
                if !remainder.isEmpty { summary.append(remainder) }
                continue
            }
            if lower.hasPrefix("## next") || lower.hasPrefix("next steps:") || lower.hasPrefix("next:") || lower.hasPrefix("下一步:") || lower.hasPrefix("下一步：") {
                current = .nextSteps
                let remainder = trimmed.drop(while: { $0 != ":" && $0 != "：" }).dropFirst().trimmingCharacters(in: .whitespaces)
                if !remainder.isEmpty { nextSteps.append(remainder) }
                continue
            }
            if lower.hasPrefix("## blocker") || lower.hasPrefix("blockers:") || lower.hasPrefix("阻塞:") || lower.hasPrefix("阻塞项:") || lower.hasPrefix("阻塞项：") {
                current = .blockers
                let remainder = trimmed.drop(while: { $0 != ":" && $0 != "：" }).dropFirst().trimmingCharacters(in: .whitespaces)
                if !remainder.isEmpty { blockers.append(remainder) }
                continue
            }
            let cleaned = trimmed.hasPrefix("- ") ? String(trimmed.dropFirst(2)) : trimmed
            switch current {
            case .summary: summary.append(cleaned)
            case .nextSteps: nextSteps.append(cleaned)
            case .blockers: blockers.append(cleaned)
            }
        }
        return CatchUpSectionsModel(
            summaryLines: summary,
            nextStepLines: nextSteps,
            blockerLines: blockers,
            rawText: text
        )
    }
}

/// Stable, `Equatable`, `Sendable` timeline row model consumed by `ThreadTimelineTableView` (`NSTableView`).
public struct ThreadTimelineItem: Identifiable, Sendable, Equatable {
    public enum Kind: Sendable, Equatable {
        case branchOrigin(parentThreadID: String, parentSeq: Int64)
        case userMessage(MessageRecord, isOfflinePending: Bool)
        case agentMessage(MessageRecord, backendLabel: String, isCoderDispatch: Bool)
        case streamingResponse(StreamingTextState, backendLabel: String, isCoderDispatch: Bool)
        case comment(MessageRecord)
        case planCard([PlanStepState])
        case toolCall(AgentToolState)
        case systemNotice(title: String, detail: String, tone: GuildBadgeTone, icon: GuildIcon, createdAt: Int64)
        case prCommitCard(ThreadPRCommitCardModel)
        case pinnedDecision(DecisionRecord)
        case approvalNotice(ApprovalState)
        case releaseSignOff(SignOffRequestRecord)
    }

    public let id: String
    public let seq: Int64?
    public let kind: Kind

    public init(id: String, seq: Int64? = nil, kind: Kind) {
        self.id = id
        self.seq = seq
        self.kind = kind
    }

    /// Cell reuse identifier key (maps 1:1 to `NSUserInterfaceItemIdentifier` in `NSTableView`).
    public var reuseIdentifierKey: String {
        switch kind {
        case .branchOrigin: return "gh.timeline.branchOrigin"
        case .userMessage: return "gh.timeline.userMessage"
        case .agentMessage: return "gh.timeline.agentMessage"
        case .streamingResponse: return "gh.timeline.streamingResponse"
        case .comment: return "gh.timeline.comment"
        case .planCard: return "gh.timeline.planCard"
        case .toolCall: return "gh.timeline.toolCall"
        case .systemNotice: return "gh.timeline.systemNotice"
        case .prCommitCard: return "gh.timeline.prCommitCard"
        case .pinnedDecision: return "gh.timeline.pinnedDecision"
        case .approvalNotice: return "gh.timeline.approvalNotice"
        case .releaseSignOff: return "gh.timeline.releaseSignOff"
        }
    }
}

/// Incremental row diff result applied surgically to `NSTableView` (zero full reloads on deltas).
public struct ThreadTimelineDiffResult: Sendable, Equatable {
    public let requiresFullReload: Bool
    public let removedIndexes: IndexSet
    public let insertedIndexes: IndexSet
    public let updatedIndexes: IndexSet

    public var isEmpty: Bool {
        !requiresFullReload && removedIndexes.isEmpty && insertedIndexes.isEmpty && updatedIndexes.isEmpty
    }

    public static func compute(old: [ThreadTimelineItem], new: [ThreadTimelineItem]) -> ThreadTimelineDiffResult {
        if old.isEmpty && new.isEmpty {
            return ThreadTimelineDiffResult(requiresFullReload: false, removedIndexes: [], insertedIndexes: [], updatedIndexes: [])
        }
        if old.isEmpty || new.isEmpty {
            return ThreadTimelineDiffResult(requiresFullReload: true, removedIndexes: [], insertedIndexes: [], updatedIndexes: [])
        }

        // Fast path 1: same length & same IDs -> check changed rows in O(K) from tail first, then full scan only if needed.
        if old.count == new.count {
            var changed = IndexSet()
            var idsMatch = true
            for i in 0..<old.count {
                if old[i].id != new[i].id {
                    idsMatch = false
                    break
                }
                if old[i] != new[i] {
                    changed.insert(i)
                }
            }
            if idsMatch {
                return ThreadTimelineDiffResult(requiresFullReload: false, removedIndexes: [], insertedIndexes: [], updatedIndexes: changed)
            }
        }

        // Fast path 2: pure append at tail (extremely common when new messages or streaming items arrive).
        if new.count > old.count {
            var prefixMatches = true
            var updated = IndexSet()
            for i in 0..<old.count {
                if old[i].id != new[i].id {
                    prefixMatches = false
                    break
                }
                if old[i] != new[i] {
                    updated.insert(i)
                }
            }
            if prefixMatches {
                let inserted = IndexSet(integersIn: old.count..<new.count)
                return ThreadTimelineDiffResult(requiresFullReload: false, removedIndexes: [], insertedIndexes: inserted, updatedIndexes: updated)
            }
        }

        // General diff by stable ID.
        let oldIDs = old.map(\.id)
        let newIDs = new.map(\.id)
        let diff = newIDs.difference(from: oldIDs)
        var removed = IndexSet()
        var inserted = IndexSet()
        for change in diff {
            switch change {
            case .remove(let offset, _, _): removed.insert(offset)
            case .insert(let offset, _, _): inserted.insert(offset)
            }
        }
        // Check surviving rows for content changes using post-removal/insertion indices.
        var oldByID: [String: ThreadTimelineItem] = Dictionary(minimumCapacity: old.count)
        for item in old { oldByID[item.id] = item }
        var updated = IndexSet()
        for (idx, item) in new.enumerated() where !inserted.contains(idx) {
            if let prev = oldByID[item.id], prev != item {
                updated.insert(idx)
            }
        }
        return ThreadTimelineDiffResult(
            requiresFullReload: false,
            removedIndexes: removed,
            insertedIndexes: inserted,
            updatedIndexes: updated
        )
    }
}

/// Shared pure presentation helpers for P05 wait notices, backend/Coder labels, and timeline construction.
public enum ThreadPresentation {
    public static func backendDisplayName(_ backend: String, locale: GuildLocale) -> String {
        let lower = backend.lowercased()
        if lower.contains("hermes") { return MacL10n.string("mac.thread.agent.hermes", locale: locale) }
        if lower.contains("claude") { return MacL10n.string("mac.thread.agent.claudeCode", locale: locale) }
        if lower.contains("codex") { return MacL10n.string("mac.thread.agent.codex", locale: locale) }
        if lower.hasPrefix("acp") { return MacL10n.string("mac.thread.agent.acp", locale: locale) }
        if !backend.isEmpty { return backend }
        return MacL10n.string("mac.thread.agent.default", locale: locale)
    }

    /// Detects whether a turn/message represents a Coder Work Order dispatch (shows "Coder" chip).
    public static func isCoderDispatch(backend: String, profile: String = "", text: String = "") -> Bool {
        let b = backend.lowercased()
        let p = profile.lowercased()
        if p == "coder" || p.contains("work_order") || p.contains("workorder") {
            return true
        }
        if b.contains("claude") || b.contains("codex") || b.hasPrefix("acp") {
            return true
        }
        if text.contains("[Work Order]") || text.contains("[WO-") {
            return true
        }
        return false
    }

    /// Formats a turn waiting notice dynamically using `GuildL10n` placeholders `{start}`, `{end}`, `{countdown}`, `{n}`
    /// — NEVER hardcoding `01:00` or `05:00` (R13, R37, R48).
    public static func waitNoticeText(
        waiting: TurnWaitingState,
        window: WindowStatusState?,
        locale: GuildLocale,
        nowMs: Int64,
        timeZone: TimeZone = .current
    ) -> (title: String, detail: String, tone: GuildBadgeTone, icon: GuildIcon) {
        let reason = waiting.reason.lowercased()
        let detail = waiting.detail

        if reason == "memory" || reason == "turn.wait.memory" || reason == "memory_pressure" {
            let mins: Int64
            if let durS = detail?.expectedDurationS, durS > 0 {
                mins = max(1, (durS + 59) / 60)
            } else {
                mins = 2
            }
            let text = MacL10n.string("turn.wait.memory", locale: locale, args: [String(mins)])
            let action = detail?.actionKey.isEmpty == false
                ? MacL10n.string(detail!.actionKey, locale: locale)
                : MacL10n.string("hub.status.memory.action", locale: locale)
            return (text, action, .warning, .alertWarning)
        }

        if reason == "exclusive_window" || reason == "heavy_window" || reason == "turn.wait.heavywindow" {
            if let startedBy = detail?.startedByName, !startedBy.isEmpty {
                let text = MacL10n.string("turn.wait.heavyWindowManual", locale: locale, args: [startedBy])
                return (text, "", .warning, .exclusiveWindow)
            }
            let endStr: String
            if let endAt = detail?.windowEndAt, endAt > 0 {
                endStr = GuildL10n.formatClockTime(unixMs: endAt, locale: locale, use24Hour: true, timeZone: timeZone)
            } else {
                endStr = BuildJobPresentation.resolvedWindowEnd(window: window, locale: locale, timeZone: timeZone) ?? ""
            }
            let countdownStr: String
            if let endAt = detail?.windowEndAt, endAt > 0 {
                countdownStr = GuildL10n.formatCountdown(remainingSeconds: max(0, (endAt - nowMs) / 1000), locale: locale)
            } else if let nextEnd = window?.nextEndAt, nextEnd > 0 {
                countdownStr = GuildL10n.formatCountdown(remainingSeconds: max(0, (nextEnd - nowMs) / 1000), locale: locale)
            } else {
                countdownStr = ""
            }
            if !endStr.isEmpty && !countdownStr.isEmpty {
                let text = MacL10n.string("turn.wait.heavyWindow", locale: locale, args: [endStr, countdownStr])
                return (text, "", .warning, .exclusiveWindow)
            }
            if !endStr.isEmpty {
                let text = MacL10n.string("window.banner.during", locale: locale, args: [endStr])
                return (text, "", .warning, .exclusiveWindow)
            }
            let startStr = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone) ?? ""
            if !startStr.isEmpty {
                return (MacL10n.string("job.wait.heavyWindow", locale: locale, args: [startStr]), "", .warning, .exclusiveWindow)
            }
            return (MacL10n.string("job.wait.heavyManual", locale: locale), "", .warning, .exclusiveWindow)
        }

        if reason == "agent_slot" || reason == "turn.wait.agentslot" {
            let ahead = detail?.nAhead ?? 1
            let title = MacL10n.string("turn.wait.agentSlot", locale: locale, args: [String(ahead)])
            var sub = MacL10n.string("turn.wait.agentSlot.youCan", locale: locale)
            if let etaAt = detail?.etaAt, etaAt > 0 {
                let etaClock = GuildL10n.formatClockTime(unixMs: etaAt, locale: locale, use24Hour: true, timeZone: timeZone)
                sub = "\(MacL10n.string("queue.eta", locale: locale, args: [etaClock])) · \(sub)"
            }
            return (title, sub, .info, .clockEta)
        }

        if reason == "lock" || reason == "branch_lock" {
            let res = detail?.lockResource.isEmpty == false ? detail!.lockResource : "branch"
            let title = MacL10n.string("mac.thread.inspector.branch.lockTitle", locale: locale)
            return ("\(title) · \(res)", "", .warning, .lock)
        }

        if reason == "build_slot" {
            var title = MacL10n.string("thread.status.waitingBuild", locale: locale)
            if let ahead = detail?.nAhead, ahead > 0 {
                let pos = MacL10n.string("queue.position", locale: locale, args: [String(ahead)])
                title = "\(title) · \(pos)"
            }
            var sub = ""
            if let etaAt = detail?.etaAt, etaAt > 0 {
                let etaClock = GuildL10n.formatClockTime(unixMs: etaAt, locale: locale, use24Hour: true, timeZone: timeZone)
                sub = MacL10n.string("queue.eta", locale: locale, args: [etaClock])
            }
            return (title, sub, .info, .buildQueue)
        }

        return ("\(MacL10n.string("thread.status.waitingBuild", locale: locale)): \(waiting.reason)", "", .warning, .clockEta)
    }

    /// Builds the ordered timeline items array in a single O(N) pass (safe to run off the main actor).
    public static func buildTimelineItems(
        state: ThreadState,
        pendingOutbox: [PendingMessageRecord],
        localNotices: [ThreadTimelineItem],
        window: WindowStatusState?,
        locale: GuildLocale,
        nowMs: Int64,
        timeZone: TimeZone = .current
    ) -> [ThreadTimelineItem] {
        var items: [ThreadTimelineItem] = []
        items.reserveCapacity(
            state.messages.count
                + state.streamingItems.count
                + state.tools.count
                + state.decisions.count
                + state.approvals.count
                + state.signoffs.count
                + pendingOutbox.count
                + localNotices.count
                + 6
        )

        // 1. Branch origin indicator when this thread was branched from a parent thread.
        if let thread = state.thread, !thread.parentThreadID.isEmpty {
            items.append(ThreadTimelineItem(
                id: "branch-origin:\(thread.parentThreadID):\(thread.parentSeq)",
                seq: nil,
                kind: .branchOrigin(parentThreadID: thread.parentThreadID, parentSeq: thread.parentSeq)
            ))
        }

        // 2. Messages (user prompts, agent replies, team comments, system notices).
        let activeBackend = state.runningTurn?.backend ?? state.lastTurn?.backend ?? state.thread?.backendOverride ?? ""
        let activeProfile = state.runningTurn?.profile ?? state.lastTurn?.profile ?? ""
        let activeBackendLabel = backendDisplayName(activeBackend, locale: locale)
        let activeIsCoder = isCoderDispatch(backend: activeBackend, profile: activeProfile)

        let agentKind = Guildhall_V1_MessageKind.agent.protoEnumName
        let commentKind = Guildhall_V1_MessageKind.comment.protoEnumName
        let systemKind = Guildhall_V1_MessageKind.system.protoEnumName

        for msg in state.messages {
            let itemID = msg.id.isEmpty ? "msg-seq-\(msg.seq)" : "msg:\(msg.id)"
            if msg.kind == commentKind {
                items.append(ThreadTimelineItem(id: itemID, seq: msg.seq, kind: .comment(msg)))
            } else if msg.kind == systemKind {
                items.append(ThreadTimelineItem(
                    id: itemID,
                    seq: msg.seq,
                    kind: .systemNotice(
                        title: msg.text,
                        detail: "",
                        tone: .info,
                        icon: .alertInfo,
                        createdAt: msg.createdAt
                    )
                ))
            } else if msg.kind == agentKind {
                let coder = activeIsCoder || msg.text.contains("[Work Order]") || msg.text.contains("[WO-")
                items.append(ThreadTimelineItem(
                    id: itemID,
                    seq: msg.seq,
                    kind: .agentMessage(msg, backendLabel: activeBackendLabel, isCoderDispatch: coder)
                ))
            } else {
                items.append(ThreadTimelineItem(
                    id: itemID,
                    seq: msg.seq,
                    kind: .userMessage(msg, isOfflinePending: false)
                ))
            }
        }

        // 3. Confirmed git.push / github.pr side effects rendered as rich PR / Commit cards.
        let confirmedEnum = Guildhall_V1_SideEffectState.confirmed.protoEnumName
        for se in state.sideEffects where se.state == confirmedEnum && (se.kind == "github.pr" || se.kind == "git.push") {
            let branch = state.thread?.branch ?? ""
            let isPR = se.kind == "github.pr"
            let prURL: String? = (se.result.hasPrefix("http://") || se.result.hasPrefix("https://")) ? se.result : nil
            let sha = isPR ? "" : String(se.result.prefix(12))
            let card = ThreadPRCommitCardModel(
                id: se.id,
                seq: state.base.lastSeq,
                title: isPR ? "PR · \(se.target)" : "Commit · \(se.target)",
                branch: branch,
                commitSHA: sha,
                prURL: prURL,
                reviewCheckStatus: isPR ? "required" : "pushed",
                createdAt: se.updatedAt > 0 ? se.updatedAt : se.createdAt
            )
            items.append(ThreadTimelineItem(id: "pr:\(se.id)", seq: nil, kind: .prCommitCard(card)))
        }

        // 4. Pinned decisions.
        for decision in state.decisions {
            items.append(ThreadTimelineItem(
                id: "decision:\(decision.id)",
                seq: nil,
                kind: .pinnedDecision(decision)
            ))
        }

        // 5. Agent plan card.
        if !state.plan.isEmpty {
            items.append(ThreadTimelineItem(
                id: "plan:\(state.runningTurn?.id ?? "current")",
                seq: nil,
                kind: .planCard(state.plan)
            ))
        }

        // 6. Tool calls & terminal output.
        for tool in state.tools {
            items.append(ThreadTimelineItem(
                id: "tool:\(tool.callID)",
                seq: nil,
                kind: .toolCall(tool)
            ))
        }

        // 7. Live wait notice in timeline when turn is waiting.
        if let waiting = state.waiting {
            let formatted = waitNoticeText(waiting: waiting, window: window, locale: locale, nowMs: nowMs, timeZone: timeZone)
            items.append(ThreadTimelineItem(
                id: "wait:\(waiting.turnID):\(waiting.reason)",
                seq: nil,
                kind: .systemNotice(
                    title: formatted.title,
                    detail: formatted.detail,
                    tone: formatted.tone,
                    icon: formatted.icon,
                    createdAt: nowMs
                )
            ))
        }

        // 8. Live streaming items (delta text & reasoning summary).
        for streamItem in state.streamingItems {
            items.append(ThreadTimelineItem(
                id: "stream:\(streamItem.id)",
                seq: nil,
                kind: .streamingResponse(streamItem, backendLabel: activeBackendLabel, isCoderDispatch: activeIsCoder)
            ))
        }

        // 9. Read-only Feishu ApprovalStatus cards (NEVER an Approve button — §7.11 rule 6).
        for approval in state.approvals {
            items.append(ThreadTimelineItem(
                id: "approval:\(approval.approvalID)",
                seq: nil,
                kind: .approvalNotice(approval)
            ))
        }

        // 10. Release sign-off cards (R6 — "Sign off release", never "Approve").
        for signoff in state.signoffs {
            items.append(ThreadTimelineItem(
                id: "signoff:\(signoff.requestID)",
                seq: nil,
                kind: .releaseSignOff(signoff)
            ))
        }

        // 11. Local transient notices (e.g., tag confirmations).
        items.append(contentsOf: localNotices)

        // 12. Offline outbox pending messages waiting for reconnect (exact FIFO order).
        for pending in pendingOutbox {
            let record = MessageRecord(
                id: "offline:\(pending.clientMsgID)",
                threadID: pending.threadID,
                seq: 0,
                senderID: "",
                clientMsgID: pending.clientMsgID,
                kind: Guildhall_V1_MessageKind.prompt.protoEnumName,
                mode: pending.mode,
                state: Guildhall_V1_MessageState.queued.protoEnumName,
                text: pending.text,
                createdAt: pending.createdAt
            )
            items.append(ThreadTimelineItem(
                id: "offline:\(pending.clientMsgID)",
                seq: nil,
                kind: .userMessage(record, isOfflinePending: true)
            ))
        }

        return items
    }
}
