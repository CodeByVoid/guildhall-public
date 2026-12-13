// GuildHallTVCore — Deterministic 1920x1080 16:9 spatial layout engine for the tvOS TV Wall.
// Spec: Dev Plan §12.3, §12.8, WP-310; Master Plan C33, D2; ADR 0455.
//
// Guarantees:
//   - Deterministic coordinates from stable project & thread IDs so positions survive restarts & resyncs.
//   - Supports up to 8 projects & 40 shared threads cleanly on 1920x1080 (and scaled 4K 3840x2160) viewports.
//   - Zero overlapping structural panels, zero overlapping project cards, zero overlapping thread circles.
//   - Defense-in-depth D2 privacy exclusion: private threads are filtered out before placement.

import CoreGraphics
import Foundation
import GuildKitState

/// Axis-aligned rectangle in top-left-origin logical wall coordinates (1920x1080 reference).
public struct WallRect: Codable, Sendable, Equatable, Hashable {
    public var x: CGFloat
    public var y: CGFloat
    public var width: CGFloat
    public var height: CGFloat

    public init(x: CGFloat, y: CGFloat, width: CGFloat, height: CGFloat) {
        self.x = x
        self.y = y
        self.width = width
        self.height = height
    }

    public var minX: CGFloat { x }
    public var minY: CGFloat { y }
    public var maxX: CGFloat { x + width }
    public var maxY: CGFloat { y + height }
    public var midX: CGFloat { x + width / 2 }
    public var midY: CGFloat { y + height / 2 }

    public var cgRect: CGRect {
        CGRect(x: x, y: y, width: width, height: height)
    }

    /// Converts top-left logical rect to SpriteKit's bottom-left coordinate system.
    public func toSpriteKitRect(sceneHeight: CGFloat) -> CGRect {
        CGRect(x: x, y: sceneHeight - y - height, width: width, height: height)
    }

    /// Converts top-left logical point to SpriteKit's bottom-left coordinate system.
    public static func toSpriteKitPoint(x: CGFloat, y: CGFloat, sceneHeight: CGFloat) -> CGPoint {
        CGPoint(x: x, y: sceneHeight - y)
    }
}

/// Deterministic placement for one project area on the wall map.
public struct WallProjectLayout: Sendable, Equatable {
    public let project: WallProjectState
    public let rect: WallRect
    public let headerRect: WallRect
    public let orbitCenterX: CGFloat
    public let orbitCenterY: CGFloat
    public let orbitRadius: CGFloat
    public let stageIndex: Int
    public let colorIndex: Int
    public let active: Bool
    public let threadIDs: [String]
}

/// Deterministic placement for one shared thread node inside its project area.
public struct WallThreadLayout: Sendable, Equatable {
    public let thread: WallThreadRenderItem
    public let projectID: String
    public let x: CGFloat
    public let y: CGFloat
    public let radius: CGFloat
    public let orbitCenterX: CGFloat
    public let orbitCenterY: CGFloat
    public let orbitRadius: CGFloat
    public let orbitAngleRad: CGFloat
    public let ringIndex: Int
    public let colorIndex: Int
    public let stepIndex: Int
    public let stepTotal: Int
    public let waiting: Bool
    public let redLine: Bool
}

/// Complete deterministic layout output for one TV wall frame.
public struct WallLayoutResult: Sendable, Equatable {
    public let width: CGFloat
    public let height: CGFloat
    public let scale: CGFloat
    public let mode: WallEffectiveMode
    public let headerRect: WallRect
    public let footerRect: WallRect
    public let mapRect: WallRect
    public let sidePanelRect: WallRect
    public let projectsPanelRect: WallRect
    public let livePanelRect: WallRect
    public let ambientSummaryRect: WallRect
    public let ambientScheduleRect: WallRect
    public let projects: [WallProjectLayout]
    public let threads: [WallThreadLayout]

