// GuildHallMacCore — WP-220 P14 Analytics (`AnalyticsView`, `AnalyticsViewModel`, `AnalyticsServiceClient`).
// Features:
// - Project & organization velocity (turns, builds, failure rate, spend)
// - Queue wait p50 & p95 computed deterministically
// - Route breakdown explicitly labelling `hub`, `node: <name>`, and `cloud: <runner name>` (WP-191 / WP-201)
// - Strict D2 private-thread exclusion (zero private thread data for any role, owner/super_admin included)

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation
import SwiftUI

// MARK: - P14 Analytics DTOs

public struct ProjectVelocityItem: Sendable, Equatable, Identifiable {
    public var id: String { projectID }
    public let projectID: String
    public let projectName: String
    public let sharedTurns: Int32
    public let sharedBuilds: Int32
    public let failedBuilds: Int32
    public let spendMicro: Int64

    public var successRatePercent: Int {
        guard sharedBuilds > 0 else { return 100 }
        let ok = max(0, sharedBuilds - failedBuilds)
        return Int((Double(ok) / Double(sharedBuilds) * 100.0).rounded())
    }

    public init(
        projectID: String,
        projectName: String,
        sharedTurns: Int32,
        sharedBuilds: Int32,
        failedBuilds: Int32,
        spendMicro: Int64 = 0
    ) {
        self.projectID = projectID
        self.projectName = projectName
        self.sharedTurns = sharedTurns
        self.sharedBuilds = sharedBuilds
        self.failedBuilds = failedBuilds
        self.spendMicro = spendMicro
    }
}

public struct RouteBreakdownItem: Sendable, Equatable, Identifiable {
    public var id: String { routeLabel }
    /// Canonical route label: `"hub"`, `"node: <name>"`, or `"cloud: <runner name>"`.
    public let routeLabel: String
    public let routeCategory: String // "hub" | "node" | "cloud"
    public let jobCount: Int
    public let avgWaitSeconds: Int

    public init(routeLabel: String, routeCategory: String, jobCount: Int, avgWaitSeconds: Int = 0) {
        self.routeLabel = routeLabel
        self.routeCategory = routeCategory
        self.jobCount = jobCount
        self.avgWaitSeconds = avgWaitSeconds
    }
}

public struct AnalyticsSnapshot: Sendable, Equatable {
    public let date: String
    public let projectVelocities: [ProjectVelocityItem]
    public let queueWaitP50Seconds: Int
    public let queueWaitP95Seconds: Int
    public let routeBreakdown: [RouteBreakdownItem]
    /// Strictly shared-only count (D2: private threads are ALWAYS excluded).
    public let sharedThreadCount: Int
    public let privateExcludedNotice: Bool

    public var totalTurns: Int32 {
        projectVelocities.reduce(0) { $0 + $1.sharedTurns }
    }

    public var totalBuilds: Int32 {
        projectVelocities.reduce(0) { $0 + $1.sharedBuilds }
    }

    public var totalFailedBuilds: Int32 {
        projectVelocities.reduce(0) { $0 + $1.failedBuilds }
    }

    public init(
        date: String = DailyLogViewModel.todayDateString(),
        projectVelocities: [ProjectVelocityItem] = [],
        queueWaitP50Seconds: Int = 0,
        queueWaitP95Seconds: Int = 0,
        routeBreakdown: [RouteBreakdownItem] = [],
        sharedThreadCount: Int = 0,
        privateExcludedNotice: Bool = true
    ) {
        self.date = date
        self.projectVelocities = projectVelocities
        self.queueWaitP50Seconds = queueWaitP50Seconds
        self.queueWaitP95Seconds = queueWaitP95Seconds
        self.routeBreakdown = routeBreakdown
        self.sharedThreadCount = sharedThreadCount
        self.privateExcludedNotice = privateExcludedNotice
    }

