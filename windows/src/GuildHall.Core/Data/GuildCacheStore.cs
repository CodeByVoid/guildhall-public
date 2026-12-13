// Local SQLite cache store using Microsoft.Data.Sqlite (Dev Plan §2.7, §8.2, §8.6, WP-150).
// Enforces <= 2,000 recent events per thread and <= 20 recently opened threads (LRU eviction).
// Default location: %LOCALAPPDATA%\GuildHall\cache.sqlite.

using Microsoft.Data.Sqlite;

namespace GuildHall.Core.Data;

/// <summary>Cached topic snapshot row (<c>topic_snapshot</c>).</summary>
public sealed record CachedTopicSnapshot(
    string Topic,
    long Seq,
    byte[] Payload,
    long UpdatedAt);

/// <summary>Cached thread event row (<c>thread_event</c>).</summary>
public sealed record CachedThreadEvent(
    string ThreadId,
    long Seq,
    byte[] Payload,
    long At);

/// <summary>Cached composer draft row (<c>draft</c>).</summary>
public sealed record ThreadDraft(
    string ThreadId,
    string Text,
    long UpdatedAt);

/// <summary>
/// Thread-safe <c>Microsoft.Data.Sqlite</c> local cache and KV database for Windows
/// (<c>%LOCALAPPDATA%\GuildHall\cache.sqlite</c>).
/// </summary>
public sealed class GuildCacheStore : IDisposable
{
    public const int DefaultMaxEventsPerThread = 2_000;
    public const int DefaultMaxCachedThreads = 20;

    private readonly SqliteConnection _connection;
    private readonly object _gate = new();
    private bool _disposed;

    public GuildCacheStore(
        string? databasePath = null,
        int maxEventsPerThread = DefaultMaxEventsPerThread,
        int maxCachedThreads = DefaultMaxCachedThreads)
    {
        if (maxEventsPerThread <= 0)
        {
            throw new ArgumentOutOfRangeException(nameof(maxEventsPerThread));
        }

        if (maxCachedThreads <= 0)
        {
            throw new ArgumentOutOfRangeException(nameof(maxCachedThreads));
        }

        MaxEventsPerThread = maxEventsPerThread;
        MaxCachedThreads = maxCachedThreads;

        var isMemory = string.Equals(databasePath, ":memory:", StringComparison.Ordinal);
        if (string.IsNullOrWhiteSpace(databasePath))
        {
            databasePath = GetDefaultDatabasePath();
        }

        DatabasePath = databasePath;
        if (!isMemory)
        {
            var dir = Path.GetDirectoryName(databasePath);
            if (!string.IsNullOrEmpty(dir))
            {
                Directory.CreateDirectory(dir);
            }
        }

        var csb = new SqliteConnectionStringBuilder
        {
            DataSource = databasePath,
            Mode = isMemory ? SqliteOpenMode.Memory : SqliteOpenMode.ReadWriteCreate,
            Cache = SqliteCacheMode.Shared,
        };
        _connection = new SqliteConnection(csb.ToString());
        _connection.Open();
        InitializeSchema(isMemory);
    }

    public string DatabasePath { get; }
    public int MaxEventsPerThread { get; }
    public int MaxCachedThreads { get; }

    internal SqliteConnection Connection => _connection;
    internal object SyncRoot => _gate;

    public static GuildCacheStore CreateInMemory(
        int maxEventsPerThread = DefaultMaxEventsPerThread,
        int maxCachedThreads = DefaultMaxCachedThreads)
        => new(":memory:", maxEventsPerThread, maxCachedThreads);

    public static string GetDefaultDatabasePath()
    {
        var localAppData = Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData);
        if (string.IsNullOrEmpty(localAppData))
        {
            localAppData = Path.GetTempPath();
        }

