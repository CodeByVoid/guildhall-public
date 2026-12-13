// GuildHallMacCore — WP-220 P24 Usage & Activity Ledger (`LedgerView`, `LedgerViewModel`, `LedgerServiceClient`).
// CRITICAL V6 RULES:
// 1. Permanently renders `WhatIsRecordedCardView` from `GuildKitDesign` reflecting live settings.
// 2. Active-time view is shown by default (`privacy.active_time.enabled == true`); ONLY when an admin turns
//    it off is the active-time section replaced with `"Active time is not recorded on this hub"` / `"本中枢未记录活跃时间"`.
// 3. ZERO removed v5 Q17 banner ("banner until Q17 is answered") anywhere in en or zh-Hans.
// 4. Every budget defaults to `"Unlimited"` / `"不限"` (`nil`); ZERO `budget.warn*`, `budget.banner*`, `budget.wait*`
//    elements render when null!
// 5. Includes fair-use notice and per-org / per-project / per-member usage & spend display.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

// MARK: - DTOs

public struct LedgerDayItem: Sendable, Equatable, Identifiable {
    public var id: String { date }
    public let date: String
    public let activeMinutes: Int32
    public let prompts: Int32
    public let turns: Int32
    public let tokensIn: Int64
    public let tokensOut: Int64
    public let costMicro: Int64

    public init(
        date: String,
        activeMinutes: Int32,
        prompts: Int32,
        turns: Int32,
        tokensIn: Int64,
        tokensOut: Int64,
        costMicro: Int64
    ) {
        self.date = date
        self.activeMinutes = activeMinutes
        self.prompts = prompts
        self.turns = turns
        self.tokensIn = tokensIn
        self.tokensOut = tokensOut
        self.costMicro = costMicro
    }

    public static func from(_ d: Guildhall_V1_LedgerDay) -> LedgerDayItem {
        LedgerDayItem(
            date: d.date,
            activeMinutes: d.activeMinutes,
            prompts: d.prompts,
            turns: d.turns,
            tokensIn: d.tokensIn,
            tokensOut: d.tokensOut,
            costMicro: d.costMicro
        )
    }
}

public struct MemberLedgerItem: Sendable, Equatable, Identifiable {
    public var id: String { memberID }
    public let memberID: String
    public let memberName: String
    public let days: [LedgerDayItem]
    public let totalActiveMinutes: Int32
    public let totalCostMicro: Int64

    public var totalPrompts: Int32 { days.reduce(0) { $0 + $1.prompts } }
    public var totalTurns: Int32 { days.reduce(0) { $0 + $1.turns } }

    public init(
        memberID: String,
        memberName: String,
        days: [LedgerDayItem],
        totalActiveMinutes: Int32,
        totalCostMicro: Int64
    ) {
        self.memberID = memberID
        self.memberName = memberName
        self.days = days
        self.totalActiveMinutes = totalActiveMinutes
        self.totalCostMicro = totalCostMicro
    }

    public static func from(_ m: Guildhall_V1_MemberLedger) -> MemberLedgerItem {
        MemberLedgerItem(
            memberID: m.member.memberID,
            memberName: m.member.name,
            days: m.days.map(LedgerDayItem.from),
            totalActiveMinutes: m.totalActiveMinutes,
            totalCostMicro: m.totalCostMicro
        )
    }
}

public struct LedgerScopeSpendSummary: Sendable, Equatable, Identifiable {
    public var id: String { "\(scopeKind):\(scopeID)" }
    public let scopeKind: String // "organization" | "project" | "member"
    public let scopeID: String
    public let displayName: String
    public let spendMicro: Int64
    /// Nullable budget cap (`nil` == Unlimited; ZERO budget warnings/banners when nil!).
    public let limitMicro: Int64?

    public init(scopeKind: String, scopeID: String, displayName: String, spendMicro: Int64, limitMicro: Int64? = nil) {
        self.scopeKind = scopeKind
        self.scopeID = scopeID
        self.displayName = displayName
        self.spendMicro = spendMicro
        self.limitMicro = limitMicro
    }
}

public struct LedgerSnapshot: Sendable, Equatable {
    public let myLedger: MemberLedgerItem?
    public let teamLedgers: [MemberLedgerItem]
    public let scopeSummaries: [LedgerScopeSpendSummary]

