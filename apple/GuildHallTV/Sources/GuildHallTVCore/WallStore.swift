// GuildHallTVCore — Conformance-backed TVWallStore managing `wall` topic reduction,
// live per-device `wall_device.mode` (`full` default, `summary`, `ambient`), D2 privacy filtering,
// < 2 s admin mode-switch latency tracking, bounded pulses/ticker buffers, and StreamClient wiring.
// Spec: Dev Plan §12.3, §12.5, §12.10, WP-310; Master Plan C33, R51, D2; ADR 0455.

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// Snapshot of the projected, D2-filtered TV wall state consumed by `WallScene` and SwiftUI `Panels`.
public struct WallRenderSnapshot: Sendable, Equatable {
    public let revision: UInt64
    public let configuredMode: WallEffectiveMode
    public let effectiveMode: WallEffectiveMode
    public let locale: GuildLocale
    public let scope: String
    public let projects: [WallProjectState]
    public let threads: [WallThreadRenderItem]
    public let queue: WallQueueRenderInput?
    public let headerCounts: WallHeaderCounts
    public let pulses: [WallPulseEvent]
    public let tickerItems: [WallTickerItem]
    public let ambientData: WallAmbientData
    public let generatedAtMs: Int64
    public let connectionPhase: WallConnectionPhase

    public init(
        revision: UInt64,
        configuredMode: WallEffectiveMode,
        effectiveMode: WallEffectiveMode,
        locale: GuildLocale,
        scope: String,
        projects: [WallProjectState],
        threads: [WallThreadRenderItem],
        queue: WallQueueRenderInput?,
        headerCounts: WallHeaderCounts,
        pulses: [WallPulseEvent],
        tickerItems: [WallTickerItem],
        ambientData: WallAmbientData,
        generatedAtMs: Int64,
        connectionPhase: WallConnectionPhase
    ) {
        self.revision = revision
        self.configuredMode = configuredMode
        self.effectiveMode = effectiveMode
        self.locale = locale
        self.scope = scope
        self.projects = projects
        self.threads = threads
        self.queue = queue
        self.headerCounts = headerCounts
        self.pulses = pulses
        self.tickerItems = tickerItems
        self.ambientData = ambientData
        self.generatedAtMs = generatedAtMs
        self.connectionPhase = connectionPhase
    }
}

/// Conformance-backed reactive TV Wall store driven by `GuildKitState.WallReducer`.
/// Enforces D2 privacy exclusion, R51 `full` default, `< 2 s` mode switching, and bounded memory.
@Observable
@MainActor
public final class TVWallStore {
    /// Canonical `wall` topic reducer state (exact conformance with `13_wall_modes_and_privacy.json`).
    public private(set) var rawState: WallState = WallState()

    /// Device configured mode (`full` by default per R51 / Q24).
    public private(set) var configuredMode: WallEffectiveMode = .full

    /// Effective mode after applying the device's `ambient_start` evening schedule.
    public private(set) var effectiveMode: WallEffectiveMode = .full

    /// Device's configured evening ambient start (`"19:00"` by default; `nil` = never auto-switch).
    public private(set) var ambientStart: String? = WallConstants.defaultAmbientStart

    /// Fixed ambient end time (`"04:00"` nightly reload per Master Plan C33).
    public var ambientEnd: String = WallConstants.nightlyReloadTime

    /// Active wall display locale (`en` or `zh-Hans`).
    public private(set) var locale: GuildLocale = .en

    /// Current connection phase (synced with `WallPairingController`).
    public var connectionPhase: WallConnectionPhase = .unpaired

    /// Monotonically incremented whenever visible wall state changes (drives differential `WallScene` updates).
    public private(set) var stateRevision: UInt64 = 0

    /// Optional explicit private thread IDs excluded defensively in addition to `isPrivate` / `visibility`.
    public var privateThreadIDs: Set<String> = []

    /// Optional rich thread metadata injected alongside canonical `WallState` (filtered through D2 barrier).
    public private(set) var richThreads: [WallThreadRenderItem]?

    /// Optional extended build queue metadata (next 2 queued jobs with route labels, window end timestamp).
    public private(set) var extendedQueue: WallQueueRenderInput?

    /// Measured latency (ms) of the most recent mode switch (for `< 2 s` verification).
    public private(set) var lastModeSwitchLatencyMs: Double?

    /// Timestamp when a pending `Resync(permission_changed)` began, for latency measurement.
    private var pendingModeSwitchStartNs: UInt64?

    private var pulseBuffer = RingBuffer<WallPulseEvent>(capacity: WallConstants.maxPulses)
    private var tickerBuffer = RingBuffer<WallTickerItem>(capacity: WallConstants.maxTickerItems)

