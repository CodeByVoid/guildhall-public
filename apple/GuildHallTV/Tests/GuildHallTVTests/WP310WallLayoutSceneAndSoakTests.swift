// WP-310 Acceptance Tests: Deterministic 1920x1080 8-project/40-thread zero-overlap layout,
// golden frame snapshot verification, SpriteKit 60fps differential update benchmark (< 16.6 ms),
// simulated 8-hour soak stability (bounded nodes & <= 5% memory growth), footer route labels
// (`cloud: <runner name>`) + dynamic `{start}`/`{end}` window line, ambient auto-switch & 04:00 reload.

import Darwin
import Foundation
import GuildHallTVCore
import GuildKitCore
import GuildKitL10n
import GuildKitState
import SwiftUI
import XCTest

@MainActor
final class WP310WallLayoutSceneAndSoakTests: XCTestCase {
    private static func make8Projects40Threads() -> ([WallProjectState], [WallThreadRenderItem]) {
        let stages = WallConstants.projectStages
        var projects: [WallProjectState] = []
        var threads: [WallThreadRenderItem] = []

        for pIdx in 1...8 {
            let pid = String(format: "prj_%02d", pIdx)
            projects.append(WallProjectState(
                projectID: pid,
                name: "Project \(pIdx)",
                stage: stages[(pIdx - 1) % stages.count],
                openThreads: 5,
                runningTurns: Int32((pIdx % 3) + 1)
            ))
            for tOffset in 1...5 {
                let globalIdx = (pIdx - 1) * 5 + tOffset
                let tid = String(format: "thr_%02d", globalIdx)
                let status: String
                let waiting: WallWaitingKind
                if globalIdx % 13 == 0 {
                    status = "red_line"
                    waiting = .redLine
                } else if globalIdx % 7 == 0 {
                    status = "waiting"
                    waiting = .person
                } else {
                    status = "running"
                    waiting = .none
                }
                threads.append(WallThreadRenderItem(
                    threadID: tid,
                    projectID: pid,
                    title: "Shared work item #\(globalIdx)",
                    status: status,
                    activeMemberNames: ["Member \(pIdx)"],
                    recent: [
                        WallLineState(
                            senderName: "Hermes",
                            text: "Progress update on task #\(globalIdx) in \(pid)",
                            at: 1_797_120_000_000 + Int64(globalIdx * 1000),
                            isAgent: true
                        ),
                    ],
                    updatedAt: 1_797_120_000_000 + Int64(globalIdx * 1000),
                    visibility: "shared",
                    isPrivate: false,
                    stepIndex: ((globalIdx - 1) % 5) + 1,
                    stepTotal: 5,
                    stepLabel: "Running suite #\(globalIdx)",
                    waitingKind: waiting
                ))
            }
        }
        return (projects, threads)
    }

    private static func makeSnapshot(
        revision: UInt64,
        mode: WallEffectiveMode = .full,
        locale: GuildLocale = .en,
        projects: [WallProjectState],
        threads: [WallThreadRenderItem],
        queue: WallQueueRenderInput?,
        pulses: [WallPulseEvent] = [],
        ticker: [WallTickerItem] = [],
        nowMs: Int64 = 1_797_120_050_000
    ) -> WallRenderSnapshot {
        let nowDate = Date(timeIntervalSince1970: Double(nowMs) / 1000.0)
        return WallRenderSnapshot(
            revision: revision,
            configuredMode: mode,
            effectiveMode: mode,
            locale: locale,
            scope: "all",
            projects: projects,
            threads: threads,
            queue: queue,
            headerCounts: WallFormatting.computeHeaderCounts(projects: projects, sharedThreads: threads),
            pulses: pulses,
            tickerItems: ticker,
            ambientData: WallFormatting.deriveAmbientData(
                projects: projects,
                sharedThreads: threads,
                queue: queue,
                nowDate: nowDate,
                locale: locale,
                timeZone: TimeZone(secondsFromGMT: 0) ?? .current
            ),
            generatedAtMs: nowMs,
            connectionPhase: .connected
        )
    }

    // MARK: - 1. 8 Projects + 40 Threads Deterministic Zero-Overlap & Golden Layout Snapshot