    /// Stable geometric fingerprint for golden layout snapshot verification.
    public var goldenSignature: String {
        var lines: [String] = []
        lines.append("viewport:\(Int(width))x\(Int(height)):\(mode.rawValue)")
        lines.append("header:\(Self.fmt(headerRect))")
        lines.append("map:\(Self.fmt(mapRect))")
        lines.append("projectsPanel:\(Self.fmt(projectsPanelRect))")
        lines.append("livePanel:\(Self.fmt(livePanelRect))")
        lines.append("footer:\(Self.fmt(footerRect))")
        for p in projects {
            lines.append("p:\(p.project.projectID)=\(Self.fmt(p.rect))")
        }
        for t in threads {
            lines.append("t:\(t.thread.threadID)=\(Int(t.x.rounded())),\(Int(t.y.rounded())),r\(Int(t.radius.rounded()))")
        }
        return lines.joined(separator: "\n")
    }

    private static func fmt(_ r: WallRect) -> String {
        "\(Int(r.x.rounded())),\(Int(r.y.rounded())),\(Int(r.width.rounded())),\(Int(r.height.rounded()))"
    }
}

/// Deterministic TV Wall spatial placement engine matching `web/src/lib/wall/WallLayout.ts`.
public enum WallLayoutEngine {
    /// Deterministic 32-bit FNV-1a hash for stable ID-to-accent and orbit-phase assignment across restarts.
    public static func hashWallID(_ id: String) -> UInt32 {
        var h: UInt32 = 2_166_136_261 // FNV-1a 32-bit offset basis
        let prime: UInt32 = 16_777_619 // FNV-1a 32-bit prime
        for unit in id.utf16 {
            h ^= UInt32(unit)
            h = h &* prime
        }
        return h
    }

    /// Returns `true` iff two axis-aligned rectangles overlap with strictly positive area.
    public static func rectsOverlap(_ a: WallRect, _ b: WallRect) -> Bool {
        a.x < b.x + b.width &&
            a.x + a.width > b.x &&
            a.y < b.y + b.height &&
            a.y + a.height > b.y
    }

    /// Returns `true` iff two circles strictly overlap (touching edges do not count as overlap).
    public static func circlesOverlap(
        ax: CGFloat, ay: CGFloat, ar: CGFloat,
        bx: CGFloat, by: CGFloat, br: CGFloat
    ) -> Bool {
        let dx = ax - bx
        let dy = ay - by
        let minDist = ar + br
        return (dx * dx + dy * dy) < (minDist * minDist - 1e-6)
    }