    public init(
        myLedger: MemberLedgerItem? = nil,
        teamLedgers: [MemberLedgerItem] = [],
        scopeSummaries: [LedgerScopeSpendSummary] = []
    ) {
        self.myLedger = myLedger
        self.teamLedgers = teamLedgers
        self.scopeSummaries = scopeSummaries
    }
}

// MARK: - Service Protocol, Live RPC & Fake

public protocol LedgerServiceClient: Sendable {
    func loadLedger(includeTeam: Bool) async throws -> LedgerSnapshot
    func exportCSV() async throws -> String
}

public final class RPCLedgerServiceClient: LedgerServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func loadLedger(includeTeam: Bool) async throws -> LedgerSnapshot {
        let myResp = try await rpc.getMyLedger()
        let myItem: MemberLedgerItem? = myResp.hasLedger ? .from(myResp.ledger) : nil
        var teamItems: [MemberLedgerItem] = []
        if includeTeam, let teamResp = try? await rpc.getTeamLedger() {
            teamItems = teamResp.members.map(MemberLedgerItem.from)
        }
        let budgetsResp = try? await rpc.listBudgets()
        let rawBudgets: [Guildhall_V1_Budget] = budgetsResp?.budgets ?? []
        let scopes: [LedgerScopeSpendSummary] = rawBudgets.map { b in
            LedgerScopeSpendSummary(
                scopeKind: b.scopeKind,
                scopeID: b.scopeID,
                displayName: b.scopeID.isEmpty ? b.scopeKind : b.scopeID,
                spendMicro: b.spentMicro,
                limitMicro: b.hasCapMicro ? b.capMicro : nil
            )
        }
        return LedgerSnapshot(myLedger: myItem, teamLedgers: teamItems, scopeSummaries: scopes)
    }

    public func exportCSV() async throws -> String {
        let resp = try await rpc.exportLedger()
        return resp.csv.name.isEmpty ? "ledger-export.csv" : resp.csv.name
    }
}

public actor FakeLedgerServiceClient: LedgerServiceClient {
    public var snapshot: LedgerSnapshot
    public var shouldFail: Bool = false
    public private(set) var exportCount: Int = 0

    public init(date: String = DailyLogViewModel.todayDateString()) {
        let my = MemberLedgerItem(
            memberID: "mem_alice",
            memberName: "Alice",
            days: [
                LedgerDayItem(date: date, activeMinutes: 185, prompts: 32, turns: 26, tokensIn: 140_000, tokensOut: 42_000, costMicro: 4_850_000),
            ],
            totalActiveMinutes: 185,
            totalCostMicro: 4_850_000
        )
        let bob = MemberLedgerItem(
            memberID: "mem_bob",
            memberName: "Bob",
            days: [
                LedgerDayItem(date: date, activeMinutes: 145, prompts: 21, turns: 17, tokensIn: 92_000, tokensOut: 31_000, costMicro: 3_150_000),
            ],
            totalActiveMinutes: 145,
            totalCostMicro: 3_150_000
        )
        self.snapshot = LedgerSnapshot(
            myLedger: my,
            teamLedgers: [my, bob],
            scopeSummaries: [
                LedgerScopeSpendSummary(scopeKind: "organization", scopeID: "org_main", displayName: "Guild Hall Studio", spendMicro: 8_000_000, limitMicro: nil),
                LedgerScopeSpendSummary(scopeKind: "project", scopeID: "prj_core", displayName: "Guild Hall Core", spendMicro: 4_850_000, limitMicro: nil),
                LedgerScopeSpendSummary(scopeKind: "member", scopeID: "mem_alice", displayName: "Alice", spendMicro: 4_850_000, limitMicro: nil),
            ]
        )
    }

    public func loadLedger(includeTeam: Bool) async throws -> LedgerSnapshot {
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Ledger unavailable")
        }
        return LedgerSnapshot(
            myLedger: snapshot.myLedger,
            teamLedgers: includeTeam ? snapshot.teamLedgers : [],
            scopeSummaries: snapshot.scopeSummaries
        )
    }

    public func exportCSV() async throws -> String {
        exportCount += 1
        return "guildhall-ledger-\(exportCount).csv"
    }
}

// MARK: - ViewModel