    func testWallLayout8Projects40ThreadsZeroOverlapAndGoldenDeterminism() {
        let (projects, threads) = Self.make8Projects40Threads()
        let layout = WallLayoutEngine.compute(
            width: 1920,
            height: 1080,
            mode: .full,
            projects: projects,
            threads: threads
        )

        XCTAssertEqual(layout.projects.count, 8)
        XCTAssertEqual(layout.threads.count, 40)

        // Golden 1920x1080 region frame assertions (parity with web wall 1920x1080 geometry).
        XCTAssertEqual(layout.headerRect, WallRect(x: 24, y: 24, width: 1872, height: 89))
        XCTAssertEqual(layout.footerRect, WallRect(x: 24, y: 943, width: 1872, height: 113))
        XCTAssertEqual(layout.mapRect, WallRect(x: 24, y: 131, width: 1205, height: 794))
        XCTAssertEqual(layout.projectsPanelRect, WallRect(x: 1247, y: 131, width: 649, height: 325))
        XCTAssertEqual(layout.livePanelRect, WallRect(x: 1247, y: 474, width: 649, height: 451))

        // Zero overlap between top-level structural regions.
        let regions = [
            layout.headerRect,
            layout.mapRect,
            layout.projectsPanelRect,
            layout.livePanelRect,
            layout.footerRect,
        ]
        for i in 0..<regions.count {
            XCTAssertGreaterThanOrEqual(regions[i].minX, 0)
            XCTAssertGreaterThanOrEqual(regions[i].minY, 0)
            XCTAssertLessThanOrEqual(regions[i].maxX, 1920)
            XCTAssertLessThanOrEqual(regions[i].maxY, 1080)
            for j in (i + 1)..<regions.count {
                XCTAssertFalse(WallLayoutEngine.rectsOverlap(regions[i], regions[j]), "region \(i) overlaps \(j)")
            }
        }

        // Zero overlap between every pair of the 8 project cards, all inside mapRect.
        for i in 0..<layout.projects.count {
            let ri = layout.projects[i].rect
            XCTAssertGreaterThanOrEqual(ri.minX, layout.mapRect.minX)
            XCTAssertGreaterThanOrEqual(ri.minY, layout.mapRect.minY)
            XCTAssertLessThanOrEqual(ri.maxX, layout.mapRect.maxX)
            XCTAssertLessThanOrEqual(ri.maxY, layout.mapRect.maxY)
            for j in (i + 1)..<layout.projects.count {
                XCTAssertFalse(
                    WallLayoutEngine.rectsOverlap(ri, layout.projects[j].rect),
                    "project \(i) overlaps project \(j)"
                )
            }
        }

        // Zero overlap between every pair of the 40 thread nodes.
        for i in 0..<layout.threads.count {
            let a = layout.threads[i]
            for j in (i + 1)..<layout.threads.count {
                let b = layout.threads[j]
                XCTAssertFalse(
                    WallLayoutEngine.circlesOverlap(ax: a.x, ay: a.y, ar: a.radius, bx: b.x, by: b.y, br: b.radius),
                    "thread \(a.thread.threadID) overlaps \(b.thread.threadID)"
                )
            }
        }

        // Determinism across reversed/permuted inputs (simulating restart/resync order variance).
        let shuffledLayout = WallLayoutEngine.compute(
            width: 1920,
            height: 1080,
            mode: .full,
            projects: projects.reversed(),
            threads: threads.reversed()
        )
        XCTAssertEqual(layout.goldenSignature, shuffledLayout.goldenSignature)

        // Dense stress case: all 40 threads inside 1 single project still has ZERO circle overlap!
        let singleProj = [WallProjectState(projectID: "prj_dense", name: "Monorepo", stage: "testing", openThreads: 40, runningTurns: 8)]
        let denseThreads = threads.map { t -> WallThreadRenderItem in
            var copy = t
            copy.projectID = "prj_dense"
            return copy
        }
        let denseLayout = WallLayoutEngine.compute(
            width: 1920,
            height: 1080,
            mode: .full,
            projects: singleProj,
            threads: denseThreads
        )
        XCTAssertEqual(denseLayout.threads.count, 40)
        for i in 0..<denseLayout.threads.count {
            let a = denseLayout.threads[i]
            for j in (i + 1)..<denseLayout.threads.count {
                let b = denseLayout.threads[j]
                XCTAssertFalse(
                    WallLayoutEngine.circlesOverlap(ax: a.x, ay: a.y, ar: a.radius, bx: b.x, by: b.y, br: b.radius),
                    "dense thread \(a.thread.threadID) overlaps \(b.thread.threadID)"
                )
            }
        }
    }

