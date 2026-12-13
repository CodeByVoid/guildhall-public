// GuildHallMacCore — Service protocol, DTOs, live Connect RPC adapter, and stateful fake for
// P25 Daily log & daily updates (WP-145: today's threads, commits, builds, PRs, P3 PR test reports,
// decisions, stage notes, and daily reporter summary).

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

public struct DailyLogEntryItem: Sendable, Equatable, Identifiable, Hashable {
    public let id: String
    public let projectID: String
    public let day: String
    /// `thread`, `commit`, `pr`, `build`, `pr_test_report`, `decision`, `stage`, `note`.
    public let kind: String
    public let ref: String
    public let body: String
    public let atMs: Int64

    public init(
        id: String,
        projectID: String,
        day: String,
        kind: String,
        ref: String,
        body: String,
        atMs: Int64
    ) {
        self.id = id
        self.projectID = projectID
        self.day = day
        self.kind = kind
        self.ref = ref
        self.body = body
        self.atMs = atMs
    }

    public static func from(_ e: Guildhall_V1_DailyLogEntry) -> DailyLogEntryItem {
        DailyLogEntryItem(
            id: e.id,
            projectID: e.projectID,
            day: e.day,
            kind: e.kind,
            ref: e.ref,
            body: e.body,
            atMs: e.at
        )
    }
}

public struct DailyLogResult: Sendable, Equatable {
    public let entries: [DailyLogEntryItem]
    public let summary: String

    public init(entries: [DailyLogEntryItem], summary: String) {
        self.entries = entries
        self.summary = summary
    }
}

public struct DailyUpdateDraftItem: Sendable, Equatable {
    public let reportID: String
    public let date: String
    public let projectID: String
    public var bodyMarkdown: String
    public var confirmed: Bool
    public let generatedAtMs: Int64?

    public init(
        reportID: String,
        date: String,
        projectID: String = "",
        bodyMarkdown: String,
        confirmed: Bool = false,
        generatedAtMs: Int64? = nil
    ) {
        self.reportID = reportID
        self.date = date
        self.projectID = projectID
        self.bodyMarkdown = bodyMarkdown
        self.confirmed = confirmed
        self.generatedAtMs = generatedAtMs
    }
}

public protocol DailyLogServiceClient: Sendable {
    func getDailyLog(projectID: String, date: String) async throws -> DailyLogResult
    func listEntries(projectID: String, fromDate: String, toDate: String, kinds: [String]) async throws -> [DailyLogEntryItem]
    func getDailyUpdate(date: String, projectID: String) async throws -> DailyUpdateDraftItem?
    func confirmDailyUpdate(reportID: String, bodyMarkdown: String) async throws -> DailyUpdateDraftItem
}

public final class RPCDailyLogServiceClient: DailyLogServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getDailyLog(projectID: String, date: String) async throws -> DailyLogResult {
        let resp = try await rpc.getDailyLog(project: projectID, date: date)
        return DailyLogResult(
            entries: resp.entries.map(DailyLogEntryItem.from),
            summary: resp.summary
        )
    }

    public func listEntries(projectID: String, fromDate: String, toDate: String, kinds: [String]) async throws -> [DailyLogEntryItem] {
        var req = Guildhall_V1_ListEntriesRequest()
        req.project = projectID
        req.fromDate = fromDate
        req.toDate = toDate
        req.kind = kinds
        let resp = try await rpc.listDailyLogEntries(req)
        return resp.entries.map(DailyLogEntryItem.from)
    }

    public func getDailyUpdate(date: String, projectID: String) async throws -> DailyUpdateDraftItem? {
        let resp = try await rpc.getDailyUpdate(date: date, projectID: projectID)
        guard resp.hasUpdate else { return nil }
        return DailyUpdateDraftItem(
            reportID: resp.update.id,
            date: resp.update.date,
            projectID: projectID,
            bodyMarkdown: resp.update.bodyMarkdown,
            confirmed: resp.confirmed,
            generatedAtMs: resp.update.hasGeneratedAt ? resp.update.generatedAt : nil
        )
    }

    public func confirmDailyUpdate(reportID: String, bodyMarkdown: String) async throws -> DailyUpdateDraftItem {
        let resp = try await rpc.confirmDailyUpdate(reportID: reportID, bodyMarkdown: bodyMarkdown)
        return DailyUpdateDraftItem(
            reportID: resp.update.id,
            date: resp.update.date,
            projectID: "",
            bodyMarkdown: resp.update.bodyMarkdown,
            confirmed: true,
            generatedAtMs: resp.update.hasGeneratedAt ? resp.update.generatedAt : nil
        )
    }
}

