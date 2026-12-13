// GuildHallTVCore — SpriteKit (`SKScene`) 60fps differential renderer for the tvOS TV Wall (P27).
// Spec: Dev Plan §12.1–§12.12, WP-310; Master Plan C33, R51, D2; ADR 0455.
//
// Performance & correctness invariants:
//   - Differential node updates ONLY: zero per-frame full scene rebuilds.
//   - Pooled thread nodes (<= 64), pooled pulse rings (<= 32), total node budget <= 600.
//   - 100% `GuildTokens`-backed colors, radii, spacing, and typography (0 design-token lint findings).
//   - D2 privacy defense-in-depth: private threads filtered before layout and before node binding.
//   - Strict mode projection: `summary` and `ambient` clear all thread titles, message texts,
//     and build log tail labels synchronously on update.

import CoreGraphics
import Foundation
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SpriteKit

/// Snapshot of scene telemetry inspected by performance & 8-hour soak tests.
public struct WallSceneMetrics: Sendable, Equatable {
    public let activeNodeCount: Int
    public let visibleProjectCount: Int
    public let visibleThreadCount: Int
    public let rebuildCount: Int
    public let differentialUpdateCount: Int
    public let animationTickCount: Int
    public let lastApplyDurationMs: Double
    public let lastTickDurationMs: Double
    public let averageTickDurationMs: Double
    public let effectiveMode: WallEffectiveMode
    public let footerWindowLine: String
    public let footerRouteLabels: [String]
}

/// SpriteKit 60fps TV wall scene with differential node updates and bounded pooling.
@MainActor
public final class WallScene: SKScene {
    // MARK: - Configuration & Telemetry

    public private(set) var palette: WallPalette
    public private(set) var currentLayout: WallLayoutResult?
    public private(set) var currentSnapshot: WallRenderSnapshot?
    public private(set) var rebuildCount: Int = 0
    public private(set) var differentialUpdateCount: Int = 0
    public private(set) var animationTickCount: Int = 0
    public private(set) var lastApplyDurationMs: Double = 0
    public private(set) var lastTickDurationMs: Double = 0
    public private(set) var footerWindowLine: String = ""
    public private(set) var footerRouteLabels: [String] = []
    public private(set) var lastAppliedRevision: UInt64 = 0

    /// Optional deterministic spotlight thread index override for Full-mode LivePanel tests.
    public var spotlightIndexOverride: Int?

    /// Clock timezone & 24-hour preference for header clock and footer timestamps.
    public var timeZone: TimeZone = .current
    public var use24HourClock: Bool = true

    private var frameTimesMs = RingBuffer<Double>(capacity: WallConstants.maxFrameSamples)
    private var lastAppliedSize: CGSize = .zero
    private var hierarchyBuilt: Bool = false
    private var animationElapsedSec: TimeInterval = 0
    private var lastUpdateTimestamp: TimeInterval?

    // MARK: - Persistent Structural Layers (allocated ONCE, updated differentially)

    private let headerLayer = SKNode()
    private let mapLayer = SKNode()
    private let sidePanelLayer = SKNode()
    private let ambientLayer = SKNode()
    private let footerLayer = SKNode()
    private let reconnectOverlayLayer = SKNode()

    // Header nodes
    private let headerCard = SKShapeNode()
    private let headerTitleLabel = SKLabelNode()
    private let headerModeLabel = SKLabelNode()
    private let headerClockLabel = SKLabelNode()
    private var headerKPIValueLabels: [SKLabelNode] = []
    private var headerKPICaptionLabels: [SKLabelNode] = []

    // Map pooled nodes (Projects & Threads & Pulses)
    @MainActor
    private final class ProjectNodeBundle {
        let root = SKNode()
        let card = SKShapeNode()
        let orbitGuide = SKShapeNode()
        let nameLabel = SKLabelNode()
        let stageLabel = SKLabelNode()
        let stageSegments: [SKShapeNode]
        var lastRect: WallRect?

        init() {
            var segs: [SKShapeNode] = []
            segs.reserveCapacity(6)
            for _ in 0..<6 {
                let seg = SKShapeNode()
                seg.lineWidth = 0
                root.addChild(seg)
                segs.append(seg)
            }
            self.stageSegments = segs
            root.addChild(card)
            root.addChild(orbitGuide)
            root.addChild(nameLabel)
            root.addChild(stageLabel)
            card.zPosition = 0
            orbitGuide.zPosition = 1
            for s in segs { s.zPosition = 2 }
            nameLabel.zPosition = 3
            stageLabel.zPosition = 3
        }
    }

    @MainActor
    private final class ThreadNodeBundle {
        let root = SKNode()
        let stepRing = SKShapeNode()
        let waitingHalo = SKShapeNode()
        let coreGlyph = SKShapeNode()
        let cometDot = SKShapeNode()
        let primaryLabel = SKLabelNode()
        let secondaryLabel = SKLabelNode()

        var lastRadius: CGFloat = -1
        var lastRedLine: Bool = false
        var ringRadius: CGFloat = 0
        var baseAngle: CGFloat = 0
        var animateComet: Bool = false

        init() {
            root.addChild(stepRing)
            root.addChild(waitingHalo)
            root.addChild(coreGlyph)
            root.addChild(cometDot)
            root.addChild(primaryLabel)
            root.addChild(secondaryLabel)
            stepRing.zPosition = 1
            waitingHalo.zPosition = 2
            coreGlyph.zPosition = 3
            cometDot.zPosition = 4
            primaryLabel.zPosition = 5
            secondaryLabel.zPosition = 5
        }
    }

    private var projectNodesByID: [String: ProjectNodeBundle] = [:]
    private var projectReusePool: [ProjectNodeBundle] = []
    private var threadNodesByID: [String: ThreadNodeBundle] = [:]
    private var threadReusePool: [ThreadNodeBundle] = []
    private var pulseRingPool: [SKShapeNode] = []
    private let mapEmptyLabel = SKLabelNode()

    // Side panels: Projects summary + Live/Summary panel
    private let projectsPanelCard = SKShapeNode()
    private let projectsPanelTitle = SKLabelNode()
    private var projectSummaryRows: [(name: SKLabelNode, meta: SKLabelNode)] = []

    private let livePanelCard = SKShapeNode()
    private let livePanelTitle = SKLabelNode()
    private let liveFeaturedTitle = SKLabelNode()
    private let liveFeaturedMeta = SKLabelNode()
    private var liveMessageLabels: [SKLabelNode] = []
    private let liveLogBox = SKShapeNode()
    private let liveLogHeader = SKLabelNode()
    private var liveLogLineLabels: [SKLabelNode] = []

    // Ambient cards
    private let ambientSummaryCard = SKShapeNode()
    private let ambientSummaryHeader = SKLabelNode()
    private let ambientSummaryTitle = SKLabelNode()
    private var ambientMetricLabels: [SKLabelNode] = []
    private let ambientClockLabel = SKLabelNode()
    private let ambientScheduleCard = SKShapeNode()
    private let ambientScheduleTitle = SKLabelNode()
    private var ambientScheduleRows: [SKLabelNode] = []

    // Footer nodes
    private let footerCard = SKShapeNode()
    private let footerRunningLabel = SKLabelNode()
    private let footerNextQueuedLabel = SKLabelNode()
    private let footerTickerLabel = SKLabelNode()
    private let footerWindowLabel = SKLabelNode()

    // Reconnect overlay nodes
    private let reconnectScrim = SKShapeNode()
    private let reconnectCard = SKShapeNode()
    private let reconnectTitleLabel = SKLabelNode()
    private let reconnectSubtitleLabel = SKLabelNode()

    // MARK: - Init

    public init(
        size: CGSize = CGSize(width: WallConstants.referenceWidth, height: WallConstants.referenceHeight),
        colorScheme: WallColorScheme = .dark
    ) {
        self.palette = WallPalette.resolve(scheme: colorScheme)
        super.init(size: size)
        self.scaleMode = .aspectFit
        self.backgroundColor = palette.skColor(palette.surfaceCanvas)
        ensureSceneHierarchy()
    }

    @available(*, unavailable)
    public required init?(coder aDecoder: NSCoder) {
        fatalError("init(coder:) is not supported for WallScene")
    }

    // MARK: - Public API

    /// Updates visual theme (`dark` or `light`) using semantic `GuildTokens` exclusively.
    public func setColorScheme(_ scheme: WallColorScheme) {
        guard palette.scheme != scheme else { return }
        palette = WallPalette.resolve(scheme: scheme)
        backgroundColor = palette.skColor(palette.surfaceCanvas)
        if let snap = currentSnapshot {
            applySnapshot(snap, forceUpdate: true)
        }
    }