    // MARK: - 2. SpriteKit Differential Updates & 60fps Frame Update Budget (< 16.6 ms)

    func testWallSceneDifferentialUpdatesAnd60FPSFrameBudget() {
        let (projects, threads) = Self.make8Projects40Threads()
        let queue = WallQueueRenderInput(
            base: WallQueueState(
                length: 4,
                runningJobID: "job_run_01",
                runningTitle: "Build GuildHallTV 4K",
                runningRouteLabel: "cloud: mac-runner-01",
                logTail: ["Compiling WallScene.swift", "Linking GuildHallTV"],
                heavyWindowStart: "22:30",
                heavyWindowEnd: "03:30",
                heavyWindowActive: false
            ),
            nextQueued: [
                WallQueuedJobSummary(jobID: "job_q1", kind: "test", title: "Run tvOS tests", routeLabel: "node: Studio-M4", position: 1),
                WallQueuedJobSummary(jobID: "job_q2", kind: "release", title: "Export IPA", routeLabel: "hub", position: 2),
            ],
            waitingCount: 3
        )
        let pulses: [WallPulseEvent] = (0..<20).map { (i: Int) -> WallPulseEvent in
            let tid = String(format: "thr_%02d", (i % 40) + 1)
            let kind: WallPulseKind = (i % 2 == 0) ? .testsPassed : .threadStarted
            let ts: Int64 = 1_797_120_049_000 + Int64(i) * 40
            return WallPulseEvent(id: "p_\(i)", threadID: tid, kind: kind, atMs: ts)
        }

        let scene = WallScene(size: CGSize(width: 1920, height: 1080), colorScheme: .dark)
        let initialMetrics = scene.applySnapshot(Self.makeSnapshot(
            revision: 1,
            projects: projects,
            threads: threads,
            queue: queue,
            pulses: pulses
        ))

        XCTAssertEqual(initialMetrics.visibleProjectCount, 8)
        XCTAssertEqual(initialMetrics.visibleThreadCount, 40)
        XCTAssertLessThanOrEqual(initialMetrics.activeNodeCount, WallConstants.maxSceneNodes)
        let rebuildsAfterFirstApply = scene.rebuildCount

        // Apply 60 differential state updates (changing thread status / revision) — ZERO scene rebuilds!
        var maxApplyMs = 0.0
        for rev in UInt64(2)...61 {
            var mutThreads = threads
            mutThreads[Int(rev) % mutThreads.count].updatedAt += Int64(rev * 250)
            let m = scene.applySnapshot(Self.makeSnapshot(
                revision: rev,
                projects: projects,
                threads: mutThreads,
                queue: queue,
                pulses: pulses,
                nowMs: 1_797_120_050_000 + Int64(rev * 250)
            ))
            maxApplyMs = max(maxApplyMs, m.lastApplyDurationMs)
        }
        XCTAssertEqual(scene.rebuildCount, rebuildsAfterFirstApply, "Differential updates must NEVER rebuild scene tree")
        XCTAssertEqual(scene.differentialUpdateCount, 61)
        XCTAssertLessThanOrEqual(scene.activeNodeCount, WallConstants.maxSceneNodes)

        // Benchmark 300 animation frame ticks at 60fps (5 seconds of wall time):
        // average and worst-case tick duration MUST be well under 16.6 ms!
        var tickDurations: [Double] = []
        tickDurations.reserveCapacity(300)
        for _ in 0..<300 {
            tickDurations.append(scene.stepAnimation(deltaSeconds: 1.0 / 60.0))
        }
        let avgTickMs = tickDurations.reduce(0, +) / Double(tickDurations.count)
        let sortedTicks = tickDurations.sorted()
        let p95TickMs = sortedTicks[Int(Double(sortedTicks.count) * 0.95)]

        XCTAssertLessThan(avgTickMs, WallConstants.targetFrameBudgetMs)
        XCTAssertLessThan(p95TickMs, WallConstants.targetFrameBudgetMs)
        XCTAssertLessThan(maxApplyMs, WallConstants.targetFrameBudgetMs * 4.0)
    }

