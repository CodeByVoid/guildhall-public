// GuildHallTVCore — Automatic evening ambient schedule (`ambient_start`, default 19:00)
// and fixed nightly clean reload timer (`04:00` local time, independent of exclusive window).
// Spec: Dev Plan §12.7, §12.8, WP-310; Master Plan C33; ADR 0455.

import Foundation

/// Pure local-time schedule evaluator for automatic evening ambient mode.
public enum AmbientSchedule {
    /// Parses `HH:MM` (`00:00`...`23:59`) into minutes since midnight, returning `nil` if invalid.
    public static func parseHHMM(_ raw: String?) -> Int? {
        guard let raw else { return nil }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = trimmed.split(separator: ":", omittingEmptySubsequences: false)
        guard parts.count == 2,
              (1...2).contains(parts[0].count),
              parts[1].count == 2,
              let hour = Int(parts[0]),
              let minute = Int(parts[1]),
              (0...23).contains(hour),
              (0...59).contains(minute)
        else {
            return nil
        }
        return hour * 60 + minute
    }

    /// Returns `true` when `now` in `calendar` falls inside `[ambientStart, ambientEnd)`
    /// (supports midnight wrap such as `19:00` -> `04:00`). Returns `false` when `ambientStart` is `nil`/empty.
    public static func isInAmbientWindow(
        now: Date,
        ambientStart: String? = WallConstants.defaultAmbientStart,
        ambientEnd: String = WallConstants.nightlyReloadTime,
        calendar: Calendar = .current
    ) -> Bool {
        guard let ambientStart,
              !ambientStart.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              let startMin = parseHHMM(ambientStart),
              let endMin = parseHHMM(ambientEnd),
              startMin != endMin
        else {
            return false
        }
        let comps = calendar.dateComponents([.hour, .minute], from: now)
        let nowMin = (comps.hour ?? 0) * 60 + (comps.minute ?? 0)
        if startMin < endMin {
            return nowMin >= startMin && nowMin < endMin
        }
        // Midnight wrap (e.g. 19:00 -> 04:00).
        return nowMin >= startMin || nowMin < endMin
    }

    /// Resolves effective wall mode for a device at `now`:
    /// - Configured `.ambient` stays `.ambient` all day.
    /// - Configured `.full` or `.summary` automatically switches to `.ambient` during
    ///   `[ambientStart, ambientEnd)` unless `ambientStart` is explicitly `nil`/empty ("Never").
    public static func resolveEffectiveMode(
        configuredMode: WallEffectiveMode,
        now: Date,
        ambientStart: String? = WallConstants.defaultAmbientStart,
        ambientEnd: String = WallConstants.nightlyReloadTime,
        calendar: Calendar = .current
    ) -> WallEffectiveMode {
        if configuredMode == .ambient {
            return .ambient
        }
        if isInAmbientWindow(now: now, ambientStart: ambientStart, ambientEnd: ambientEnd, calendar: calendar) {
            return .ambient
        }
        return configuredMode
    }
}

/// Snapshot of a computed next nightly reload deadline.
public struct NightlyReloadPlan: Sendable, Equatable {
    public let targetHHMM: String
    public let scheduledFor: Date
    public let delaySeconds: TimeInterval

    public init(targetHHMM: String, scheduledFor: Date, delaySeconds: TimeInterval) {
        self.targetHHMM = targetHHMM
        self.scheduledFor = scheduledFor
        self.delaySeconds = delaySeconds
    }
}

/// Schedules a clean nightly wall reload at `04:00` local time (fixed clock time, independent
/// of the configurable exclusive heavy-job window) with a guard preventing reload loops.
@MainActor
public final class NightlyReloadScheduler {
    public let targetHHMM: String
    public let minGuardSeconds: TimeInterval
    private let calendar: Calendar
    private let nowProvider: @Sendable () -> Date
    private var reloadTask: Task<Void, Never>?
    public private(set) var currentPlan: NightlyReloadPlan?
    public private(set) var triggerCount: Int = 0
    public private(set) var lastTriggeredAt: Date?
    private var onReload: (@MainActor () -> Void)?

    public init(
        targetHHMM: String = WallConstants.nightlyReloadTime,
        minGuardSeconds: TimeInterval = 1.0,
        calendar: Calendar = .current,
        nowProvider: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.targetHHMM = targetHHMM
        self.minGuardSeconds = max(0.01, minGuardSeconds)
        self.calendar = calendar
        self.nowProvider = nowProvider
    }