    private let nowProvider: @Sendable () -> Date
    private let calendar: Calendar
    private var streamClient: StreamClient?

    /// Optional async resync hook invoked immediately when a `Resync` frame arrives on topic `wall`.
    public var onResyncRequested: (@MainActor (_ reason: String) async -> Void)?

    public init(
        initialLocale: GuildLocale = .en,
        ambientStart: String? = WallConstants.defaultAmbientStart,
        ambientEnd: String = WallConstants.nightlyReloadTime,
        calendar: Calendar = .current,
        nowProvider: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.locale = initialLocale
        self.ambientStart = ambientStart
        self.ambientEnd = ambientEnd
        self.calendar = calendar
        self.nowProvider = nowProvider
        self.effectiveMode = AmbientSchedule.resolveEffectiveMode(
            configuredMode: .full,
            now: nowProvider(),
            ambientStart: ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )
    }

    // MARK: - Projected, D2-Safe Properties

    /// D2-filtered and mode-projected shared threads (`title` & `recent` stripped outside `.full`).
    public var visibleThreads: [WallThreadRenderItem] {
        let source: [WallThreadRenderItem]
        if let richThreads {
            source = richThreads
        } else {
            source = rawState.threads.map { WallThreadRenderItem(state: $0) }
        }
        return WallPrivacyFilter.filterAndProject(
            threads: source,
            effectiveMode: effectiveMode,
            privateThreadIDs: privateThreadIDs
        )
    }

    /// Capped shared projects list (`<= 8`).
    public var visibleProjects: [WallProjectState] {
        Array(rawState.projects.prefix(WallConstants.maxProjects))
    }

    /// Mode-projected build queue (`logTail` and `runningTitle` stripped outside `.full`).
    public var visibleQueue: WallQueueRenderInput? {
        let source: WallQueueRenderInput?
        if let extendedQueue {
            source = extendedQueue
        } else if let q = rawState.queue {
            source = WallQueueRenderInput(base: q)
        } else {
            source = nil
        }
        return WallPrivacyFilter.filterQueue(source, effectiveMode: effectiveMode)
    }

    public var pulses: [WallPulseEvent] {
        pulseBuffer.toArray()
    }

    /// Ticker items strictly bounded; in `summary`/`ambient` mode only non-text operational alerts appear.
    public var visibleTickerItems: [WallTickerItem] {
        let items = tickerBuffer.toArray()
        if effectiveMode == .full {
            return items
        }
        return items.filter(\.isAlert)
    }

    public var headerCounts: WallHeaderCounts {
        WallFormatting.computeHeaderCounts(projects: visibleProjects, sharedThreads: visibleThreads)
    }

    /// Complete immutable render snapshot passed to `WallScene` and SwiftUI `Panels`.
    public func makeRenderSnapshot(at date: Date? = nil) -> WallRenderSnapshot {
        let now = date ?? nowProvider()
        let projects = visibleProjects
        let threads = visibleThreads
        let queue = visibleQueue
        let ambient = WallFormatting.deriveAmbientData(
            projects: projects,
            sharedThreads: threads,
            queue: queue,
            nowDate: now,
            locale: locale,
            timeZone: calendar.timeZone
        )
        return WallRenderSnapshot(
            revision: stateRevision,
            configuredMode: configuredMode,
            effectiveMode: effectiveMode,
            locale: locale,
            scope: rawState.scope.isEmpty ? "all" : rawState.scope,
            projects: projects,
            threads: threads,
            queue: queue,
            headerCounts: WallFormatting.computeHeaderCounts(projects: projects, sharedThreads: threads),
            pulses: pulses,
            tickerItems: visibleTickerItems,
            ambientData: ambient,
            generatedAtMs: rawState.generatedAt > 0 ? rawState.generatedAt : Int64(now.timeIntervalSince1970 * 1000),
            connectionPhase: connectionPhase
        )
    }

    // MARK: - Conformance Frame Reduction & Live Mode Switching