    /// Computes deterministic, zero-overlap spatial placement for the entire TV wall viewport.
    /// Runs D2 private-thread filtering defensively so private threads can never be placed.
    public static func compute(
        width rawWidth: CGFloat = WallConstants.referenceWidth,
        height rawHeight: CGFloat = WallConstants.referenceHeight,
        mode: WallEffectiveMode,
        projects: [WallProjectState],
        threads: [WallThreadRenderItem],
        privateThreadIDs: Set<String> = []
    ) -> WallLayoutResult {
        let width = max(640, rawWidth.rounded())
        let height = max(360, rawHeight.rounded())
        let scale = min(width / WallConstants.referenceWidth, height / WallConstants.referenceHeight)

        let outerPad = max(12, (24 * scale).rounded())
        let gap = max(10, (18 * scale).rounded())
        let headerH = max(52, (height * 0.082).rounded())
        let footerH = max(64, (height * 0.105).rounded())

        let headerRect = WallRect(
            x: outerPad,
            y: outerPad,
            width: width - outerPad * 2,
            height: headerH
        )

        let footerRect = WallRect(
            x: outerPad,
            y: height - outerPad - footerH,
            width: width - outerPad * 2,
            height: footerH
        )

        let bodyY = headerRect.y + headerRect.height + gap
        let bodyH = max(180, footerRect.y - gap - bodyY)
        let bodyW = width - outerPad * 2

        let mapW = floor((bodyW - gap) * 0.65)
        let sideW = bodyW - gap - mapW

        let mapRect = WallRect(x: outerPad, y: bodyY, width: mapW, height: bodyH)
        let sidePanelRect = WallRect(x: mapRect.x + mapRect.width + gap, y: bodyY, width: sideW, height: bodyH)

        let projectsPanelH = floor((bodyH - gap) * 0.42)
        let projectsPanelRect = WallRect(
            x: sidePanelRect.x,
            y: sidePanelRect.y,
            width: sidePanelRect.width,
            height: projectsPanelH
        )
        let livePanelRect = WallRect(
            x: sidePanelRect.x,
            y: projectsPanelRect.y + projectsPanelRect.height + gap,
            width: sidePanelRect.width,
            height: bodyH - projectsPanelH - gap
        )

        let ambientHalfW = floor((bodyW - gap) * 0.5)
        let ambientSummaryRect = WallRect(x: outerPad, y: bodyY, width: ambientHalfW, height: bodyH)
        let ambientScheduleRect = WallRect(
            x: outerPad + ambientHalfW + gap,
            y: bodyY,
            width: bodyW - ambientHalfW - gap,
            height: bodyH
        )

        // Defense-in-depth D2 privacy exclusion & mode text projection.
        let safeThreads = WallPrivacyFilter.filterAndProject(
            threads: threads,
            effectiveMode: mode,
            privateThreadIDs: privateThreadIDs
        )

        // Cap & deterministically sort projects by stable projectID.
        var sortedProjects = Array(
            projects
                .sorted { $0.projectID < $1.projectID }
                .prefix(WallConstants.maxProjects)
        )
        var knownProjectIDs = Set(sortedProjects.map(\.projectID))
        let cappedThreads = Array(
            safeThreads
                .sorted { $0.threadID < $1.threadID }
                .prefix(WallConstants.maxThreads)
        )

        // Synthesize fallback zone for shared threads referencing a project missing from `projects`.
        for t in cappedThreads {
            if sortedProjects.count >= WallConstants.maxProjects { break }
            if !t.projectID.isEmpty && !knownProjectIDs.contains(t.projectID) {
                knownProjectIDs.insert(t.projectID)
                sortedProjects.append(WallProjectState(
                    projectID: t.projectID,
                    name: t.projectID,
                    stage: "development",
                    openThreads: 1,
                    runningTurns: t.isRunning ? 1 : 0
                ))
            }
        }
        sortedProjects.sort { $0.projectID < $1.projectID }

        // Group threads deterministically by projectID.
        var threadsByProject: [String: [WallThreadRenderItem]] = [:]
        for p in sortedProjects {
            threadsByProject[p.projectID] = []
        }
        var orphanThreads: [WallThreadRenderItem] = []
        for t in cappedThreads {
            if threadsByProject[t.projectID] != nil {
                threadsByProject[t.projectID]?.append(t)
            } else if !sortedProjects.isEmpty {
                let key = t.projectID.isEmpty ? t.threadID : t.projectID
                let idx = Int(hashWallID(key) % UInt32(sortedProjects.count))
                threadsByProject[sortedProjects[idx].projectID]?.append(t)
            } else {
                orphanThreads.append(t)
            }
        }

        var projectLayouts: [WallProjectLayout] = []
        var threadLayouts: [WallThreadLayout] = []
        projectLayouts.reserveCapacity(sortedProjects.count)
        threadLayouts.reserveCapacity(cappedThreads.count)

        if !sortedProjects.isEmpty {
            let (cols, rows) = chooseProjectGrid(
                count: sortedProjects.count,
                mapAspect: mapRect.width / max(1, mapRect.height)
            )
            let cellGap = max(8, (14 * scale).rounded())
            let cellW = floor((mapRect.width - cellGap * CGFloat(cols - 1)) / CGFloat(cols))
            let cellH = floor((mapRect.height - cellGap * CGFloat(rows - 1)) / CGFloat(rows))

            for (i, proj) in sortedProjects.enumerated() {
                let col = i % cols
                let row = i / cols
                let rect = WallRect(
                    x: mapRect.x + CGFloat(col) * (cellW + cellGap),
                    y: mapRect.y + CGFloat(row) * (cellH + cellGap),
                    width: cellW,
                    height: cellH
                )
                let innerPad = max(8, (12 * scale).rounded())
                let pHeaderH = max(38, (52 * scale).rounded())
                let pHeaderRect = WallRect(
                    x: rect.x + innerPad,
                    y: rect.y + innerPad,
                    width: max(40, rect.width - innerPad * 2),
                    height: min(pHeaderH, floor(rect.height * 0.34))
                )

                let fieldX = rect.x + innerPad
                let fieldY = pHeaderRect.y + pHeaderRect.height + max(6, (8 * scale).rounded())
                let fieldW = max(40, rect.width - innerPad * 2)
                let fieldH = max(40, rect.y + rect.height - innerPad - fieldY)
                let centerX = fieldX + fieldW / 2
                let centerY = fieldY + fieldH / 2
                let maxOrbitR = max(14, min(fieldW, fieldH) / 2 - max(12, (20 * scale).rounded()))

                let projThreads = threadsByProject[proj.projectID] ?? []
                let colorIndex = Int(hashWallID(proj.projectID) % UInt32(WallConstants.maxProjects))
                let active = proj.runningTurns > 0
                    || proj.openThreads > 0
                    || projThreads.contains { $0.status.lowercased() != "done" }

                projectLayouts.append(WallProjectLayout(
                    project: proj,
                    rect: rect,
                    headerRect: pHeaderRect,
                    orbitCenterX: centerX,
                    orbitCenterY: centerY,
                    orbitRadius: maxOrbitR,
                    stageIndex: WallFormatting.resolveProjectStageIndex(proj.stage),
                    colorIndex: colorIndex,
                    active: active,
                    threadIDs: projThreads.map(\.threadID)
                ))

                placeThreadsInsideField(
                    threads: projThreads,
                    projectID: proj.projectID,
                    projectColorIndex: colorIndex,
                    field: WallRect(x: fieldX, y: fieldY, width: fieldW, height: fieldH),
                    scale: scale,
                    out: &threadLayouts
                )
            }
        } else if !orphanThreads.isEmpty {
            placeThreadsInsideField(
                threads: orphanThreads,
                projectID: "",
                projectColorIndex: 0,
                field: mapRect,
                scale: scale,
                out: &threadLayouts
            )
        }

        return WallLayoutResult(
            width: width,
            height: height,
            scale: scale,
            mode: mode,
            headerRect: headerRect,
            footerRect: footerRect,
            mapRect: mapRect,
            sidePanelRect: sidePanelRect,
            projectsPanelRect: projectsPanelRect,
            livePanelRect: livePanelRect,
            ambientSummaryRect: ambientSummaryRect,
            ambientScheduleRect: ambientScheduleRect,
            projects: projectLayouts,
            threads: threadLayouts
        )
    }

