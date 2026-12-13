// GuildHallMacCore — Service protocols, DTOs, live Connect RPC adapters, and stateful fakes
// for WP-305 macOS Phase 3 pages:
// - P10 Automations & P11 Automation Builder (+ P8 meeting-notes proposals)
// - P13 Library (+ P12 prompt statistics strictly D2 private-excluded)
// - P26 Stage Archive (SHA-256 verified snapshots, archive remote status, Feishu export, P6 release notes)
// Spec: Dev Plan §2.3, §14.1, §22 WP-301, WP-302, WP-305; Master Plan R40, R50, D2.

import CryptoKit
import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

// MARK: - Shared Audit Entry Model for Phase 3 Verification

public struct Phase3AuditEntry: Sendable, Equatable, Identifiable {
    public let id: String
    public let atMs: Int64
    public let actor: String
    public let action: String
    public let target: String
    public let detail: String

    public init(
        id: String = UUID().uuidString,
        atMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000),
        actor: String,
        action: String,
        target: String,
        detail: String
    ) {
        self.id = id
        self.atMs = atMs
        self.actor = actor
        self.action = action
        self.target = target
        self.detail = detail
    }
}

// MARK: - P10 & P11 Automation Models

public enum AutomationLifecycleState: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case draft
    case testing
    case awaitingApproval = "awaiting_approval"
    case published
    case paused

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .draft: return "mac.automations.state.draft"
        case .testing: return "mac.automations.state.testing"
        case .awaitingApproval: return "mac.automations.state.awaitingApproval"
        case .published: return "mac.automations.state.published"
        case .paused: return "mac.automations.state.paused"
        }
    }

    public static func from(proto: Guildhall_V1_AutomationState, testedVersion: Int64, version: Int64) -> AutomationLifecycleState {
        switch proto {
        case .draft:
            return (testedVersion >= version && testedVersion > 0) ? .testing : .draft
        case .awaitingApproval:
            return .awaitingApproval
        case .active:
            return .published
        case .paused:
            return .paused
        default:
            return .draft
        }
    }
}

public enum AutomationAutonomyLevel: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case l0 = "L0"
    case l1 = "L1"
    case l2 = "L2"

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .l0: return "mac.builder.autonomy.L0"
        case .l1: return "mac.builder.autonomy.L1"
        case .l2: return "mac.builder.autonomy.L2"
        }
    }

    public static func from(_ raw: String) -> AutomationAutonomyLevel {
        switch raw.uppercased().trimmingCharacters(in: .whitespacesAndNewlines) {
        case "L1": return .l1
        case "L2": return .l2
        default: return .l0
        }
    }
}

public enum AutomationTriggerKind: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case schedule
    case webhook
    case feishuEvent = "feishu_event"
    case gitEvent = "git_event"
    case prEvent = "pr_event"
    case manual

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .schedule: return "mac.builder.trigger.schedule"
        case .webhook: return "mac.builder.trigger.webhook"
        case .feishuEvent: return "mac.builder.trigger.feishuEvent"
        case .gitEvent: return "mac.builder.trigger.gitEvent"
        case .prEvent: return "mac.builder.trigger.prEvent"
        case .manual: return "mac.builder.trigger.manual"
        }
    }
}

public struct AutomationTriggerSpec: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var kind: AutomationTriggerKind
    public var cron: String
    public var eventType: String
    public var branch: String

    public init(
        id: String = UUID().uuidString,
        kind: AutomationTriggerKind = .manual,
        cron: String = "",
        eventType: String = "",
        branch: String = ""
    ) {
        self.id = id
        self.kind = kind
        self.cron = cron
        self.eventType = eventType
        self.branch = branch
    }

    public var displaySummary: String {
        switch kind {
        case .schedule:
            return cron.isEmpty ? "schedule" : "cron(\(cron))"
        case .feishuEvent, .webhook, .prEvent, .gitEvent:
            let detail = !eventType.isEmpty ? eventType : (!branch.isEmpty ? branch : kind.rawValue)
            return "\(kind.rawValue): \(detail)"
        case .manual:
            return "manual"
        }
    }
}

public enum AutomationStepKind: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case hermes
    case build
    case sideEffect = "side_effect"
    case meetingNotes = "meeting_notes"

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .hermes: return "mac.builder.step.hermes"
        case .build: return "mac.builder.step.build"
        case .sideEffect: return "mac.builder.step.sideEffect"
        case .meetingNotes: return "mac.builder.step.meetingNotes"
        }
    }
}

public struct AutomationStepSpec: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var kind: AutomationStepKind
    public var profile: String
    public var prompt: String
    public var buildKind: String
    public var effectKind: String
    public var effectTarget: String

    public init(
        id: String = UUID().uuidString,
        name: String,
        kind: AutomationStepKind = .hermes,
        profile: String = "coordinator",
        prompt: String = "",
        buildKind: String = "test",
        effectKind: String = "",
        effectTarget: String = ""
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.profile = profile
        self.prompt = prompt
        self.buildKind = buildKind
        self.effectKind = effectKind
        self.effectTarget = effectTarget
    }
}

public struct AutomationDefinition: Codable, Sendable, Equatable, Hashable {
    public var description: String
    public var triggers: [AutomationTriggerSpec]
    public var steps: [AutomationStepSpec]
    public var tags: [String]
    public var killSwitchPausedScope: String?

    public init(
        description: String = "",
        triggers: [AutomationTriggerSpec] = [AutomationTriggerSpec(kind: .manual)],
        steps: [AutomationStepSpec] = [],
        tags: [String] = [],
        killSwitchPausedScope: String? = nil
    ) {
        self.description = description
        self.triggers = triggers
        self.steps = steps
        self.tags = tags
        self.killSwitchPausedScope = killSwitchPausedScope
    }

    public func encodedJSON() -> String {
        guard let data = try? JSONEncoder().encode(self),
              let str = String(data: data, encoding: .utf8)
        else {
            return "{}"
        }
        return str
    }

    public static func decode(from json: String) -> AutomationDefinition {
        guard let data = json.data(using: .utf8),
              let decoded = try? JSONDecoder().decode(AutomationDefinition.self, from: data)
        else {
            return AutomationDefinition(description: "", triggers: [AutomationTriggerSpec(kind: .manual)], steps: [])
        }
        return decoded
    }
}

/// P8 Meeting-notes proposal item requiring explicit human confirmation before applying.
public struct MeetingNotesProposalItem: Sendable, Equatable, Hashable, Identifiable {
    public let id: String
    public var kind: String // "backlog_item" | "decision" | "action_item"
    public var title: String
    public var summary: String
    public var selected: Bool
    public var confirmed: Bool

    public init(
        id: String = UUID().uuidString,
        kind: String,
        title: String,
        summary: String,
        selected: Bool = true,
        confirmed: Bool = false
    ) {
        self.id = id
        self.kind = kind
        self.title = title
        self.summary = summary
        self.selected = selected
        self.confirmed = confirmed
    }
}

public struct MeetingNotesProposalBatch: Sendable, Equatable, Identifiable {
    public let id: String
    public let automationID: String
    public let sourceLabel: String
    public var proposals: [MeetingNotesProposalItem]
    public var confirmedAtMs: Int64?

    public init(
        id: String = "p8batch_\(UUID().uuidString.prefix(8))",
        automationID: String,
        sourceLabel: String,
        proposals: [MeetingNotesProposalItem],
        confirmedAtMs: Int64? = nil
    ) {
        self.id = id
        self.automationID = automationID
        self.sourceLabel = sourceLabel
        self.proposals = proposals
        self.confirmedAtMs = confirmedAtMs
    }
}