    /// Differentially reconciles the SpriteKit scene graph with `snapshot`.
    /// Never rebuilds the scene tree; updates only changed nodes, fills, positions, and labels.
    @discardableResult
    public func applySnapshot(
        _ snapshot: WallRenderSnapshot,
        nowDate: Date? = nil,
        privateThreadIDs: Set<String> = [],
        forceUpdate: Bool = false
    ) -> WallSceneMetrics {
        let startNs = DispatchTime.now().uptimeNanoseconds
        ensureSceneHierarchy()

        let effectiveSize = CGSize(
            width: max(640, size.width.rounded()),
            height: max(360, size.height.rounded())
        )
        let sizeChanged = effectiveSize != lastAppliedSize

        if !forceUpdate && !sizeChanged && currentSnapshot != nil && snapshot.revision == lastAppliedRevision {
            return metrics()
        }

        // Defense-in-depth D2 privacy exclusion & mode projection inside WallScene itself.
        let safeThreads = WallPrivacyFilter.filterAndProject(
            threads: snapshot.threads,
            effectiveMode: snapshot.effectiveMode,
            privateThreadIDs: privateThreadIDs
        )
        let safeProjects = Array(snapshot.projects.prefix(WallConstants.maxProjects))
        let safeQueue = WallPrivacyFilter.filterQueue(snapshot.queue, effectiveMode: snapshot.effectiveMode)

        let layout = WallLayoutEngine.compute(
            width: effectiveSize.width,
            height: effectiveSize.height,
            mode: snapshot.effectiveMode,
            projects: safeProjects,
            threads: safeThreads,
            privateThreadIDs: privateThreadIDs
        )

        self.currentSnapshot = snapshot
        self.currentLayout = layout
        self.lastAppliedSize = effectiveSize
        self.lastAppliedRevision = snapshot.revision
        if sizeChanged {
            rebuildCount += 1
        }
        differentialUpdateCount += 1

        let now = nowDate ?? Date(timeIntervalSince1970: Double(snapshot.generatedAtMs) / 1000.0)
        let nowMs = snapshot.generatedAtMs > 0
            ? snapshot.generatedAtMs
            : Int64(now.timeIntervalSince1970 * 1000.0)

        backgroundColor = palette.skColor(palette.surfaceCanvas)

        updateHeader(layout: layout, snapshot: snapshot, nowMs: nowMs)

        let isAmbient = snapshot.effectiveMode == .ambient
        mapLayer.isHidden = isAmbient
        sidePanelLayer.isHidden = isAmbient
        ambientLayer.isHidden = !isAmbient

        if isAmbient {
            clearMapAndLivePanelTextForNonFullMode()
            updateAmbient(layout: layout, snapshot: snapshot, nowMs: nowMs)
        } else {
            clearAmbientLabels()
            updateMap(layout: layout, snapshot: snapshot, nowMs: nowMs)
            updateProjectsPanel(layout: layout, snapshot: snapshot)
            updateLiveOrSummaryPanel(
                layout: layout,
                snapshot: snapshot,
                safeThreads: safeThreads,
                safeProjects: safeProjects,
                safeQueue: safeQueue,
                nowMs: nowMs
            )
        }

        updateFooter(layout: layout, snapshot: snapshot, safeQueue: safeQueue, nowMs: nowMs)
        updateReconnectOverlay(layout: layout, snapshot: snapshot)

        let elapsedMs = Double(DispatchTime.now().uptimeNanoseconds &- startNs) / 1_000_000.0
        lastApplyDurationMs = elapsedMs
        return metrics()
    }

    /// SpriteKit per-frame 60fps animation update: advances comets and pulse rings ONLY.
    /// Zero allocations, zero scene rebuilds, zero layout recomputations.
    public override func update(_ currentTime: TimeInterval) {
        let dt: TimeInterval
        if let prev = lastUpdateTimestamp {
            dt = max(0, min(0.1, currentTime - prev))
        } else {
            dt = 1.0 / 60.0
        }
        lastUpdateTimestamp = currentTime
        stepAnimation(deltaSeconds: dt)
    }

    /// Deterministic single-frame animation step (invoked by `update(_:)` and 60fps / 8-hour soak tests).
    @discardableResult
    public func stepAnimation(deltaSeconds: TimeInterval) -> Double {
        let startNs = DispatchTime.now().uptimeNanoseconds
        animationElapsedSec += max(0, deltaSeconds)
        animationTickCount += 1

        if !mapLayer.isHidden {
            let angularSpeed: CGFloat = 1.0 / 1.8 // radians/sec matching web wall 1800 ms cycle
            for bundle in threadNodesByID.values where bundle.animateComet && !bundle.root.isHidden {
                let angle = bundle.baseAngle + CGFloat(animationElapsedSec) * angularSpeed
                let cx = cos(angle) * bundle.ringRadius
                let cy = sin(angle) * bundle.ringRadius
                bundle.cometDot.position = CGPoint(x: cx, y: cy)
            }

            // Gently animate visible pulse rings without allocating nodes.
            for ring in pulseRingPool where !ring.isHidden {
                let nextAlpha = max(0, ring.alpha - CGFloat(deltaSeconds) * 0.25)
                if nextAlpha <= 0.02 {
                    ring.isHidden = true
                    ring.alpha = 0
                } else {
                    ring.alpha = nextAlpha
                    let s = min(2.2, ring.xScale + CGFloat(deltaSeconds) * 0.35)
                    ring.setScale(s)
                }
            }
        }

        let elapsedMs = Double(DispatchTime.now().uptimeNanoseconds &- startNs) / 1_000_000.0
        lastTickDurationMs = elapsedMs
        frameTimesMs.push(elapsedMs)
        return elapsedMs
    }

    // MARK: - Inspection & Telemetry Helpers (for verification & diagnostics)

    /// Total recursive SpriteKit node count currently attached to the scene (`<= 600` per C33).
    public var activeNodeCount: Int {
        Self.countNodes(in: self)
    }

    /// Stable sorted list of currently active project node IDs in the scene.
    public var projectNodeIDs: [String] {
        projectNodesByID.keys.sorted()
    }

    /// Stable sorted list of currently active thread node IDs in the scene.
    public var threadNodeIDs: [String] {
        threadNodesByID.keys.sorted()
    }

    /// All non-empty visible text strings currently rendered across visible `SKLabelNode`s.
    /// Used by automated acceptance tests to prove zero message text in `summary` mode and zero
    /// private thread leakage in any mode.
    public var renderedTexts: [String] {
        var texts: [String] = []
        Self.collectVisibleLabelTexts(in: self, ancestorHidden: false, out: &texts)
        return texts
    }

    public func metrics() -> WallSceneMetrics {
        var sum = 0.0
        var cnt = 0
        frameTimesMs.forEach { ms in
            sum += ms
            cnt += 1
        }
        let avg = cnt > 0 ? (sum / Double(cnt)) : lastTickDurationMs
        return WallSceneMetrics(
            activeNodeCount: activeNodeCount,
            visibleProjectCount: projectNodesByID.count,
            visibleThreadCount: threadNodesByID.count,
            rebuildCount: rebuildCount,
            differentialUpdateCount: differentialUpdateCount,
            animationTickCount: animationTickCount,
            lastApplyDurationMs: lastApplyDurationMs,
            lastTickDurationMs: lastTickDurationMs,
            averageTickDurationMs: avg,
            effectiveMode: currentSnapshot?.effectiveMode ?? .full,
            footerWindowLine: footerWindowLine,
            footerRouteLabels: footerRouteLabels
        )
    }

    // MARK: - One-Time Scene Hierarchy Allocation

