// GuildHallIOSCore — Foreground-only WebSocket lifecycle (30s background grace period)
// and BGAppRefreshTask hourly outbox/queue/inbox refresh (WP-203, Dev Plan §9.7).

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitNet
import Observation
#if os(iOS) && canImport(UIKit)
import UIKit
#endif
#if os(iOS) && canImport(BackgroundTasks)
import BackgroundTasks
#endif

/// Scene lifecycle phase normalized across iOS/iPadOS and macOS test host.
public enum IOSAppPhase: String, Sendable, Equatable {
    case active
    case inactive
    case background
}

/// Abstract socket control seam so `BackgroundLifecycleManager` is deterministically testable.
public protocol SocketLifecycleController: Sendable {
    func connectAndReplay() async
    func closeForBackground() async
}

/// Abstract `BGAppRefreshTask` scheduler seam (real `BGTaskScheduler` on iOS, fake in Swift Testing).
public protocol BackgroundRefreshScheduling: Sendable {
    func register(taskIdentifier: String, handler: @escaping @Sendable () async -> Bool) -> Bool
    func scheduleNextRefresh(taskIdentifier: String, earliestIntervalSeconds: TimeInterval) throws
}

/// Outcome of one background refresh execution.
public struct BackgroundRefreshOutcome: Sendable, Equatable {
    public let flushedOutboxCount: Int
    public let refreshedQueue: Bool
    public let refreshedInbox: Bool
    public let succeeded: Bool

    public init(
        flushedOutboxCount: Int,
        refreshedQueue: Bool,
        refreshedInbox: Bool,
        succeeded: Bool
    ) {
        self.flushedOutboxCount = flushedOutboxCount
        self.refreshedQueue = refreshedQueue
        self.refreshedInbox = refreshedInbox
        self.succeeded = succeeded
    }
}

/// Default iOS `BGTaskScheduler` adapter (guarded with `#if os(iOS)`).
public final class SystemBackgroundRefreshScheduler: BackgroundRefreshScheduling, Sendable {
    public init() {}

    public func register(taskIdentifier: String, handler: @escaping @Sendable () async -> Bool) -> Bool {
        #if os(iOS) && canImport(BackgroundTasks)
        return BGTaskScheduler.shared.register(forTaskWithIdentifier: taskIdentifier, using: nil) { task in
            guard let refreshTask = task as? BGAppRefreshTask else {
                task.setTaskCompleted(success: false)
                return
            }
            let box = RefreshTaskBox(task: refreshTask)
            let work = Task {
                let ok = await handler()
                box.task.setTaskCompleted(success: ok)
            }
            refreshTask.expirationHandler = {
                work.cancel()
            }
        }
        #else
        _ = (taskIdentifier, handler)
        return true
        #endif
    }

    #if os(iOS) && canImport(BackgroundTasks)
    /// `BGAppRefreshTask` is not `Sendable`; the system hands it to exactly one launch handler and
    /// `setTaskCompleted(success:)` is documented as callable from any thread, so it is safe to move
    /// it into the completion task.
    private final class RefreshTaskBox: @unchecked Sendable {
        let task: BGAppRefreshTask
        init(task: BGAppRefreshTask) { self.task = task }
    }
    #endif

    public func scheduleNextRefresh(taskIdentifier: String, earliestIntervalSeconds: TimeInterval) throws {
        #if os(iOS) && canImport(BackgroundTasks)
        let request = BGAppRefreshTaskRequest(identifier: taskIdentifier)
        request.earliestBeginDate = Date(timeIntervalSinceNow: earliestIntervalSeconds)
        try BGTaskScheduler.shared.submit(request)
        #else
        _ = (taskIdentifier, earliestIntervalSeconds)
        #endif
    }
}

/// Manages WP-203 / Dev Plan §9.7 background rules:
/// - Socket open in foreground only; closes 30 s after entering background (`beginBackgroundTask` on iOS).
/// - Returning to foreground within 30 s cancels closure; returning after closure reconnects & replays without gaps.
/// - Registers & schedules `BGAppRefreshTask` (`com.guildhall.ios.refresh`) at most once per hour (3600 s)
///   to retry pending outbox messages and refresh build queue & inbox summaries.
@Observable
@MainActor
public final class BackgroundLifecycleManager {
    public static let defaultGracePeriodSeconds: TimeInterval = 30.0
    public static let refreshTaskIdentifier = "com.guildhall.ios.refresh"
    public static let minimumRefreshIntervalSeconds: TimeInterval = 3600.0 // Once per hour at most (§9.7)

    public private(set) var phase: IOSAppPhase = .active
    public private(set) var isSocketOpen: Bool = true
    public private(set) var socketClosedByBackgroundCount: Int = 0
    public private(set) var foregroundReconnectCount: Int = 0
    public private(set) var isRefreshTaskRegistered: Bool = false
    public private(set) var scheduledRefreshIntervals: [TimeInterval] = []
    public private(set) var lastRefreshOutcome: BackgroundRefreshOutcome?

    public let gracePeriodSeconds: TimeInterval
    private let socketController: any SocketLifecycleController
    private let refreshScheduler: any BackgroundRefreshScheduling
    private let sleepFn: @Sendable (TimeInterval) async -> Void
    private let refreshWork: @Sendable () async -> BackgroundRefreshOutcome