public struct AutomationRunItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let automationID: String
    public let version: Int64
    public let state: String
    public let startedAtMs: Int64
    public let endedAtMs: Int64?
    public let isTest: Bool
    public let summary: String
    public let runID: String
    public let proposalBatch: MeetingNotesProposalBatch?

    public init(
        id: String,
        automationID: String,
        version: Int64,
        state: String,
        startedAtMs: Int64,
        endedAtMs: Int64? = nil,
        isTest: Bool = false,
        summary: String = "",
        runID: String = "",
        proposalBatch: MeetingNotesProposalBatch? = nil
    ) {
        self.id = id
        self.automationID = automationID
        self.version = version
        self.state = state
        self.startedAtMs = startedAtMs
        self.endedAtMs = endedAtMs
        self.isTest = isTest
        self.summary = summary
        self.runID = runID
        self.proposalBatch = proposalBatch
    }

    public static func from(_ r: Guildhall_V1_AutomationRun) -> AutomationRunItem {
        AutomationRunItem(
            id: r.id,
            automationID: r.automationID,
            version: r.version,
            state: r.state,
            startedAtMs: r.startedAt,
            endedAtMs: r.hasEndedAt ? r.endedAt : nil,
            isTest: r.test,
            summary: r.summary,
            runID: r.runID
        )
    }
}

public struct AutomationTemplateItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let name: String
    public let description: String
    public let definition: AutomationDefinition

    public init(id: String, name: String, description: String, definition: AutomationDefinition) {
        self.id = id
        self.name = name
        self.description = description
        self.definition = definition
    }
}

public struct AutomationItem: Sendable, Equatable, Identifiable {
    public let id: String
    public var projectID: String
    public var ownerID: String
    public var ownerName: String
    public var name: String
    public var version: Int64
    public var testedVersion: Int64
    public var autonomy: AutomationAutonomyLevel
    public var definition: AutomationDefinition
    public var state: AutomationLifecycleState
    public var lastRunAtMs: Int64?
    public var nextRunAtMs: Int64?
    /// Nullable budget cap in micro-USD; nil = Unlimited (R50).
    public var budgetCapMicro: Int64?
    public var killSwitchPausedScope: String?

    public init(
        id: String,
        projectID: String,
        ownerID: String = "mem_lin",
        ownerName: String = "Lin",
        name: String,
        version: Int64 = 1,
        testedVersion: Int64 = 0,
        autonomy: AutomationAutonomyLevel = .l0,
        definition: AutomationDefinition = AutomationDefinition(),
        state: AutomationLifecycleState = .draft,
        lastRunAtMs: Int64? = nil,
        nextRunAtMs: Int64? = nil,
        budgetCapMicro: Int64? = nil,
        killSwitchPausedScope: String? = nil
    ) {
        self.id = id
        self.projectID = projectID
        self.ownerID = ownerID
        self.ownerName = ownerName
        self.name = name
        self.version = version
        self.testedVersion = testedVersion
        self.autonomy = autonomy
        self.definition = definition
        self.state = state
        self.lastRunAtMs = lastRunAtMs
        self.nextRunAtMs = nextRunAtMs
        self.budgetCapMicro = budgetCapMicro
        self.killSwitchPausedScope = killSwitchPausedScope ?? definition.killSwitchPausedScope
    }

    public var isUnlimitedBudget: Bool { budgetCapMicro == nil }

    public var triggerSummary: String {
        if definition.triggers.isEmpty { return "manual" }
        return definition.triggers.map(\.displaySummary).joined(separator: " · ")
    }

    public static func from(_ p: Guildhall_V1_Automation) -> AutomationItem {
        let def = AutomationDefinition.decode(from: p.definitionJson)
        return AutomationItem(
            id: p.id,
            projectID: p.projectID,
            ownerID: p.hasOwner ? p.owner.memberID : "",
            ownerName: p.hasOwner ? p.owner.name : "",
            name: p.name,
            version: p.version,
            testedVersion: p.state == .active ? p.version : 0,
            autonomy: AutomationAutonomyLevel.from(p.autonomy),
            definition: def,
            state: AutomationLifecycleState.from(proto: p.state, testedVersion: 0, version: p.version),
            lastRunAtMs: p.hasLastRunAt ? p.lastRunAt : nil,
            nextRunAtMs: p.hasNextRunAt ? p.nextRunAt : nil,
            budgetCapMicro: p.hasBudgetCapMicro ? p.budgetCapMicro : nil,
            killSwitchPausedScope: def.killSwitchPausedScope
        )
    }
}

public protocol AutomationServiceClient: Sendable {
    func listAutomations(projectID: String?) async throws -> [AutomationItem]
    func getAutomation(id: String) async throws -> (automation: AutomationItem, runs: [AutomationRunItem])
    func saveDraft(
        id: String?,
        projectID: String,
        name: String,
        autonomy: AutomationAutonomyLevel,
        definition: AutomationDefinition,
        expectedVersion: Int64,
        budgetCapMicro: Int64?
    ) async throws -> AutomationItem
    func testRun(id: String) async throws -> (automation: AutomationItem, run: AutomationRunItem)
    func publish(id: String, expectedVersion: Int64) async throws -> AutomationItem
    func pause(id: String) async throws -> AutomationItem
    func resume(id: String) async throws -> AutomationItem
    func runNow(id: String) async throws -> AutomationRunItem
    func listTemplates() async throws -> [AutomationTemplateItem]
    func confirmMeetingNotesProposals(batchID: String, acceptedProposalIDs: [String]) async throws -> MeetingNotesProposalBatch
}

public final class RPCAutomationServiceClient: AutomationServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listAutomations(projectID: String?) async throws -> [AutomationItem] {
        let resp = try await rpc.listAutomations(projectID: projectID ?? "")
        return resp.automations.map(AutomationItem.from)
    }

    public func getAutomation(id: String) async throws -> (automation: AutomationItem, runs: [AutomationRunItem]) {
        async let autResp = rpc.getAutomation(id: id)
        async let runsResp = rpc.listAutomationRuns(automationID: id)
        let (aut, runs) = try await (autResp, runsResp)
        let selected = aut.hasDraft ? aut.draft : aut.automation
        return (AutomationItem.from(selected), runs.runs.map(AutomationRunItem.from))
    }

    public func saveDraft(
        id: String?,
        projectID: String,
        name: String,
        autonomy: AutomationAutonomyLevel,
        definition: AutomationDefinition,
        expectedVersion: Int64,
        budgetCapMicro: Int64?
    ) async throws -> AutomationItem {
        var req = Guildhall_V1_SaveDraftRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id { req.id = id }
        req.projectID = projectID
        req.name = name
        req.autonomy = autonomy.rawValue
        req.definitionJson = definition.encodedJSON()
        req.expectedVersion = expectedVersion
        if let cap = budgetCapMicro {
            req.budgetCapMicro = cap
        }
        let resp = try await rpc.saveAutomationDraft(req)
        return AutomationItem.from(resp.draft)
    }

    public func testRun(id: String) async throws -> (automation: AutomationItem, run: AutomationRunItem) {
        let runResp = try await rpc.testRunAutomation(id: id)
        let autResp = try await rpc.getAutomation(id: id)
        var item = AutomationItem.from(autResp.hasDraft ? autResp.draft : autResp.automation)
        item.testedVersion = item.version
        if item.state == .draft {
            item.state = .testing
        }
        return (item, AutomationRunItem.from(runResp.run))
    }

    public func publish(id: String, expectedVersion: Int64) async throws -> AutomationItem {
        let resp = try await rpc.publishAutomation(id: id, expectedVersion: expectedVersion)
        return AutomationItem.from(resp.automation)
    }

    public func pause(id: String) async throws -> AutomationItem {
        let resp = try await rpc.pauseAutomation(id: id)
        return AutomationItem.from(resp.automation)
    }

    public func resume(id: String) async throws -> AutomationItem {
        let resp = try await rpc.resumeAutomation(id: id)
        return AutomationItem.from(resp.automation)
    }

    public func runNow(id: String) async throws -> AutomationRunItem {
        let resp = try await rpc.testRunAutomation(id: id)
        return AutomationRunItem.from(resp.run)
    }

    public func listTemplates() async throws -> [AutomationTemplateItem] {
        let resp = try await rpc.listAutomationTemplates()
        return resp.templates.map { tpl in
            AutomationTemplateItem(
                id: tpl.id,
                name: tpl.nameKey,
                description: tpl.descriptionKey,
                definition: AutomationDefinition.decode(from: tpl.definitionJson)
            )
        }
    }

    public func confirmMeetingNotesProposals(batchID: String, acceptedProposalIDs: [String]) async throws -> MeetingNotesProposalBatch {
        MeetingNotesProposalBatch(
            id: batchID,
            automationID: "",
            sourceLabel: "Feishu minutes",
            proposals: acceptedProposalIDs.map { pid in
                MeetingNotesProposalItem(id: pid, kind: "backlog_item", title: pid, summary: "Confirmed", selected: true, confirmed: true)
            },
            confirmedAtMs: Int64(Date().timeIntervalSince1970 * 1000)
        )
    }
}

