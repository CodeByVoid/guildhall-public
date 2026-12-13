package com.guildhall.core.data.outbox

import com.guildhall.core.data.db.OutboxDao
import com.guildhall.core.data.db.PendingMessageEntity
import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildErrorCode
import com.guildhall.core.model.GuildUUIDv7
import com.guildhall.core.model.SystemGuildClock
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

enum class OutboxActionKind {
    MESSAGE,
    EMERGENCY_ADMIN_ACTION,
}

class EmergencyActionForbiddenException : IllegalStateException(
    "Emergency admin actions are live-only and must never be queued in the offline outbox (Dev Plan §2.7, §16.11).",
)

data class PendingOutboxMessage(
    val id: Long = 0L,
    val clientMsgId: String,
    val threadId: String,
    val mode: String = "MESSAGE_MODE_QUEUE",
    val text: String,
    val attachmentsJson: String = "[]",
    val createdAt: Long,
    val attempts: Int = 0,
    val lastError: String = "",
)

interface OutboxStore {
    suspend fun enqueue(message: PendingOutboxMessage)
    suspend fun listFifo(): List<PendingOutboxMessage>
    suspend fun remove(clientMsgId: String)
    suspend fun markFailed(clientMsgId: String, error: String)
    suspend fun pendingCount(): Int
}

class RoomOutboxStore(private val dao: OutboxDao) : OutboxStore {
    override suspend fun enqueue(message: PendingOutboxMessage) {
        dao.insert(
            PendingMessageEntity(
                clientMsgId = message.clientMsgId,
                threadId = message.threadId,
                mode = message.mode,
                text = message.text,
                attachmentsJson = message.attachmentsJson,
                createdAt = message.createdAt,
                attempts = message.attempts,
                lastError = message.lastError,
            ),
        )
    }

    override suspend fun listFifo(): List<PendingOutboxMessage> =
        dao.listAllFifo().map {
            PendingOutboxMessage(
                id = it.id,
                clientMsgId = it.clientMsgId,
                threadId = it.threadId,
                mode = it.mode,
                text = it.text,
                attachmentsJson = it.attachmentsJson,
                createdAt = it.createdAt,
                attempts = it.attempts,
                lastError = it.lastError,
            )
        }

    override suspend fun remove(clientMsgId: String) {
        dao.deleteByClientMsgId(clientMsgId)
    }

    override suspend fun markFailed(clientMsgId: String, error: String) {
        dao.recordFailure(clientMsgId, error)
    }

    override suspend fun pendingCount(): Int = dao.count()
}

class InMemoryOutboxStore : OutboxStore {
    private val mutex = Mutex()
    private val items = mutableListOf<PendingOutboxMessage>()
    private var nextId = 1L

    override suspend fun enqueue(message: PendingOutboxMessage) = mutex.withLock {
        if (items.any { it.clientMsgId == message.clientMsgId }) return@withLock
        items.add(message.copy(id = nextId++))
    }

    override suspend fun listFifo(): List<PendingOutboxMessage> = mutex.withLock {
        items.sortedWith(compareBy<PendingOutboxMessage>({ it.createdAt }, { it.id }))
    }

    override suspend fun remove(clientMsgId: String) = mutex.withLock {
        items.removeAll { it.clientMsgId == clientMsgId }
        Unit
    }

    override suspend fun markFailed(clientMsgId: String, error: String) = mutex.withLock {
        val idx = items.indexOfFirst { it.clientMsgId == clientMsgId }
        if (idx >= 0) {
            items[idx] = items[idx].copy(attempts = items[idx].attempts + 1, lastError = error)
        }
    }

    override suspend fun pendingCount(): Int = mutex.withLock { items.size }
}

data class OutboxFlushResult(
    val sentCount: Int,
    val remainingCount: Int,
    val failedClientMsgId: String? = null,
)

/**
 * Offline FIFO message outbox (Master Plan C27 `OutboxActor`, CR4; Dev Plan §2.7, §10.7).
 * - Stores ONLY unsent user messages with their `client_msg_id` (UUIDv7).
 * - Refuses emergency admin actions outright ([EmergencyActionForbiddenException]).
 * - Flushes strictly in FIFO `(createdAt, id)` typing order per thread; stops flushing that thread on
 *   transient error so later messages never overtake an earlier unsent message.
 * - Treats `already_exists/client_msg_id` as idempotent success.
 */
class OutboxManager(
    private val store: OutboxStore,
    private val clock: GuildClock = SystemGuildClock,
) {
    private val flushMutex = Mutex()

    suspend fun enqueueMessage(
        threadId: String,
        text: String,
        mode: String = "MESSAGE_MODE_QUEUE",
        attachmentsJson: String = "[]",
        actionKind: OutboxActionKind = OutboxActionKind.MESSAGE,
        clientMsgId: String = GuildUUIDv7.generate(clock.nowMs()),
    ): PendingOutboxMessage {
        if (actionKind == OutboxActionKind.EMERGENCY_ADMIN_ACTION) {
            throw EmergencyActionForbiddenException()
        }
        val entry = PendingOutboxMessage(
            clientMsgId = clientMsgId,
            threadId = threadId,
            mode = mode,
            text = text,
            attachmentsJson = attachmentsJson,
            createdAt = clock.nowMs(),
        )
        store.enqueue(entry)
        return entry
    }

    suspend fun pendingMessages(): List<PendingOutboxMessage> = store.listFifo()

    suspend fun pendingCount(): Int = store.pendingCount()

    suspend fun flushFifo(
        sender: suspend (PendingOutboxMessage) -> Unit,
    ): OutboxFlushResult = flushMutex.withLock {
        val pending = store.listFifo()
        var sent = 0
        var firstFailedId: String? = null
        val blockedThreads = mutableSetOf<String>()

        for (msg in pending) {
            if (blockedThreads.contains(msg.threadId)) continue
            try {
                sender(msg)
                store.remove(msg.clientMsgId)
                sent++
            } catch (err: GuildError) {
                if (err.code == GuildErrorCode.ALREADY_EXISTS && err.reason == ErrorReason.ClientMsgId) {
                    store.remove(msg.clientMsgId)
                    sent++
                } else {
                    store.markFailed(msg.clientMsgId, err.detailMessage)
                    blockedThreads.add(msg.threadId)
                    if (firstFailedId == null) firstFailedId = msg.clientMsgId
                }
            } catch (t: Throwable) {
                store.markFailed(msg.clientMsgId, t.message ?: t::class.java.simpleName)
                blockedThreads.add(msg.threadId)
                if (firstFailedId == null) firstFailedId = msg.clientMsgId
            }
        }
        OutboxFlushResult(
            sentCount = sent,
            remainingCount = store.pendingCount(),
            failedClientMsgId = firstFailedId,
        )
    }
}