    // MARK: - 3. Simulated 8-Hour Soak Stability (Bounded Nodes & Memory Growth <= 5%)

    func testSimulated8HourSoakStability() {
        let (projects, baseThreads) = Self.make8Projects40Threads()
        let queue = WallQueueRenderInput(
            base: WallQueueState(
                length: 3,
                runningJobID: "job_soak",
                runningTitle: "Nightly soak build",
                runningRouteLabel: "cloud: runner-soak",
                logTail: ["Step 1 ok", "Step 2 ok"],
                heavyWindowStart: "22:30",
                heavyWindowEnd: "03:30"
            )
        )
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(secondsFromGMT: 0) ?? .current
        let baseDate = cal.date(from: DateComponents(year: 2026, month: 12, day: 13, hour: 9, minute: 0))!
        let store = TVWallStore(initialLocale: .en, ambientStart: nil, calendar: cal, nowProvider: { baseDate })
        let scene = WallScene(size: CGSize(width: 1920, height: 1080), colorScheme: .dark)

        // Seed initial state and warm up allocator/pools before recording baseline RSS.
        var initialProto = Guildhall_V1_WallSnapshot()
        initialProto.mode = .full
        initialProto.scope = "all"
        initialProto.language = "en"
        initialProto.projects = projects.map { p in
            var gp = Guildhall_V1_WallProject()
            gp.projectID = p.projectID
            gp.name = p.name
            gp.stage = p.stage
            gp.openThreads = p.openThreads
            gp.runningTurns = p.runningTurns
            return gp
        }
        store.applySnapshotProto(initialProto, seq: 1)
        store.setRichThreads(baseThreads)
        store.setExtendedQueue(queue)
        for warmup in 0..<20 {
            store.recordPulse(WallPulseEvent(id: "w_\(warmup)", threadID: "thr_01", kind: .testsPassed, atMs: 1_797_120_000_000))
            store.recordTickerItem(WallTickerItem(id: "wt_\(warmup)", text: "Warmup \(warmup)", atMs: 1_797_120_000_000))
            scene.applySnapshot(store.makeRenderSnapshot(at: baseDate))
            scene.stepAnimation(deltaSeconds: 1.0 / 60.0)
        }

        let baselineNodes = scene.activeNodeCount
        let baselineRebuilds = scene.rebuildCount
        let baselineRSS = Self.currentResidentMemoryBytes()
        var soakMonitor = SoakMemoryMonitor(baselineBytes: baselineRSS)

        // Simulate 8 hours (28,800 s) across 960 30-second soak epochs with continuous churn,
        // 20 pulses/min (~9,600 total pulses pushed), ticker lines, and animation frames.
        for epoch in 1...960 {
            autoreleasepool {
                let simulatedTime = baseDate.addingTimeInterval(TimeInterval(epoch * 30))
                let nowMs = Int64(simulatedTime.timeIntervalSince1970 * 1000)

                // 10 pulses per 30-second epoch = 20 pulses/min over 8 hours.
                for p in 0..<10 {
                    let tid = String(format: "thr_%02d", ((epoch + p) % 40) + 1)
                    store.recordPulse(WallPulseEvent(
                        id: "soak_\(epoch)_\(p)",
                        threadID: tid,
                        kind: p % 4 == 0 ? .prMerged : .testsPassed,
                        atMs: nowMs
                    ))
                }
                store.recordTickerItem(WallTickerItem(
                    id: "tick_\(epoch)",
                    text: "Epoch \(epoch): shared tests green",
                    atMs: nowMs
                ))

                // Periodically churn active threads and reconcile SpriteKit scene.
                var activeThreads = baseThreads
                if epoch % 5 == 0 {
                    activeThreads.removeLast(4)
                }
                store.setRichThreads(activeThreads)
                scene.applySnapshot(store.makeRenderSnapshot(at: simulatedTime), nowDate: simulatedTime)
                scene.stepAnimation(deltaSeconds: 1.0 / 60.0)
            }
            if epoch % 120 == 0 {
                soakMonitor.recordSample(bytes: Self.currentResidentMemoryBytes())
            }
        }

        // Restore full 40 threads at end of 8 hours and verify strictly bounded node & buffer counts.
        store.setRichThreads(baseThreads)
        scene.applySnapshot(store.makeRenderSnapshot(at: baseDate.addingTimeInterval(28_800)))
        soakMonitor.recordSample(bytes: Self.currentResidentMemoryBytes())

        XCTAssertEqual(scene.rebuildCount, baselineRebuilds, "8-hour soak must incur zero scene rebuilds")
        XCTAssertLessThanOrEqual(scene.activeNodeCount, WallConstants.maxSceneNodes)
        XCTAssertEqual(scene.activeNodeCount, baselineNodes, "Pooled SpriteKit node count must remain flat over 8 hours")
        XCTAssertLessThanOrEqual(store.pulses.count, WallConstants.maxPulses)
        XCTAssertLessThanOrEqual(store.visibleTickerItems.count, WallConstants.maxTickerItems)
        XCTAssertLessThanOrEqual(
            soakMonitor.growthRatio,
            WallConstants.soakMaxMemoryGrowthRatio,
            "8-hour soak RSS growth must stay <= 5% (got \(String(format: "%.2f%%", soakMonitor.growthRatio * 100)))"
        )
    }