    /// Pure calculation of the next nightly reload occurrence strictly after `now + minGuardSeconds`.
    public static func computeNextReload(
        from now: Date,
        targetHHMM: String = WallConstants.nightlyReloadTime,
        minGuardSeconds: TimeInterval = 1.0,
        calendar: Calendar = .current
    ) -> NightlyReloadPlan {
        let targetMinutes = AmbientSchedule.parseHHMM(targetHHMM)
            ?? AmbientSchedule.parseHHMM(WallConstants.nightlyReloadTime)
            ?? 240
        let targetHour = targetMinutes / 60
        let targetMinute = targetMinutes % 60
        let guardInterval = max(0.01, minGuardSeconds)

        var comps = calendar.dateComponents([.year, .month, .day], from: now)
        comps.hour = targetHour
        comps.minute = targetMinute
        comps.second = 0
        comps.nanosecond = 0

        var candidate = calendar.date(from: comps) ?? now.addingTimeInterval(3600)
        if candidate.timeIntervalSince(now) < guardInterval {
            candidate = calendar.date(byAdding: .day, value: 1, to: candidate) ?? candidate.addingTimeInterval(86_400)
        }
        return NightlyReloadPlan(
            targetHHMM: targetHHMM,
            scheduledFor: candidate,
            delaySeconds: max(guardInterval, candidate.timeIntervalSince(now))
        )
    }

    /// Arms a one-shot timer for the next nightly reload and returns the computed schedule.
    @discardableResult
    public func arm(onReload: @escaping @MainActor () -> Void) -> NightlyReloadPlan {
        cancel()
        self.onReload = onReload
        let plan = Self.computeNextReload(
            from: nowProvider(),
            targetHHMM: targetHHMM,
            minGuardSeconds: minGuardSeconds,
            calendar: calendar
        )
        self.currentPlan = plan
        let sleepNs = UInt64(min(plan.delaySeconds, 86_400 * 2) * 1_000_000_000)
        reloadTask = Task { @MainActor [weak self] in
            do {
                try await Task.sleep(nanoseconds: sleepNs)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            self.fireReload(at: self.nowProvider())
        }
        return plan
    }

    /// Evaluates whether the scheduled `04:00` deadline has been reached for deterministic clock tests.
    @discardableResult
    public func evaluate(at now: Date) -> Bool {
        guard let plan = currentPlan else { return false }
        guard now >= plan.scheduledFor else { return false }
        fireReload(at: now)
        return true
    }

    public func cancel() {
        reloadTask?.cancel()
        reloadTask = nil
    }

    private func fireReload(at now: Date) {
        reloadTask?.cancel()
        reloadTask = nil
        triggerCount += 1
        lastTriggeredAt = now
        let handler = onReload
        // Re-plan for tomorrow so repeated evaluations at the same instant never loop.
        currentPlan = Self.computeNextReload(
            from: now,
            targetHHMM: targetHHMM,
            minGuardSeconds: minGuardSeconds,
            calendar: calendar
        )
        handler?()
    }
}

/// Evaluates 8-hour soak memory stability (`<= 5%` growth budget per Master Plan C33 / Dev Plan §12.8).
public struct SoakMemoryMonitor: Sendable, Equatable {
    public let baselineBytes: UInt64
    public private(set) var peakBytes: UInt64
    public private(set) var latestBytes: UInt64

    public init(baselineBytes: UInt64) {
        let safeBase = max(1, baselineBytes)
        self.baselineBytes = safeBase
        self.peakBytes = safeBase
        self.latestBytes = safeBase
    }

    public mutating func recordSample(bytes: UInt64) {
        latestBytes = bytes
        if bytes > peakBytes {
            peakBytes = bytes
        }
    }

    /// Fractional memory growth above baseline (0.0 when latest <= baseline).
    public var growthRatio: Double {
        guard latestBytes > baselineBytes else { return 0.0 }
        return Double(latestBytes - baselineBytes) / Double(baselineBytes)
    }

    /// Master Plan C33: growth exceeding 5% over 8 hours triggers an early clean reload at the next quiet minute.
    public var shouldTriggerEarlyReload: Bool {
        growthRatio > WallConstants.soakMaxMemoryGrowthRatio
    }
}
