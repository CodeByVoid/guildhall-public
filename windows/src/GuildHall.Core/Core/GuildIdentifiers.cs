// Prefixed ULIDs (mem_, thr_, job_, dev_, err_, ...), UUIDv7 idempotency keys,
// and server-offset clock corrected by Welcome.server_time (Dev Plan §2.7, §7.13).

using System.Security.Cryptography;

namespace GuildHall.Core.Core;

/// <summary>Prefixed Crockford Base32 ULID generator matching backend ID conventions.</summary>
public static class GuildUlid
{
    private const string Alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";

    public static string Generate(string prefix = "", DateTimeOffset? timestamp = null)
    {
        var ms = (timestamp ?? DateTimeOffset.UtcNow).ToUnixTimeMilliseconds();
        Span<char> chars = stackalloc char[26];

        // 48-bit timestamp -> 10 Base32 chars (big-endian)
        var t = (ulong)Math.Max(0L, ms);
        for (var i = 9; i >= 0; i--)
        {
            chars[i] = Alphabet[(int)(t & 31UL)];
            t >>= 5;
        }

        // 80-bit randomness -> 16 Base32 chars
        Span<byte> random = stackalloc byte[10];
        RandomNumberGenerator.Fill(random);
        var bitBuffer = 0UL;
        var bitCount = 0;
        var idx = 10;
        for (var i = 0; i < random.Length; i++)
        {
            bitBuffer = (bitBuffer << 8) | random[i];
            bitCount += 8;
            while (bitCount >= 5 && idx < 26)
            {
                bitCount -= 5;
                chars[idx++] = Alphabet[(int)((bitBuffer >> bitCount) & 31UL)];
            }
        }

        return string.IsNullOrEmpty(prefix) ? new string(chars) : prefix + new string(chars);
    }
}

/// <summary>RFC 9562 UUIDv7 generator for client_msg_id and idempotency_key values.</summary>
public static class GuildUuidV7
{
    public static string Generate(DateTimeOffset? timestamp = null)
    {
        var ms = (ulong)Math.Max(0L, (timestamp ?? DateTimeOffset.UtcNow).ToUnixTimeMilliseconds());
        Span<byte> bytes = stackalloc byte[16];
        RandomNumberGenerator.Fill(bytes);

        bytes[0] = (byte)((ms >> 40) & 0xFF);
        bytes[1] = (byte)((ms >> 32) & 0xFF);
        bytes[2] = (byte)((ms >> 24) & 0xFF);
        bytes[3] = (byte)((ms >> 16) & 0xFF);
        bytes[4] = (byte)((ms >> 8) & 0xFF);
        bytes[5] = (byte)(ms & 0xFF);

        // Version 7
        bytes[6] = (byte)((bytes[6] & 0x0F) | 0x70);
        // Variant RFC 4122 (10xx)
        bytes[8] = (byte)((bytes[8] & 0x3F) | 0x80);

        return string.Create(36, bytes.ToArray(), static (span, b) =>
        {
            const string hex = "0123456789abcdef";
            var pos = 0;
            for (var i = 0; i < 16; i++)
            {
                if (i is 4 or 6 or 8 or 10)
                {
                    span[pos++] = '-';
                }

                span[pos++] = hex[b[i] >> 4];
                span[pos++] = hex[b[i] & 0x0F];
            }
        });
    }
}

/// <summary>Injectable UTC millisecond clock for deterministic tests and countdowns.</summary>
public interface IGuildClock
{
    long UtcNowMs();
}

/// <summary>System UTC wall-clock implementation.</summary>
public sealed class SystemGuildClock : IGuildClock
{
    public static readonly SystemGuildClock Instance = new();

    public long UtcNowMs() => DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
}

/// <summary>Deterministic controllable clock for tests.</summary>
public sealed class FakeGuildClock : IGuildClock
{
    private long _nowMs;

    public FakeGuildClock(long initialMs)
    {
        _nowMs = initialMs;
    }

    public long UtcNowMs() => Interlocked.Read(ref _nowMs);

    public void SetNowMs(long valueMs) => Interlocked.Exchange(ref _nowMs, valueMs);

    public void AdvanceMs(long deltaMs) => Interlocked.Add(ref _nowMs, deltaMs);
}

/// <summary>
/// Server-aligned clock corrected by <c>Welcome.server_time</c> (Dev Plan §2.7).
/// All window countdowns use this offset so local PC clock skew does not drift countdowns.
/// </summary>
public sealed class ServerOffsetClock : IGuildClock
{
    private readonly IGuildClock _localClock;
    private long _offsetMs;

    public ServerOffsetClock(IGuildClock? localClock = null)
    {
        _localClock = localClock ?? SystemGuildClock.Instance;
    }

    public long OffsetMs => Interlocked.Read(ref _offsetMs);

    public void SyncServerTime(long serverTimeMs)
    {
        if (serverTimeMs <= 0)
        {
            return;
        }

        var localNow = _localClock.UtcNowMs();
        Interlocked.Exchange(ref _offsetMs, serverTimeMs - localNow);
    }

    public long UtcNowMs() => _localClock.UtcNowMs() + Interlocked.Read(ref _offsetMs);
}