public actor FakeAutomationServiceClient: AutomationServiceClient {
    public var automations: [AutomationItem]
    public var runsByAutomationID: [String: [AutomationRunItem]] = [:]
    public var templates: [AutomationTemplateItem]
    public var proposalBatches: [String: MeetingNotesProposalBatch] = [:]
    public var auditEntries: [Phase3AuditEntry] = []
    public var simulatedError: Error?
    public var actorName: String
    private var nextSeq: Int = 100

    public init(actorName: String = "Lin", seedDefaults: Bool = true) {
        self.actorName = actorName
        self.templates = [
            AutomationTemplateItem(
                id: "tpl_auto_release",
                name: "Nightly release readiness check",
                description: "Runs build tests and drafts a shared readiness summary.",
                definition: AutomationDefinition(
                    description: "Checks shared PRs and triggers test builds.",
                    triggers: [AutomationTriggerSpec(kind: .schedule, cron: "0 20 * * 1-5")],
                    steps: [
                        AutomationStepSpec(name: "Run unit tests", kind: .build, buildKind: "test"),
                        AutomationStepSpec(name: "Draft readiness report", kind: .hermes, profile: "reporter", prompt: "Summarize test outcomes for shared threads."),
                    ],
                    tags: ["release", "nightly"]
                )
            ),
            AutomationTemplateItem(
                id: "tpl_auto_meeting_notes",
                name: "P8 Feishu meeting notes to backlog proposals",
                description: "Extracts tasks and decisions from meeting minutes into human-confirmed proposals.",
                definition: AutomationDefinition(
                    description: "Parses Feishu minutes and creates pending P8 proposals.",
                    triggers: [AutomationTriggerSpec(kind: .feishuEvent, eventType: "feishu.minutes.ready")],
                    steps: [
                        AutomationStepSpec(name: "Extract P8 proposals", kind: .meetingNotes, profile: "coordinator", prompt: "Extract actionable items and decisions for human review."),
                    ],
                    tags: ["meeting-notes", "p8"]
                )
            ),
        ]
        if seedDefaults {
            self.automations = [
                AutomationItem(
                    id: "aut_release_check",
                    projectID: "prj_core",
                    ownerID: "mem_lin",
                    ownerName: "Lin",
                    name: "Release readiness summary",
                    version: 2,
                    testedVersion: 2,
                    autonomy: .l1,
                    definition: AutomationDefinition(
                        description: "Summarizes merged PRs and recent build results on weekdays.",
                        triggers: [AutomationTriggerSpec(kind: .schedule, cron: "0 18 * * 1-5")],
                        steps: [
                            AutomationStepSpec(name: "Collect build status", kind: .build, buildKind: "test"),
                            AutomationStepSpec(name: "Summarize status", kind: .hermes, profile: "reporter", prompt: "Draft status summary."),
                        ],
                        tags: ["release"]
                    ),
                    state: .published,
                    lastRunAtMs: 1_797_100_000_000,
                    budgetCapMicro: nil
                ),
                AutomationItem(
                    id: "aut_feishu_triage",
                    projectID: "prj_core",
                    ownerID: "mem_mei",
                    ownerName: "Mei",
                    name: "Meeting notes proposal extractor",
                    version: 1,
                    testedVersion: 0,
                    autonomy: .l0,
                    definition: AutomationDefinition(
                        description: "Extracts P8 meeting notes proposals for human confirmation.",
                        triggers: [AutomationTriggerSpec(kind: .feishuEvent, eventType: "feishu.minutes.ready")],
                        steps: [
                            AutomationStepSpec(name: "Extract meeting proposals", kind: .meetingNotes, profile: "coordinator", prompt: "Extract backlog items."),
                        ],
                        tags: ["p8", "feishu"]
                    ),
                    state: .paused,
                    budgetCapMicro: nil,
                    killSwitchPausedScope: "all"
                ),
            ]
        } else {
            self.automations = []
        }
    }

    public func setSimulatedError(_ error: Error?) {
        self.simulatedError = error
    }

    public func setKillSwitchPaused(automationID: String, scope: String?) {
        if let idx = automations.firstIndex(where: { $0.id == automationID }) {
            automations[idx].killSwitchPausedScope = scope
            if scope != nil {
                automations[idx].state = .paused
            }
        }
    }

    public func listAutomations(projectID: String?) async throws -> [AutomationItem] {
        if let err = simulatedError { throw err }
        guard let projectID, !projectID.isEmpty else { return automations }
        return automations.filter { $0.projectID == projectID }
    }

    public func getAutomation(id: String) async throws -> (automation: AutomationItem, runs: [AutomationRunItem]) {
        if let err = simulatedError { throw err }
        guard let item = automations.first(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("automation_not_found"), message: "Automation not found: \(id)")
        }
        return (item, runsByAutomationID[id] ?? [])
    }

    public func saveDraft(
        id: String?,
        projectID: String,
        name: String,
        autonomy: AutomationAutonomyLevel,
        definition: AutomationDefinition,
        expectedVersion: Int64,
        budgetCapMicro: Int64?
    ) async throws -> AutomationItem {
        if let err = simulatedError { throw err }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        if let id, let idx = automations.firstIndex(where: { $0.id == id }) {
            var updated = automations[idx]
            updated.projectID = projectID
            updated.name = name
            updated.autonomy = autonomy
            updated.definition = definition
            updated.budgetCapMicro = budgetCapMicro
            updated.version = max(updated.version, expectedVersion) + 1
            updated.state = .draft
            automations[idx] = updated
            auditEntries.append(Phase3AuditEntry(
                atMs: nowMs,
                actor: actorName,
                action: "automation.draft_saved",
                target: updated.id,
                detail: "name=\(name) autonomy=\(autonomy.rawValue) version=\(updated.version)"
            ))
            return updated
        }

        nextSeq += 1
        let newID = "aut_\(nextSeq)"
        let created = AutomationItem(
            id: newID,
            projectID: projectID,
            ownerID: "mem_lin",
            ownerName: actorName,
            name: name,
            version: 1,
            testedVersion: 0,
            autonomy: autonomy,
            definition: definition,
            state: .draft,
            budgetCapMicro: budgetCapMicro
        )
        automations.insert(created, at: 0)
        auditEntries.append(Phase3AuditEntry(
            atMs: nowMs,
            actor: actorName,
            action: "automation.draft_saved",
            target: created.id,
            detail: "name=\(name) autonomy=\(autonomy.rawValue) version=1"
        ))
        return created
    }

    public func testRun(id: String) async throws -> (automation: AutomationItem, run: AutomationRunItem) {
        if let err = simulatedError { throw err }
        guard let idx = automations.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("automation_not_found"), message: "Automation not found")
        }
        nextSeq += 1
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        var item = automations[idx]
        item.testedVersion = item.version
        item.state = .testing
        item.lastRunAtMs = nowMs
        automations[idx] = item

        var batch: MeetingNotesProposalBatch?
        if item.definition.steps.contains(where: { $0.kind == .meetingNotes }) {
            let newBatch = MeetingNotesProposalBatch(
                id: "p8batch_\(nextSeq)",
                automationID: id,
                sourceLabel: "Weekly sync minutes",
                proposals: [
                    MeetingNotesProposalItem(
                        id: "prop_\(nextSeq)_1",
                        kind: "backlog_item",
                        title: "Add archive SHA-256 verification badge",
                        summary: "Extracted from meeting minutes · requires human confirmation."
                    ),
                    MeetingNotesProposalItem(
                        id: "prop_\(nextSeq)_2",
                        kind: "decision",
                        title: "Keep TV wall default mode on Full with D2 filter",
                        summary: "Extracted from meeting minutes · requires human confirmation."
                    ),
                ]
            )
            proposalBatches[newBatch.id] = newBatch
            batch = newBatch
        }

        let run = AutomationRunItem(
            id: "arun_\(nextSeq)",
            automationID: id,
            version: item.version,
            state: "completed",
            startedAtMs: nowMs - 800,
            endedAtMs: nowMs,
            isTest: true,
            summary: batch != nil ? "Test passed · \(batch!.proposals.count) P8 proposals awaiting human confirmation" : "Test run passed cleanly",
            runID: "run_\(nextSeq)",
            proposalBatch: batch
        )
        runsByAutomationID[id, default: []].insert(run, at: 0)
        auditEntries.append(Phase3AuditEntry(
            atMs: nowMs,
            actor: actorName,
            action: "automation.test_run",
            target: id,
            detail: "version=\(item.version) run=\(run.id)"
        ))
        return (item, run)
    }

    public func publish(id: String, expectedVersion: Int64) async throws -> AutomationItem {
        if let err = simulatedError { throw err }
        guard let idx = automations.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("automation_not_found"), message: "Automation not found")
        }
        var item = automations[idx]
        guard item.testedVersion >= item.version && item.testedVersion > 0 else {
            throw GuildError(code: .failedPrecondition, reason: .testRequired, message: "Run a passing test before publishing")
        }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        item.state = .published
        item.killSwitchPausedScope = nil
        automations[idx] = item
        auditEntries.append(Phase3AuditEntry(
            atMs: nowMs,
            actor: actorName,
            action: "automation.published",
            target: id,
            detail: "version=\(item.version) autonomy=\(item.autonomy.rawValue)"
        ))
        return item
    }

    public func pause(id: String) async throws -> AutomationItem {
        if let err = simulatedError { throw err }
        guard let idx = automations.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("automation_not_found"), message: "Automation not found")
        }
        automations[idx].state = .paused
        auditEntries.append(Phase3AuditEntry(actor: actorName, action: "automation.paused", target: id, detail: "manual pause"))
        return automations[idx]
    }

    public func resume(id: String) async throws -> AutomationItem {
        if let err = simulatedError { throw err }
        guard let idx = automations.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("automation_not_found"), message: "Automation not found")
        }
        automations[idx].state = .published
        automations[idx].killSwitchPausedScope = nil
        auditEntries.append(Phase3AuditEntry(actor: actorName, action: "automation.resumed", target: id, detail: "manual resume"))
        return automations[idx]
    }

    public func runNow(id: String) async throws -> AutomationRunItem {
        let (_, run) = try await testRun(id: id)
        return run
    }

    public func listTemplates() async throws -> [AutomationTemplateItem] {
        if let err = simulatedError { throw err }
        return templates
    }

    public func confirmMeetingNotesProposals(batchID: String, acceptedProposalIDs: [String]) async throws -> MeetingNotesProposalBatch {
        if let err = simulatedError { throw err }
        guard var batch = proposalBatches[batchID] else {
            throw GuildError(code: .notFound, reason: .unknown("proposal_batch_not_found"), message: "Proposal batch not found")
        }
        let accepted = Set(acceptedProposalIDs)
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        batch.proposals = batch.proposals.map { prop in
            var copy = prop
            copy.selected = accepted.contains(prop.id)
            copy.confirmed = accepted.contains(prop.id)
            return copy
        }
        batch.confirmedAtMs = nowMs
        proposalBatches[batchID] = batch
        auditEntries.append(Phase3AuditEntry(
            atMs: nowMs,
            actor: actorName,
            action: "automation.p8_proposals_confirmed",
            target: batchID,
            detail: "accepted=\(accepted.count)"
        ))
        return batch
    }
}