        return Path.Combine(localAppData, "GuildHall", "cache.sqlite");
    }

    private void InitializeSchema(bool isMemory)
    {
        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = (isMemory ? string.Empty : "PRAGMA journal_mode = WAL;\n") + """
                PRAGMA foreign_keys = ON;
                CREATE TABLE IF NOT EXISTS topic_snapshot (
                    topic TEXT PRIMARY KEY NOT NULL,
                    seq INTEGER NOT NULL,
                    payload BLOB NOT NULL,
                    updated_at INTEGER NOT NULL
                );
                CREATE TABLE IF NOT EXISTS thread_meta (
                    thread_id TEXT PRIMARY KEY NOT NULL,
                    last_opened_at INTEGER NOT NULL
                );
                CREATE TABLE IF NOT EXISTS thread_event (
                    thread_id TEXT NOT NULL,
                    seq INTEGER NOT NULL,
                    payload BLOB NOT NULL,
                    at INTEGER NOT NULL,
                    PRIMARY KEY (thread_id, seq)
                );
                CREATE INDEX IF NOT EXISTS idx_thread_event_thread_seq ON thread_event(thread_id, seq);
                CREATE TABLE IF NOT EXISTS draft (
                    thread_id TEXT PRIMARY KEY NOT NULL,
                    text TEXT NOT NULL,
                    updated_at INTEGER NOT NULL
                );
                CREATE TABLE IF NOT EXISTS pending_message (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    client_msg_id TEXT NOT NULL UNIQUE,
                    thread_id TEXT NOT NULL,
                    mode TEXT NOT NULL,
                    text TEXT NOT NULL,
                    attachments_json TEXT NOT NULL,
                    created_at INTEGER NOT NULL,
                    attempts INTEGER NOT NULL DEFAULT 0,
                    last_error TEXT NOT NULL DEFAULT ''
                );
                CREATE INDEX IF NOT EXISTS idx_pending_message_order ON pending_message(created_at ASC, id ASC);
                CREATE TABLE IF NOT EXISTS kv (
                    key TEXT PRIMARY KEY NOT NULL,
                    value BLOB NOT NULL,
                    updated_at INTEGER NOT NULL
                );
                """;
            cmd.ExecuteNonQuery();
        }
    }

    // ---- Topic Snapshots ----

    public void SaveSnapshot(CachedTopicSnapshot snapshot)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentNullException.ThrowIfNull(snapshot);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = """
                INSERT INTO topic_snapshot(topic, seq, payload, updated_at)
                VALUES ($topic, $seq, $payload, $updated_at)
                ON CONFLICT(topic) DO UPDATE SET
                    seq = excluded.seq,
                    payload = excluded.payload,
                    updated_at = excluded.updated_at;
                """;
            cmd.Parameters.AddWithValue("$topic", snapshot.Topic);
            cmd.Parameters.AddWithValue("$seq", snapshot.Seq);
            cmd.Parameters.AddWithValue("$payload", snapshot.Payload);
            cmd.Parameters.AddWithValue("$updated_at", snapshot.UpdatedAt);
            cmd.ExecuteNonQuery();
        }
    }

    public CachedTopicSnapshot? LoadSnapshot(string topic)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(topic);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = "SELECT topic, seq, payload, updated_at FROM topic_snapshot WHERE topic = $topic;";
            cmd.Parameters.AddWithValue("$topic", topic);
            using var reader = cmd.ExecuteReader();
            if (!reader.Read())
            {
                return null;
            }

            return new CachedTopicSnapshot(
                reader.GetString(0),
                reader.GetInt64(1),
                (byte[])reader[2],
                reader.GetInt64(3));
        }
    }

    // ---- Thread Event Ring + LRU Eviction (<= 2,000 events/thread, <= 20 threads) ----

    public void AppendThreadEvents(string threadId, IReadOnlyList<CachedThreadEvent> events, long openedAtMs)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(threadId);
        ArgumentNullException.ThrowIfNull(events);

        lock (_gate)
        {
            using var tx = _connection.BeginTransaction();

            using (var metaCmd = _connection.CreateCommand())
            {
                metaCmd.Transaction = tx;
                metaCmd.CommandText = """
                    INSERT INTO thread_meta(thread_id, last_opened_at)
                    VALUES ($thread_id, $opened_at)
                    ON CONFLICT(thread_id) DO UPDATE SET last_opened_at = excluded.last_opened_at;
                    """;
                metaCmd.Parameters.AddWithValue("$thread_id", threadId);
                metaCmd.Parameters.AddWithValue("$opened_at", openedAtMs);
                metaCmd.ExecuteNonQuery();
            }

            using (var insertCmd = _connection.CreateCommand())
            {
                insertCmd.Transaction = tx;
                insertCmd.CommandText = """
                    INSERT INTO thread_event(thread_id, seq, payload, at)
                    VALUES ($thread_id, $seq, $payload, $at)
                    ON CONFLICT(thread_id, seq) DO UPDATE SET
                        payload = excluded.payload,
                        at = excluded.at;
                    """;
                var pThread = insertCmd.Parameters.Add("$thread_id", SqliteType.Text);
                var pSeq = insertCmd.Parameters.Add("$seq", SqliteType.Integer);
                var pPayload = insertCmd.Parameters.Add("$payload", SqliteType.Blob);
                var pAt = insertCmd.Parameters.Add("$at", SqliteType.Integer);

                foreach (var ev in events)
                {
                    pThread.Value = ev.ThreadId;
                    pSeq.Value = ev.Seq;
                    pPayload.Value = ev.Payload;
                    pAt.Value = ev.At;
                    insertCmd.ExecuteNonQuery();
                }
            }

            // Cap events for this thread to the newest MaxEventsPerThread rows.
            using (var capCmd = _connection.CreateCommand())
            {
                capCmd.Transaction = tx;
                capCmd.CommandText = """
                    DELETE FROM thread_event
                    WHERE thread_id = $thread_id
                      AND seq NOT IN (
                          SELECT seq FROM thread_event
                          WHERE thread_id = $thread_id
                          ORDER BY seq DESC
                          LIMIT $limit
                      );
                    """;
                capCmd.Parameters.AddWithValue("$thread_id", threadId);
                capCmd.Parameters.AddWithValue("$limit", MaxEventsPerThread);
                capCmd.ExecuteNonQuery();
            }

            // Enforce LRU thread cap (keep newest MaxCachedThreads).
            var evicted = new List<string>();
            using (var lruCmd = _connection.CreateCommand())
            {
                lruCmd.Transaction = tx;
                lruCmd.CommandText = """
                    SELECT thread_id FROM thread_meta
                    ORDER BY last_opened_at DESC, thread_id DESC
                    LIMIT -1 OFFSET $offset;
                    """;
                lruCmd.Parameters.AddWithValue("$offset", MaxCachedThreads);
                using var reader = lruCmd.ExecuteReader();
                while (reader.Read())
                {
                    evicted.Add(reader.GetString(0));
                }
            }

            foreach (var oldId in evicted)
            {
                using var delEvents = _connection.CreateCommand();
                delEvents.Transaction = tx;
                delEvents.CommandText = "DELETE FROM thread_event WHERE thread_id = $id;";
                delEvents.Parameters.AddWithValue("$id", oldId);
                delEvents.ExecuteNonQuery();

                using var delSnap = _connection.CreateCommand();
                delSnap.Transaction = tx;
                delSnap.CommandText = "DELETE FROM topic_snapshot WHERE topic = $topic;";
                delSnap.Parameters.AddWithValue("$topic", "thread:" + oldId);
                delSnap.ExecuteNonQuery();

                using var delMeta = _connection.CreateCommand();
                delMeta.Transaction = tx;
                delMeta.CommandText = "DELETE FROM thread_meta WHERE thread_id = $id;";
                delMeta.Parameters.AddWithValue("$id", oldId);
                delMeta.ExecuteNonQuery();
            }

            tx.Commit();
        }
    }

    public IReadOnlyList<CachedThreadEvent> LoadThreadEvents(string threadId, long afterSeq = 0)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(threadId);

        lock (_gate)
        {
            var results = new List<CachedThreadEvent>();
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = """
                SELECT thread_id, seq, payload, at
                FROM thread_event
                WHERE thread_id = $thread_id AND seq > $after_seq
                ORDER BY seq ASC;
                """;
            cmd.Parameters.AddWithValue("$thread_id", threadId);
            cmd.Parameters.AddWithValue("$after_seq", afterSeq);
            using var reader = cmd.ExecuteReader();
            while (reader.Read())
            {
                results.Add(new CachedThreadEvent(
                    reader.GetString(0),
                    reader.GetInt64(1),
                    (byte[])reader[2],
                    reader.GetInt64(3)));
            }

            return results;
        }
    }

    public IReadOnlyList<string> ListCachedThreadIds()
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        lock (_gate)
        {
            var ids = new List<string>();
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = "SELECT thread_id FROM thread_meta ORDER BY last_opened_at DESC, thread_id DESC;";
            using var reader = cmd.ExecuteReader();
            while (reader.Read())
            {
                ids.Add(reader.GetString(0));
            }

            return ids;
        }
    }

    // ---- Drafts ----

    public void SaveDraft(string threadId, string text, long updatedAtMs)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(threadId);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            if (string.IsNullOrEmpty(text))
            {
                cmd.CommandText = "DELETE FROM draft WHERE thread_id = $thread_id;";
                cmd.Parameters.AddWithValue("$thread_id", threadId);
            }
            else
            {
                cmd.CommandText = """
                    INSERT INTO draft(thread_id, text, updated_at)
                    VALUES ($thread_id, $text, $updated_at)
                    ON CONFLICT(thread_id) DO UPDATE SET
                        text = excluded.text,
                        updated_at = excluded.updated_at;
                    """;
                cmd.Parameters.AddWithValue("$thread_id", threadId);
                cmd.Parameters.AddWithValue("$text", text);
                cmd.Parameters.AddWithValue("$updated_at", updatedAtMs);
            }

            cmd.ExecuteNonQuery();
        }
    }

    public ThreadDraft? LoadDraft(string threadId)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(threadId);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = "SELECT thread_id, text, updated_at FROM draft WHERE thread_id = $thread_id;";
            cmd.Parameters.AddWithValue("$thread_id", threadId);
            using var reader = cmd.ExecuteReader();
            if (!reader.Read())
            {
                return null;
            }

            return new ThreadDraft(reader.GetString(0), reader.GetString(1), reader.GetInt64(2));
        }
    }

    // ---- Generic KV (used by SetupResumeStore & client preferences) ----

    public void PutKv(string key, byte[] value, long updatedAtMs)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(key);
        ArgumentNullException.ThrowIfNull(value);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = """
                INSERT INTO kv(key, value, updated_at)
                VALUES ($key, $value, $updated_at)
                ON CONFLICT(key) DO UPDATE SET
                    value = excluded.value,
                    updated_at = excluded.updated_at;
                """;
            cmd.Parameters.AddWithValue("$key", key);
            cmd.Parameters.AddWithValue("$value", value);
            cmd.Parameters.AddWithValue("$updated_at", updatedAtMs);
            cmd.ExecuteNonQuery();
        }
    }

    public byte[]? GetKv(string key)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(key);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = "SELECT value FROM kv WHERE key = $key;";
            cmd.Parameters.AddWithValue("$key", key);
            var scalar = cmd.ExecuteScalar();
            return scalar is byte[] bytes ? bytes : null;
        }
    }

    public void DeleteKv(string key)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(key);

        lock (_gate)
        {
            using var cmd = _connection.CreateCommand();
            cmd.CommandText = "DELETE FROM kv WHERE key = $key;";
            cmd.Parameters.AddWithValue("$key", key);
            cmd.ExecuteNonQuery();
        }
    }

    public void Dispose()
    {
        if (_disposed)
        {
            return;
        }

        _disposed = true;
        lock (_gate)
        {
            _connection.Dispose();
        }
    }
}
