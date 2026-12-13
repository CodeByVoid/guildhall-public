// GuildHallTVCore — Read-only SwiftUI TV Wall Panels, Pairing, Revoked, Reconnecting, and Root View.
// Spec: Dev Plan §12.1–§12.13, WP-310; Master Plan C33, R22, R51, D2; ADR 0455.
//
// 100% token-backed (`GuildTokens`, `Color.gh*`, `Font.gh*`) — ZERO hardcoded hex colors,
// raw point sizes, or raw corner radii.

import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SpriteKit
import SwiftUI

// MARK: - Top Header Panel

public struct WallHeaderPanel: View {
    public let snapshot: WallRenderSnapshot
    public let clockText: String

    public init(snapshot: WallRenderSnapshot, clockText: String) {
        self.snapshot = snapshot
        self.clockText = clockText
    }

    public var body: some View {
        HStack(spacing: GuildTokens.Spacing.s6) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(WallL10n.appName(locale: snapshot.locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(
                        WallL10n.modeLabel(snapshot.effectiveMode, locale: snapshot.locale),
                        tone: snapshot.effectiveMode == .ambient ? .neutral : .info
                    )
                    Text(WallL10n.copy(.readOnlyBadge, locale: snapshot.locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            if snapshot.effectiveMode != .ambient {
                Spacer(minLength: GuildTokens.Spacing.s4)
                HStack(spacing: GuildTokens.Spacing.s6) {
                    kpiMetric(
                        value: snapshot.headerCounts.projectsRunning,
                        label: WallL10n.copy(.projectsRunning, locale: snapshot.locale),
                        color: .ghBrandPrimary
                    )
                    kpiMetric(
                        value: snapshot.headerCounts.agentsWorking,
                        label: WallL10n.copy(.agentsWorking, locale: snapshot.locale),
                        color: .ghStatusSuccess
                    )
                    kpiMetric(
                        value: snapshot.headerCounts.threadsLive,
                        label: WallL10n.copy(.threadsLive, locale: snapshot.locale),
                        color: .ghStatusInfo
                    )
                    kpiMetric(
                        value: snapshot.headerCounts.peopleOnline,
                        label: WallL10n.copy(.peopleOnline, locale: snapshot.locale),
                        color: .ghAccentAi
                    )
                }
            }

            Spacer(minLength: GuildTokens.Spacing.s4)
            Text(clockText)
                .font(.ghMono)
                .foregroundStyle(Color.ghTextPrimary)
        }
        .guildCardStyle()
    }

    private func kpiMetric(value: Int, label: String, color: Color) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text("\(value)")
                .font(.ghTitleLarge)
                .foregroundStyle(color)
            Text(label)
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
                .lineLimit(1)
        }
    }
}

// MARK: - Projects Stage Panel

public struct WallProjectsPanel: View {
    public let projects: [WallProjectState]
    public let locale: GuildLocale

