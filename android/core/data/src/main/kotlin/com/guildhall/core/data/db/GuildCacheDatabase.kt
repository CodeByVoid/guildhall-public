package com.guildhall.core.data.db

import android.content.Context
import androidx.room.ColumnInfo
import androidx.room.Dao
import androidx.room.Database
import androidx.room.Entity
import androidx.room.Index
import androidx.room.Insert
import androidx.room.OnConflictStrategy
import androidx.room.PrimaryKey
import androidx.room.Query
import androidx.room.Room
import androidx.room.RoomDatabase

@Entity(tableName = "topic_snapshot")
data class TopicSnapshotEntity(
    @PrimaryKey val topic: String,
    val seq: Long,
    val payload: ByteArray,
    @ColumnInfo(name = "updated_at") val updatedAt: Long,
) {
    override fun equals(other: Any?): Boolean =
        other is TopicSnapshotEntity && topic == other.topic && seq == other.seq &&
            payload.contentEquals(other.payload) && updatedAt == other.updatedAt

    override fun hashCode(): Int =
        31 * (31 * (31 * topic.hashCode() + seq.hashCode()) + payload.contentHashCode()) + updatedAt.hashCode()
}

@Entity(tableName = "thread_meta")
data class ThreadMetaEntity(
    @PrimaryKey @ColumnInfo(name = "thread_id") val threadId: String,
    @ColumnInfo(name = "last_opened_at") val lastOpenedAt: Long,
)

@Entity(
    tableName = "thread_event",
    primaryKeys = ["thread_id", "seq"],
    indices = [Index(value = ["thread_id", "seq"])],
)
data class ThreadEventEntity(
    @ColumnInfo(name = "thread_id") val threadId: String,
    val seq: Long,
    val payload: ByteArray,
    val at: Long,
) {
    override fun equals(other: Any?): Boolean =
        other is ThreadEventEntity && threadId == other.threadId && seq == other.seq &&
            payload.contentEquals(other.payload) && at == other.at

    override fun hashCode(): Int =
        31 * (31 * (31 * threadId.hashCode() + seq.hashCode()) + payload.contentHashCode()) + at.hashCode()
}

@Entity(tableName = "draft")
data class ThreadDraftEntity(
    @PrimaryKey @ColumnInfo(name = "thread_id") val threadId: String,
    val text: String,
    @ColumnInfo(name = "updated_at") val updatedAt: Long,
)

@Entity(
    tableName = "pending_message",
    indices = [
        Index(value = ["client_msg_id"], unique = true),
        Index(value = ["created_at", "id"]),
    ],
)
data class PendingMessageEntity(
    @PrimaryKey(autoGenerate = true) val id: Long = 0L,
    @ColumnInfo(name = "client_msg_id") val clientMsgId: String,
    @ColumnInfo(name = "thread_id") val threadId: String,
    val mode: String = "MESSAGE_MODE_QUEUE",
    val text: String,
    @ColumnInfo(name = "attachments_json") val attachmentsJson: String = "[]",
    @ColumnInfo(name = "created_at") val createdAt: Long,
    val attempts: Int = 0,
    @ColumnInfo(name = "last_error") val lastError: String = "",
)

@Entity(tableName = "kv")
data class KeyValueEntity(
    @PrimaryKey val key: String,
    val value: String,
    @ColumnInfo(name = "updated_at") val updatedAt: Long,
)

@Entity(tableName = "crash_queue")
data class CrashQueueEntity(
    @PrimaryKey(autoGenerate = true) val id: Long = 0L,
    @ColumnInfo(name = "payload_json") val payloadJson: String,
    @ColumnInfo(name = "created_at") val createdAt: Long,
)

@Dao
interface TopicCacheDao {
    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun saveSnapshot(entity: TopicSnapshotEntity)

    @Query("SELECT * FROM topic_snapshot WHERE topic = :topic")
    suspend fun loadSnapshot(topic: String): TopicSnapshotEntity?

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun touchThread(meta: ThreadMetaEntity)

    @Query("SELECT thread_id FROM thread_meta ORDER BY last_opened_at DESC")
    suspend fun listThreadIdsByRecency(): List<String>

    @Query("DELETE FROM thread_meta WHERE thread_id IN (:threadIds)")
    suspend fun deleteThreadMeta(threadIds: List<String>)

    @Query("DELETE FROM thread_event WHERE thread_id IN (:threadIds)")
    suspend fun deleteEventsForThreads(threadIds: List<String>)

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun insertEvents(events: List<ThreadEventEntity>)

    @Query("SELECT * FROM thread_event WHERE thread_id = :threadId ORDER BY seq ASC")
    suspend fun loadEvents(threadId: String): List<ThreadEventEntity>

    @Query(
        """
        DELETE FROM thread_event
        WHERE thread_id = :threadId
          AND seq NOT IN (
              SELECT seq FROM thread_event WHERE thread_id = :threadId ORDER BY seq DESC LIMIT :maxEvents
          )
        """,
    )
    suspend fun trimThreadEvents(threadId: String, maxEvents: Int)

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun saveDraft(draft: ThreadDraftEntity)

    @Query("SELECT * FROM draft WHERE thread_id = :threadId")
    suspend fun loadDraft(threadId: String): ThreadDraftEntity?

    @Query("DELETE FROM draft WHERE thread_id = :threadId")
    suspend fun deleteDraft(threadId: String)

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun putKv(entry: KeyValueEntity)