    /// Computes p50 & p95 from raw queue wait durations (seconds).
    public static func percentiles(from waitSeconds: [Int]) -> (p50: Int, p95: Int) {
        guard !waitSeconds.isEmpty else { return (0, 0) }
        let sorted = waitSeconds.sorted()
        let p50Idx = min(sorted.count - 1, Int(Double(sorted.count - 1) * 0.50))
        let p95Idx = min(sorted.count - 1, Int(ceil(Double(sorted.count) * 0.95)) - 1)
        return (sorted[max(0, p50Idx)], sorted[max(0, p95Idx)])
    }

    /// Normalizes any route to canonical display label (`hub`, `node: <name>`, `cloud: <runner>`).
    public static func canonicalRouteLabel(kind: String, nodeName: String, label: String) -> (display: String, category: String) {
        let lowerKind = kind.lowercased()
        if lowerKind.contains("cloud") || label.lowercased().hasPrefix("cloud:") {
            let clean = label.replacingOccurrences(of: "cloud:", with: "", options: .caseInsensitive)
                .trimmingCharacters(in: .whitespaces)
            let runnerName = clean.isEmpty ? (nodeName.isEmpty ? "runner" : nodeName) : clean
            return ("cloud: \(runnerName)", "cloud")
        }
        if lowerKind.contains("node") || label.lowercased().hasPrefix("node:") {
            let clean = nodeName.isEmpty
                ? label.replacingOccurrences(of: "node:", with: "", options: .caseInsensitive).trimmingCharacters(in: .whitespaces)
                : nodeName
            return ("node: \(clean.isEmpty ? "worker" : clean)", "node")
        }
        return ("hub", "hub")
    }
}

// MARK: - Service Protocol, Live RPC & Fake

public protocol AnalyticsServiceClient: Sendable {
    func loadAnalytics(date: String, departmentID: String) async throws -> AnalyticsSnapshot
}

public final class RPCAnalyticsServiceClient: AnalyticsServiceClient, Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func loadAnalytics(date: String, departmentID: String) async throws -> AnalyticsSnapshot {
        let todayResp = try await rpc.getTeamToday(date: date, departmentID: departmentID)
        let queueResp = try? await rpc.listQueue(includeRecent: true)

        let velocities = todayResp.projects.map { p in
            ProjectVelocityItem(
                projectID: p.projectID,
                projectName: p.name,
                sharedTurns: p.turns,
                sharedBuilds: p.jobs,
                failedBuilds: p.failedJobs,
                spendMicro: p.spendMicro
            )
        }

        let jobs = queueResp?.jobs ?? []
        var waits: [Int] = []
        var countsByRoute: [String: (category: String, count: Int, waitSum: Int)] = [:]

        for job in jobs {
            let waitSec: Int
            if job.hasStartedAt && job.startedAt >= job.enqueuedAt {
                waitSec = Int((job.startedAt - job.enqueuedAt) / 1000)
            } else {
                waitSec = 0
            }
            waits.append(waitSec)
            let (display, cat) = AnalyticsSnapshot.canonicalRouteLabel(
                kind: job.route.kind.protoEnumName,
                nodeName: job.route.nodeName,
                label: job.route.label
            )
            var entry = countsByRoute[display] ?? (cat, 0, 0)
            entry.count += 1
            entry.waitSum += waitSec
            countsByRoute[display] = entry
        }

        let (p50, p95) = AnalyticsSnapshot.percentiles(from: waits)
        let breakdown = countsByRoute.map { key, val in
            RouteBreakdownItem(
                routeLabel: key,
                routeCategory: val.category,
                jobCount: val.count,
                avgWaitSeconds: val.count > 0 ? val.waitSum / val.count : 0
            )
        }.sorted { lhs, rhs in
            if lhs.jobCount != rhs.jobCount { return lhs.jobCount > rhs.jobCount }
            return lhs.routeLabel < rhs.routeLabel
        }

        return AnalyticsSnapshot(
            date: todayResp.date.isEmpty ? date : todayResp.date,
            projectVelocities: velocities,
            queueWaitP50Seconds: p50,
            queueWaitP95Seconds: p95,
            routeBreakdown: breakdown,
            sharedThreadCount: velocities.reduce(0) { $0 + Int($1.sharedTurns) },
            privateExcludedNotice: true
        )
    }
}

