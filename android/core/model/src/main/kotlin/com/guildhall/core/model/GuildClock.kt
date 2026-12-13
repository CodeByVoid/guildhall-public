package com.guildhall.core.model

import java.util.concurrent.atomic.AtomicLong

/**
 * Thread-safe UTC millisecond clock abstraction (Dev Plan §2.4, §2.7).
 */
interface GuildClock {
    fun nowMs(): Long
}

/**
 * Real system wall-clock implementation.
 */
object SystemGuildClock : GuildClock {
    override fun nowMs(): Long = System.currentTimeMillis()
}

/**
 * Clock adjusted by `Welcome.server_time - local_time` so local window countdowns and
 * disconnect timers track hub time accurately (Dev Plan §2.7).
 */
class ServerOffsetClock(
    private val base: GuildClock = SystemGuildClock,
) : GuildClock {
    private val offsetMs = AtomicLong(0L)

    fun update(serverTimeMs: Long) {
        if (serverTimeMs <= 0L) return
        offsetMs.set(serverTimeMs - base.nowMs())
    }

    val currentOffsetMs: Long
        get() = offsetMs.get()

    override fun nowMs(): Long = base.nowMs() + offsetMs.get()
}

/**
 * Deterministic manual clock for JVM unit tests.
 */
class ManualGuildClock(initialMs: Long = 1_797_120_000_000L) : GuildClock {
    private val currentMs = AtomicLong(initialMs)

    override fun nowMs(): Long = currentMs.get()

    fun set(ms: Long) {
        currentMs.set(ms)
    }

    fun advanceBy(deltaMs: Long) {
        currentMs.addAndGet(deltaMs)
    }
}