    private func ensureSceneHierarchy() {
        guard !hierarchyBuilt else { return }
        hierarchyBuilt = true
        rebuildCount += 1

        headerLayer.zPosition = 10
        mapLayer.zPosition = 20
        sidePanelLayer.zPosition = 30
        ambientLayer.zPosition = 35
        footerLayer.zPosition = 40
        reconnectOverlayLayer.zPosition = 100

        addChild(headerLayer)
        addChild(mapLayer)
        addChild(sidePanelLayer)
        addChild(ambientLayer)
        addChild(footerLayer)
        addChild(reconnectOverlayLayer)

        // Header static nodes
        headerLayer.addChild(headerCard)
        configureLabel(headerTitleLabel, bold: true, hAlign: .left, vAlign: .center)
        configureLabel(headerModeLabel, bold: true, hAlign: .left, vAlign: .center)
        configureLabel(headerClockLabel, mono: true, hAlign: .right, vAlign: .center)
        headerLayer.addChild(headerTitleLabel)
        headerLayer.addChild(headerModeLabel)
        headerLayer.addChild(headerClockLabel)
        for _ in 0..<4 {
            let val = SKLabelNode()
            let cap = SKLabelNode()
            configureLabel(val, bold: true, hAlign: .left, vAlign: .center)
            configureLabel(cap, bold: false, hAlign: .left, vAlign: .center)
            headerLayer.addChild(val)
            headerLayer.addChild(cap)
            headerKPIValueLabels.append(val)
            headerKPICaptionLabels.append(cap)
        }

        // Map empty label + pulse pool
        configureLabel(mapEmptyLabel, bold: false, hAlign: .center, vAlign: .center)
        mapEmptyLabel.isHidden = true
        mapLayer.addChild(mapEmptyLabel)
        for _ in 0..<WallConstants.maxPulses {
            let ring = SKShapeNode(circleOfRadius: palette.spaceMD)
            ring.fillColor = .clear
            ring.lineWidth = 2
            ring.isHidden = true
            ring.zPosition = 9
            mapLayer.addChild(ring)
            pulseRingPool.append(ring)
        }

        // Projects side panel
        sidePanelLayer.addChild(projectsPanelCard)
        configureLabel(projectsPanelTitle, bold: true, hAlign: .left, vAlign: .top)
        sidePanelLayer.addChild(projectsPanelTitle)
        for _ in 0..<WallConstants.maxProjects {
            let name = SKLabelNode()
            let meta = SKLabelNode()
            configureLabel(name, bold: true, hAlign: .left, vAlign: .top)
            configureLabel(meta, bold: false, hAlign: .right, vAlign: .top)
            sidePanelLayer.addChild(name)
            sidePanelLayer.addChild(meta)
            projectSummaryRows.append((name, meta))
        }

        // Live / Summary panel
        sidePanelLayer.addChild(livePanelCard)
        configureLabel(livePanelTitle, bold: true, hAlign: .left, vAlign: .top)
        configureLabel(liveFeaturedTitle, bold: true, hAlign: .left, vAlign: .top)
        configureLabel(liveFeaturedMeta, bold: false, hAlign: .left, vAlign: .top)
        sidePanelLayer.addChild(livePanelTitle)
        sidePanelLayer.addChild(liveFeaturedTitle)
        sidePanelLayer.addChild(liveFeaturedMeta)
        for _ in 0..<(WallConstants.maxRecentPerThread * 2) {
            let lbl = SKLabelNode()
            configureLabel(lbl, bold: false, hAlign: .left, vAlign: .top)
            sidePanelLayer.addChild(lbl)
            liveMessageLabels.append(lbl)
        }
        liveLogBox.isHidden = true
        sidePanelLayer.addChild(liveLogBox)
        configureLabel(liveLogHeader, mono: true, hAlign: .left, vAlign: .top)
        liveLogHeader.isHidden = true
        sidePanelLayer.addChild(liveLogHeader)
        for _ in 0..<WallConstants.maxLogTailLines {
            let lbl = SKLabelNode()
            configureLabel(lbl, mono: true, hAlign: .left, vAlign: .top)
            lbl.isHidden = true
            sidePanelLayer.addChild(lbl)
            liveLogLineLabels.append(lbl)
        }

        // Ambient cards
        ambientLayer.isHidden = true
        ambientLayer.addChild(ambientSummaryCard)
        configureLabel(ambientSummaryHeader, bold: true, hAlign: .left, vAlign: .top)
        configureLabel(ambientSummaryTitle, bold: true, hAlign: .left, vAlign: .top)
        configureLabel(ambientClockLabel, mono: true, hAlign: .left, vAlign: .bottom)
        ambientLayer.addChild(ambientSummaryHeader)
        ambientLayer.addChild(ambientSummaryTitle)
        ambientLayer.addChild(ambientClockLabel)
        for _ in 0..<4 {
            let lbl = SKLabelNode()
            configureLabel(lbl, bold: true, hAlign: .left, vAlign: .top)
            ambientLayer.addChild(lbl)
            ambientMetricLabels.append(lbl)
        }
        ambientLayer.addChild(ambientScheduleCard)
        configureLabel(ambientScheduleTitle, bold: true, hAlign: .left, vAlign: .top)
        ambientLayer.addChild(ambientScheduleTitle)
        for _ in 0..<6 {
            let lbl = SKLabelNode()
            configureLabel(lbl, bold: false, hAlign: .left, vAlign: .top)
            ambientLayer.addChild(lbl)
            ambientScheduleRows.append(lbl)
        }

        // Footer nodes
        footerLayer.addChild(footerCard)
        configureLabel(footerRunningLabel, bold: true, hAlign: .left, vAlign: .center)
        configureLabel(footerNextQueuedLabel, bold: false, hAlign: .left, vAlign: .center)
        configureLabel(footerTickerLabel, bold: false, hAlign: .center, vAlign: .center)
        configureLabel(footerWindowLabel, bold: true, hAlign: .right, vAlign: .center)
        footerLayer.addChild(footerRunningLabel)
        footerLayer.addChild(footerNextQueuedLabel)
        footerLayer.addChild(footerTickerLabel)
        footerLayer.addChild(footerWindowLabel)

        // Reconnect overlay
        reconnectOverlayLayer.isHidden = true
        reconnectOverlayLayer.addChild(reconnectScrim)
        reconnectOverlayLayer.addChild(reconnectCard)
        configureLabel(reconnectTitleLabel, bold: true, hAlign: .center, vAlign: .center)
        configureLabel(reconnectSubtitleLabel, bold: false, hAlign: .center, vAlign: .center)
        reconnectOverlayLayer.addChild(reconnectTitleLabel)
        reconnectOverlayLayer.addChild(reconnectSubtitleLabel)
    }

    // MARK: - Differential Region Updaters

    private func updateHeader(layout: WallLayoutResult, snapshot: WallRenderSnapshot, nowMs: Int64) {
        let r = layout.headerRect
        let s = layout.scale
        let skRect = r.toSpriteKitRect(sceneHeight: layout.height)
        updateRoundedCard(
            headerCard,
            rect: skRect,
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfacePrimary),
            stroke: palette.skColor(palette.borderDefault),
            lineWidth: 1
        )

        let padX = max(palette.spaceSM, palette.spaceLG * s)
        let titleFontSize = max(palette.labelSize, palette.titleLargeSize * s)
        let captionFontSize = max(palette.microSize, palette.captionSize * s)

        headerTitleLabel.text = WallL10n.appName(locale: snapshot.locale)
        headerTitleLabel.fontSize = titleFontSize
        headerTitleLabel.fontColor = palette.skColor(palette.textPrimary)
        headerTitleLabel.position = WallRect.toSpriteKitPoint(
            x: r.x + padX,
            y: r.y + r.height * 0.36,
            sceneHeight: layout.height
        )

        let modeStr = WallL10n.modeLabel(snapshot.effectiveMode, locale: snapshot.locale)
        let roStr = WallL10n.copy(.readOnlyBadge, locale: snapshot.locale)
        headerModeLabel.text = "\(modeStr) · \(roStr)"
        headerModeLabel.fontSize = captionFontSize
        headerModeLabel.fontColor = snapshot.effectiveMode == .ambient
            ? palette.skColor(palette.textMuted)
            : palette.skColor(palette.brandPrimary)
        headerModeLabel.position = WallRect.toSpriteKitPoint(
            x: r.x + padX,
            y: r.y + r.height * 0.72,
            sceneHeight: layout.height
        )

        let kpis: [(String, String, GuildTokens.ColorToken)] = [
            (WallL10n.copy(.projectsRunning, locale: snapshot.locale), "\(snapshot.headerCounts.projectsRunning)", palette.brandPrimary),
            (WallL10n.copy(.agentsWorking, locale: snapshot.locale), "\(snapshot.headerCounts.agentsWorking)", palette.statusSuccess),
            (WallL10n.copy(.threadsLive, locale: snapshot.locale), "\(snapshot.headerCounts.threadsLive)", palette.statusInfo),
            (WallL10n.copy(.peopleOnline, locale: snapshot.locale), "\(snapshot.headerCounts.peopleOnline)", palette.accentAi),
        ]
        let stripX = r.x + r.width * 0.28
        let slotW = (r.width * 0.54) / CGFloat(kpis.count)
        let hideKPIs = snapshot.effectiveMode == .ambient

        for i in 0..<headerKPIValueLabels.count {
            let valLbl = headerKPIValueLabels[i]
            let capLbl = headerKPICaptionLabels[i]
            valLbl.isHidden = hideKPIs
            capLbl.isHidden = hideKPIs
            if !hideKPIs {
                let kx = stripX + CGFloat(i) * slotW
                valLbl.text = kpis[i].1
                valLbl.fontSize = titleFontSize
                valLbl.fontColor = palette.skColor(kpis[i].2)
                valLbl.position = WallRect.toSpriteKitPoint(x: kx, y: r.y + r.height * 0.35, sceneHeight: layout.height)

                capLbl.text = kpis[i].0
                capLbl.fontSize = captionFontSize
                capLbl.fontColor = palette.skColor(palette.textSecondary)
                capLbl.position = WallRect.toSpriteKitPoint(x: kx, y: r.y + r.height * 0.72, sceneHeight: layout.height)
            } else {
                valLbl.text = ""
                capLbl.text = ""
            }
        }