@Observable
@MainActor
public final class LedgerViewModel {
    public enum LedgerMode: String, CaseIterable, Sendable, Identifiable {
        case mine
        case team
        public var id: String { rawValue }
    }

    public let appStore: AppStore
    private let service: any LedgerServiceClient

    public var mode: LedgerMode = .mine
    public var snapshot: LedgerSnapshot = LedgerSnapshot()
    public private(set) var isLoading: Bool = false
    public var errorMessage: String?
    public var lastExportedFilename: String?

    public init(
        appStore: AppStore,
        service: (any LedgerServiceClient)? = nil
    ) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCLedgerServiceClient(rpc: rpc)
        } else {
            self.service = FakeLedgerServiceClient()
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var canViewTeamLedger: Bool {
        roleSet.canViewTeamDashboard
    }

    /// Live `privacy.active_time.enabled` state (ON by default per V6 / WP-185 / WP-220).
    public var isActiveTimeEnabled: Bool {
        appStore.activeTimeEnabled
    }

    /// Live snapshot driving permanent `WhatIsRecordedCardView` (WP-185 / WP-220).
    public var whatIsRecordedSnapshot: WhatIsRecordedSnapshot {
        WhatIsRecordedSnapshot.from(appStore: appStore)
    }

    /// True iff all displayed scopes have `limitMicro == nil` (Unlimited; ZERO budget banners/warnings render!).
    public var allBudgetsUnlimited: Bool {
        snapshot.scopeSummaries.allSatisfy { $0.limitMicro == nil }
    }

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            self.snapshot = try await service.loadLedger(includeTeam: canViewTeamLedger)
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    @discardableResult
    public func exportCSV() async -> String? {
        guard roleSet.isAdmin else { return nil }
        do {
            let file = try await service.exportCSV()
            self.lastExportedFilename = file
            return file
        } catch {
            self.errorMessage = error.localizedDescription
            return nil
        }
    }

    /// Deterministic rendered copy projection for WP-220 acceptance assertions:
    /// - Permanent `WhatIsRecordedCardView` text
    /// - Active-time view ON by default OR `"Active time is not recorded on this hub"` when off
    /// - `"Unlimited"` default with ZERO `budget.warn*` / `budget.banner*` / `budget.wait*`
    /// - ZERO removed v5 Q17 banner!
    public func renderedAuditStrings(locale: GuildLocale) -> [String] {
        var lines: [String] = [
            MacL10n.string("ledger.title", locale: locale),
            MacL10n.string("mac.ledger.fairUseNotice", locale: locale),
        ]
        if isActiveTimeEnabled {
            lines.append(MacL10n.string("ledger.activeTime", locale: locale))
            if let my = snapshot.myLedger {
                lines.append(MacL10n.string("mac.ledger.activeMinutes", locale: locale, args: [String(my.totalActiveMinutes)]))
            }
        } else {
            lines.append(MacL10n.string("mac.privacy.activeTimeNotRecorded", locale: locale))
        }
        for scope in snapshot.scopeSummaries {
            let capText = scope.limitMicro == nil
                ? GuildL10n.shared.unlimitedLabel(locale: locale)
                : String(format: "$%.2f", Double(scope.limitMicro!) / 1_000_000.0)
            lines.append("\(scope.displayName): \(capText)")
        }
        let cardModel = WhatIsRecordedCardModel.make(snapshot: whatIsRecordedSnapshot, locale: locale)
        lines.append(cardModel.allRenderedText)
        return lines
    }
}

// MARK: - SwiftUI View (P24 Usage & Activity Ledger)

public struct LedgerView: View {
    @Bindable public var viewModel: LedgerViewModel
    public let locale: GuildLocale