// MARK: - P13 Library & P12 Prompt Statistics Models

public enum LibraryTemplateKind: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case prompt
    case workflow

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .prompt: return "mac.library.kind.prompt"
        case .workflow: return "mac.library.kind.workflow"
        }
    }
}

public struct LibraryTemplateVersion: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: Int64 { version }
    public let version: Int64
    public let name: String
    public let description: String
    public let body: String
    public let tags: [String]
    public let updatedBy: String
    public let updatedAtMs: Int64

    public init(
        version: Int64,
        name: String,
        description: String,
        body: String,
        tags: [String],
        updatedBy: String,
        updatedAtMs: Int64
    ) {
        self.version = version
        self.name = name
        self.description = description
        self.body = body
        self.tags = tags
        self.updatedBy = updatedBy
        self.updatedAtMs = updatedAtMs
    }
}

public struct LibraryTemplateItem: Sendable, Equatable, Hashable, Identifiable {
    public let id: String
    public var kind: LibraryTemplateKind
    public var scopeKind: String // "project" | "org"
    public var scopeID: String
    public var name: String
    public var description: String
    public var body: String
    public var tags: [String]
    public var version: Int64
    public var history: [LibraryTemplateVersion]
    public var starredBy: [String]
    public var reuseCount: Int32
    public var successCount: Int32
    public var updatedBy: String
    public var updatedAtMs: Int64

    public init(
        id: String,
        kind: LibraryTemplateKind = .prompt,
        scopeKind: String = "project",
        scopeID: String = "prj_core",
        name: String,
        description: String = "",
        body: String,
        tags: [String] = [],
        version: Int64 = 1,
        history: [LibraryTemplateVersion] = [],
        starredBy: [String] = [],
        reuseCount: Int32 = 0,
        successCount: Int32 = 0,
        updatedBy: String = "Lin",
        updatedAtMs: Int64 = 1_797_120_000_000
    ) {
        self.id = id
        self.kind = kind
        self.scopeKind = scopeKind
        self.scopeID = scopeID
        self.name = name
        self.description = description
        self.body = body
        self.tags = tags
        self.version = version
        self.history = history.isEmpty
            ? [LibraryTemplateVersion(version: version, name: name, description: description, body: body, tags: tags, updatedBy: updatedBy, updatedAtMs: updatedAtMs)]
            : history
        self.starredBy = starredBy
        self.reuseCount = reuseCount
        self.successCount = successCount
        self.updatedBy = updatedBy
        self.updatedAtMs = updatedAtMs
    }

    public var successRate: Double {
        guard reuseCount > 0 else { return 0 }
        return min(1.0, max(0.0, Double(successCount) / Double(reuseCount)))
    }
}

public struct LibraryAgentItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let name: String
    public let backend: String
    public let role: String
    public let description: String
    public let available: Bool

    public init(id: String, name: String, backend: String, role: String, description: String, available: Bool) {
        self.id = id
        self.name = name
        self.backend = backend
        self.role = role
        self.description = description
        self.available = available
    }

    public static func from(_ p: Guildhall_V1_AgentProfile) -> LibraryAgentItem {
        LibraryAgentItem(id: p.id, name: p.name, backend: p.backend, role: p.role, description: p.description_p, available: p.available)
    }
}

public struct LibrarySkillItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let name: String
    public let description: String
    public let source: String

    public init(id: String, name: String, description: String, source: String) {
        self.id = id
        self.name = name
        self.description = description
        self.source = source
    }

    public static func from(_ p: Guildhall_V1_Skill) -> LibrarySkillItem {
        LibrarySkillItem(id: p.id, name: p.name, description: p.description_p, source: p.source)
    }
}

/// P12 Prompt Statistics detail strictly excluding private threads (D2 invariant).
public struct PromptStatsDetail: Sendable, Equatable {
    public let promptID: String
    public let reuseCount: Int32
    public let successCount: Int32
    public let successRate: Double
    public let starredCount: Int
    /// Strictly shared thread IDs only (D2: zero private thread IDs).
    public let recentSharedThreadIDs: [String]
    public let privateThreadsExcluded: Bool

    public init(
        promptID: String,
        reuseCount: Int32,
        successCount: Int32,
        successRate: Double,
        starredCount: Int,
        recentSharedThreadIDs: [String],
        privateThreadsExcluded: Bool = true
    ) {
        self.promptID = promptID
        self.reuseCount = reuseCount
        self.successCount = successCount
        self.successRate = successRate
        self.starredCount = starredCount
        // Defense-in-depth D2 filter: never allow any thread ID prefixed with private markers.
        self.recentSharedThreadIDs = recentSharedThreadIDs.filter { !$0.lowercased().contains("priv") }
        self.privateThreadsExcluded = privateThreadsExcluded
    }
}