        headerClockLabel.text = GuildL10n.formatClockTime(
            unixMs: nowMs,
            locale: snapshot.locale,
            use24Hour: use24HourClock,
            timeZone: timeZone
        )
        headerClockLabel.fontSize = titleFontSize
        headerClockLabel.fontColor = palette.skColor(palette.textPrimary)
        headerClockLabel.position = WallRect.toSpriteKitPoint(
            x: r.maxX - padX,
            y: r.midY,
            sceneHeight: layout.height
        )
    }

    private func updateMap(layout: WallLayoutResult, snapshot: WallRenderSnapshot, nowMs: Int64) {
        let s = layout.scale
        let desiredProjectIDs = Set(layout.projects.map(\.project.projectID))

        // Return removed project bundles to pool cleanly.
        for (pid, bundle) in projectNodesByID where !desiredProjectIDs.contains(pid) {
            bundle.root.isHidden = true
            bundle.nameLabel.text = ""
            bundle.stageLabel.text = ""
            projectNodesByID.removeValue(forKey: pid)
            if projectReusePool.count < WallConstants.maxProjects {
                projectReusePool.append(bundle)
            } else {
                bundle.root.removeFromParent()
            }
        }

        // Upsert active project nodes differentially.
        for projLayout in layout.projects {
            let pid = projLayout.project.projectID
            let bundle: ProjectNodeBundle
            if let existing = projectNodesByID[pid] {
                bundle = existing
            } else if let recycled = projectReusePool.popLast() {
                bundle = recycled
                projectNodesByID[pid] = bundle
            } else {
                bundle = ProjectNodeBundle()
                mapLayer.addChild(bundle.root)
                projectNodesByID[pid] = bundle
            }
            bundle.root.isHidden = false
            bundle.root.alpha = projLayout.active ? 1.0 : 0.72

            let accent = palette.projectAccent(at: projLayout.colorIndex)
            let fill = projLayout.active ? palette.surfacePrimary : palette.surfaceSecondary
            let stroke = projLayout.active ? accent : palette.borderSubtle
            let skCardRect = projLayout.rect.toSpriteKitRect(sceneHeight: layout.height)
            if bundle.lastRect != projLayout.rect {
                updateRoundedCard(
                    bundle.card,
                    rect: skCardRect,
                    radius: palette.cardRadius * s,
                    fill: palette.skColor(fill),
                    stroke: palette.skColor(stroke),
                    lineWidth: projLayout.active ? 1.5 : 1.0
                )
                if projLayout.orbitRadius >= 14 {
                    let orbitCenter = WallRect.toSpriteKitPoint(
                        x: projLayout.orbitCenterX,
                        y: projLayout.orbitCenterY,
                        sceneHeight: layout.height
                    )
                    bundle.orbitGuide.path = CGPath(
                        ellipseIn: CGRect(
                            x: orbitCenter.x - projLayout.orbitRadius,
                            y: orbitCenter.y - projLayout.orbitRadius,
                            width: projLayout.orbitRadius * 2,
                            height: projLayout.orbitRadius * 2
                        ),
                        transform: nil
                    )
                    bundle.orbitGuide.isHidden = false
                } else {
                    bundle.orbitGuide.isHidden = true
                }
                bundle.lastRect = projLayout.rect
            } else {
                bundle.card.fillColor = palette.skColor(fill)
                bundle.card.strokeColor = palette.skColor(stroke)
            }
            bundle.orbitGuide.fillColor = .clear
            bundle.orbitGuide.strokeColor = palette.skColor(palette.borderSubtle)
            bundle.orbitGuide.lineWidth = 1

            let h = projLayout.headerRect
            let headSize = max(palette.microSize, palette.headlineSize * s)
            let capSize = max(palette.microSize, palette.captionSize * s)

            configureLabel(bundle.nameLabel, bold: true, hAlign: .left, vAlign: .top)
            bundle.nameLabel.fontSize = headSize
            bundle.nameLabel.fontColor = palette.skColor(palette.textPrimary)
            bundle.nameLabel.text = WallFormatting.truncate(
                projLayout.project.name.isEmpty ? projLayout.project.projectID : projLayout.project.name,
                maxChars: 24
            )
            bundle.nameLabel.position = WallRect.toSpriteKitPoint(x: h.x, y: h.y, sceneHeight: layout.height)

            configureLabel(bundle.stageLabel, bold: true, hAlign: .right, vAlign: .top)
            bundle.stageLabel.fontSize = capSize
            bundle.stageLabel.fontColor = palette.skColor(accent)
            let stageText = projLayout.project.stage.isEmpty ? "dev" : projLayout.project.stage
            bundle.stageLabel.text = "\(stageText) · \(projLayout.project.runningTurns)/\(projLayout.project.openThreads)"
            bundle.stageLabel.position = WallRect.toSpriteKitPoint(x: h.maxX, y: h.y, sceneHeight: layout.height)

            // 6-part stage bar
            let barY = h.y + headSize + max(palette.spaceXS, palette.spaceSM * s)
            let barH = max(palette.spaceXS, palette.spaceXS * s)
            let segGap = max(2, palette.spaceXS * s)
            let segW = max(6, (h.width - segGap * 5) / 6)
            for idx in 0..<6 {
                let seg = bundle.stageSegments[idx]
                let segRect = WallRect(
                    x: h.x + CGFloat(idx) * (segW + segGap),
                    y: barY,
                    width: segW,
                    height: barH
                ).toSpriteKitRect(sceneHeight: layout.height)
                seg.path = CGPath(rect: segRect, transform: nil)
                seg.fillColor = idx <= projLayout.stageIndex
                    ? palette.skColor(accent)
                    : palette.skColor(palette.borderSubtle)
            }
        }

        mapEmptyLabel.isHidden = !layout.projects.isEmpty
        if layout.projects.isEmpty {
            mapEmptyLabel.text = WallL10n.copy(.noProjects, locale: snapshot.locale)
            mapEmptyLabel.fontSize = max(palette.captionSize, palette.headlineSize * s)
            mapEmptyLabel.fontColor = palette.skColor(palette.textMuted)
            mapEmptyLabel.position = WallRect.toSpriteKitPoint(
                x: layout.mapRect.midX,
                y: layout.mapRect.midY,
                sceneHeight: layout.height
            )
        } else {
            mapEmptyLabel.text = ""
        }

        // Differential thread node update backed by fixed pool (<= 64).
        let desiredThreadIDs = Set(layout.threads.map(\.thread.threadID))
        for (tid, bundle) in threadNodesByID where !desiredThreadIDs.contains(tid) {
            bundle.root.isHidden = true
            bundle.primaryLabel.text = ""
            bundle.secondaryLabel.text = ""
            bundle.animateComet = false
            threadNodesByID.removeValue(forKey: tid)
            if threadReusePool.count < WallConstants.maxPooledThreadNodes {
                threadReusePool.append(bundle)
            } else {
                bundle.root.removeFromParent()
            }
        }

        var cometBudget = WallConstants.maxPooledCometNodes
        let capSize = max(palette.microSize, palette.captionSize * s)

        for tLayout in layout.threads {
            let tid = tLayout.thread.threadID
            let bundle: ThreadNodeBundle
            if let existing = threadNodesByID[tid] {
                bundle = existing
            } else if let recycled = threadReusePool.popLast() {
                bundle = recycled
                threadNodesByID[tid] = bundle
            } else {
                bundle = ThreadNodeBundle()
                mapLayer.addChild(bundle.root)
                threadNodesByID[tid] = bundle
            }

            bundle.root.isHidden = false
            bundle.root.position = WallRect.toSpriteKitPoint(x: tLayout.x, y: tLayout.y, sceneHeight: layout.height)

            let accent = palette.projectAccent(at: tLayout.colorIndex)
            let ringR = tLayout.radius + max(3, palette.spaceXS * s)
            bundle.ringRadius = ringR
            bundle.baseAngle = tLayout.orbitAngleRad

            if bundle.lastRadius != tLayout.radius || bundle.lastRedLine != tLayout.redLine {
                bundle.stepRing.path = CGPath(
                    ellipseIn: CGRect(x: -ringR, y: -ringR, width: ringR * 2, height: ringR * 2),
                    transform: nil
                )
                let haloR = tLayout.radius + max(4, palette.spaceSM * s)
                bundle.waitingHalo.path = CGPath(
                    ellipseIn: CGRect(x: -haloR, y: -haloR, width: haloR * 2, height: haloR * 2),
                    transform: nil
                )
                if tLayout.redLine {
                    bundle.coreGlyph.path = Self.hexagonPath(radius: tLayout.radius)
                } else {
                    bundle.coreGlyph.path = CGPath(
                        ellipseIn: CGRect(x: -tLayout.radius, y: -tLayout.radius, width: tLayout.radius * 2, height: tLayout.radius * 2),
                        transform: nil
                    )
                }
                let cometR = max(2, palette.spaceXS * 0.75 * s)
                bundle.cometDot.path = CGPath(
                    ellipseIn: CGRect(x: -cometR, y: -cometR, width: cometR * 2, height: cometR * 2),
                    transform: nil
                )
                bundle.lastRadius = tLayout.radius
                bundle.lastRedLine = tLayout.redLine
            }

            bundle.stepRing.fillColor = .clear
            bundle.stepRing.strokeColor = palette.skColor(palette.borderDefault)
            bundle.stepRing.lineWidth = 1

            bundle.waitingHalo.isHidden = !tLayout.waiting || tLayout.redLine
            bundle.waitingHalo.fillColor = .clear
            bundle.waitingHalo.strokeColor = palette.skColor(palette.statusWaiting)
            bundle.waitingHalo.lineWidth = max(1.5, 2 * s)

            if tLayout.redLine {
                bundle.coreGlyph.fillColor = palette.skColor(palette.statusCriticalTint)
                bundle.coreGlyph.strokeColor = palette.skColor(palette.statusCritical)
                bundle.coreGlyph.lineWidth = 2
            } else {
                bundle.coreGlyph.fillColor = tLayout.waiting
                    ? palette.skColor(palette.statusWaiting)
                    : palette.skColor(accent)
                bundle.coreGlyph.strokeColor = .clear
                bundle.coreGlyph.lineWidth = 0
            }

            let canAnimateComet = tLayout.thread.isRunning && !tLayout.waiting && !tLayout.redLine && cometBudget > 0
            bundle.animateComet = canAnimateComet
            bundle.cometDot.isHidden = !canAnimateComet
            if canAnimateComet {
                cometBudget -= 1
                bundle.cometDot.fillColor = palette.skColor(palette.brandPrimary)
                bundle.cometDot.strokeColor = .clear
                let angle = bundle.baseAngle + CGFloat(animationElapsedSec) / 1.8
                bundle.cometDot.position = CGPoint(x: cos(angle) * ringR, y: sin(angle) * ringR)
            }

            configureLabel(bundle.primaryLabel, bold: false, hAlign: .center, vAlign: .top)
            configureLabel(bundle.secondaryLabel, bold: false, hAlign: .center, vAlign: .top)
            bundle.primaryLabel.fontSize = capSize
            bundle.secondaryLabel.fontSize = capSize
            let labelOffsetY = -(ringR + max(2, palette.spaceXS * s))

            if snapshot.effectiveMode == .full && !tLayout.thread.title.isEmpty {
                bundle.primaryLabel.isHidden = false
                bundle.primaryLabel.fontColor = palette.skColor(palette.textPrimary)
                bundle.primaryLabel.text = WallFormatting.truncate(tLayout.thread.title, maxChars: 22)
                bundle.primaryLabel.position = CGPoint(x: 0, y: labelOffsetY)

                let stepBase = "Step \(tLayout.stepIndex)/\(tLayout.stepTotal)"
                let stepStr: String
                if let lbl = tLayout.thread.stepLabel, !lbl.isEmpty {
                    stepStr = "\(stepBase) · \(WallFormatting.truncate(lbl, maxChars: 18))"
                } else {
                    stepStr = stepBase
                }
                bundle.secondaryLabel.isHidden = false
                bundle.secondaryLabel.fontColor = palette.skColor(palette.textSecondary)
                bundle.secondaryLabel.text = stepStr
                bundle.secondaryLabel.position = CGPoint(x: 0, y: labelOffsetY - capSize - 2)
            } else {
                // Summary mode: strictly step & status labels ONLY — ZERO thread title, ZERO text!
                let statusStr: String
                if tLayout.redLine {
                    statusStr = WallL10n.copy(.statusRedLine, locale: snapshot.locale)
                } else if tLayout.waiting {
                    statusStr = WallL10n.copy(.statusWaiting, locale: snapshot.locale)
                } else if tLayout.thread.isRunning {
                    statusStr = WallL10n.copy(.statusRunning, locale: snapshot.locale)
                } else {
                    statusStr = WallL10n.copy(.statusIdle, locale: snapshot.locale)
                }
                bundle.primaryLabel.isHidden = false
                bundle.primaryLabel.fontColor = palette.skColor(palette.textSecondary)
                bundle.primaryLabel.text = "Step \(tLayout.stepIndex)/\(tLayout.stepTotal) · \(statusStr)"
                bundle.primaryLabel.position = CGPoint(x: 0, y: labelOffsetY)
                bundle.secondaryLabel.text = ""
                bundle.secondaryLabel.isHidden = true
            }
        }

        // Bind recent pulses into fixed reusable pulse pool.
        let threadPositions = Dictionary(
            uniqueKeysWithValues: layout.threads.map { ($0.thread.threadID, $0) }
        )
        var usedPulses = 0
        for pulse in snapshot.pulses where usedPulses < pulseRingPool.count {
            let ageMs = nowMs - pulse.atMs
            guard ageMs >= 0 && ageMs <= 4_000, let target = threadPositions[pulse.threadID] else { continue }
            let ring = pulseRingPool[usedPulses]
            usedPulses += 1
            let progress = CGFloat(ageMs) / 4_000.0
            ring.isHidden = false
            ring.position = WallRect.toSpriteKitPoint(x: target.x, y: target.y, sceneHeight: layout.height)
            ring.setScale(1.0 + progress * 1.4)
            ring.alpha = max(0.08, 1.0 - progress)
            ring.strokeColor = palette.skColor(pulseColorToken(pulse.kind))
        }
        for i in usedPulses..<pulseRingPool.count {
            pulseRingPool[i].isHidden = true
            pulseRingPool[i].alpha = 0
        }
    }

    private func updateProjectsPanel(layout: WallLayoutResult, snapshot: WallRenderSnapshot) {
        let r = layout.projectsPanelRect
        let s = layout.scale
        let pad = max(palette.spaceSM, palette.spaceMD * s)

        updateRoundedCard(
            projectsPanelCard,
            rect: r.toSpriteKitRect(sceneHeight: layout.height),
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfacePrimary),
            stroke: palette.skColor(palette.borderDefault),
            lineWidth: 1
        )

        let headSize = max(palette.captionSize, palette.headlineSize * s)
        let bodySize = max(palette.microSize, palette.bodySize * s)
        let capSize = max(palette.microSize, palette.captionSize * s)

        projectsPanelTitle.text = "\(WallL10n.copy(.projectsPanelTitle, locale: snapshot.locale)) (\(layout.projects.count))"
        projectsPanelTitle.fontSize = headSize
        projectsPanelTitle.fontColor = palette.skColor(palette.textPrimary)
        projectsPanelTitle.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: r.y + pad, sceneHeight: layout.height)

        let listTop = r.y + pad + headSize + max(palette.spaceSM, palette.spaceMD * 0.75 * s)
        let availH = max(24, r.maxY - pad - listTop)
        let count = min(layout.projects.count, projectSummaryRows.count)
        let rowH = count > 0 ? max(22, floor(availH / CGFloat(count))) : 24

        for i in 0..<projectSummaryRows.count {
            let row = projectSummaryRows[i]
            if i < count {
                let proj = layout.projects[i]
                let y = listTop + CGFloat(i) * rowH
                row.name.isHidden = false
                row.meta.isHidden = false
                row.name.fontSize = bodySize
                row.name.fontColor = palette.skColor(palette.textPrimary)
                row.name.text = WallFormatting.truncate(
                    proj.project.name.isEmpty ? proj.project.projectID : proj.project.name,
                    maxChars: 24
                )
                row.name.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: y, sceneHeight: layout.height)

                row.meta.fontSize = capSize
                row.meta.fontColor = palette.skColor(palette.textSecondary)
                let st = proj.project.stage.isEmpty ? "dev" : proj.project.stage
                row.meta.text = "\(st) · \(proj.project.runningTurns)/\(proj.project.openThreads)"
                row.meta.position = WallRect.toSpriteKitPoint(x: r.maxX - pad, y: y, sceneHeight: layout.height)
            } else {
                row.name.isHidden = true
                row.name.text = ""
                row.meta.isHidden = true
                row.meta.text = ""
            }
        }
    }

    private func updateLiveOrSummaryPanel(
        layout: WallLayoutResult,
        snapshot: WallRenderSnapshot,
        safeThreads: [WallThreadRenderItem],
        safeProjects: [WallProjectState],
        safeQueue: WallQueueRenderInput?,
        nowMs: Int64
    ) {
        let r = layout.livePanelRect
        let s = layout.scale
        let pad = max(palette.spaceSM, palette.spaceMD * s)
        let isFull = snapshot.effectiveMode == .full

        updateRoundedCard(
            livePanelCard,
            rect: r.toSpriteKitRect(sceneHeight: layout.height),
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfacePrimary),
            stroke: palette.skColor(isFull ? palette.brandBorder : palette.borderDefault),
            lineWidth: isFull ? 1.5 : 1.0
        )

        let headSize = max(palette.captionSize, palette.headlineSize * s)
        let bodySize = max(palette.microSize, palette.bodySize * s)
        let capSize = max(palette.microSize, palette.captionSize * s)
        let monoSize = max(palette.microSize, palette.monoSmallSize * s)

        livePanelTitle.fontSize = headSize
        livePanelTitle.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: r.y + pad, sceneHeight: layout.height)

        var cursorY = r.y + pad + headSize + max(palette.spaceSM, palette.spaceMD * 0.65 * s)

        if !isFull {
            // Summary mode: strictly counts & stages only — ZERO thread titles, ZERO message text, ZERO log tail!
            livePanelTitle.text = WallL10n.copy(.summaryPanelTitle, locale: snapshot.locale)
            livePanelTitle.fontColor = palette.skColor(palette.textPrimary)

            liveFeaturedTitle.text = ""
            liveFeaturedTitle.isHidden = true
            liveFeaturedMeta.text = ""
            liveFeaturedMeta.isHidden = true
            liveLogBox.isHidden = true
            liveLogHeader.text = ""
            liveLogHeader.isHidden = true
            for lbl in liveLogLineLabels {
                lbl.text = ""
                lbl.isHidden = true
            }

            let waitingCount = safeThreads.filter { $0.isWaiting || $0.isRedLine }.count
            let summaryLines: [(String, GuildTokens.ColorToken)] = [
                ("\(safeThreads.count)  \(WallL10n.copy(.summaryActiveThreads, locale: snapshot.locale))", palette.statusInfo),
                ("\(waitingCount)  \(WallL10n.copy(.summaryWaitingThreads, locale: snapshot.locale))", palette.statusWaiting),
                ("\(safeQueue?.base.length ?? 0)  \(WallL10n.copy(.summaryRunningJobs, locale: snapshot.locale))", palette.brandPrimary),
                (WallL10n.copy(.summaryNoTextNotice, locale: snapshot.locale), palette.textMuted),
            ]
            for i in 0..<liveMessageLabels.count {
                let lbl = liveMessageLabels[i]
                if i < summaryLines.count {
                    lbl.isHidden = false
                    lbl.fontSize = i == 3 ? capSize : bodySize
                    lbl.fontColor = palette.skColor(summaryLines[i].1)
                    lbl.text = summaryLines[i].0
                    lbl.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: cursorY, sceneHeight: layout.height)
                    cursorY += bodySize + max(palette.spaceSM, palette.spaceMD * s)
                } else {
                    lbl.text = ""
                    lbl.isHidden = true
                }
            }
            return
        }

        // Full mode: rotating LiveThreadsPanel showing shared thread title, recent 3 messages/code, and build log tail.
        livePanelTitle.text = WallL10n.copy(.liveThreadsTitle, locale: snapshot.locale)
        livePanelTitle.fontColor = palette.skColor(palette.brandPrimary)

        let ordered = WallLayoutEngine.selectLivePanelThreadOrder(safeThreads)
        if ordered.isEmpty {
            liveFeaturedTitle.isHidden = false
            liveFeaturedTitle.fontSize = bodySize
            liveFeaturedTitle.fontColor = palette.skColor(palette.textMuted)
            liveFeaturedTitle.text = WallL10n.copy(.noActiveThreads, locale: snapshot.locale)
            liveFeaturedTitle.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: cursorY, sceneHeight: layout.height)

            liveFeaturedMeta.text = ""
            liveFeaturedMeta.isHidden = true
            for lbl in liveMessageLabels {
                lbl.text = ""
                lbl.isHidden = true
            }
        } else {
            let rotateStepMs = Int64(WallConstants.livePanelRotateSeconds * 1000)
            let rotIdx: Int
            if let override = spotlightIndexOverride {
                rotIdx = abs(override) % ordered.count
            } else {
                rotIdx = Int((max(0, nowMs) / max(1, rotateStepMs)) % Int64(ordered.count))
            }
            let featured = ordered[rotIdx]
            let projName = safeProjects.first(where: { $0.projectID == featured.projectID })?.name ?? featured.projectID

            liveFeaturedTitle.isHidden = false
            liveFeaturedTitle.fontSize = bodySize
            liveFeaturedTitle.fontColor = palette.skColor(palette.textPrimary)
            liveFeaturedTitle.text = WallFormatting.truncate(
                featured.title.isEmpty ? featured.threadID : featured.title,
                maxChars: 44
            )
            liveFeaturedTitle.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: cursorY, sceneHeight: layout.height)
            cursorY += bodySize + max(palette.spaceXS, palette.spaceSM * s)

            liveFeaturedMeta.isHidden = false
            liveFeaturedMeta.fontSize = capSize
            liveFeaturedMeta.fontColor = palette.skColor(palette.textSecondary)
            liveFeaturedMeta.text = "\(projName) · \(featured.status) · \(rotIdx + 1)/\(ordered.count)"
            liveFeaturedMeta.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: cursorY, sceneHeight: layout.height)
            cursorY += capSize + max(palette.spaceSM, palette.spaceMD * 0.65 * s)

            let recent = Array(featured.recent.suffix(WallConstants.maxRecentPerThread))
            var labelIdx = 0
            for line in recent where labelIdx + 1 < liveMessageLabels.count {
                let senderLbl = liveMessageLabels[labelIdx]
                let bodyLbl = liveMessageLabels[labelIdx + 1]
                labelIdx += 2

                let ts = line.at > 0
                    ? GuildL10n.formatClockTime(unixMs: line.at, locale: snapshot.locale, use24Hour: use24HourClock, timeZone: timeZone)
                    : ""
                senderLbl.isHidden = false
                senderLbl.fontSize = capSize
                senderLbl.fontColor = palette.skColor(line.isAgent ? palette.accentAi : palette.statusInfo)
                senderLbl.text = ts.isEmpty ? line.senderName : "\(line.senderName) · \(ts)"
                senderLbl.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: cursorY, sceneHeight: layout.height)
                cursorY += capSize + max(2, palette.spaceXS * s)

                let isCode = WallFormatting.isCodeLine(line)
                bodyLbl.isHidden = false
                bodyLbl.fontName = isCode ? palette.monoFontName : palette.sansFontName
                bodyLbl.fontSize = isCode ? monoSize : bodySize
                bodyLbl.fontColor = palette.skColor(isCode ? palette.terminalAccent : palette.textPrimary)
                let formatted = isCode
                    ? WallFormatting.extractCodeLines(line.text).prefix(2).joined(separator: "  ")
                    : line.text
                bodyLbl.text = WallFormatting.truncate(formatted, maxChars: WallConstants.maxRecentChars)
                bodyLbl.position = WallRect.toSpriteKitPoint(x: r.x + pad, y: cursorY, sceneHeight: layout.height)
                cursorY += bodySize + max(palette.spaceSM, palette.spaceMD * 0.65 * s)
            }
            for i in labelIdx..<liveMessageLabels.count {
                liveMessageLabels[i].text = ""
                liveMessageLabels[i].isHidden = true
            }
        }

        // Running build log tail box in Full mode.
        let logTail = Array((safeQueue?.base.logTail ?? []).suffix(WallConstants.maxLogTailLines))
        if logTail.isEmpty {
            liveLogBox.isHidden = true
            liveLogHeader.text = ""
            liveLogHeader.isHidden = true
            for lbl in liveLogLineLabels {
                lbl.text = ""
                lbl.isHidden = true
            }
        } else {
            let logH = min(r.height * 0.36, max(84, 148 * s))
            let logRect = WallRect(
                x: r.x + pad,
                y: r.maxY - pad - logH,
                width: r.width - pad * 2,
                height: logH
            )
            liveLogBox.isHidden = false
            updateRoundedCard(
                liveLogBox,
                rect: logRect.toSpriteKitRect(sceneHeight: layout.height),
                radius: palette.tagRadius * s,
                fill: palette.skColor(palette.terminalBackground),
                stroke: palette.skColor(palette.terminalBorder),
                lineWidth: 1
            )
            let innerPad = max(palette.spaceXS, palette.spaceSM * s)
            let headerTitle = WallL10n.copy(.buildLogTailTitle, locale: snapshot.locale)
            let runTitle = safeQueue?.base.runningTitle ?? ""
            liveLogHeader.isHidden = false
            liveLogHeader.fontSize = capSize
            liveLogHeader.fontColor = palette.skColor(palette.terminalAccent)
            liveLogHeader.text = runTitle.isEmpty
                ? headerTitle
                : "\(headerTitle) · \(WallFormatting.truncate(runTitle, maxChars: 28))"
            liveLogHeader.position = WallRect.toSpriteKitPoint(
                x: logRect.x + innerPad,
                y: logRect.y + innerPad,
                sceneHeight: layout.height
            )

            let lineStep = monoSize + max(2, palette.spaceXS * 0.75 * s)
            let textTop = logRect.y + innerPad + capSize + max(palette.spaceXS, palette.spaceSM * 0.6 * s)
            let maxFit = max(1, Int(floor((logRect.maxY - innerPad - textTop) / max(1, lineStep))))
            let shown = Array(logTail.suffix(min(maxFit, liveLogLineLabels.count)))
            for i in 0..<liveLogLineLabels.count {
                let lbl = liveLogLineLabels[i]
                if i < shown.count {
                    lbl.isHidden = false
                    lbl.fontSize = monoSize
                    lbl.fontColor = palette.skColor(palette.terminalText)
                    lbl.text = WallFormatting.truncate(shown[i], maxChars: 68)
                    lbl.position = WallRect.toSpriteKitPoint(
                        x: logRect.x + innerPad,
                        y: textTop + CGFloat(i) * lineStep,
                        sceneHeight: layout.height
                    )
                } else {
                    lbl.text = ""
                    lbl.isHidden = true
                }
            }
        }
    }

    private func updateAmbient(layout: WallLayoutResult, snapshot: WallRenderSnapshot, nowMs: Int64) {
        let s = layout.scale
        let pad = max(palette.spaceMD, palette.spaceXL * s)
        let titleSize = max(palette.headlineSize, palette.titleLargeSize * s)
        let bodySize = max(palette.captionSize, palette.bodySize * s)
        let capSize = max(palette.microSize, palette.captionSize * s)

        let left = layout.ambientSummaryRect
        updateRoundedCard(
            ambientSummaryCard,
            rect: left.toSpriteKitRect(sceneHeight: layout.height),
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfaceSecondary),
            stroke: palette.skColor(palette.borderSubtle),
            lineWidth: 1
        )
        let amb = snapshot.ambientData
        ambientSummaryHeader.text = "\(WallL10n.copy(.ambientTitle, locale: snapshot.locale)) · \(amb.daySummary.date)"
        ambientSummaryHeader.fontSize = capSize
        ambientSummaryHeader.fontColor = palette.skColor(palette.textSecondary)
        ambientSummaryHeader.position = WallRect.toSpriteKitPoint(x: left.x + pad, y: left.y + pad, sceneHeight: layout.height)

        ambientSummaryTitle.text = WallL10n.copy(.ambientDaySummaryTitle, locale: snapshot.locale)
        ambientSummaryTitle.fontSize = titleSize
        ambientSummaryTitle.fontColor = palette.skColor(palette.textPrimary)
        ambientSummaryTitle.position = WallRect.toSpriteKitPoint(
            x: left.x + pad,
            y: left.y + pad + capSize + palette.spaceSM * s,
            sceneHeight: layout.height
        )

        let metricsData: [(String, Int, GuildTokens.ColorToken)] = [
            (WallL10n.copy(.ambientActiveProjects, locale: snapshot.locale), amb.daySummary.activeProjects, palette.brandPrimary),
            (WallL10n.copy(.ambientSharedThreads, locale: snapshot.locale), amb.daySummary.sharedThreadsLive, palette.statusInfo),
            (WallL10n.copy(.ambientRunningTurns, locale: snapshot.locale), amb.daySummary.runningTurns, palette.statusSuccess),
            (WallL10n.copy(.ambientQueuedBuilds, locale: snapshot.locale), amb.daySummary.buildsQueued, palette.accentAi),
        ]
        var my = left.y + pad + capSize + titleSize + palette.spaceXL * s
        for i in 0..<ambientMetricLabels.count {
            let lbl = ambientMetricLabels[i]
            lbl.text = "\(metricsData[i].1)  \(metricsData[i].0)"
            lbl.fontSize = titleSize
            lbl.fontColor = palette.skColor(metricsData[i].2)
            lbl.position = WallRect.toSpriteKitPoint(x: left.x + pad, y: my, sceneHeight: layout.height)
            my += titleSize + palette.spaceLG * s
        }

        ambientClockLabel.text = GuildL10n.formatClockTime(
            unixMs: nowMs,
            locale: snapshot.locale,
            use24Hour: use24HourClock,
            timeZone: timeZone
        )
        ambientClockLabel.fontSize = titleSize
        ambientClockLabel.fontColor = palette.skColor(palette.textMuted)
        ambientClockLabel.position = WallRect.toSpriteKitPoint(
            x: left.x + pad,
            y: left.maxY - pad,
            sceneHeight: layout.height
        )

        let right = layout.ambientScheduleRect
        updateRoundedCard(
            ambientScheduleCard,
            rect: right.toSpriteKitRect(sceneHeight: layout.height),
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfaceSecondary),
            stroke: palette.skColor(palette.borderSubtle),
            lineWidth: 1
        )
        ambientScheduleTitle.text = WallL10n.copy(.ambientTomorrowTitle, locale: snapshot.locale)
        ambientScheduleTitle.fontSize = titleSize
        ambientScheduleTitle.fontColor = palette.skColor(palette.textPrimary)
        ambientScheduleTitle.position = WallRect.toSpriteKitPoint(x: right.x + pad, y: right.y + pad, sceneHeight: layout.height)

        var sy = right.y + pad + titleSize + palette.spaceLG * s
        let items = amb.tomorrowSchedule
        if items.isEmpty {
            ambientScheduleRows[0].isHidden = false
            ambientScheduleRows[0].text = WallL10n.copy(.ambientNoSchedule, locale: snapshot.locale)
            ambientScheduleRows[0].fontSize = bodySize
            ambientScheduleRows[0].fontColor = palette.skColor(palette.textMuted)
            ambientScheduleRows[0].position = WallRect.toSpriteKitPoint(x: right.x + pad, y: sy, sceneHeight: layout.height)
            for i in 1..<ambientScheduleRows.count {
                ambientScheduleRows[i].text = ""
                ambientScheduleRows[i].isHidden = true
            }
        } else {
            for i in 0..<ambientScheduleRows.count {
                let lbl = ambientScheduleRows[i]
                if i < items.count {
                    lbl.isHidden = false
                    lbl.text = "\(items[i].scheduledAt)  \(WallFormatting.truncate(items[i].label, maxChars: 52))"
                    lbl.fontSize = bodySize
                    lbl.fontColor = palette.skColor(palette.textPrimary)
                    lbl.position = WallRect.toSpriteKitPoint(x: right.x + pad, y: sy, sceneHeight: layout.height)
                    sy += bodySize + palette.spaceMD * s
                } else {
                    lbl.text = ""
                    lbl.isHidden = true
                }
            }
        }
    }

    private func updateFooter(
        layout: WallLayoutResult,
        snapshot: WallRenderSnapshot,
        safeQueue: WallQueueRenderInput?,
        nowMs: Int64
    ) {
        let r = layout.footerRect
        let s = layout.scale
        let padX = max(palette.spaceSM, palette.spaceLG * s)
        let bodySize = max(palette.microSize, palette.bodySize * s)
        let capSize = max(palette.microSize, palette.captionSize * s)

        updateRoundedCard(
            footerCard,
            rect: r.toSpriteKitRect(sceneHeight: layout.height),
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfacePrimary),
            stroke: palette.skColor(palette.borderDefault),
            lineWidth: 1
        )

        var collectedRoutes: [String] = []
        if let q = safeQueue, (!q.base.runningJobID.isEmpty || q.base.length > 0) {
            let routeLabel = WallFormatting.formatRouteLabel(q.base.runningRouteLabel, locale: snapshot.locale)
            collectedRoutes.append(routeLabel)
            let runningDesc: String
            if snapshot.effectiveMode == .full && !q.base.runningTitle.isEmpty {
                runningDesc = "\(WallFormatting.truncate(q.base.runningTitle, maxChars: 34)) [\(routeLabel)]"
            } else if !q.base.runningJobID.isEmpty {
                runningDesc = "\(q.base.runningJobID) [\(routeLabel)]"
            } else {
                runningDesc = "\(WallL10n.copy(.buildQueueTitle, locale: snapshot.locale)) (\(q.base.length))"
            }
            footerRunningLabel.text = "\(WallL10n.copy(.buildQueueTitle, locale: snapshot.locale)): \(runningDesc)"
            footerRunningLabel.fontSize = bodySize
            footerRunningLabel.fontColor = palette.skColor(palette.textPrimary)
            footerRunningLabel.position = WallRect.toSpriteKitPoint(
                x: r.x + padX,
                y: r.y + r.height * 0.34,
                sceneHeight: layout.height
            )

            var parts: [String] = []
            for (idx, nj) in q.nextQueued.prefix(WallConstants.maxNextQueued).enumerated() {
                let njRoute = WallFormatting.formatRouteLabel(nj.routeLabel, locale: snapshot.locale)
                collectedRoutes.append(njRoute)
                let njName = (snapshot.effectiveMode == .full && !nj.title.isEmpty)
                    ? WallFormatting.truncate(nj.title, maxChars: 20)
                    : (nj.kind.isEmpty ? nj.jobID : nj.kind)
                let pos = nj.position > 0 ? nj.position : idx + 1
                parts.append("#\(pos) \(njName) (\(njRoute))")
            }
            let baseWaiting = q.waitingCount ?? max(0, Int(q.base.length) - (q.base.runningJobID.isEmpty ? 0 : 1))
            let remaining = max(0, baseWaiting - min(q.nextQueued.count, WallConstants.maxNextQueued))
            if remaining > 0 {
                parts.append("+\(remaining) \(WallL10n.copy(.moreWaitingSuffix, locale: snapshot.locale))")
            }
            if parts.isEmpty {
                footerNextQueuedLabel.text = ""
                footerNextQueuedLabel.isHidden = true
            } else {
                footerNextQueuedLabel.isHidden = false
                footerNextQueuedLabel.text = "\(WallL10n.copy(.nextUpLabel, locale: snapshot.locale)): \(parts.joined(separator: " · "))"
                footerNextQueuedLabel.fontSize = capSize
                footerNextQueuedLabel.fontColor = palette.skColor(palette.textSecondary)
                footerNextQueuedLabel.position = WallRect.toSpriteKitPoint(
                    x: r.x + padX,
                    y: r.y + r.height * 0.72,
                    sceneHeight: layout.height
                )
            }
        } else {
            footerRunningLabel.text = WallL10n.copy(.buildQueueIdle, locale: snapshot.locale)
            footerRunningLabel.fontSize = bodySize
            footerRunningLabel.fontColor = palette.skColor(palette.textSecondary)
            footerRunningLabel.position = WallRect.toSpriteKitPoint(
                x: r.x + padX,
                y: r.midY,
                sceneHeight: layout.height
            )
            footerNextQueuedLabel.text = ""
            footerNextQueuedLabel.isHidden = true
        }
        self.footerRouteLabels = collectedRoutes

        // Center ticker / alert line (bounded, sanitized; only alert items outside full mode).
        if let latestTicker = snapshot.tickerItems.last {
            footerTickerLabel.isHidden = false
            footerTickerLabel.text = WallFormatting.truncate(latestTicker.text, maxChars: 56)
            footerTickerLabel.fontSize = capSize
            footerTickerLabel.fontColor = palette.skColor(latestTicker.isAlert ? palette.statusWarning : palette.textMuted)
            footerTickerLabel.position = WallRect.toSpriteKitPoint(
                x: r.midX,
                y: r.y + r.height * 0.72,
                sceneHeight: layout.height
            )
        } else {
            footerTickerLabel.text = ""
            footerTickerLabel.isHidden = true
        }

        // Right: dynamic configured window line ({start}/{end}/{countdown} — ZERO hardcoded times).
        let winLine = WallFormatting.formatWindowLine(
            queue: safeQueue,
            locale: snapshot.locale,
            nowMs: nowMs,
            use24Hour: use24HourClock,
            timeZone: timeZone
        )
        self.footerWindowLine = winLine
        footerWindowLabel.isHidden = winLine.isEmpty
        footerWindowLabel.text = winLine
        footerWindowLabel.fontSize = bodySize
        footerWindowLabel.fontColor = palette.skColor(
            (safeQueue?.base.heavyWindowActive ?? false) ? palette.statusWarning : palette.textSecondary
        )
        footerWindowLabel.position = WallRect.toSpriteKitPoint(
            x: r.maxX - padX,
            y: r.midY,
            sceneHeight: layout.height
        )
    }

    private func updateReconnectOverlay(layout: WallLayoutResult, snapshot: WallRenderSnapshot) {
        let show = snapshot.connectionPhase == .reconnecting
        reconnectOverlayLayer.isHidden = !show
        if !show {
            reconnectTitleLabel.text = ""
            reconnectSubtitleLabel.text = ""
            return
        }
        let s = layout.scale
        reconnectScrim.path = CGPath(rect: CGRect(x: 0, y: 0, width: layout.width, height: layout.height), transform: nil)
        reconnectScrim.fillColor = palette.skColor(palette.surfaceScrim)
        reconnectScrim.strokeColor = .clear

        let cardW = min(layout.width - 40, (460 * max(0.8, s)).rounded())
        let cardH = (112 * max(0.8, s)).rounded()
        let cardRect = WallRect(
            x: ((layout.width - cardW) / 2).rounded(),
            y: ((layout.height - cardH) / 2).rounded(),
            width: cardW,
            height: cardH
        )
        updateRoundedCard(
            reconnectCard,
            rect: cardRect.toSpriteKitRect(sceneHeight: layout.height),
            radius: palette.cardRadius * s,
            fill: palette.skColor(palette.surfaceElevated),
            stroke: palette.skColor(palette.statusWarning),
            lineWidth: 2
        )

        reconnectTitleLabel.text = WallL10n.copy(.reconnectingOverlay, locale: snapshot.locale)
        reconnectTitleLabel.fontSize = max(palette.headlineSize, palette.titleLargeSize * s)
        reconnectTitleLabel.fontColor = palette.skColor(palette.textPrimary)
        reconnectTitleLabel.position = WallRect.toSpriteKitPoint(
            x: layout.width / 2,
            y: cardRect.y + cardH * 0.38,
            sceneHeight: layout.height
        )

        reconnectSubtitleLabel.text = WallL10n.copy(.reconnectingSubtext, locale: snapshot.locale)
        reconnectSubtitleLabel.fontSize = max(palette.microSize, palette.bodySize * s)
        reconnectSubtitleLabel.fontColor = palette.skColor(palette.textSecondary)
        reconnectSubtitleLabel.position = WallRect.toSpriteKitPoint(
            x: layout.width / 2,
            y: cardRect.y + cardH * 0.72,
            sceneHeight: layout.height
        )
    }

    private func clearMapAndLivePanelTextForNonFullMode() {
        for bundle in threadNodesByID.values {
            bundle.primaryLabel.text = ""
            bundle.secondaryLabel.text = ""
        }
        liveFeaturedTitle.text = ""
        liveFeaturedMeta.text = ""
        for lbl in liveMessageLabels { lbl.text = "" }
        liveLogHeader.text = ""
        for lbl in liveLogLineLabels { lbl.text = "" }
    }

    private func clearAmbientLabels() {
        ambientSummaryHeader.text = ""
        ambientSummaryTitle.text = ""
        ambientClockLabel.text = ""
        for lbl in ambientMetricLabels { lbl.text = "" }
        ambientScheduleTitle.text = ""
        for lbl in ambientScheduleRows { lbl.text = "" }
    }

    // MARK: - Low-level SpriteKit Helpers

    private func configureLabel(
        _ label: SKLabelNode,
        bold: Bool = false,
        mono: Bool = false,
        hAlign: SKLabelHorizontalAlignmentMode,
        vAlign: SKLabelVerticalAlignmentMode
    ) {
        if mono {
            label.fontName = palette.monoFontName
        } else {
            label.fontName = bold ? palette.sansBoldFontName : palette.sansFontName
        }
        label.horizontalAlignmentMode = hAlign
        label.verticalAlignmentMode = vAlign
    }

    private func updateRoundedCard(
        _ node: SKShapeNode,
        rect: CGRect,
        radius: CGFloat,
        fill: SKColor,
        stroke: SKColor,
        lineWidth: CGFloat
    ) {
        let clampedR = max(0, min(radius, min(rect.width, rect.height) / 2))
        node.path = CGPath(roundedRect: rect, cornerWidth: clampedR, cornerHeight: clampedR, transform: nil)
        node.fillColor = fill
        node.strokeColor = stroke
        node.lineWidth = lineWidth
    }

    private func pulseColorToken(_ kind: WallPulseKind) -> GuildTokens.ColorToken {
        switch kind {
        case .testsPassed: return palette.statusSuccess
        case .testsFailed: return palette.statusFailed
        case .prMerged: return palette.accentAi
        case .threadStarted: return palette.brandPrimary
        }
    }

    private static func hexagonPath(radius r: CGFloat) -> CGPath {
        let path = CGMutablePath()
        for i in 0..<6 {
            let angle = (CGFloat.pi / 3.0) * CGFloat(i) - (CGFloat.pi / 6.0)
            let pt = CGPoint(x: cos(angle) * r, y: sin(angle) * r)
            if i == 0 { path.move(to: pt) } else { path.addLine(to: pt) }
        }
        path.closeSubpath()
        return path
    }

    private static func countNodes(in node: SKNode) -> Int {
        var total = 1
        for child in node.children {
            total += countNodes(in: child)
        }
        return total
    }

    private static func collectVisibleLabelTexts(in node: SKNode, ancestorHidden: Bool, out: inout [String]) {
        let hidden = ancestorHidden || node.isHidden
        guard !hidden else { return }
        if let label = node as? SKLabelNode, let text = label.text, !text.isEmpty {
            out.append(text)
        }
        for child in node.children {
            collectVisibleLabelTexts(in: child, ancestorHidden: hidden, out: &out)
        }
    }
}