    /// Applies one `ServerFrame` through the exact conformance reducer `GuildKitState.WallReducer.reduce`.
    @discardableResult
    public func applyFrame(_ frame: Guildhall_V1_ServerFrame) -> WallState {
        let previousThreads = Set(rawState.threads.map(\.threadID))
        let previousMode = effectiveMode
        let hadSnapshot = rawState.base.hasSnapshot

        let next = WallReducer.reduce(rawState, frame: frame)
        rawState = next

        // When a fresh snapshot or wall.updated arrives, drop any stale richThreads override unless re-supplied.
        if next.base.lastOutcome == .snapshot || next.base.lastOutcome == .applied {
            richThreads = nil
            if let q = next.queue, var ext = extendedQueue {
                ext.base = q
                extendedQueue = ext
            }
        }

        if !next.language.isEmpty {
            locale = GuildLocale.resolve(next.language)
        }
        if !next.mode.isEmpty {
            configuredMode = WallEffectiveMode.normalize(next.mode)
        }

        let now = nowProvider()
        effectiveMode = AmbientSchedule.resolveEffectiveMode(
            configuredMode: configuredMode,
            now: now,
            ambientStart: ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )

        // Track mode-switch latency when transitioning from Resync or live wall.updated.
        if next.base.lastOutcome == .resync {
            pendingModeSwitchStartNs = DispatchTime.now().uptimeNanoseconds
            let reason = next.base.resyncReason
            if let hook = onResyncRequested {
                Task { @MainActor in
                    await hook(reason)
                }
            }
        } else if previousMode != effectiveMode || (pendingModeSwitchStartNs != nil && next.base.lastOutcome == .snapshot) {
            if let startNs = pendingModeSwitchStartNs {
                let elapsedNs = DispatchTime.now().uptimeNanoseconds &- startNs
                lastModeSwitchLatencyMs = Double(elapsedNs) / 1_000_000.0
                pendingModeSwitchStartNs = nil
            } else {
                lastModeSwitchLatencyMs = 0.0
            }
        }

        // Emit bounded pulse events for newly appearing shared threads.
        if hadSnapshot && next.base.hasSnapshot {
            let nowMs = Int64(now.timeIntervalSince1970 * 1000)
            for t in next.threads where !previousThreads.contains(t.threadID) && !privateThreadIDs.contains(t.threadID) {
                recordPulse(WallPulseEvent(
                    id: "pulse_\(t.threadID)_\(nowMs)",
                    threadID: t.threadID,
                    kind: .threadStarted,
                    atMs: nowMs
                ))
            }
        }

        stateRevision &+= 1
        return next
    }

    /// Wraps a `Guildhall_V1_WallSnapshot` into a canonical `ServerFrame.snapshot` and reduces it.
    @discardableResult
    public func applySnapshotProto(_ snapshot: Guildhall_V1_WallSnapshot, seq: Int64? = nil) -> WallState {
        let nextSeq = max(rawState.base.lastSeq, seq ?? 1)
        var snapFrame = Guildhall_V1_Snapshot()
        snapFrame.topic = StreamTopic.wall
        snapFrame.seq = nextSeq
        snapFrame.wall = snapshot
        var frame = Guildhall_V1_ServerFrame()
        frame.snapshot = snapFrame
        return applyFrame(frame)
    }

    /// Applies an admin mode change (`full` / `summary` / `ambient`) immediately with latency measurement.
    public func applyAdminModeSwitch(_ newMode: WallEffectiveMode, startedAtUptimeNs: UInt64? = nil) {
        let startNs = startedAtUptimeNs ?? pendingModeSwitchStartNs ?? DispatchTime.now().uptimeNanoseconds
        configuredMode = newMode
        rawState.mode = newMode.protoEnumName
        if newMode != .full {
            // Strip text from raw state in lockstep with WallReducer semantics.
            rawState.threads = rawState.threads.map { t in
                var copy = t
                copy.recent = []
                if newMode == .ambient {
                    copy.title = ""
                }
                return copy
            }
            if var q = rawState.queue {
                q.logTail = []
                rawState.queue = q
            }
        }
        effectiveMode = AmbientSchedule.resolveEffectiveMode(
            configuredMode: configuredMode,
            now: nowProvider(),
            ambientStart: ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )
        let elapsedNs = DispatchTime.now().uptimeNanoseconds &- startNs
        lastModeSwitchLatencyMs = Double(elapsedNs) / 1_000_000.0
        pendingModeSwitchStartNs = nil
        stateRevision &+= 1
    }

    /// Updates per-device configuration (mode, ambientStart, locale) from pairing or P18 › Walls.
    public func applyDeviceConfiguration(
        mode: WallEffectiveMode? = nil,
        ambientStart: String?? = nil,
        locale: GuildLocale? = nil
    ) {
        if let mode {
            configuredMode = mode
        }
        if let ambientStart {
            self.ambientStart = ambientStart
        }
        if let locale {
            self.locale = locale
        }
        effectiveMode = AmbientSchedule.resolveEffectiveMode(
            configuredMode: configuredMode,
            now: nowProvider(),
            ambientStart: self.ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )
        stateRevision &+= 1
    }