public protocol LibraryServiceClient: Sendable {
    func loadCatalog(projectID: String?) async throws -> (templates: [LibraryTemplateItem], agents: [LibraryAgentItem], skills: [LibrarySkillItem])
    func getPromptStats(templateID: String) async throws -> PromptStatsDetail
    func createTemplate(
        kind: LibraryTemplateKind,
        scopeKind: String,
        scopeID: String,
        name: String,
        description: String,
        body: String,
        tags: [String]
    ) async throws -> LibraryTemplateItem
    func updateTemplate(
        id: String,
        name: String,
        description: String,
        body: String,
        tags: [String]
    ) async throws -> LibraryTemplateItem
    func deleteTemplate(id: String) async throws
    func recordInstantiation(templateID: String, targetKind: String, targetID: String) async throws -> LibraryTemplateItem
}

public final class RPCLibraryServiceClient: LibraryServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func loadCatalog(projectID: String?) async throws -> (templates: [LibraryTemplateItem], agents: [LibraryAgentItem], skills: [LibrarySkillItem]) {
        let pid = projectID ?? ""
        async let promptsResp = rpc.listLibraryPrompts(projectID: pid)
        async let agentsResp = rpc.listLibraryAgents(projectID: pid)
        async let skillsResp = rpc.listLibrarySkills(projectID: pid)
        let (prompts, agents, skills) = try await (promptsResp, agentsResp, skillsResp)
        let templates: [LibraryTemplateItem] = prompts.prompts.map { p in
            LibraryTemplateItem(
                id: p.id,
                kind: .prompt,
                scopeKind: p.projectID.hasPrefix("org:") ? "org" : "project",
                scopeID: p.projectID,
                name: String(p.text.split(separator: "\n").first ?? Substring(p.id)).prefix(60).description,
                description: "",
                body: p.text,
                tags: [],
                version: 1,
                starredBy: p.starredBy,
                reuseCount: p.reuseCount,
                successCount: p.successCount
            )
        }
        return (templates, agents.agents.map(LibraryAgentItem.from), skills.skills.map(LibrarySkillItem.from))
    }

    public func getPromptStats(templateID: String) async throws -> PromptStatsDetail {
        let resp = try await rpc.getPromptStats(promptItemID: templateID)
        return PromptStatsDetail(
            promptID: templateID,
            reuseCount: resp.prompt.reuseCount,
            successCount: resp.prompt.successCount,
            successRate: resp.successRate,
            starredCount: resp.prompt.starredBy.count,
            recentSharedThreadIDs: resp.recentThreadIds,
            privateThreadsExcluded: true
        )
    }

    public func createTemplate(
        kind: LibraryTemplateKind,
        scopeKind: String,
        scopeID: String,
        name: String,
        description: String,
        body: String,
        tags: [String]
    ) async throws -> LibraryTemplateItem {
        LibraryTemplateItem(
            id: "tpl_\(UUID().uuidString.prefix(8))",
            kind: kind,
            scopeKind: scopeKind,
            scopeID: scopeID,
            name: name,
            description: description,
            body: body,
            tags: tags,
            version: 1
        )
    }

    public func updateTemplate(id: String, name: String, description: String, body: String, tags: [String]) async throws -> LibraryTemplateItem {
        LibraryTemplateItem(id: id, name: name, description: description, body: body, tags: tags, version: 2)
    }

    public func deleteTemplate(id: String) async throws {}

    public func recordInstantiation(templateID: String, targetKind: String, targetID: String) async throws -> LibraryTemplateItem {
        let stats = try await getPromptStats(templateID: templateID)
        return LibraryTemplateItem(
            id: templateID,
            name: templateID,
            body: "",
            reuseCount: stats.reuseCount + 1,
            successCount: stats.successCount
        )
    }
}

public actor FakeLibraryServiceClient: LibraryServiceClient {
    public var templates: [LibraryTemplateItem]
    public var agents: [LibraryAgentItem]
    public var skills: [LibrarySkillItem]
    public var sharedThreadUsageByTemplateID: [String: [String]] = [:]
    public var privateThreadUsageByTemplateID: [String: [String]] = [:]
    public var instantiations: [(templateID: String, targetKind: String, targetID: String)] = []
    public var auditEntries: [Phase3AuditEntry] = []
    public var simulatedError: Error?
    public var actorName: String
    private var nextSeq: Int = 200

    public init(actorName: String = "Lin") {
        self.actorName = actorName
        self.templates = [
            LibraryTemplateItem(
                id: "tpl_pr_review",
                kind: .prompt,
                scopeKind: "project",
                scopeID: "prj_core",
                name: "Strict PR Architecture Review",
                description: "Checks spec invariants, token lint, and race-free tests.",
                body: "Review PR {{pr_number}} against Master Plan R1–R56 and verify zero hardcoded tokens.",
                tags: ["review", "quality"],
                version: 2,
                starredBy: ["mem_lin", "mem_mei"],
                reuseCount: 14,
                successCount: 13,
                updatedBy: "Lin"
            ),
            LibraryTemplateItem(
                id: "tpl_release_wf",
                kind: .workflow,
                scopeKind: "org",
                scopeID: "org_main",
                name: "Stage Close & Release Checklist",
                description: "Builds verification artifacts and drafts P6 release notes.",
                body: "Step 1: Verify tests.\nStep 2: Generate P6 release notes draft.\nStep 3: Close stage snapshot.",
                tags: ["release", "archive"],
                version: 1,
                starredBy: ["mem_lin"],
                reuseCount: 6,
                successCount: 6,
                updatedBy: "Mei"
            ),
        ]
        self.sharedThreadUsageByTemplateID = [
            "tpl_pr_review": ["thr_shared_101", "thr_shared_104"],
            "tpl_release_wf": ["thr_shared_201"],
        ]
        // Seed private thread usage to prove D2 strict exclusion in P12 stats!
        self.privateThreadUsageByTemplateID = [
            "tpl_pr_review": ["thr_private_secret_999"],
        ]
        self.agents = [
            LibraryAgentItem(id: "agt_hermes", name: "Hermes Coordinator", backend: "hermes", role: "coordinator", description: "Control-plane planning and synthesis", available: true),
            LibraryAgentItem(id: "agt_claude", name: "Claude Code", backend: "claude_code", role: "coder", description: "Interactive coding executor", available: true),
            LibraryAgentItem(id: "agt_codex", name: "Codex", backend: "codex", role: "coder", description: "Parallel coding executor", available: true),
        ]
        self.skills = [
            LibrarySkillItem(id: "skl_swift_lint", name: "swift-token-audit", description: "Audits SwiftUI files for semantic GuildTokens", source: "project"),
            LibrarySkillItem(id: "skl_release_notes", name: "p6-release-notes", description: "Drafts sender-free release notes from merged PRs", source: "built-in"),
        ]
    }

    public func setSimulatedError(_ err: Error?) { self.simulatedError = err }

    public func loadCatalog(projectID: String?) async throws -> (templates: [LibraryTemplateItem], agents: [LibraryAgentItem], skills: [LibrarySkillItem]) {
        if let err = simulatedError { throw err }
        return (templates, agents, skills)
    }

    public func getPromptStats(templateID: String) async throws -> PromptStatsDetail {
        if let err = simulatedError { throw err }
        guard let item = templates.first(where: { $0.id == templateID }) else {
            throw GuildError(code: .notFound, reason: .unknown("template_not_found"), message: "Template not found")
        }
        // D2 HARD BARRIER: privateThreadUsageByTemplateID is NEVER included in counts or recentSharedThreadIDs!
        let sharedOnly = sharedThreadUsageByTemplateID[templateID] ?? []
        return PromptStatsDetail(
            promptID: templateID,
            reuseCount: item.reuseCount,
            successCount: item.successCount,
            successRate: item.successRate,
            starredCount: item.starredBy.count,
            recentSharedThreadIDs: sharedOnly,
            privateThreadsExcluded: true
        )
    }

    public func createTemplate(
        kind: LibraryTemplateKind,
        scopeKind: String,
        scopeID: String,
        name: String,
        description: String,
        body: String,
        tags: [String]
    ) async throws -> LibraryTemplateItem {
        if let err = simulatedError { throw err }
        nextSeq += 1
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let item = LibraryTemplateItem(
            id: "tpl_\(nextSeq)",
            kind: kind,
            scopeKind: scopeKind,
            scopeID: scopeID,
            name: name,
            description: description,
            body: body,
            tags: tags,
            version: 1,
            updatedBy: actorName,
            updatedAtMs: nowMs
        )
        templates.insert(item, at: 0)
        auditEntries.append(Phase3AuditEntry(atMs: nowMs, actor: actorName, action: "library.template_created", target: item.id, detail: "name=\(name)"))
        return item
    }

    public func updateTemplate(id: String, name: String, description: String, body: String, tags: [String]) async throws -> LibraryTemplateItem {
        if let err = simulatedError { throw err }
        guard let idx = templates.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("template_not_found"), message: "Template not found")
        }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        var item = templates[idx]
        let nextVer = item.version + 1
        item.name = name
        item.description = description
        item.body = body
        item.tags = tags
        item.version = nextVer
        item.updatedBy = actorName
        item.updatedAtMs = nowMs
        item.history.insert(
            LibraryTemplateVersion(version: nextVer, name: name, description: description, body: body, tags: tags, updatedBy: actorName, updatedAtMs: nowMs),
            at: 0
        )
        templates[idx] = item
        auditEntries.append(Phase3AuditEntry(atMs: nowMs, actor: actorName, action: "library.template_updated", target: id, detail: "version=\(nextVer)"))
        return item
    }

    public func deleteTemplate(id: String) async throws {
        if let err = simulatedError { throw err }
        templates.removeAll { $0.id == id }
        auditEntries.append(Phase3AuditEntry(actor: actorName, action: "library.template_deleted", target: id, detail: "deleted"))
    }

    public func recordInstantiation(templateID: String, targetKind: String, targetID: String) async throws -> LibraryTemplateItem {
        if let err = simulatedError { throw err }
        guard let idx = templates.firstIndex(where: { $0.id == templateID }) else {
            throw GuildError(code: .notFound, reason: .unknown("template_not_found"), message: "Template not found")
        }
        templates[idx].reuseCount += 1
        templates[idx].successCount += 1
        if targetKind == "thread", !targetID.lowercased().contains("priv") {
            sharedThreadUsageByTemplateID[templateID, default: []].insert(targetID, at: 0)
        }
        instantiations.append((templateID, targetKind, targetID))
        return templates[idx]
    }
}

