// GuildKitCore — Clocks and server-time offset tracking.
// Spec: Dev Plan §2.4, §2.7, §7.3 (server_time offset for local window countdowns).

import Foundation

/// Thread-safe UTC millisecond clock abstraction.
public protocol GuildClock: Sendable {
    func nowMs() -> Int64
}

extension GuildClock {
    public func nowDate() -> Date {
        Date(timeIntervalSince1970: Double(nowMs()) / 1000.0)
    }
}

/// Real wall-clock implementation.
public struct SystemGuildClock: GuildClock, Sendable {
    public init() {}

    public func nowMs() -> Int64 {
        Int64((Date().timeIntervalSince1970 * 1000.0).rounded())
    }
}

/// Clock adjusted by the `Welcome.server_time - local_time` offset (Dev Plan §2.7).
public final class ServerOffsetClock: GuildClock, @unchecked Sendable {
    private let base: any GuildClock
    private let lock = NSLock()
    private var offsetMs: Int64 = 0

    public init(base: any GuildClock = SystemGuildClock()) {
        self.base = base
    }

    public func update(serverTimeMs: Int64) {
        let local = base.nowMs()
        lock.lock()
        offsetMs = serverTimeMs - local
        lock.unlock()
    }

    public var currentOffsetMs: Int64 {
        lock.lock()
        defer { lock.unlock() }
        return offsetMs
    }

    public func nowMs() -> Int64 {
        lock.lock()
        let off = offsetMs
        lock.unlock()
        return base.nowMs() + off
    }
}

/// Deterministic manual clock for unit tests.
public final class ManualGuildClock: GuildClock, @unchecked Sendable {
    private let lock = NSLock()
    private var currentMs: Int64

    public init(initialMs: Int64 = 1_797_120_000_000) {
        self.currentMs = initialMs
    }

    public func nowMs() -> Int64 {
        lock.lock()
        defer { lock.unlock() }
        return currentMs
    }

    public func set(ms: Int64) {
        lock.lock()
        currentMs = ms
        lock.unlock()
    }

    public func advance(byMs delta: Int64) {
        lock.lock()
        currentMs += delta
        lock.unlock()
    }
}