public actor FakeAnalyticsServiceClient: AnalyticsServiceClient {
    public var snapshot: AnalyticsSnapshot
    public var shouldFail: Bool = false

    public init(snapshot: AnalyticsSnapshot? = nil) {
        if let snapshot {
            self.snapshot = snapshot
        } else {
            self.snapshot = AnalyticsSnapshot(
                date: DailyLogViewModel.todayDateString(),
                projectVelocities: [
                    ProjectVelocityItem(projectID: "prj_core", projectName: "Guild Hall Core", sharedTurns: 24, sharedBuilds: 11, failedBuilds: 1, spendMicro: 14_500_000),
                    ProjectVelocityItem(projectID: "prj_mobile", projectName: "Mobile Apps", sharedTurns: 16, sharedBuilds: 8, failedBuilds: 0, spendMicro: 9_200_000),
                ],
                queueWaitP50Seconds: 18,
                queueWaitP95Seconds: 145,
                routeBreakdown: [
                    RouteBreakdownItem(routeLabel: "hub", routeCategory: "hub", jobCount: 9, avgWaitSeconds: 14),
                    RouteBreakdownItem(routeLabel: "node: Mac-Studio-Builder", routeCategory: "node", jobCount: 7, avgWaitSeconds: 22),
                    RouteBreakdownItem(routeLabel: "cloud: GitHub-Win-Runner", routeCategory: "cloud", jobCount: 3, avgWaitSeconds: 48),
                ],
                sharedThreadCount: 19,
                privateExcludedNotice: true
            )
        }
    }

    public func loadAnalytics(date: String, departmentID: String) async throws -> AnalyticsSnapshot {
        _ = departmentID
        if shouldFail {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "Analytics unavailable")
        }
        return AnalyticsSnapshot(
            date: date.isEmpty ? snapshot.date : date,
            projectVelocities: snapshot.projectVelocities,
            queueWaitP50Seconds: snapshot.queueWaitP50Seconds,
            queueWaitP95Seconds: snapshot.queueWaitP95Seconds,
            routeBreakdown: snapshot.routeBreakdown,
            sharedThreadCount: snapshot.sharedThreadCount,
            privateExcludedNotice: true
        )
    }
}

// MARK: - ViewModel

@Observable
@MainActor
public final class AnalyticsViewModel {
    public let appStore: AppStore
    private let service: any AnalyticsServiceClient