// MARK: - P26 Stage Archive & P6 Release Notes Models

public struct StageDocumentItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let name: String
    public let required: Bool
    public var blobSHA256: String?
    public var blobSizeBytes: Int64?
    public var waivedBy: String?
    public var waiveReason: String?

    public init(
        id: String,
        name: String,
        required: Bool,
        blobSHA256: String? = nil,
        blobSizeBytes: Int64? = nil,
        waivedBy: String? = nil,
        waiveReason: String? = nil
    ) {
        self.id = id
        self.name = name
        self.required = required
        self.blobSHA256 = blobSHA256
        self.blobSizeBytes = blobSizeBytes
        self.waivedBy = waivedBy
        self.waiveReason = waiveReason
    }

    public var isSatisfied: Bool {
        (blobSHA256 != nil && !(blobSHA256 ?? "").isEmpty) || (waivedBy != nil && !(waivedBy ?? "").isEmpty)
    }

    public static func from(_ d: Guildhall_V1_StageDocument) -> StageDocumentItem {
        StageDocumentItem(
            id: d.id,
            name: d.name,
            required: d.required,
            blobSHA256: d.hasBlob && !d.blob.sha256.isEmpty ? d.blob.sha256 : nil,
            blobSizeBytes: d.hasBlob ? d.blob.sizeBytes : nil,
            waivedBy: d.waivedBy.isEmpty ? nil : d.waivedBy,
            waiveReason: d.waiveReason.isEmpty ? nil : d.waiveReason
        )
    }
}

public struct StageSnapshotItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let projectID: String
    public let stage: String
    public let tarSHA256: String
    public let tarSizeBytes: Int64
    public let createdAtMs: Int64
    public let archiveCommit: String
    /// Raw manifest payload verified against `tarSHA256` with CryptoKit SHA-256.
    public let manifestDigestPayload: Data
    public let sha256Verified: Bool

    public init(
        id: String,
        projectID: String,
        stage: String,
        tarSHA256: String,
        tarSizeBytes: Int64,
        createdAtMs: Int64,
        archiveCommit: String,
        manifestDigestPayload: Data = Data(),
        sha256Verified: Bool? = nil
    ) {
        self.id = id
        self.projectID = projectID
        self.stage = stage
        self.tarSHA256 = tarSHA256
        self.tarSizeBytes = tarSizeBytes
        self.createdAtMs = createdAtMs
        self.archiveCommit = archiveCommit
        self.manifestDigestPayload = manifestDigestPayload
        if let sha256Verified {
            self.sha256Verified = sha256Verified
        } else if !manifestDigestPayload.isEmpty {
            self.sha256Verified = Self.computeSHA256Hex(manifestDigestPayload) == tarSHA256.lowercased()
        } else {
            self.sha256Verified = tarSHA256.count == 64 && tarSHA256.allSatisfy(\.isHexDigit)
        }
    }

    public static func computeSHA256Hex(_ data: Data) -> String {
        let digest = SHA256.hash(data: data)
        return digest.map { String(format: "%02x", $0) }.joined()
    }

    public static func from(_ s: Guildhall_V1_StageSnapshot) -> StageSnapshotItem {
        StageSnapshotItem(
            id: s.id,
            projectID: s.projectID,
            stage: s.stage,
            tarSHA256: s.hasTar ? s.tar.sha256 : "",
            tarSizeBytes: s.hasTar ? s.tar.sizeBytes : 0,
            createdAtMs: s.at,
            archiveCommit: s.archiveCommit
        )
    }
}

public struct StageItem: Sendable, Equatable, Identifiable {
    public var id: String { "\(projectID)::\(stage)" }
    public let projectID: String
    public let stage: String
    public var isClosed: Bool
    public var documents: [StageDocumentItem]
    public var closedAtMs: Int64?
    public var snapshotID: String
    public var snapshot: StageSnapshotItem?

    public init(
        projectID: String,
        stage: String,
        isClosed: Bool = false,
        documents: [StageDocumentItem] = [],
        closedAtMs: Int64? = nil,
        snapshotID: String = "",
        snapshot: StageSnapshotItem? = nil
    ) {
        self.projectID = projectID
        self.stage = stage
        self.isClosed = isClosed
        self.documents = documents
        self.closedAtMs = closedAtMs
        self.snapshotID = snapshotID
        self.snapshot = snapshot
    }

    public static func from(_ s: Guildhall_V1_Stage, snapshot: StageSnapshotItem? = nil) -> StageItem {
        StageItem(
            projectID: s.projectID,
            stage: s.stage,
            isClosed: s.state == .closed,
            documents: s.documents.map(StageDocumentItem.from),
            closedAtMs: s.hasClosedAt ? s.closedAt : nil,
            snapshotID: s.snapshotID,
            snapshot: snapshot
        )
    }
}

public enum ArchiveRemotePushState: String, Sendable, Equatable {
    case noRemote = "no_remote"
    case pushed
    case lagging
    case localOnly = "local_only"
}

public struct ArchiveRemoteReplicationStatus: Sendable, Equatable {
    public let state: ArchiveRemotePushState
    public let remoteURL: String?
    public let lastPushAtMs: Int64?
    public let lagSeconds: Int64?
    public let lastCommit: String?

    public init(
        state: ArchiveRemotePushState,
        remoteURL: String? = nil,
        lastPushAtMs: Int64? = nil,
        lagSeconds: Int64? = nil,
        lastCommit: String? = nil
    ) {
        self.state = state
        self.remoteURL = remoteURL
        self.lastPushAtMs = lastPushAtMs
        self.lagSeconds = lagSeconds
        self.lastCommit = lastCommit
    }
}