    public init(viewModel: LedgerViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            if let err = viewModel.errorMessage {
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [MacL10n.string("ledger.title", locale: locale), err]),
                    details: err,
                    locale: locale,
                    onRetry: { Task { await viewModel.load() } }
                )
            } else if viewModel.isLoading && viewModel.snapshot.myLedger == nil {
                AdminTabLoadingSkeletonView(locale: locale)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        // Fair-use notice (WP-220)
                        fairUseNoticeCard

                        // Active-time section: shown by default; replaced cleanly ONLY when turned off!
                        activeTimeSection

                        // Usage & spend per org / project / member (Unlimited by default; ZERO budget banners/warnings!)
                        scopeSpendSection

                        // My activity vs Team overview breakdown
                        if viewModel.mode == .team && viewModel.canViewTeamLedger {
                            teamLedgerSection
                        } else if let my = viewModel.snapshot.myLedger {
                            myLedgerDaysSection(my)
                        }

                        // Permanent "What is recorded / never recorded" card (WP-185 / WP-220; ZERO Q17 banner!)
                        WhatIsRecordedCardView(snapshot: viewModel.whatIsRecordedSnapshot, locale: locale)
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
                Text(MacL10n.string("ledger.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.ledger.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            if viewModel.canViewTeamLedger {
                Picker("", selection: $viewModel.mode) {
                    Text(MacL10n.string("ledger.myView", locale: locale)).tag(LedgerViewModel.LedgerMode.mine)
                    Text(MacL10n.string("ledger.teamView", locale: locale)).tag(LedgerViewModel.LedgerMode.team)
                }
                .pickerStyle(.segmented)
                .frame(maxWidth: 240)
            }
            if viewModel.roleSet.isAdmin {
                Button(MacL10n.string("mac.ledger.exportCSV", locale: locale)) {
                    Task { _ = await viewModel.exportCSV() }
                }
            }
            Button(MacL10n.string("common.refresh", locale: locale)) {
                Task { await viewModel.load() }
            }
            .disabled(viewModel.isLoading)
        }
    }

    private var fairUseNoticeCard: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertInfo.swiftUIImage
                .foregroundStyle(Color.ghStatusInfo)
            Text(MacL10n.string("mac.ledger.fairUseNotice", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var activeTimeSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("ledger.activeTime", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.isActiveTimeEnabled {
                if let my = viewModel.snapshot.myLedger {
                    HStack(spacing: GuildTokens.Spacing.s4) {
                        GuildStatusBadge(
                            MacL10n.string("mac.ledger.activeMinutes", locale: locale, args: [String(my.totalActiveMinutes)]),
                            tone: .success,
                            icon: .clockEta
                        )
                        Text(MacL10n.string(
                            "mac.ledger.promptsTurnsSummary",
                            locale: locale,
                            args: [String(my.totalPrompts), String(my.totalTurns)]
                        ))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                        Spacer()
                    }
                } else {
                    Text(MacL10n.string("mac.ledger.empty", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            } else {
                Text(MacL10n.string("mac.privacy.activeTimeNotRecorded", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    private var scopeSpendSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.ledger.spendByScope", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(viewModel.snapshot.scopeSummaries) { row in
                HStack(spacing: GuildTokens.Spacing.s3) {
                    GuildStatusBadge(MacL10n.string("budget.scope.\(row.scopeKind)", locale: locale), tone: .neutral)
                    Text(row.displayName)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    let spendText = String(format: "$%.2f", Double(row.spendMicro) / 1_000_000.0)
                    Text(MacL10n.string("ledger.spendThisMonth", locale: locale, args: [spendText]))
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                    UnlimitedValueView(microAmount: row.limitMicro, locale: locale)
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
        }
        .guildCardStyle()
    }

    private func myLedgerDaysSection(_ my: MemberLedgerItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("ledger.myView", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(my.days) { day in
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
                    Text(MacL10n.string("mac.ledger.promptsTurnsSummary", locale: locale, args: [String(day.prompts), String(day.turns)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                    Text(String(format: "$%.2f", Double(day.costMicro) / 1_000_000.0))
                        .font(.ghMonoSmall)
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }
        }
        .guildCardStyle()
    }

    private var teamLedgerSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("ledger.teamView", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(viewModel.snapshot.teamLedgers) { member in
                HStack(spacing: GuildTokens.Spacing.s3) {
                    Text(member.memberName)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    if viewModel.isActiveTimeEnabled {
                        GuildStatusBadge(
                            MacL10n.string("mac.ledger.activeMinutes", locale: locale, args: [String(member.totalActiveMinutes)]),
                            tone: .success
                        )
                    }
                    Text(MacL10n.string("mac.ledger.promptsTurnsSummary", locale: locale, args: [String(member.totalPrompts), String(member.totalTurns)]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                    Text(String(format: "$%.2f", Double(member.totalCostMicro) / 1_000_000.0))
                        .font(.ghMonoSmall)
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }
        }
        .guildCardStyle()
    }
}