    private var graceTask: Task<Void, Never>?
    #if os(iOS) && canImport(UIKit)
    private var uiBackgroundTaskID: UIBackgroundTaskIdentifier = .invalid
    #endif

    public init(
        gracePeriodSeconds: TimeInterval = BackgroundLifecycleManager.defaultGracePeriodSeconds,
        socketController: any SocketLifecycleController,
        refreshScheduler: any BackgroundRefreshScheduling = SystemBackgroundRefreshScheduler(),
        sleepFn: @escaping @Sendable (TimeInterval) async -> Void = { seconds in
            guard seconds > 0 else { return }
            try? await Task.sleep(nanoseconds: UInt64(seconds * 1_000_000_000))
        },
        refreshWork: @escaping @Sendable () async -> BackgroundRefreshOutcome = {
            BackgroundRefreshOutcome(flushedOutboxCount: 0, refreshedQueue: true, refreshedInbox: true, succeeded: true)
        }
    ) {
        self.gracePeriodSeconds = gracePeriodSeconds
        self.socketController = socketController
        self.refreshScheduler = refreshScheduler
        self.sleepFn = sleepFn
        self.refreshWork = refreshWork
    }

    /// Registers `BGAppRefreshTask` (`com.guildhall.ios.refresh`) at app launch.
    @discardableResult
    public func registerBackgroundRefresh() -> Bool {
        guard !isRefreshTaskRegistered else { return true }
        let work = refreshWork
        let scheduler = refreshScheduler
        let interval = Self.minimumRefreshIntervalSeconds
        let taskID = Self.refreshTaskIdentifier
        let ok = scheduler.register(taskIdentifier: taskID) { [weak self] in
            let outcome = await work()
            await MainActor.run {
                self?.lastRefreshOutcome = outcome
            }
            try? scheduler.scheduleNextRefresh(taskIdentifier: taskID, earliestIntervalSeconds: interval)
            return outcome.succeeded
        }
        isRefreshTaskRegistered = ok
        return ok
    }

    /// Executes the registered background refresh workflow directly (invoked by `BGAppRefreshTask` or tests).
    @discardableResult
    public func performBackgroundRefreshNow() async -> BackgroundRefreshOutcome {
        let outcome = await refreshWork()
        lastRefreshOutcome = outcome
        scheduleNextBackgroundRefresh()
        return outcome
    }

    /// Schedules the next hourly `BGAppRefreshTask` (enforcing `>= 3600 s` per §9.7).
    public func scheduleNextBackgroundRefresh(requestedInterval: TimeInterval = minimumRefreshIntervalSeconds) {
        let enforced = max(Self.minimumRefreshIntervalSeconds, requestedInterval)
        try? refreshScheduler.scheduleNextRefresh(
            taskIdentifier: Self.refreshTaskIdentifier,
            earliestIntervalSeconds: enforced
        )
        scheduledRefreshIntervals.append(enforced)
    }

    /// Transitions scene phase and applies the 30-second background WebSocket grace period.
    public func handlePhaseChange(_ nextPhase: IOSAppPhase) async {
        phase = nextPhase
        switch nextPhase {
        case .background:
            beginBackgroundGraceCountdown()
            scheduleNextBackgroundRefresh()

        case .active:
            cancelBackgroundGraceCountdown()
            if !isSocketOpen {
                await socketController.connectAndReplay()
                isSocketOpen = true
                foregroundReconnectCount += 1
            }

        case .inactive:
            break
        }
    }

    /// Forces any pending grace-period task to finish (helper for deterministic tests).
    public func waitForPendingGraceClosure() async {
        await graceTask?.value
    }

    private func beginBackgroundGraceCountdown() {
        cancelBackgroundGraceCountdown()
        #if os(iOS) && canImport(UIKit)
        uiBackgroundTaskID = UIApplication.shared.beginBackgroundTask(withName: "GuildHallWebSocketGrace") { [weak self] in
            Task { @MainActor [weak self] in
                await self?.closeSocketAfterGrace()
            }
        }
        #endif

        let grace = gracePeriodSeconds
        let sleeper = sleepFn
        graceTask = Task { @MainActor [weak self] in
            await sleeper(grace)
            guard !Task.isCancelled else { return }
            guard let self, self.phase == .background else { return }
            await self.closeSocketAfterGrace()
        }
    }

    private func closeSocketAfterGrace() async {
        guard isSocketOpen else {
            endPlatformBackgroundTask()
            return
        }
        await socketController.closeForBackground()
        isSocketOpen = false
        socketClosedByBackgroundCount += 1
        endPlatformBackgroundTask()
    }

    private func cancelBackgroundGraceCountdown() {
        graceTask?.cancel()
        graceTask = nil
        endPlatformBackgroundTask()
    }

    private func endPlatformBackgroundTask() {
        #if os(iOS) && canImport(UIKit)
        if uiBackgroundTaskID != .invalid {
            UIApplication.shared.endBackgroundTask(uiBackgroundTaskID)
            uiBackgroundTaskID = .invalid
        }
        #endif
    }
}

/// Bridges `BackgroundLifecycleManager` to a live `GuildKitNet.StreamClient`.
public final class StreamClientSocketLifecycleAdapter: SocketLifecycleController, Sendable {
    private let streamClient: StreamClient

    public init(streamClient: StreamClient) {
        self.streamClient = streamClient
    }

    public func connectAndReplay() async {
        await streamClient.start()
    }

    public func closeForBackground() async {
        await streamClient.stop()
    }
}
