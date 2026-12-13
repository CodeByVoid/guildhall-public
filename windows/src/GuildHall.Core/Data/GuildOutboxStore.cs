// Persistent FIFO offline message outbox backed by Microsoft.Data.Sqlite
// (Dev Plan §2.7, §8.2, §16.11, WP-150).
// Rules:
// - Stores unsent messages with idempotent client_msg_id and flushes in strict typing order.
// - Emergency admin actions are live-only and MUST NEVER be queued in the outbox (§16.11).

using GuildHall.Core.Core;
using GuildHall.Core.Rpc;
using Microsoft.Data.Sqlite;

namespace GuildHall.Core.Data;

/// <summary>Action classification enforced by the offline outbox (Dev Plan §2.7, §16.11).</summary>
public enum OutboxActionKind
{
    Message,
    EmergencyAdminAction,
}

/// <summary>Thrown when code attempts to enqueue a live-only emergency admin action offline.</summary>
public sealed class EmergencyActionOfflineException : InvalidOperationException
{
    public EmergencyActionOfflineException()
        : base("Not sent: emergency admin actions are live-only and are never queued offline (Dev Plan §16.11).")
    {
    }

    public string LocalizationKey => "admin.emergency.offline";
}

/// <summary>One queued offline message persisted in SQLite (<c>pending_message</c>).</summary>
public sealed record PendingOutboxMessage(
    long Id,
    string ClientMsgId,
    string ThreadId,
    string Mode,
    string Text,
    string AttachmentsJson,
    long CreatedAt,
    int Attempts,
    string LastError);

/// <summary>Result summary from flushing the offline outbox on reconnect.</summary>
public sealed record OutboxFlushResult(
    int DeliveredCount,
    int RemainingCount,
    string? StoppedOnError = null);

/// <summary>
/// Persistent FIFO offline outbox built over <see cref="GuildCacheStore"/>'s SQLite database.
/// Enforces idempotent <c>client_msg_id</c> deduplication and strictly refuses emergency admin actions.
/// </summary>
public sealed class GuildOutboxStore
{
    private readonly GuildCacheStore _cache;

    public GuildOutboxStore(GuildCacheStore cache)
    {
        _cache = cache ?? throw new ArgumentNullException(nameof(cache));
    }

    /// <summary>
    /// Enqueues a thread message for FIFO delivery on reconnect.
    /// Rejects <see cref="OutboxActionKind.EmergencyAdminAction"/> immediately without writing to SQLite.
    /// </summary>
    public PendingOutboxMessage Enqueue(
        string threadId,
        string text,
        long createdAtMs,
        string? clientMsgId = null,
        string mode = "MESSAGE_MODE_QUEUE",
        string attachmentsJson = "[]",
        OutboxActionKind actionKind = OutboxActionKind.Message)
    {
        if (actionKind == OutboxActionKind.EmergencyAdminAction)
        {
            throw new EmergencyActionOfflineException();
        }

        ArgumentException.ThrowIfNullOrEmpty(threadId);
        ArgumentNullException.ThrowIfNull(text);

        var msgId = string.IsNullOrWhiteSpace(clientMsgId) ? GuildUuidV7.Generate() : clientMsgId;

        lock (_cache.SyncRoot)
        {
            var conn = _cache.Connection;
            // Idempotent insert by client_msg_id.
            using (var check = conn.CreateCommand())
            {
                check.CommandText = """
                    SELECT id, client_msg_id, thread_id, mode, text, attachments_json, created_at, attempts, last_error
                    FROM pending_message
                    WHERE client_msg_id = $cid;
                    """;
                check.Parameters.AddWithValue("$cid", msgId);
                using var reader = check.ExecuteReader();
                if (reader.Read())
                {
                    return ReadRow(reader);
                }
            }

            using (var insert = conn.CreateCommand())
            {
                insert.CommandText = """
                    INSERT INTO pending_message(client_msg_id, thread_id, mode, text, attachments_json, created_at, attempts, last_error)
                    VALUES ($cid, $tid, $mode, $text, $att, $at, 0, '');
                    SELECT last_insert_rowid();
                    """;
                insert.Parameters.AddWithValue("$cid", msgId);
                insert.Parameters.AddWithValue("$tid", threadId);
                insert.Parameters.AddWithValue("$mode", mode);
                insert.Parameters.AddWithValue("$text", text);
                insert.Parameters.AddWithValue("$att", attachmentsJson);
                insert.Parameters.AddWithValue("$at", createdAtMs);
                var rowId = (long)(insert.ExecuteScalar() ?? 0L);

                return new PendingOutboxMessage(rowId, msgId, threadId, mode, text, attachmentsJson, createdAtMs, 0, string.Empty);
            }
        }
    }

