// GuildHallMacCore — ViewModel for P25 Daily log & daily updates (WP-145).

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

@Observable
@MainActor
public final class DailyLogViewModel {
    public static let supportedKinds: [String] = [
        "thread", "commit", "pr", "build", "pr_test_report", "decision", "stage", "note",
    ]

    public let appStore: AppStore
    private let service: any DailyLogServiceClient

    public var selectedProjectID: String
    public var selectedDate: String
    public var selectedKindFilter: String = "" // "" = all
    public var entries: [DailyLogEntryItem] = []
    public var dailySummary: String = ""

    // WP-220 08:05 personal daily update draft & inline edit
    public var dailyUpdateDraft: DailyUpdateDraftItem?
    public var dailyUpdateEditText: String = ""
    public private(set) var isConfirmingUpdate: Bool = false

    public private(set) var isLoading: Bool = false
    public var errorMessage: String?

    public nonisolated static func todayDateString(now: Date = Date()) -> String {
        let fmt = DateFormatter()
        fmt.calendar = Calendar(identifier: .gregorian)
        fmt.locale = Locale(identifier: "en_US_POSIX")
        fmt.dateFormat = "yyyy-MM-dd"
        return fmt.string(from: now)
    }

    public init(
        appStore: AppStore,
        projectID: String? = nil,
        date: String? = nil,
        service: (any DailyLogServiceClient)? = nil
    ) {
        self.appStore = appStore
        let resolvedProject = projectID ?? appStore.projectStore.selectedProject?.id ?? appStore.projectStore.projects.first?.id ?? "prj_core"
        self.selectedProjectID = resolvedProject
        let resolvedDate = date ?? Self.todayDateString()
        self.selectedDate = resolvedDate
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCDailyLogServiceClient(rpc: rpc)
        } else {
            self.service = FakeDailyLogServiceClient(defaultProjectID: resolvedProject, defaultDate: resolvedDate)
        }
    }

    public var filteredEntries: [DailyLogEntryItem] {
        guard !selectedKindFilter.isEmpty else { return entries }
        return entries.filter { $0.kind == selectedKindFilter }
    }

    public var countsByKind: [String: Int] {
        var counts: [String: Int] = [:]
        for entry in entries {
            counts[entry.kind, default: 0] += 1
        }
        return counts
    }

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let result = try await service.getDailyLog(projectID: selectedProjectID, date: selectedDate)
            self.entries = result.entries.sorted { $0.atMs > $1.atMs }
            self.dailySummary = result.summary
            if let draft = try? await service.getDailyUpdate(date: selectedDate, projectID: selectedProjectID) {
                self.dailyUpdateDraft = draft
                self.dailyUpdateEditText = draft.bodyMarkdown
            } else {
                self.dailyUpdateDraft = nil
                self.dailyUpdateEditText = ""
            }
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    @discardableResult
    public func confirmDailyUpdate() async -> DailyUpdateDraftItem? {
        guard let draft = dailyUpdateDraft else { return nil }
        isConfirmingUpdate = true
        errorMessage = nil
        defer { isConfirmingUpdate = false }
        do {
            let trimmed = dailyUpdateEditText.trimmingCharacters(in: .whitespacesAndNewlines)
            let updated = try await service.confirmDailyUpdate(
                reportID: draft.reportID,
                bodyMarkdown: trimmed.isEmpty ? draft.bodyMarkdown : trimmed
            )
            self.dailyUpdateDraft = updated
            self.dailyUpdateEditText = updated.bodyMarkdown
            // Refresh daily log to include the newly posted daily update note.
            if let refreshed = try? await service.getDailyLog(projectID: selectedProjectID, date: selectedDate) {
                self.entries = refreshed.entries.sorted { $0.atMs > $1.atMs }
            }
            return updated
        } catch {
            self.errorMessage = error.localizedDescription
            return nil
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

    /// Maps an entry's `kind` + `ref` to a native macOS route when clickable.
    public func targetRoute(for entry: DailyLogEntryItem) -> MacRoute? {
        if entry.kind == "thread", entry.ref.hasPrefix("thr_") {
            return .thread(threadID: entry.ref, scrollToSeq: nil)
        }
        if entry.kind == "build", entry.ref.hasPrefix("job_") {
            return .buildWorkspace(jobID: entry.ref)
        }
        if !entry.projectID.isEmpty {
            return .projectOverview(projectID: entry.projectID)
        }
        return nil
    }
}