    public init(projects: [WallProjectState], locale: GuildLocale) {
        self.projects = Array(projects.prefix(WallConstants.maxProjects))
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text("\(WallL10n.copy(.projectsPanelTitle, locale: locale)) (\(projects.count))")
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if projects.isEmpty {
                Text(WallL10n.copy(.noProjects, locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextMuted)
            } else {
                ForEach(projects, id: \.projectID) { project in
                    let stageIndex = WallFormatting.resolveProjectStageIndex(project.stage)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack {
                            Text(project.name.isEmpty ? project.projectID : project.name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(1)
                            Spacer()
                            Text("\(project.stage.isEmpty ? "dev" : project.stage) · \(project.runningTurns)/\(project.openThreads)")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            ForEach(0..<6, id: \.self) { idx in
                                RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                                    .fill(idx <= stageIndex ? Color.ghBrandPrimary : Color.ghBorderSubtle)
                                    .frame(height: GuildTokens.Spacing.s1)
                            }
                        }
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }
}

// MARK: - Live Shared Threads Panel (Full mode) vs Summary Panel (Summary mode)

public struct WallLiveThreadsPanel: View {
    public let snapshot: WallRenderSnapshot
    public let spotlightIndex: Int

    public init(snapshot: WallRenderSnapshot, spotlightIndex: Int = 0) {
        self.snapshot = snapshot
        self.spotlightIndex = spotlightIndex
    }

    public var body: some View {
        let safeThreads = WallPrivacyFilter.filterAndProject(
            threads: snapshot.threads,
            effectiveMode: snapshot.effectiveMode
        )
        let safeQueue = WallPrivacyFilter.filterQueue(snapshot.queue, effectiveMode: snapshot.effectiveMode)

        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if snapshot.effectiveMode == .full {
                Text(WallL10n.copy(.liveThreadsTitle, locale: snapshot.locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghBrandPrimary)

                let ordered = WallLayoutEngine.selectLivePanelThreadOrder(safeThreads)
                if ordered.isEmpty {
                    Text(WallL10n.copy(.noActiveThreads, locale: snapshot.locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextMuted)
                } else {
                    let featured = ordered[abs(spotlightIndex) % ordered.count]
                    let projName = snapshot.projects.first(where: { $0.projectID == featured.projectID })?.name ?? featured.projectID

                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(WallFormatting.truncate(featured.title.isEmpty ? featured.threadID : featured.title, maxChars: 64))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                            .lineLimit(1)
                        Text("\(projName) · \(featured.status)")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }

                    ForEach(Array(featured.recent.suffix(WallConstants.maxRecentPerThread).enumerated()), id: \.offset) { _, line in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(line.senderName)
                                .font(.ghCaption)
                                .foregroundStyle(line.isAgent ? Color.ghAccentAi : Color.ghStatusInfo)
                            if WallFormatting.isCodeLine(line) {
                                Text(WallFormatting.extractCodeLines(line.text).joined(separator: "\n"))
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTerminalText)
                                    .padding(GuildTokens.Spacing.s2)
                                    .frame(maxWidth: .infinity, alignment: .leading)
                                    .background(Color.ghTerminalBackground)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                            } else {
                                Text(WallFormatting.truncate(line.text, maxChars: WallConstants.maxRecentChars))
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .lineLimit(3)
                            }
                        }
                    }
                }

                if let logTail = safeQueue?.base.logTail, !logTail.isEmpty {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(WallL10n.copy(.buildLogTailTitle, locale: snapshot.locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTerminalAccent)
                        ForEach(Array(logTail.suffix(WallConstants.maxLogTailLines).enumerated()), id: \.offset) { _, logLine in
                            Text(WallFormatting.truncate(logLine, maxChars: 96))
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTerminalText)
                                .lineLimit(1)
                        }
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color.ghTerminalBackground)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
            } else {
                // Summary mode: counts & stages ONLY — ZERO thread titles, ZERO message text, ZERO build logs!
                Text(WallL10n.copy(.summaryPanelTitle, locale: snapshot.locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                let waitingCount = safeThreads.filter { $0.isWaiting || $0.isRedLine }.count
                summaryRow(
                    value: safeThreads.count,
                    label: WallL10n.copy(.summaryActiveThreads, locale: snapshot.locale),
                    color: .ghStatusInfo
                )
                summaryRow(
                    value: waitingCount,
                    label: WallL10n.copy(.summaryWaitingThreads, locale: snapshot.locale),
                    color: .ghStatusWaiting
                )
                summaryRow(
                    value: Int(safeQueue?.base.length ?? 0),
                    label: WallL10n.copy(.summaryRunningJobs, locale: snapshot.locale),
                    color: .ghBrandPrimary
                )
                Spacer(minLength: GuildTokens.Spacing.s2)
                Text(WallL10n.copy(.summaryNoTextNotice, locale: snapshot.locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextMuted)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        .guildCardStyle()
    }

    private func summaryRow(value: Int, label: String, color: Color) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            Text("\(value)")
                .font(.ghTitleLarge)
                .foregroundStyle(color)
            Text(label)
                .font(.ghBody)
                .foregroundStyle(Color.ghTextSecondary)
        }
    }
}

// MARK: - Ambient Mode Panel

public struct WallAmbientPanel: View {
    public let ambient: WallAmbientData
    public let locale: GuildLocale
    public let clockText: String

    public init(ambient: WallAmbientData, locale: GuildLocale, clockText: String) {
        self.ambient = ambient
        self.locale = locale
        self.clockText = clockText
    }

    public var body: some View {
        HStack(spacing: GuildTokens.Spacing.s6) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                Text("\(WallL10n.copy(.ambientTitle, locale: locale)) · \(ambient.daySummary.date)")
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(WallL10n.copy(.ambientDaySummaryTitle, locale: locale))
                    .font(.ghDisplay)
                    .foregroundStyle(Color.ghTextPrimary)
                metricRow(ambient.daySummary.activeProjects, WallL10n.copy(.ambientActiveProjects, locale: locale), .ghBrandPrimary)
                metricRow(ambient.daySummary.sharedThreadsLive, WallL10n.copy(.ambientSharedThreads, locale: locale), .ghStatusInfo)
                metricRow(ambient.daySummary.runningTurns, WallL10n.copy(.ambientRunningTurns, locale: locale), .ghStatusSuccess)
                metricRow(ambient.daySummary.buildsQueued, WallL10n.copy(.ambientQueuedBuilds, locale: locale), .ghAccentAi)
                Spacer()
                Text(clockText)
                    .font(.ghMono)
                    .foregroundStyle(Color.ghTextMuted)
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            .guildCardStyle()

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                Text(WallL10n.copy(.ambientTomorrowTitle, locale: locale))
                    .font(.ghDisplay)
                    .foregroundStyle(Color.ghTextPrimary)
                if ambient.tomorrowSchedule.isEmpty {
                    Text(WallL10n.copy(.ambientNoSchedule, locale: locale))
                        .font(.ghBody)
                        .foregroundStyle(Color.ghTextMuted)
                } else {
                    ForEach(ambient.tomorrowSchedule) { entry in
                        HStack(spacing: GuildTokens.Spacing.s3) {
                            Text(entry.scheduledAt)
                                .font(.ghMono)
                                .foregroundStyle(Color.ghBrandPrimary)
                            Text(entry.label)
                                .font(.ghBody)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(1)
                        }
                    }
                }
                Spacer()
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            .guildCardStyle()
        }
    }

    private func metricRow(_ value: Int, _ label: String, _ color: Color) -> some View {
        HStack(spacing: GuildTokens.Spacing.s4) {
            Text("\(value)")
                .font(.ghTitleLarge)
                .foregroundStyle(color)
            Text(label)
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextSecondary)
        }
    }
}

// MARK: - Footer Queue & Alert Ticker Panel

public struct WallFooterQueuePanel: View {
    public let snapshot: WallRenderSnapshot
    public let nowMs: Int64
    public let timeZone: TimeZone

    public init(snapshot: WallRenderSnapshot, nowMs: Int64, timeZone: TimeZone = .current) {
        self.snapshot = snapshot
        self.nowMs = nowMs
        self.timeZone = timeZone
    }

    public var body: some View {
        let safeQueue = WallPrivacyFilter.filterQueue(snapshot.queue, effectiveMode: snapshot.effectiveMode)
        let windowLine = WallFormatting.formatWindowLine(
            queue: safeQueue,
            locale: snapshot.locale,
            nowMs: nowMs,
            use24Hour: true,
            timeZone: timeZone
        )

        HStack(spacing: GuildTokens.Spacing.s4) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                if let q = safeQueue, (!q.base.runningJobID.isEmpty || q.base.length > 0) {
                    let routeLabel = WallFormatting.formatRouteLabel(q.base.runningRouteLabel, locale: snapshot.locale)
                    let desc = (snapshot.effectiveMode == .full && !q.base.runningTitle.isEmpty)
                        ? "\(q.base.runningTitle) [\(routeLabel)]"
                        : "\(q.base.runningJobID.isEmpty ? WallL10n.copy(.buildQueueTitle, locale: snapshot.locale) : q.base.runningJobID) [\(routeLabel)]"
                    Text("\(WallL10n.copy(.buildQueueTitle, locale: snapshot.locale)): \(desc)")
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(1)

                    if !q.nextQueued.isEmpty {
                        let nextSummary = q.nextQueued.prefix(WallConstants.maxNextQueued).map { job in
                            let r = WallFormatting.formatRouteLabel(job.routeLabel, locale: snapshot.locale)
                            let n = (snapshot.effectiveMode == .full && !job.title.isEmpty) ? job.title : job.kind
                            return "#\(job.position) \(n) (\(r))"
                        }.joined(separator: " · ")
                        Text(verbatim: "\(WallL10n.copy(.nextUpLabel, locale: snapshot.locale)): \(nextSummary)")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                            .lineLimit(1)
                    }
                } else {
                    Text(WallL10n.copy(.buildQueueIdle, locale: snapshot.locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            Spacer(minLength: GuildTokens.Spacing.s4)

            if let latestTicker = snapshot.tickerItems.last {
                GuildStatusBadge(
                    WallFormatting.truncate(latestTicker.text, maxChars: 48),
                    tone: latestTicker.isAlert ? .warning : .neutral
                )
            }

            if !windowLine.isEmpty {
                Text(windowLine)
                    .font(.ghLabel)
                    .foregroundStyle(
                        (safeQueue?.base.heavyWindowActive ?? false)
                            ? Color.ghStatusWarning
                            : Color.ghTextSecondary
                    )
                    .lineLimit(1)
            }
        }
        .guildCardStyle()
    }
}

// MARK: - Pairing, Revoked, Reconnecting, and 8 GB Hub Guidance Views

public struct WallPairingView: View {
    @Bindable public var pairing: WallPairingController
    public let store: TVWallStore

    public init(pairing: WallPairingController, store: TVWallStore) {
        self.pairing = pairing
        self.store = store
    }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s6) {
            if pairing.revokedNoticeVisible {
                GuildStatusBadge(
                    WallL10n.copy(.pairingRevokedBanner, locale: pairing.locale),
                    tone: .critical
                )
            }

            Text(WallL10n.copy(.pairingTitle, locale: pairing.locale))
                .font(.ghDisplay)
                .foregroundStyle(Color.ghTextPrimary)

            VStack(spacing: GuildTokens.Spacing.s2) {
                Text(WallL10n.copy(.pairingCodeHeading, locale: pairing.locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(pairing.activePairingCode)
                    .font(.ghDisplay)
                    .foregroundStyle(Color.ghBrandPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s8)
                    .padding(.vertical, GuildTokens.Spacing.s4)
                    .background(Color.ghBrandPrimaryTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                            .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
                    )
            }

            Text(WallL10n.pairingHint(locale: pairing.locale))
                .font(.ghBody)
                .foregroundStyle(Color.ghTextSecondary)
                .multilineTextAlignment(.center)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text("1. \(WallL10n.copy(.pairingStep1, locale: pairing.locale))")
                Text("2. \(WallL10n.copy(.pairingStep2, locale: pairing.locale))")
                Text("3. \(WallL10n.copy(.pairingStep3, locale: pairing.locale))")
            }
            .font(.ghBodyCompact)
            .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s3) {
                TextField(
                    WallL10n.copy(.pairingEnterCodePlaceholder, locale: pairing.locale),
                    text: $pairing.enteredPairingCode
                )
                .font(.ghMono)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                Button(WallL10n.copy(.pairingSubmitButton, locale: pairing.locale)) {
                    Task {
                        await pairing.submitPairing(into: store)
                    }
                }
                .disabled(pairing.isPairingInFlight)

                Button(WallL10n.copy(.pairingRefreshCode, locale: pairing.locale)) {
                    pairing.regeneratePairingCode()
                }
            }

            if let err = pairing.pairingErrorMessage, !err.isEmpty {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            Text(WallL10n.copy(.pairingExpiresLabel, locale: pairing.locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextMuted)
        }
        .padding(GuildTokens.Spacing.s10)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Color.ghSurfaceCanvas)
    }
}

public struct WallRevokedView: View {
    @Bindable public var pairing: WallPairingController
    public let store: TVWallStore

    public init(pairing: WallPairingController, store: TVWallStore) {
        self.pairing = pairing
        self.store = store
    }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s4) {
            GuildStatusBadge(
                WallL10n.copy(.pairingRevokedTitle, locale: pairing.locale),
                tone: .critical
            )
            WallPairingView(pairing: pairing, store: store)
        }
        .background(Color.ghSurfaceCanvas)
    }
}

public struct WallOnHubGuidanceView: View {
    public let guidance: WallHubBlockedGuidance

    public init(guidance: WallHubBlockedGuidance) {
        self.guidance = guidance
    }

    public var body: some View {
        VStack(spacing: GuildTokens.Spacing.s4) {
            Text(guidance.title)
                .font(.ghDisplay)
                .foregroundStyle(Color.ghTextPrimary)
            Text(guidance.body)
                .font(.ghBody)
                .foregroundStyle(Color.ghTextSecondary)
                .multilineTextAlignment(.center)
            Text(guidance.wallURL)
                .font(.ghMono)
                .foregroundStyle(Color.ghBrandPrimary)
        }
        .padding(GuildTokens.Spacing.s10)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Color.ghSurfaceCanvas)
    }
}

// MARK: - Top-Level Read-Only TV Wall Root View

public struct WallRootView: View {
    @Bindable public var store: TVWallStore
    @Bindable public var pairing: WallPairingController
    public let scene: WallScene

    public init(store: TVWallStore, pairing: WallPairingController, scene: WallScene) {
        self.store = store
        self.pairing = pairing
        self.scene = scene
    }

    public var body: some View {
        Group {
            switch pairing.phase {
            case .unpaired:
                WallPairingView(pairing: pairing, store: store)
            case .revoked:
                WallRevokedView(pairing: pairing, store: store)
            case .hubBlocked:
                if let guidance = pairing.hubBlockedGuidance {
                    WallOnHubGuidanceView(guidance: guidance)
                } else {
                    WallPairingView(pairing: pairing, store: store)
                }
            case .connecting, .connected, .reconnecting:
                SpriteView(scene: scene)
                    .ignoresSafeArea()
                    .onChange(of: store.stateRevision) { _, _ in
                        scene.applySnapshot(store.makeRenderSnapshot())
                    }
                    .onAppear {
                        scene.applySnapshot(store.makeRenderSnapshot())
                    }
            }
        }
        .background(Color.ghSurfaceCanvas)
    }
}
