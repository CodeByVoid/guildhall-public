// GuildHallMacCore — WP-220 P23 Morning Brief (`MorningBriefView`, `MorningBriefViewModel`, `MorningBriefServiceClient`).
// Features:
// - Powered by `BriefService.GetBrief` & `BriefService.GenerateNow`
// - Structured daily brief sections parsed from Markdown headings
// - Date navigation (`←` / YYYY-MM-DD / `→`)
// - Missed-brief `"Run now"` action calling `BriefService.GenerateNow`

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

// MARK: - DTOs

public struct MorningBriefSection: Sendable, Equatable, Identifiable {
    public var id: String { "\(index):\(heading)" }
    public let index: Int
    public let heading: String
    public let bodyLines: [String]

    public init(index: Int, heading: String, bodyLines: [String]) {
        self.index = index
        self.heading = heading
        self.bodyLines = bodyLines
    }
}

public struct MorningBriefItem: Sendable, Equatable {
    public let id: String
    public let date: String
    public let state: Guildhall_V1_ReportState
    public let bodyMarkdown: String
    public let runID: String
    public let generatedAtMs: Int64?

    public var isMissed: Bool {
        state == .missed
    }

    public var isReady: Bool {
        state == .ready
    }

    /// Parses Markdown `## Heading` sections cleanly for structured display.
    public var parsedSections: [MorningBriefSection] {
        let lines = bodyMarkdown.components(separatedBy: .newlines)
        var sections: [MorningBriefSection] = []
        var currentHeading = ""
        var currentBody: [String] = []

        func flush() {
            let trimmedBody = currentBody
                .map { $0.trimmingCharacters(in: .whitespaces) }
                .filter { !$0.isEmpty }
            if !currentHeading.isEmpty || !trimmedBody.isEmpty {
                sections.append(MorningBriefSection(
                    index: sections.count,
                    heading: currentHeading.isEmpty ? "Summary" : currentHeading,
                    bodyLines: trimmedBody
                ))
            }
        }

        for line in lines {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if trimmed.hasPrefix("## ") {
                flush()
                currentHeading = String(trimmed.dropFirst(3)).trimmingCharacters(in: .whitespaces)
                currentBody = []
            } else if trimmed.hasPrefix("# ") {
                if currentHeading.isEmpty {
                    currentHeading = String(trimmed.dropFirst(2)).trimmingCharacters(in: .whitespaces)
                } else {
                    flush()
                    currentHeading = String(trimmed.dropFirst(2)).trimmingCharacters(in: .whitespaces)
                    currentBody = []
                }
            } else {
                currentBody.append(line)
            }
        }
        flush()
        return sections
    }

    public init(
        id: String = "",
        date: String = DailyLogViewModel.todayDateString(),
        state: Guildhall_V1_ReportState = .pending,
        bodyMarkdown: String = "",
        runID: String = "",
        generatedAtMs: Int64? = nil
    ) {
        self.id = id
        self.date = date
        self.state = state
        self.bodyMarkdown = bodyMarkdown
        self.runID = runID
        self.generatedAtMs = generatedAtMs
    }

    public static func from(_ r: Guildhall_V1_Report) -> MorningBriefItem {
        MorningBriefItem(
            id: r.id,
            date: r.date,
            state: r.state,
            bodyMarkdown: r.bodyMarkdown,
            runID: r.runID,
            generatedAtMs: r.hasGeneratedAt ? r.generatedAt : nil
        )
    }
}

// MARK: - Service Protocol, Live RPC & Fake

public protocol MorningBriefServiceClient: Sendable {
    func getBrief(date: String) async throws -> MorningBriefItem?
    func generateBriefNow(date: String) async throws -> MorningBriefItem
}

public final class RPCMorningBriefServiceClient: MorningBriefServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getBrief(date: String) async throws -> MorningBriefItem? {
        let resp = try await rpc.getBrief(date: date)
        guard resp.hasBrief else { return nil }
        return .from(resp.brief)
    }

    public func generateBriefNow(date: String) async throws -> MorningBriefItem {
        let resp = try await rpc.generateBriefNow(date: date)
        return .from(resp.brief)
    }
}

public actor FakeMorningBriefServiceClient: MorningBriefServiceClient {
    public var briefsByDate: [String: MorningBriefItem]
    public private(set) var generateNowCallCount: Int = 0
    public var shouldFail: Bool = false

    public init(defaultDate: String = DailyLogViewModel.todayDateString(), missedByDefault: Bool = false) {
        let nowMs: Int64 = 1_797_120_000_000
        let sampleMarkdown = """
        ## Overnight highlights
        - Guild Hall Core: 12 shared turns completed, 3 PRs merged with green P3 test reports.
        - Build queue: 100% pass rate across hub and node: Mac-Studio-Builder.

        ## Needs attention today
        - Review PR #152 (WP-188/WP-197 macOS P18 & P28 setup).
        - Confirm Apple developer account in P19 › Developer info and signing.

        ## Upcoming milestones
        - Phase 2 macOS insights & team dashboards snapshot review.
        """
        if missedByDefault {
            self.briefsByDate = [
                defaultDate: MorningBriefItem(
                    id: "rpt_missed_\(defaultDate)",
                    date: defaultDate,
                    state: .missed,
                    bodyMarkdown: "Morning brief missed while hub was offline at 08:30.",
                    runID: "",
                    generatedAtMs: nil
                ),
            ]
        } else {
            self.briefsByDate = [
                defaultDate: MorningBriefItem(
                    id: "rpt_brief_\(defaultDate)",
                    date: defaultDate,
                    state: .ready,
                    bodyMarkdown: sampleMarkdown,
                    runID: "run_brief_1",
                    generatedAtMs: nowMs
                ),
            ]
        }
    }

    public func seedBrief(_ brief: MorningBriefItem) {
        briefsByDate[brief.date] = brief
    }

    public func getBrief(date: String) async throws -> MorningBriefItem? {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Brief service unavailable")
        }
        return briefsByDate[date]
    }

    public func generateBriefNow(date: String) async throws -> MorningBriefItem {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Brief generation failed")
        }
        generateNowCallCount += 1
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let generated = MorningBriefItem(
            id: "rpt_brief_gen_\(date)",
            date: date,
            state: .ready,
            bodyMarkdown: """
            ## Generated on demand
            - Morning brief generated via Run now for \(date).
            - All shared project threads and build summaries included (private threads excluded).
            """,
            runID: "run_brief_now_\(generateNowCallCount)",
            generatedAtMs: nowMs
        )
        briefsByDate[date] = generated
        return generated
    }
}