    /// Re-evaluates automatic evening ambient schedule at `atDate` (default current clock).
    @discardableResult
    public func evaluateAmbientClock(at date: Date? = nil) -> WallEffectiveMode {
        let next = AmbientSchedule.resolveEffectiveMode(
            configuredMode: configuredMode,
            now: date ?? nowProvider(),
            ambientStart: ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )
        if next != effectiveMode {
            effectiveMode = next
            stateRevision &+= 1
        }
        return next
    }

    /// Restores a cached snapshot for `< 2.0 s` first frame while stream reconnects.
    public func restoreCachedState(_ cached: WallState) {
        guard cached.base.topic == StreamTopic.wall, cached.base.hasSnapshot else { return }
        var restored = cached
        restored.base.needsResync = false
        rawState = restored
        if !restored.mode.isEmpty {
            configuredMode = WallEffectiveMode.normalize(restored.mode)
        }
        if !restored.language.isEmpty {
            locale = GuildLocale.resolve(restored.language)
        }
        effectiveMode = AmbientSchedule.resolveEffectiveMode(
            configuredMode: configuredMode,
            now: nowProvider(),
            ambientStart: ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )
        stateRevision &+= 1
    }

    /// Injects rich thread metadata (e.g. step labels, waiting kinds, or D2 test threads) cleanly
    /// through the D2 filter pipeline while preserving canonical reducer state.
    public func setRichThreads(_ threads: [WallThreadRenderItem]?) {
        richThreads = threads
        stateRevision &+= 1
    }

    /// Injects extended queue metadata (running job + next 2 queued jobs with route labels).
    public func setExtendedQueue(_ queue: WallQueueRenderInput?) {
        extendedQueue = queue
        if let q = queue {
            rawState.queue = q.base
        }
        stateRevision &+= 1
    }

    /// Records a bounded event pulse (`<= 32` ring capacity).
    public func recordPulse(_ event: WallPulseEvent) {
        guard !privateThreadIDs.contains(event.threadID) else { return }
        pulseBuffer.push(event)
        stateRevision &+= 1
    }

    /// Records a bounded live ticker or operational alert item (`<= 16` ring capacity).
    public func recordTickerItem(_ item: WallTickerItem) {
        var clean = item
        clean.text = WallFormatting.truncate(WallOutputSanitizer.sanitize(item.text), maxChars: 120)
        tickerBuffer.push(clean)
        stateRevision &+= 1
    }

    /// Connects a dedicated `GuildKitNet.StreamClient` subscribed strictly to topic `"wall"`.
    public func connectStream(
        hubBaseURL: URL,
        appVersion: String = "1.0.0-tvos",
        transport: any WebSocketTransport = URLSessionWebSocketTransport(),
        tokenProvider: @escaping StreamClient.TokenProvider,
        onStateChange: (@MainActor (StreamConnectionState) -> Void)? = nil
    ) async {
        await disconnectStream()
        let config = StreamClientConfig(
            streamURL: StreamClientConfig.streamURL(fromHubURL: hubBaseURL),
            appVersion: appVersion,
            language: locale.rawValue
        )
        let client = StreamClient(
            config: config,
            transport: transport,
            tokenProvider: tokenProvider,
            onFrame: { [weak self] frame in
                await MainActor.run {
                    _ = self?.applyFrame(frame)
                }
            },
            onState: { [weak self] state in
                await MainActor.run {
                    guard let self else { return }
                    switch state {
                    case .connected: self.connectionPhase = .connected
                    case .connecting: self.connectionPhase = self.rawState.base.hasSnapshot ? .reconnecting : .connecting
                    case .reconnecting: self.connectionPhase = .reconnecting
                    case .revoked: self.connectionPhase = .revoked
                    case .disconnected: break
                    }
                    onStateChange?(state)
                }
            }
        )
        streamClient = client
        await client.start()
        await client.subscribe(topic: StreamTopic.wall, fromSeq: rawState.base.lastSeq)
    }

    public func disconnectStream() async {
        if let client = streamClient {
            await client.stop()
            streamClient = nil
        }
    }

    /// Clears all state, pulses, ticker items, and mode overrides cleanly (called on revoke / nightly reload).
    public func reset() {
        rawState = WallState()
        configuredMode = .full
        effectiveMode = AmbientSchedule.resolveEffectiveMode(
            configuredMode: .full,
            now: nowProvider(),
            ambientStart: ambientStart,
            ambientEnd: ambientEnd,
            calendar: calendar
        )
        richThreads = nil
        extendedQueue = nil
        pendingModeSwitchStartNs = nil
        pulseBuffer.clear()
        tickerBuffer.clear()
        stateRevision &+= 1
    }
}