    /// <summary>Lists all pending messages in strict typing FIFO order (<c>created_at ASC, id ASC</c>).</summary>
    public IReadOnlyList<PendingOutboxMessage> ListPending(string? threadId = null)
    {
        lock (_cache.SyncRoot)
        {
            var list = new List<PendingOutboxMessage>();
            using var cmd = _cache.Connection.CreateCommand();
            if (string.IsNullOrEmpty(threadId))
            {
                cmd.CommandText = """
                    SELECT id, client_msg_id, thread_id, mode, text, attachments_json, created_at, attempts, last_error
                    FROM pending_message
                    ORDER BY created_at ASC, id ASC;
                    """;
            }
            else
            {
                cmd.CommandText = """
                    SELECT id, client_msg_id, thread_id, mode, text, attachments_json, created_at, attempts, last_error
                    FROM pending_message
                    WHERE thread_id = $tid
                    ORDER BY created_at ASC, id ASC;
                    """;
                cmd.Parameters.AddWithValue("$tid", threadId);
            }

            using var reader = cmd.ExecuteReader();
            while (reader.Read())
            {
                list.Add(ReadRow(reader));
            }

            return list;
        }
    }

    public int CountPending()
    {
        lock (_cache.SyncRoot)
        {
            using var cmd = _cache.Connection.CreateCommand();
            cmd.CommandText = "SELECT COUNT(*) FROM pending_message;";
            return Convert.ToInt32(cmd.ExecuteScalar(), System.Globalization.CultureInfo.InvariantCulture);
        }
    }

    public void MarkDelivered(string clientMsgId)
    {
        ArgumentException.ThrowIfNullOrEmpty(clientMsgId);
        lock (_cache.SyncRoot)
        {
            using var cmd = _cache.Connection.CreateCommand();
            cmd.CommandText = "DELETE FROM pending_message WHERE client_msg_id = $cid;";
            cmd.Parameters.AddWithValue("$cid", clientMsgId);
            cmd.ExecuteNonQuery();
        }
    }

    public void RecordAttemptFailure(string clientMsgId, string errorMessage)
    {
        ArgumentException.ThrowIfNullOrEmpty(clientMsgId);
        lock (_cache.SyncRoot)
        {
            using var cmd = _cache.Connection.CreateCommand();
            cmd.CommandText = """
                UPDATE pending_message
                SET attempts = attempts + 1, last_error = $err
                WHERE client_msg_id = $cid;
                """;
            cmd.Parameters.AddWithValue("$cid", clientMsgId);
            cmd.Parameters.AddWithValue("$err", errorMessage ?? string.Empty);
            cmd.ExecuteNonQuery();
        }
    }

    /// <summary>
    /// Flushes pending messages in strict FIFO order on reconnect.
    /// Treats <c>already_exists/client_msg_id</c> as idempotent success and stops on the first
    /// transient failure to preserve strict typing order.
    /// </summary>
    public async Task<OutboxFlushResult> FlushAsync(
        Func<PendingOutboxMessage, CancellationToken, Task> sendAsync,
        CancellationToken cancellationToken = default)
    {
        ArgumentNullException.ThrowIfNull(sendAsync);
        var pending = ListPending();
        var delivered = 0;

        foreach (var item in pending)
        {
            cancellationToken.ThrowIfCancellationRequested();
            try
            {
                await sendAsync(item, cancellationToken).ConfigureAwait(false);
                MarkDelivered(item.ClientMsgId);
                delivered++;
            }
            catch (GuildRpcException ex) when (ex.Code == ConnectCode.AlreadyExists && ex.Reason == GuildErrorReason.ClientMsgId)
            {
                // Server already accepted this client_msg_id earlier — idempotent success.
                MarkDelivered(item.ClientMsgId);
                delivered++;
            }
            catch (Exception ex) when (ex is not OperationCanceledException)
            {
                RecordAttemptFailure(item.ClientMsgId, ex.Message);
                return new OutboxFlushResult(delivered, CountPending(), ex.Message);
            }
        }

        return new OutboxFlushResult(delivered, CountPending());
    }

    private static PendingOutboxMessage ReadRow(SqliteDataReader reader) => new(
        reader.GetInt64(0),
        reader.GetString(1),
        reader.GetString(2),
        reader.GetString(3),
        reader.GetString(4),
        reader.GetString(5),
        reader.GetInt64(6),
        reader.GetInt32(7),
        reader.GetString(8));
}