    // MARK: - 4. Footer Route Labels (`cloud: <runner>`) & Dynamic `{start}`/`{end}` Window Line

    func testFooterShowsCloudRunnerRouteLabelsAndDynamicWindowTimesWithoutHardcoding() {
        let (projects, threads) = Self.make8Projects40Threads()
        let customQueue = WallQueueRenderInput(
            base: WallQueueState(
                length: 4,
                runningJobID: "job_cloud_01",
                runningTitle: "Compile Windows WinUI",
                runningRouteLabel: "cloud: gh-win-runner-07",
                logTail: ["MSBuild ok"],
                heavyWindowStart: "22:30",
                heavyWindowEnd: "03:30",
                heavyWindowActive: false
            ),
            nextQueued: [
                WallQueuedJobSummary(jobID: "job_n1", kind: "test", title: "tvOS UI test", routeLabel: "node: Studio-M4", position: 1),
                WallQueuedJobSummary(jobID: "job_n2", kind: "build", title: "Android APK", routeLabel: "cloud: linux-arm64", position: 2),
            ],
            waitingCount: 3
        )

        let scene = WallScene(colorScheme: .dark)
        scene.timeZone = TimeZone(secondsFromGMT: 0) ?? .current

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let snap = Self.makeSnapshot(
                revision: locale == .en ? 1 : 2,
                mode: .full,
                locale: locale,
                projects: Array(projects.prefix(2)),
                threads: Array(threads.prefix(4)),
                queue: customQueue
            )
            let metrics = scene.applySnapshot(snap, forceUpdate: true)

            XCTAssertTrue(metrics.footerRouteLabels.contains("cloud: gh-win-runner-07"), "locale \(locale)")
            XCTAssertTrue(metrics.footerRouteLabels.contains("node: Studio-M4"), "locale \(locale)")
            XCTAssertTrue(metrics.footerRouteLabels.contains("cloud: linux-arm64"), "locale \(locale)")
            XCTAssertTrue(metrics.footerWindowLine.contains("22:30"), "locale \(locale): \(metrics.footerWindowLine)")
            XCTAssertTrue(metrics.footerWindowLine.contains("03:30"), "locale \(locale): \(metrics.footerWindowLine)")

            // Strictly ZERO hardcoded default window times ("01:00" or "05:00") anywhere in rendered text!
            let allText = scene.renderedTexts.joined(separator: "\n")
            XCTAssertFalse(allText.contains("01:00"), "Hardcoded 01:00 found in \(locale)")
            XCTAssertFalse(allText.contains("05:00"), "Hardcoded 05:00 found in \(locale)")
            XCTAssertTrue(allText.contains("cloud: gh-win-runner-07"), "locale \(locale)")
        }

