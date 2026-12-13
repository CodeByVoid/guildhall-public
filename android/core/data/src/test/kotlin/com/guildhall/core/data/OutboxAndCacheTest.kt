package com.guildhall.core.data

import android.content.Context
import androidx.test.core.app.ApplicationProvider
import androidx.work.BackoffPolicy
import androidx.work.ListenableWorker
import androidx.work.NetworkType
import androidx.work.testing.TestListenableWorkerBuilder
import com.guildhall.core.data.db.GuildCacheDatabase
import com.guildhall.core.data.db.ThreadEventEntity
import com.guildhall.core.data.db.TopicCacheRepository
import com.guildhall.core.data.outbox.EmergencyActionForbiddenException
import com.guildhall.core.data.outbox.OutboxActionKind
import com.guildhall.core.data.outbox.OutboxFlushResult
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.outbox.OutboxRetryWorker
import com.guildhall.core.data.outbox.RoomOutboxStore
import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildErrorCode
import com.guildhall.core.model.ManualGuildClock
import kotlinx.coroutines.test.runTest
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.util.concurrent.TimeUnit

/**
 * Robolectric + Room + WorkManager tests verifying:
 * - Room cache snapshots, drafts, per-thread event trimming (2,000-event cap), and LRU thread eviction.
 * - Offline FIFO outbox ordering, transient error head-of-line preservation per thread,
 *   `already_exists/client_msg_id` idempotent completion, and refusal of emergency admin actions.
 * - WorkManager hourly retry worker constraints (`NetworkType.CONNECTED`, exponential 30 s backoff)
 *   and retry/success return behavior.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [36])
class OutboxAndCacheTest {

    private lateinit var context: Context
    private lateinit var db: GuildCacheDatabase

    @Before
    fun setUp() {
        context = ApplicationProvider.getApplicationContext()
        db = GuildCacheDatabase.createInMemory(context)
        OutboxRetryWorker.flushDelegate = null
    }

    @After
    fun tearDown() {
        OutboxRetryWorker.flushDelegate = null
        db.close()
    }

    @Test
    fun roomCacheEnforcesSnapshotsDraftsEventCapAndLruThreadEviction() = runTest {
        val repo = TopicCacheRepository(
            dao = db.topicCacheDao(),
            maxEventsPerThread = 5,
            maxCachedThreads = 3,
        )

        // Snapshots & drafts round-trip cleanly.
        repo.saveSnapshot("hub", 12L, byteArrayOf(1, 2, 3), 1_000L)
        val snap = repo.loadSnapshot("hub")!!
        assertEquals(12L, snap.seq)
        assertArrayEquals(byteArrayOf(1, 2, 3), snap.payload)

        repo.saveDraft("thr_1", "unsent draft text", 2_000L)
        assertEquals("unsent draft text", repo.loadDraft("thr_1")?.text)
        repo.saveDraft("thr_1", "", 2_500L)
        assertNull(repo.loadDraft("thr_1"))

        // Event cap keeps the newest `maxEventsPerThread` events by seq.
        val events = (1L..8L).map { seq ->
            ThreadEventEntity("thr_1", seq, "ev_$seq".toByteArray(), 1_000L + seq)
        }
        repo.appendThreadEvents("thr_1", events, openedAtMs = 1_000L)
        assertEquals(listOf(4L, 5L, 6L, 7L, 8L), repo.loadThreadEvents("thr_1").map { it.seq })

        // Opening 4 threads evicts the least recently opened thread (`thr_1` when maxCachedThreads=3).
        repo.appendThreadEvents("thr_2", listOf(ThreadEventEntity("thr_2", 1L, byteArrayOf(2), 2_000L)), 2_000L)
        repo.appendThreadEvents("thr_3", listOf(ThreadEventEntity("thr_3", 1L, byteArrayOf(3), 3_000L)), 3_000L)
        repo.appendThreadEvents("thr_4", listOf(ThreadEventEntity("thr_4", 1L, byteArrayOf(4), 4_000L)), 4_000L)

        assertTrue("Oldest thread thr_1 must be evicted", repo.loadThreadEvents("thr_1").isEmpty())
        assertEquals(1, repo.loadThreadEvents("thr_2").size)
        assertEquals(1, repo.loadThreadEvents("thr_3").size)
        assertEquals(1, repo.loadThreadEvents("thr_4").size)
    }

    @Test
    fun outboxFlushesStrictlyFifoHandlesAlreadyExistsAndRefusesEmergencyAdminActions() = runTest {
        val clock = ManualGuildClock(10_000L)
        val outbox = OutboxManager(RoomOutboxStore(db.outboxDao()), clock)

        // Emergency admin actions MUST be refused immediately (Dev Plan §2.7, §16.11).
        try {
            outbox.enqueueMessage(
                threadId = "thr_admin",
                text = "freeze hub",
                actionKind = OutboxActionKind.EMERGENCY_ADMIN_ACTION,
            )
            fail("Expected EmergencyActionForbiddenException")
        } catch (_: EmergencyActionForbiddenException) {
            // Expected.
        }
        assertEquals(0, outbox.pendingCount())

        // Enqueue 3 messages across 2 threads in typing order.
        val m1 = outbox.enqueueMessage("thr_a", "first A")
        clock.advanceBy(10L)
        val m2 = outbox.enqueueMessage("thr_a", "second A")
        clock.advanceBy(10L)
        val m3 = outbox.enqueueMessage("thr_b", "first B")
        assertEquals(3, outbox.pendingCount())

        // First flush: m1 fails transiently -> m2 (same thread) must NOT overtake m1,
        // while m3 (different thread) can still be sent!
        val sentOrder = mutableListOf<String>()
        val firstFlush = outbox.flushFifo { msg ->
            if (msg.clientMsgId == m1.clientMsgId) {
                throw GuildError(code = GuildErrorCode.UNAVAILABLE, reason = ErrorReason.HubRecovering, detailMessage = "starting")
            }
            sentOrder.add(msg.text)
        }
        assertEquals(1, firstFlush.sentCount)
        assertEquals(2, firstFlush.remainingCount)
        assertEquals(m1.clientMsgId, firstFlush.failedClientMsgId)
        assertEquals(listOf("first B"), sentOrder)

        // Second flush: m1 returns already_exists/client_msg_id (idempotent success), then m2 sends.
        val secondFlush = outbox.flushFifo { msg ->
            if (msg.clientMsgId == m1.clientMsgId) {
                throw GuildError(code = GuildErrorCode.ALREADY_EXISTS, reason = ErrorReason.ClientMsgId, detailMessage = "duplicate")
            }
            sentOrder.add(msg.text)
        }
        assertEquals(2, secondFlush.sentCount)
        assertEquals(0, secondFlush.remainingCount)
        assertNull(secondFlush.failedClientMsgId)
        assertEquals(listOf("first B", "second A"), sentOrder)
    }

    @Test
    fun outboxRetryWorkerHasHourlyConnectedConstraintsAndReturnsRetryOrSuccess() = runTest {
        val req = OutboxRetryWorker.buildHourlyRequest()
        val spec = req.workSpec
        assertEquals(NetworkType.CONNECTED, spec.constraints.requiredNetworkType)
        assertEquals(BackoffPolicy.EXPONENTIAL, spec.backoffPolicy)
        assertEquals(TimeUnit.SECONDS.toMillis(30L), spec.backoffDelayDuration)
        assertEquals(TimeUnit.HOURS.toMillis(1L), spec.intervalDuration)

        // When flush leaves a failed item, worker requests retry.
        OutboxRetryWorker.flushDelegate = {
            OutboxFlushResult(sentCount = 0, remainingCount = 1, failedClientMsgId = "msg_1")
        }
        val retryWorker = TestListenableWorkerBuilder<OutboxRetryWorker>(context).build()
        assertEquals(ListenableWorker.Result.retry(), retryWorker.doWork())

        // When flush succeeds with 0 remaining, worker succeeds.
        OutboxRetryWorker.flushDelegate = {
            OutboxFlushResult(sentCount = 1, remainingCount = 0, failedClientMsgId = null)
        }
        val okWorker = TestListenableWorkerBuilder<OutboxRetryWorker>(context).build()
        assertEquals(ListenableWorker.Result.success(), okWorker.doWork())
    }
}