    /// Prioritizes shared threads for the Full-mode rotating `LivePanel`:
    /// red-line threads first, then waiting/needs-input threads, then most recently updated (tie-break by ID).
    public static func selectLivePanelThreadOrder(
        _ sharedThreads: [WallThreadRenderItem]
    ) -> [WallThreadRenderItem] {
        sharedThreads.sorted { a, b in
            if a.isRedLine != b.isRedLine { return a.isRedLine }
            if a.isWaiting != b.isWaiting { return a.isWaiting }
            if a.updatedAt != b.updatedAt { return a.updatedAt > b.updatedAt }
            return a.threadID < b.threadID
        }
    }

    // MARK: - Internal placement helpers

    private static func chooseProjectGrid(count: Int, mapAspect: CGFloat) -> (cols: Int, rows: Int) {
        if count <= 1 { return (1, 1) }
        if count == 2 { return mapAspect >= 1.1 ? (2, 1) : (1, 2) }
        if count <= 4 { return (2, 2) }
        if count <= 6 { return (3, 2) }
        return (4, 2)
    }

    private static func inferStepProgress(_ t: WallThreadRenderItem) -> (stepIndex: Int, stepTotal: Int) {
        if let idx = t.stepIndex, let total = t.stepTotal, total > 0 {
            let clampedTotal = max(1, min(8, total))
            let clampedIdx = max(1, min(clampedTotal, idx))
            return (clampedIdx, clampedTotal)
        }
        let st = t.status.lowercased()
        if st == "done" || st == "closed" || st == "archived" { return (5, 5) }
        if st == "waiting" || st == "needs_input" || st == "red_line" { return (3, 5) }
        if st == "running" || st == "active" {
            return (2 + Int(hashWallID(t.threadID) % 3), 5)
        }
        return (1, 5)
    }