        // Also test active window countdown formatting and manual run_now attribution.
        var activeQ = customQueue
        activeQ.base.heavyWindowActive = true
        activeQ.nextWindowEndAt = 1_797_120_050_000 + 45 * 60 * 1000
        let activeLine = WallFormatting.formatWindowLine(
            queue: activeQ,
            locale: .en,
            nowMs: 1_797_120_050_000,
            timeZone: TimeZone(secondsFromGMT: 0) ?? .current
        )
        XCTAssertTrue(activeLine.contains("03:30"))
        XCTAssertTrue(activeLine.contains("45 min"))

        var runNowQ = customQueue
        runNowQ.base.runNowByName = "Lin"
        runNowQ.base.runNowAt = 1_797_120_000_000
        let runNowLine = WallFormatting.formatWindowLine(
            queue: runNowQ,
            locale: .en,
            nowMs: 1_797_120_050_000,
            timeZone: TimeZone(secondsFromGMT: 0) ?? .current
        )
        XCTAssertTrue(runNowLine.contains("Lin"))
    }

    // MARK: - 5. Ambient Auto-Switch (`ambient_start`, default 19:00) & Nightly Reload (`04:00`)

    func testAmbientAutoSwitchPerDeviceAndNightly0400Reload() {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(secondsFromGMT: 0) ?? .current

        func utcDate(hour: Int, minute: Int, second: Int = 0) -> Date {
            cal.date(from: DateComponents(year: 2026, month: 12, day: 13, hour: hour, minute: minute, second: second))!
        }

        // Default ambient_start = 19:00 -> ambient in [19:00, 04:00), full outside.
        XCTAssertEqual(AmbientSchedule.resolveEffectiveMode(configuredMode: .full, now: utcDate(hour: 18, minute: 59), calendar: cal), .full)
        XCTAssertEqual(AmbientSchedule.resolveEffectiveMode(configuredMode: .full, now: utcDate(hour: 19, minute: 0), calendar: cal), .ambient)
        XCTAssertEqual(AmbientSchedule.resolveEffectiveMode(configuredMode: .full, now: utcDate(hour: 23, minute: 45), calendar: cal), .ambient)
        XCTAssertEqual(AmbientSchedule.resolveEffectiveMode(configuredMode: .full, now: utcDate(hour: 3, minute: 59), calendar: cal), .ambient)
        XCTAssertEqual(AmbientSchedule.resolveEffectiveMode(configuredMode: .full, now: utcDate(hour: 4, minute: 0), calendar: cal), .full)

        // Two walls with different per-device ambient_start (18:00 vs 19:00) switch at their own times.
        let at1830 = utcDate(hour: 18, minute: 30)
        let store18 = TVWallStore(initialLocale: .en, ambientStart: "18:00", calendar: cal, nowProvider: { at1830 })
        let store19 = TVWallStore(initialLocale: .en, ambientStart: "19:00", calendar: cal, nowProvider: { at1830 })
        XCTAssertEqual(store18.effectiveMode, .ambient)
        XCTAssertEqual(store19.effectiveMode, .full)

        // Advancing store19 to 19:00 switches it to ambient; advancing to 04:00 returns to full.
        XCTAssertEqual(store19.evaluateAmbientClock(at: utcDate(hour: 19, minute: 0)), .ambient)
        XCTAssertEqual(store19.evaluateAmbientClock(at: utcDate(hour: 4, minute: 0)), .full)

        // ambientStart == nil ("Never") never auto-switches.
        XCTAssertEqual(AmbientSchedule.resolveEffectiveMode(configuredMode: .full, now: utcDate(hour: 21, minute: 0), ambientStart: nil, calendar: cal), .full)

        // Nightly 04:00 reload planner:
        let planEvening = NightlyReloadScheduler.computeNextReload(from: utcDate(hour: 22, minute: 0), calendar: cal)
        XCTAssertEqual(planEvening.delaySeconds, 6 * 3600, accuracy: 0.01)

        let planPreDawn = NightlyReloadScheduler.computeNextReload(from: utcDate(hour: 3, minute: 59, second: 30), calendar: cal)
        XCTAssertEqual(planPreDawn.delaySeconds, 30, accuracy: 0.01)

        // Anti-loop guard right at 04:00:00 -> advances cleanly to tomorrow's 04:00 (24 h away).
        let planAt0400 = NightlyReloadScheduler.computeNextReload(from: utcDate(hour: 4, minute: 0, second: 0), calendar: cal)
        XCTAssertEqual(planAt0400.delaySeconds, 86_400, accuracy: 0.01)

        // Scheduler fires deterministically when clock crosses 04:00.
        let startAt = utcDate(hour: 3, minute: 59, second: 0)
        let scheduler = NightlyReloadScheduler(calendar: cal, nowProvider: { startAt })
        var reloadFired = 0
        _ = scheduler.arm { reloadFired += 1 }
        XCTAssertFalse(scheduler.evaluate(at: utcDate(hour: 3, minute: 59, second: 59)))
        XCTAssertEqual(reloadFired, 0)
        XCTAssertTrue(scheduler.evaluate(at: utcDate(hour: 4, minute: 0, second: 0)))
        XCTAssertEqual(reloadFired, 1)
        // Re-evaluating at 04:00:01 does NOT double-fire because plan rolled forward to tomorrow!
        XCTAssertFalse(scheduler.evaluate(at: utcDate(hour: 4, minute: 0, second: 1)))
        XCTAssertEqual(reloadFired, 1)
        scheduler.cancel()
    }

    // MARK: - 6. Bilingual (`en` & `zh-Hans`) & SwiftUI Panels Smoke Verification

    func testBilingualCopyCompletenessAndSwiftUIPanelsInstantiation() {
        for key in WallCopyKey.allCases {
            let en = WallL10n.copy(key, locale: .en)
            let zh = WallL10n.copy(key, locale: .zhHans)
            XCTAssertFalse(en.isEmpty, "Missing en copy for \(key)")
            XCTAssertFalse(zh.isEmpty, "Missing zh-Hans copy for \(key)")
            XCTAssertFalse(en.contains("01:00") || en.contains("05:00"), "Hardcoded window time in en \(key)")
            XCTAssertFalse(zh.contains("01:00") || zh.contains("05:00"), "Hardcoded window time in zh-Hans \(key)")
            XCTAssertFalse(en.contains("wall_on_hub") || zh.contains("wall_on_hub"), "Raw wall_on_hub in \(key)")
        }

        let (projects, threads) = Self.make8Projects40Threads()
        let snap = Self.makeSnapshot(revision: 1, mode: .full, locale: .zhHans, projects: projects, threads: threads, queue: nil)
        let store = TVWallStore(initialLocale: .zhHans)
        let pairing = WallPairingController(locale: .zhHans)
        let scene = WallScene(colorScheme: .dark)

        // Instantiate every SwiftUI panel view to verify compile/layout contracts cleanly.
        _ = WallHeaderPanel(snapshot: snap, clockText: "14:00").body
        _ = WallProjectsPanel(projects: projects, locale: .zhHans).body
        _ = WallLiveThreadsPanel(snapshot: snap, spotlightIndex: 0).body
        _ = WallAmbientPanel(ambient: snap.ambientData, locale: .zhHans, clockText: "20:00").body
        _ = WallFooterQueuePanel(snapshot: snap, nowMs: 1_797_120_050_000).body
        _ = WallPairingView(pairing: pairing, store: store).body
        _ = WallRevokedView(pairing: pairing, store: store).body
        _ = WallOnHubGuidanceView(guidance: WallHubBlockedGuidance(title: "t", body: "b", wallURL: "https://hub/wall/")).body
        _ = WallRootView(store: store, pairing: pairing, scene: scene).body
    }

    // MARK: - Memory Helper

    private static func currentResidentMemoryBytes() -> UInt64 {
        var info = mach_task_basic_info()
        var count = mach_msg_type_number_t(MemoryLayout<mach_task_basic_info>.size / MemoryLayout<natural_t>.size)
        let kr: kern_return_t = withUnsafeMutablePointer(to: &info) { ptr in
            ptr.withMemoryRebound(to: integer_t.self, capacity: Int(count)) { intPtr in
                task_info(mach_task_self_, task_flavor_t(MACH_TASK_BASIC_INFO), intPtr, &count)
            }
        }
        return kr == KERN_SUCCESS ? info.resident_size : 1
    }
}