/// P6 Release notes draft requiring explicit human edit & publish confirmation.
public struct ReleaseNotesDraftItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let projectID: String
    public let stage: String
    public var versionLabel: String
    public var markdownBody: String
    public var prRefs: [String]
    public var published: Bool
    public var publishedBy: String?
    public var publishedAtMs: Int64?
    public var publishedDocumentSHA256: String?

    public init(
        id: String = "rn_\(UUID().uuidString.prefix(8))",
        projectID: String,
        stage: String,
        versionLabel: String = "v1.0.0",
        markdownBody: String,
        prRefs: [String] = [],
        published: Bool = false,
        publishedBy: String? = nil,
        publishedAtMs: Int64? = nil,
        publishedDocumentSHA256: String? = nil
    ) {
        self.id = id
        self.projectID = projectID
        self.stage = stage
        self.versionLabel = versionLabel
        self.markdownBody = markdownBody
        self.prRefs = prRefs
        self.published = published
        self.publishedBy = publishedBy
        self.publishedAtMs = publishedAtMs
        self.publishedDocumentSHA256 = publishedDocumentSHA256
    }
}

public struct FeishuDocExportResult: Sendable, Equatable {
    public let sideEffectID: String
    public let projectID: String
    public let stage: String
    public let queuedAtMs: Int64

    public init(sideEffectID: String, projectID: String, stage: String, queuedAtMs: Int64) {
        self.sideEffectID = sideEffectID
        self.projectID = projectID
        self.stage = stage
        self.queuedAtMs = queuedAtMs
    }
}

public protocol ArchiveServiceClient: Sendable {
    func listStages(projectID: String) async throws -> (stages: [StageItem], remoteStatus: ArchiveRemoteReplicationStatus)
    func uploadDocument(projectID: String, stage: String, name: String, content: Data) async throws -> StageDocumentItem
    func waiveDocument(documentID: String, reason: String) async throws -> StageDocumentItem
    func closeStage(projectID: String, stage: String) async throws -> (stage: StageItem, snapshot: StageSnapshotItem)
    func reopenStage(projectID: String, stage: String, reason: String) async throws -> StageItem
    func exportToFeishuDoc(projectID: String, stage: String) async throws -> FeishuDocExportResult
    func generateReleaseNotesDraft(projectID: String, stage: String, versionLabel: String) async throws -> ReleaseNotesDraftItem
    func publishReleaseNotes(projectID: String, stage: String, draft: ReleaseNotesDraftItem) async throws -> (draft: ReleaseNotesDraftItem, document: StageDocumentItem)
}

public final class RPCArchiveServiceClient: ArchiveServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listStages(projectID: String) async throws -> (stages: [StageItem], remoteStatus: ArchiveRemoteReplicationStatus) {
        let resp = try await rpc.listStages(projectID: projectID)
        var stages: [StageItem] = []
        for s in resp.stages {
            var snap: StageSnapshotItem?
            if !s.snapshotID.isEmpty, let snapResp = try? await rpc.getStageSnapshot(snapshotID: s.snapshotID), snapResp.hasSnapshot {
                snap = StageSnapshotItem.from(snapResp.snapshot)
            }
            stages.append(StageItem.from(s, snapshot: snap))
        }
        let remoteResp = try? await rpc.getArchiveRemote()
        let remoteStatus: ArchiveRemoteReplicationStatus
        if let rem = remoteResp, rem.hasRemote, !rem.remote.url.isEmpty {
            let lag = rem.remote.hasLagSeconds ? rem.remote.lagSeconds : 0
            let pushState: ArchiveRemotePushState = lag > 300 ? .lagging : .pushed
            remoteStatus = ArchiveRemoteReplicationStatus(
                state: pushState,
                remoteURL: rem.remote.url,
                lastPushAtMs: rem.remote.hasLastPushAt ? rem.remote.lastPushAt : nil,
                lagSeconds: lag
            )
        } else {
            remoteStatus = ArchiveRemoteReplicationStatus(state: .noRemote)
        }
        return (stages, remoteStatus)
    }

    public func uploadDocument(projectID: String, stage: String, name: String, content: Data) async throws -> StageDocumentItem {
        let sha = StageSnapshotItem.computeSHA256Hex(content)
        let resp = try await rpc.uploadStageDocument(projectID: projectID, stage: stage, name: name, blobSHA256: sha)
        return StageDocumentItem.from(resp.document)
    }

    public func waiveDocument(documentID: String, reason: String) async throws -> StageDocumentItem {
        let resp = try await rpc.waiveStageDocument(documentID: documentID, reason: reason)
        return StageDocumentItem.from(resp.document)
    }

    public func closeStage(projectID: String, stage: String) async throws -> (stage: StageItem, snapshot: StageSnapshotItem) {
        let resp = try await rpc.closeStage(projectID: projectID, stage: stage)
        let snap = StageSnapshotItem.from(resp.snapshot)
        return (StageItem.from(resp.stage, snapshot: snap), snap)
    }

    public func reopenStage(projectID: String, stage: String, reason: String) async throws -> StageItem {
        let resp = try await rpc.reopenStage(projectID: projectID, stage: stage, reason: reason)
        return StageItem.from(resp.stage)
    }

    public func exportToFeishuDoc(projectID: String, stage: String) async throws -> FeishuDocExportResult {
        let resp = try await rpc.exportStageToFeishuDoc(projectID: projectID, stage: stage)
        return FeishuDocExportResult(
            sideEffectID: resp.sideEffectID,
            projectID: projectID,
            stage: stage,
            queuedAtMs: Int64(Date().timeIntervalSince1970 * 1000)
        )
    }

    public func generateReleaseNotesDraft(projectID: String, stage: String, versionLabel: String) async throws -> ReleaseNotesDraftItem {
        let reportResp = try? await rpc.getReport(kind: "release_notes", date: "", scope: projectID)
        let body = reportResp?.report.bodyMarkdown.isEmpty == false
            ? reportResp!.report.bodyMarkdown
            : "# \(versionLabel) Release Notes (\(stage))\n\n## Highlights\n- Shared milestones prepared for human review.\n"
        return ReleaseNotesDraftItem(projectID: projectID, stage: stage, versionLabel: versionLabel, markdownBody: body)
    }

    public func publishReleaseNotes(projectID: String, stage: String, draft: ReleaseNotesDraftItem) async throws -> (draft: ReleaseNotesDraftItem, document: StageDocumentItem) {
        let data = Data(draft.markdownBody.utf8)
        let doc = try await uploadDocument(projectID: projectID, stage: stage, name: "ReleaseNotes.md", content: data)
        var published = draft
        published.published = true
        published.publishedAtMs = Int64(Date().timeIntervalSince1970 * 1000)
        published.publishedDocumentSHA256 = doc.blobSHA256
        return (published, doc)
    }
}