public actor FakeDailyLogServiceClient: DailyLogServiceClient {
    public private(set) var entriesByDayKey: [String: DailyLogResult]
    public private(set) var dailyUpdatesByKey: [String: DailyUpdateDraftItem]
    public private(set) var confirmedUpdateCount: Int = 0
    public var shouldFail: Bool = false

    public init(
        defaultProjectID: String = "prj_core",
        defaultDate: String = DailyLogViewModel.todayDateString()
    ) {
        let baseMs: Int64 = 1_797_120_000_000
        let sampleEntries: [DailyLogEntryItem] = [
            DailyLogEntryItem(
                id: "dl_1",
                projectID: defaultProjectID,
                day: defaultDate,
                kind: "thread",
                ref: "thr_p18",
                body: "Shipped P18 Admin · Hub and operations 5-tab shell and status strip.",
                atMs: baseMs - 7_200_000
            ),
            DailyLogEntryItem(
                id: "dl_2",
                projectID: defaultProjectID,
                day: defaultDate,
                kind: "commit",
                ref: "9f2a10c",
                body: "feat(macos): WP-145/WP-187 P17 privacy card, P18 alert inbox & ⌘F search",
                atMs: baseMs - 5_400_000
            ),
            DailyLogEntryItem(
                id: "dl_3",
                projectID: defaultProjectID,
                day: defaultDate,
                kind: "build",
                ref: "job_pkg_42",
                body: "macOS package build succeeded on Mac-Studio-Builder (4m 18s)",
                atMs: baseMs - 3_600_000
            ),
            DailyLogEntryItem(
                id: "dl_4",
                projectID: defaultProjectID,
                day: defaultDate,
                kind: "pr",
                ref: "PR #148",
                body: "WP-145/WP-187 macOS Settings, Admin Hub, Providers, Audit & Daily Log",
                atMs: baseMs - 1_800_000
            ),
            DailyLogEntryItem(
                id: "dl_5",
                projectID: defaultProjectID,
                day: defaultDate,
                kind: "pr_test_report",
                ref: "PR #148 · P3",
                body: "P3 PR test report: 100% pass (swift test + design/gen/lint 0 violations)",
                atMs: baseMs - 900_000
            ),
        ]
        let summary = "Completed P17 Settings, P18 5-tab Hub and operations, P19 Providers, P20 Audit, and P25 Daily log with green P3 PR test reports."
        self.entriesByDayKey = [
            "\(defaultProjectID)|\(defaultDate)": DailyLogResult(entries: sampleEntries, summary: summary),
        ]
        self.dailyUpdatesByKey = [
            "\(defaultProjectID)|\(defaultDate)": DailyUpdateDraftItem(
                reportID: "rpt_du_\(defaultDate)",
                date: defaultDate,
                projectID: defaultProjectID,
                bodyMarkdown: "- Finished P18 V6 slots & P28 steps 6–13\n- Next: verify WP-220 macOS Phase 2 pages",
                confirmed: false,
                generatedAtMs: baseMs
            ),
        ]
    }

    public func seed(projectID: String, date: String, entries: [DailyLogEntryItem], summary: String) {
        entriesByDayKey["\(projectID)|\(date)"] = DailyLogResult(entries: entries, summary: summary)
    }

    public func getDailyLog(projectID: String, date: String) async throws -> DailyLogResult {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Daily log unavailable")
        }
        return entriesByDayKey["\(projectID)|\(date)"] ?? DailyLogResult(entries: [], summary: "")
    }

    public func listEntries(projectID: String, fromDate: String, toDate: String, kinds: [String]) async throws -> [DailyLogEntryItem] {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Daily log entries unavailable")
        }
        let all = entriesByDayKey.values.flatMap(\.entries)
        return all.filter { entry in
            (projectID.isEmpty || entry.projectID == projectID)
                && (fromDate.isEmpty || entry.day >= fromDate)
                && (toDate.isEmpty || entry.day <= toDate)
                && (kinds.isEmpty || kinds.contains(entry.kind))
        }.sorted { $0.atMs > $1.atMs }
    }

    public func getDailyUpdate(date: String, projectID: String) async throws -> DailyUpdateDraftItem? {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Daily update draft unavailable")
        }
        return dailyUpdatesByKey["\(projectID)|\(date)"]
    }

    public func confirmDailyUpdate(reportID: String, bodyMarkdown: String) async throws -> DailyUpdateDraftItem {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Confirm daily update failed")
        }
        confirmedUpdateCount += 1
        for (key, var item) in dailyUpdatesByKey where item.reportID == reportID {
            item.bodyMarkdown = bodyMarkdown.isEmpty ? item.bodyMarkdown : bodyMarkdown
            item.confirmed = true
            dailyUpdatesByKey[key] = item
            // Also mirror confirmed update as a daily log `note` entry (WP-201 parity).
            if var existingLog = entriesByDayKey[key] {
                let noteEntry = DailyLogEntryItem(
                    id: "dl_du_\(confirmedUpdateCount)",
                    projectID: item.projectID,
                    day: item.date,
                    kind: "note",
                    ref: reportID,
                    body: item.bodyMarkdown,
                    atMs: Int64(Date().timeIntervalSince1970 * 1000)
                )
                let updatedEntries = [noteEntry] + existingLog.entries.filter { $0.ref != reportID }
                existingLog = DailyLogResult(entries: updatedEntries, summary: existingLog.summary)
                entriesByDayKey[key] = existingLog
            }
            return item
        }
        return DailyUpdateDraftItem(
            reportID: reportID,
            date: DailyLogViewModel.todayDateString(),
            projectID: "",
            bodyMarkdown: bodyMarkdown,
            confirmed: true
        )
    }
}