    public var selectedDate: String
    public var departmentFilter: String = ""
    public var snapshot: AnalyticsSnapshot = AnalyticsSnapshot()
    public private(set) var isLoading: Bool = false
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        date: String? = nil,
        service: (any AnalyticsServiceClient)? = nil
    ) {
        self.appStore = appStore
        self.selectedDate = date ?? DailyLogViewModel.todayDateString()
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCAnalyticsServiceClient(rpc: rpc)
        } else {
            self.service = FakeAnalyticsServiceClient()
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var canView: Bool {
        roleSet.canViewTeamDashboard
    }

    public func load() async {
        guard canView else { return }
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            self.snapshot = try await service.loadAnalytics(date: selectedDate, departmentID: departmentFilter)
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    /// Testable rendered copy inventory for bilingual & D2 assertions.
    public func renderedAuditStrings(locale: GuildLocale) -> [String] {
        var lines: [String] = [
            MacL10n.string("mac.analytics.title", locale: locale),
            MacL10n.string("mac.analytics.subtitle", locale: locale),
            MacL10n.string("mac.analytics.privateExcluded", locale: locale),
            MacL10n.string("mac.analytics.queueWaitP50", locale: locale),
            MacL10n.string("mac.analytics.queueWaitP95", locale: locale),
        ]
        for proj in snapshot.projectVelocities {
            lines.append(proj.projectName)
        }
        for route in snapshot.routeBreakdown {
            lines.append(route.routeLabel)
        }
        return lines
    }
}

// MARK: - SwiftUI View (P14 Analytics)

public struct AnalyticsView: View {
    @Bindable public var viewModel: AnalyticsViewModel
    public let locale: GuildLocale
    public let onOpenTeamDashboard: () -> Void
    public let onOpenProjectDrilldown: (String) -> Void

    public init(
        viewModel: AnalyticsViewModel,
        locale: GuildLocale,
        onOpenTeamDashboard: @escaping () -> Void = {},
        onOpenProjectDrilldown: @escaping (String) -> Void = { _ in }
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onOpenTeamDashboard = onOpenTeamDashboard
        self.onOpenProjectDrilldown = onOpenProjectDrilldown
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            if !viewModel.canView {
                GuildEmptyStateView(
                    icon: .lock,
                    title: MacL10n.string("mac.analytics.title", locale: locale),
                    detail: MacL10n.string("mac.team.accessDenied", locale: locale)
                )
            } else if let err = viewModel.errorMessage {
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [MacL10n.string("mac.analytics.title", locale: locale), err]),
                    details: err,
                    locale: locale,
                    onRetry: { Task { await viewModel.load() } }
                )
            } else if viewModel.isLoading && viewModel.snapshot.projectVelocities.isEmpty {
                AdminTabLoadingSkeletonView(locale: locale)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        d2PrivacyBanner
                        kpiStrip
                        routeBreakdownCard
                        projectVelocityCard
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
                Text(MacL10n.string("mac.analytics.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.analytics.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            Button(MacL10n.string("mac.analytics.openTeamDashboard", locale: locale)) {
                onOpenTeamDashboard()
            }
            Button(MacL10n.string("common.refresh", locale: locale)) {
                Task { await viewModel.load() }
            }
            .disabled(viewModel.isLoading)
        }
    }

    private var d2PrivacyBanner: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.lock.swiftUIImage
                .foregroundStyle(Color.ghStatusInfo)
            Text(MacL10n.string("mac.analytics.privateExcluded", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private var kpiStrip: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            kpiCard(
                title: MacL10n.string("mac.analytics.totalTurns", locale: locale),
                value: "\(viewModel.snapshot.totalTurns)"
            )
            kpiCard(
                title: MacL10n.string("mac.analytics.totalBuilds", locale: locale),
                value: "\(viewModel.snapshot.totalBuilds)"
            )
            kpiCard(
                title: MacL10n.string("mac.analytics.queueWaitP50", locale: locale),
                value: "\(viewModel.snapshot.queueWaitP50Seconds) s"
            )
            kpiCard(
                title: MacL10n.string("mac.analytics.queueWaitP95", locale: locale),
                value: "\(viewModel.snapshot.queueWaitP95Seconds) s"
            )
        }
    }

    private func kpiCard(title: String, value: String) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(title)
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Text(value)
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    private var routeBreakdownCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.analytics.routeBreakdown", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.snapshot.routeBreakdown.isEmpty {
                Text(MacL10n.string("mac.analytics.routeEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.snapshot.routeBreakdown) { item in
                    HStack(spacing: GuildTokens.Spacing.s3) {
                        GuildStatusBadge(
                            item.routeLabel,
                            tone: item.routeCategory == "cloud" ? .ai : (item.routeCategory == "node" ? .info : .neutral)
                        )
                        Spacer()
                        Text(MacL10n.string("mac.analytics.routeJobs", locale: locale, args: [String(item.jobCount), String(item.avgWaitSeconds)]))
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var projectVelocityCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.analytics.projectVelocity", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.snapshot.projectVelocities.isEmpty {
                Text(MacL10n.string("mac.analytics.velocityEmpty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.snapshot.projectVelocities) { proj in
                    Button {
                        onOpenProjectDrilldown(proj.projectID)
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s3) {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(proj.projectName)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text(MacL10n.string(
                                    "mac.analytics.projectRowStats",
                                    locale: locale,
                                    args: [String(proj.sharedTurns), String(proj.sharedBuilds), String(proj.successRatePercent)]
                                ))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            }
                            Spacer()
                            Text(String(format: "$%.2f", Double(proj.spendMicro) / 1_000_000.0))
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .guildCardStyle()
    }
}