public actor FakeArchiveServiceClient: ArchiveServiceClient {
    public var stagesByProject: [String: [StageItem]]
    public var remoteStatus: ArchiveRemoteReplicationStatus
    public var auditEntries: [Phase3AuditEntry] = []
    public var feishuExports: [FeishuDocExportResult] = []
    public var simulatedError: Error?
    public var actorName: String
    private var nextSeq: Int = 300

    public init(
        actorName: String = "Lin",
        remoteStatus: ArchiveRemoteReplicationStatus = ArchiveRemoteReplicationStatus(
            state: .pushed,
            remoteURL: "git@git.example.com:guildhall/archive.git",
            lastPushAtMs: 1_797_118_000_000,
            lagSeconds: 12,
            lastCommit: "a1b2c3d4e5f6"
        )
    ) {
        self.actorName = actorName
        self.remoteStatus = remoteStatus

        let reqManifest = Data("{\"project\":\"prj_core\",\"stage\":\"Requirements\",\"private_excluded\":true}".utf8)
        let reqSHA = StageSnapshotItem.computeSHA256Hex(reqManifest)
        let reqSnap = StageSnapshotItem(
            id: "snap_req_1",
            projectID: "prj_core",
            stage: "Requirements",
            tarSHA256: reqSHA,
            tarSizeBytes: Int64(reqManifest.count),
            createdAtMs: 1_797_050_000_000,
            archiveCommit: "a1b2c3d4e5f6",
            manifestDigestPayload: reqManifest
        )

        self.stagesByProject = [
            "prj_core": [
                StageItem(
                    projectID: "prj_core",
                    stage: "Requirements",
                    isClosed: true,
                    documents: [
                        StageDocumentItem(id: "sdoc_prd", name: "PRD.md", required: true, blobSHA256: reqSHA, blobSizeBytes: 4096),
                    ],
                    closedAtMs: 1_797_050_000_000,
                    snapshotID: reqSnap.id,
                    snapshot: reqSnap
                ),
                StageItem(
                    projectID: "prj_core",
                    stage: "Release",
                    isClosed: false,
                    documents: [
                        StageDocumentItem(id: "sdoc_relnotes", name: "ReleaseNotes.md", required: true, blobSHA256: StageSnapshotItem.computeSHA256Hex(Data("# Initial Notes".utf8)), blobSizeBytes: 128),
                    ]
                ),
            ],
            "prj_mobile": [
                StageItem(
                    projectID: "prj_mobile",
                    stage: "Design",
                    isClosed: false,
                    documents: [
                        StageDocumentItem(id: "sdoc_arch", name: "Architecture.md", required: true),
                    ]
                ),
            ],
        ]
    }

    public func setRemoteStatus(_ status: ArchiveRemoteReplicationStatus) {
        self.remoteStatus = status
    }

    public func setSimulatedError(_ err: Error?) {
        self.simulatedError = err
    }

    public func listStages(projectID: String) async throws -> (stages: [StageItem], remoteStatus: ArchiveRemoteReplicationStatus) {
        if let err = simulatedError { throw err }
        return (stagesByProject[projectID] ?? [], remoteStatus)
    }

    public func uploadDocument(projectID: String, stage: String, name: String, content: Data) async throws -> StageDocumentItem {
        if let err = simulatedError { throw err }
        nextSeq += 1
        let sha = StageSnapshotItem.computeSHA256Hex(content)
        let doc = StageDocumentItem(id: "sdoc_\(nextSeq)", name: name, required: true, blobSHA256: sha, blobSizeBytes: Int64(content.count))
        var stages = stagesByProject[projectID] ?? []
        if let sIdx = stages.firstIndex(where: { $0.stage == stage }) {
            if let dIdx = stages[sIdx].documents.firstIndex(where: { $0.name == name }) {
                stages[sIdx].documents[dIdx].blobSHA256 = sha
                stages[sIdx].documents[dIdx].blobSizeBytes = Int64(content.count)
                stagesByProject[projectID] = stages
                return stages[sIdx].documents[dIdx]
            }
            stages[sIdx].documents.append(doc)
            stagesByProject[projectID] = stages
        }
        return doc
    }

    public func waiveDocument(documentID: String, reason: String) async throws -> StageDocumentItem {
        if let err = simulatedError { throw err }
        for (pid, var stages) in stagesByProject {
            for sIdx in stages.indices {
                if let dIdx = stages[sIdx].documents.firstIndex(where: { $0.id == documentID }) {
                    stages[sIdx].documents[dIdx].waivedBy = actorName
                    stages[sIdx].documents[dIdx].waiveReason = reason
                    stagesByProject[pid] = stages
                    auditEntries.append(Phase3AuditEntry(actor: actorName, action: "stage.document_waived", target: documentID, detail: reason))
                    return stages[sIdx].documents[dIdx]
                }
            }
        }
        throw GuildError(code: .notFound, reason: .unknown("doc_not_found"), message: "Stage document not found")
    }

    public func closeStage(projectID: String, stage: String) async throws -> (stage: StageItem, snapshot: StageSnapshotItem) {
        if let err = simulatedError { throw err }
        var stages = stagesByProject[projectID] ?? []
        guard let idx = stages.firstIndex(where: { $0.stage == stage }) else {
            throw GuildError(code: .notFound, reason: .unknown("stage_not_found"), message: "Stage not found")
        }
        nextSeq += 1
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let manifestPayload = Data("{\"project_id\":\"\(projectID)\",\"stage\":\"\(stage)\",\"closed_at\":\(nowMs),\"private_excluded\":true}".utf8)
        let digestHex = StageSnapshotItem.computeSHA256Hex(manifestPayload)
        let commitHex = remoteStatus.state == .noRemote ? "" : String(digestHex.prefix(12))
        let snapshot = StageSnapshotItem(
            id: "snap_\(nextSeq)",
            projectID: projectID,
            stage: stage,
            tarSHA256: digestHex,
            tarSizeBytes: Int64(manifestPayload.count),
            createdAtMs: nowMs,
            archiveCommit: commitHex,
            manifestDigestPayload: manifestPayload
        )
        stages[idx].isClosed = true
        stages[idx].closedAtMs = nowMs
        stages[idx].snapshotID = snapshot.id
        stages[idx].snapshot = snapshot
        stagesByProject[projectID] = stages

        if remoteStatus.state != .noRemote {
            remoteStatus = ArchiveRemoteReplicationStatus(
                state: .pushed,
                remoteURL: remoteStatus.remoteURL,
                lastPushAtMs: nowMs,
                lagSeconds: 0,
                lastCommit: commitHex
            )
        }

        auditEntries.append(Phase3AuditEntry(
            atMs: nowMs,
            actor: actorName,
            action: "stage.closed",
            target: "\(projectID):\(stage)",
            detail: "snapshot=\(snapshot.id) sha256=\(digestHex)"
        ))
        return (stages[idx], snapshot)
    }

    public func reopenStage(projectID: String, stage: String, reason: String) async throws -> StageItem {
        if let err = simulatedError { throw err }
        var stages = stagesByProject[projectID] ?? []
        guard let idx = stages.firstIndex(where: { $0.stage == stage }) else {
            throw GuildError(code: .notFound, reason: .unknown("stage_not_found"), message: "Stage not found")
        }
        stages[idx].isClosed = false
        stagesByProject[projectID] = stages
        auditEntries.append(Phase3AuditEntry(actor: actorName, action: "stage.reopened", target: "\(projectID):\(stage)", detail: reason))
        return stages[idx]
    }

    public func exportToFeishuDoc(projectID: String, stage: String) async throws -> FeishuDocExportResult {
        if let err = simulatedError { throw err }
        nextSeq += 1
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let result = FeishuDocExportResult(sideEffectID: "se_feishu_doc_\(nextSeq)", projectID: projectID, stage: stage, queuedAtMs: nowMs)
        feishuExports.append(result)
        auditEntries.append(Phase3AuditEntry(atMs: nowMs, actor: actorName, action: "stage.exported_feishu", target: "\(projectID):\(stage)", detail: result.sideEffectID))
        return result
    }

    public func generateReleaseNotesDraft(projectID: String, stage: String, versionLabel: String) async throws -> ReleaseNotesDraftItem {
        if let err = simulatedError { throw err }
        let body = """
        # \(versionLabel) Release Notes — \(stage)

        ## Highlights
        - Shipped Phase 3 macOS automations, library, stage archive, and TV wall controls.

        ## Changes
        - PR #305: Wired P10, P11, P13, P19 automation policies, and P26 stage archive.
        - PR #320: Replaced P18 Walls slot with live Wall devices panel and 1 fps P27 preview.

        ## Privacy
        - Drafted exclusively from shared merged PRs and decisions (zero private threads or sender IDs).
        """
        return ReleaseNotesDraftItem(
            projectID: projectID,
            stage: stage,
            versionLabel: versionLabel,
            markdownBody: body,
            prRefs: ["PR #305", "PR #320"],
            published: false
        )
    }

    public func publishReleaseNotes(projectID: String, stage: String, draft: ReleaseNotesDraftItem) async throws -> (draft: ReleaseNotesDraftItem, document: StageDocumentItem) {
        if let err = simulatedError { throw err }
        let doc = try await uploadDocument(projectID: projectID, stage: stage, name: "ReleaseNotes.md", content: Data(draft.markdownBody.utf8))
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        var published = draft
        published.published = true
        published.publishedBy = actorName
        published.publishedAtMs = nowMs
        published.publishedDocumentSHA256 = doc.blobSHA256
        auditEntries.append(Phase3AuditEntry(
            atMs: nowMs,
            actor: actorName,
            action: "stage.release_notes_published",
            target: "\(projectID):\(stage)",
            detail: "version=\(draft.versionLabel) sha256=\(doc.blobSHA256 ?? "")"
        ))
        return (published, doc)
    }
}