// MARK: - ViewModel

@Observable
@MainActor
public final class MorningBriefViewModel {
    public let appStore: AppStore
    private let service: any MorningBriefServiceClient

    public var selectedDate: String
    public var brief: MorningBriefItem?
    public private(set) var isLoading: Bool = false
    public private(set) var isGeneratingNow: Bool = false
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        date: String? = nil,
        service: (any MorningBriefServiceClient)? = nil
    ) {
        self.appStore = appStore
        let resolvedDate = (date?.isEmpty == false) ? date! : DailyLogViewModel.todayDateString()
        self.selectedDate = resolvedDate
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCMorningBriefServiceClient(rpc: rpc)
        } else {
            self.service = FakeMorningBriefServiceClient(defaultDate: resolvedDate)
        }
    }

    public var canRunNow: Bool {
        brief == nil || brief?.isMissed == true || brief?.state == .failed
    }

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            self.brief = try await service.getBrief(date: selectedDate)
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    @discardableResult
    public func runNow() async -> MorningBriefItem? {
        isGeneratingNow = true
        errorMessage = nil
        defer { isGeneratingNow = false }
        do {
            let generated = try await service.generateBriefNow(date: selectedDate)
            self.brief = generated
            return generated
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

    public func renderedAuditStrings(locale: GuildLocale) -> [String] {
        var lines = [
            MacL10n.string("brief.title", locale: locale),
            MacL10n.string("brief.date", locale: locale, args: [selectedDate]),
        ]
        if let brief {
            lines.append(brief.bodyMarkdown)
            if brief.isMissed {
                lines.append(MacL10n.string("mac.brief.missedTitle", locale: locale))
                lines.append(MacL10n.string("mac.admin.missed.runNow", locale: locale))
            }
        } else {
            lines.append(MacL10n.string("brief.empty", locale: locale, args: [selectedDate]))
        }
        return lines
    }
}

// MARK: - SwiftUI View (P23 Morning Brief)

public struct MorningBriefView: View {
    @Bindable public var viewModel: MorningBriefViewModel
    public let locale: GuildLocale

    public init(viewModel: MorningBriefViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            if let err = viewModel.errorMessage {
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [MacL10n.string("brief.title", locale: locale), err]),
                    details: err,
                    locale: locale,
                    onRetry: { Task { await viewModel.load() } }
                )
            } else if viewModel.isLoading && viewModel.brief == nil {
                AdminTabLoadingSkeletonView(locale: locale)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        if let brief = viewModel.brief {
                            if brief.isMissed {
                                missedBriefBanner
                            }
                            ForEach(brief.parsedSections) { section in
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                    Text(section.heading)
                                        .font(.ghHeadline)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    ForEach(section.bodyLines, id: \.self) { line in
                                        Text(line)
                                            .font(.ghBody)
                                            .foregroundStyle(Color.ghTextSecondary)
                                    }
                                }
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .guildCardStyle()
                            }
                        } else {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                                GuildEmptyStateView(
                                    icon: .brief,
                                    title: MacL10n.string("brief.empty", locale: locale, args: [viewModel.selectedDate]),
                                    detail: MacL10n.string("mac.brief.emptyDetail", locale: locale)
                                )
                                Button(MacL10n.string("mac.admin.missed.runNow", locale: locale)) {
                                    Task { _ = await viewModel.runNow() }
                                }
                                .disabled(viewModel.isGeneratingNow)
                            }
                            .guildCardStyle()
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
                Text(MacL10n.string("brief.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.brief.subtitle", locale: locale))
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
            if viewModel.canRunNow {
                Button(MacL10n.string("mac.admin.missed.runNow", locale: locale)) {
                    Task { _ = await viewModel.runNow() }
                }
                .disabled(viewModel.isGeneratingNow)
            }
            Button(MacL10n.string("common.refresh", locale: locale)) {
                Task { await viewModel.load() }
            }
            .disabled(viewModel.isLoading)
        }
    }

    private var missedBriefBanner: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.alertWarning.swiftUIImage
                .foregroundStyle(Color.ghStatusWarning)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.brief.missedTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghStatusWarning)
                Text(MacL10n.string("mac.brief.missedBody", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            Button(MacL10n.string("mac.admin.missed.runNow", locale: locale)) {
                Task { _ = await viewModel.runNow() }
            }
            .disabled(viewModel.isGeneratingNow)
        }
        .padding(GuildTokens.Spacing.s4)
        .background(Color.ghStatusWarningTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
        )
    }
}