    @Query("SELECT value FROM kv WHERE `key` = :key")
    suspend fun getKv(key: String): String?
}

@Dao
interface OutboxDao {
    @Insert(onConflict = OnConflictStrategy.IGNORE)
    suspend fun insert(entity: PendingMessageEntity): Long

    @Query("SELECT * FROM pending_message ORDER BY created_at ASC, id ASC")
    suspend fun listAllFifo(): List<PendingMessageEntity>

    @Query("SELECT * FROM pending_message WHERE thread_id = :threadId ORDER BY created_at ASC, id ASC")
    suspend fun listByThreadFifo(threadId: String): List<PendingMessageEntity>

    @Query("DELETE FROM pending_message WHERE client_msg_id = :clientMsgId")
    suspend fun deleteByClientMsgId(clientMsgId: String)

    @Query("UPDATE pending_message SET attempts = attempts + 1, last_error = :error WHERE client_msg_id = :clientMsgId")
    suspend fun recordFailure(clientMsgId: String, error: String)

    @Query("SELECT COUNT(*) FROM pending_message")
    suspend fun count(): Int
}

@Dao
interface CrashQueueDao {
    @Insert
    suspend fun insert(entity: CrashQueueEntity): Long

    @Query("SELECT * FROM crash_queue ORDER BY created_at ASC, id ASC")
    suspend fun listOldestFirst(): List<CrashQueueEntity>

    @Query("DELETE FROM crash_queue WHERE id = :id")
    suspend fun deleteById(id: Long)

    @Query("DELETE FROM crash_queue")
    suspend fun deleteAll()

    @Query("DELETE FROM crash_queue WHERE created_at < :cutoffMs")
    suspend fun deleteOlderThan(cutoffMs: Long)

    @Query(
        """
        DELETE FROM crash_queue
        WHERE id NOT IN (
            SELECT id FROM crash_queue ORDER BY created_at DESC, id DESC LIMIT :maxItems
        )
        """,
    )
    suspend fun trimToMax(maxItems: Int)
}

/**
 * Local Room SQLite cache + outbox database (`cache.db`, Master Plan C31, Dev Plan §10.6).
 */
@Database(
    entities = [
        TopicSnapshotEntity::class,
        ThreadMetaEntity::class,
        ThreadEventEntity::class,
        ThreadDraftEntity::class,
        PendingMessageEntity::class,
        KeyValueEntity::class,
        CrashQueueEntity::class,
    ],
    version = 1,
    exportSchema = false,
)
abstract class GuildCacheDatabase : RoomDatabase() {
    abstract fun topicCacheDao(): TopicCacheDao
    abstract fun outboxDao(): OutboxDao
    abstract fun crashQueueDao(): CrashQueueDao

    companion object {
        const val DATABASE_NAME = "cache.db"
        const val DEFAULT_MAX_EVENTS_PER_THREAD = 2_000
        const val DEFAULT_MAX_CACHED_THREADS = 20
        const val LOW_MEMORY_MAX_CACHED_THREADS = 8

        fun create(context: Context): GuildCacheDatabase =
            Room.databaseBuilder(context.applicationContext, GuildCacheDatabase::class.java, DATABASE_NAME)
                .fallbackToDestructiveMigration(dropAllTables = true)
                .build()

        fun createInMemory(context: Context): GuildCacheDatabase =
            Room.inMemoryDatabaseBuilder(context.applicationContext, GuildCacheDatabase::class.java)
                .allowMainThreadQueries()
                .build()
    }
}

/**
 * Enforces the Dev Plan §2.7 / CR8 cache bounds (2,000 events per thread, 20 or 8 recent threads LRU).
 */
class TopicCacheRepository(
    private val dao: TopicCacheDao,
    private val maxEventsPerThread: Int = GuildCacheDatabase.DEFAULT_MAX_EVENTS_PER_THREAD,
    private val maxCachedThreads: Int = GuildCacheDatabase.DEFAULT_MAX_CACHED_THREADS,
) {
    suspend fun saveSnapshot(topic: String, seq: Long, payload: ByteArray, updatedAtMs: Long) {
        dao.saveSnapshot(TopicSnapshotEntity(topic, seq, payload, updatedAtMs))
    }

    suspend fun loadSnapshot(topic: String): TopicSnapshotEntity? = dao.loadSnapshot(topic)

    suspend fun appendThreadEvents(threadId: String, events: List<ThreadEventEntity>, openedAtMs: Long) {
        dao.touchThread(ThreadMetaEntity(threadId, openedAtMs))
        if (events.isNotEmpty()) {
            dao.insertEvents(events)
            dao.trimThreadEvents(threadId, maxEventsPerThread)
        }
        evictOldThreadsIfNeeded()
    }

    suspend fun loadThreadEvents(threadId: String): List<ThreadEventEntity> = dao.loadEvents(threadId)

    suspend fun saveDraft(threadId: String, text: String, updatedAtMs: Long) {
        if (text.isEmpty()) dao.deleteDraft(threadId)
        else dao.saveDraft(ThreadDraftEntity(threadId, text, updatedAtMs))
    }

    suspend fun loadDraft(threadId: String): ThreadDraftEntity? = dao.loadDraft(threadId)

    private suspend fun evictOldThreadsIfNeeded() {
        val ordered = dao.listThreadIdsByRecency()
        if (ordered.size > maxCachedThreads) {
            val victims = ordered.drop(maxCachedThreads)
            dao.deleteThreadMeta(victims)
            dao.deleteEventsForThreads(victims)
        }
    }
}