    private static func placeThreadsInsideField(
        threads: [WallThreadRenderItem],
        projectID: String,
        projectColorIndex: Int,
        field: WallRect,
        scale: CGFloat,
        out: inout [WallThreadLayout]
    ) {
        let n = threads.count
        guard n > 0 else { return }

        let centerX = field.x + field.width / 2
        let centerY = field.y + field.height / 2
        let baseRadius = max(6, (11 * scale).rounded())
        let minPad = max(4, (6 * scale).rounded())

        if n == 1 {
            let t = threads[0]
            let r = max(4, min(baseRadius, floor(min(field.width, field.height) * 0.22)))
            let orbitR = max(r + 4, min(field.width, field.height) * 0.28)
            let (stepIdx, stepTot) = inferStepProgress(t)
            out.append(WallThreadLayout(
                thread: t,
                projectID: projectID,
                x: centerX.rounded(),
                y: centerY.rounded(),
                radius: r,
                orbitCenterX: centerX,
                orbitCenterY: centerY,
                orbitRadius: orbitR,
                orbitAngleRad: 0,
                ringIndex: 0,
                colorIndex: projectColorIndex,
                stepIndex: stepIdx,
                stepTotal: stepTot,
                waiting: t.isWaiting,
                redLine: t.isRedLine
            ))
            return
        }

        // Single circular orbit when n <= 6 and chord length guarantees zero circle overlap.
        let maxRingR = min(field.width, field.height) / 2 - baseRadius - minPad
        let chordForBase: CGFloat = maxRingR > 0 ? 2 * maxRingR * sin(.pi / CGFloat(n)) : 0
        let minPitch = baseRadius * 2 + minPad

        if n <= 6 && maxRingR >= baseRadius + minPad && chordForBase >= minPitch {
            let phaseDeg = CGFloat(hashWallID(projectID.isEmpty ? "wall" : projectID) % 360)
            let basePhase = phaseDeg * .pi / 180
            let angleStep = (.pi * 2) / CGFloat(n)

            for (i, t) in threads.enumerated() {
                let angle = basePhase + CGFloat(i) * angleStep
                let x = (centerX + cos(angle) * maxRingR).rounded()
                let y = (centerY + sin(angle) * maxRingR).rounded()
                let (stepIdx, stepTot) = inferStepProgress(t)
                out.append(WallThreadLayout(
                    thread: t,
                    projectID: projectID,
                    x: x,
                    y: y,
                    radius: baseRadius,
                    orbitCenterX: centerX,
                    orbitCenterY: centerY,
                    orbitRadius: maxRingR,
                    orbitAngleRad: angle,
                    ringIndex: 0,
                    colorIndex: projectColorIndex,
                    stepIndex: stepIdx,
                    stepTotal: stepTot,
                    waiting: t.isWaiting,
                    redLine: t.isRedLine
                ))
            }
            return
        }

        // Collision-free deterministic inner sub-grid for dense cells (up to 40 threads).
        let aspect = field.width / max(1, field.height)
        let cols = max(1, Int(ceil(sqrt(Double(n) * Double(aspect)))))
        let rows = max(1, Int(ceil(Double(n) / Double(cols))))
        let cellW = field.width / CGFloat(cols)
        let cellH = field.height / CGFloat(rows)
        let maxSafeRadius = max(3, floor(min(cellW, cellH) * 0.36))
        let nodeR = min(baseRadius, maxSafeRadius)

        for (i, t) in threads.enumerated() {
            let col = i % cols
            let row = i / cols
            let x = (field.x + (CGFloat(col) + 0.5) * cellW).rounded()
            let y = (field.y + (CGFloat(row) + 0.5) * cellH).rounded()
            let dx = x - centerX
            let dy = y - centerY
            let (stepIdx, stepTot) = inferStepProgress(t)
            out.append(WallThreadLayout(
                thread: t,
                projectID: projectID,
                x: x,
                y: y,
                radius: nodeR,
                orbitCenterX: centerX,
                orbitCenterY: centerY,
                orbitRadius: hypot(dx, dy),
                orbitAngleRad: atan2(dy, dx),
                ringIndex: row,
                colorIndex: projectColorIndex,
                stepIndex: stepIdx,
                stepTotal: stepTot,
                waiting: t.isWaiting,
                redLine: t.isRedLine
            ))
        }
    }
}
