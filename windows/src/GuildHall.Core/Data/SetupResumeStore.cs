// Persistent SQLite KV store for P28 First-run setup quit-and-resume (Dev Plan §7.18, §8.4, WP-150/WP-151).
// Write-only secrets (API keys, archive tokens, backup credentials) are NEVER serialized here (§16.11).

using System.Text;
using System.Text.Json;
using GuildHall.Core.Core;

namespace GuildHall.Core.Data;

/// <summary>Abstraction for persisting P28 wizard progress across app restarts.</summary>
public interface ISetupResumeStore
{
    void SaveJson(string hubKey, string json);
    string? LoadJson(string hubKey);
    void Clear(string hubKey);
}

/// <summary>SQLite KV-backed setup wizard resume store inside <see cref="GuildCacheStore"/>.</summary>
public sealed class SetupResumeStore : ISetupResumeStore
{
    private const string KeyPrefix = "setup.wizard.v1.";
    private readonly GuildCacheStore _cache;
    private readonly IGuildClock _clock;

    public SetupResumeStore(GuildCacheStore cache, IGuildClock? clock = null)
    {
        _cache = cache ?? throw new ArgumentNullException(nameof(cache));
        _clock = clock ?? SystemGuildClock.Instance;
    }

    public void SaveJson(string hubKey, string json)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(hubKey);
        ArgumentNullException.ThrowIfNull(json);
        _cache.PutKv(KeyPrefix + hubKey, Encoding.UTF8.GetBytes(json), _clock.UtcNowMs());
    }

    public string? LoadJson(string hubKey)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(hubKey);
        var bytes = _cache.GetKv(KeyPrefix + hubKey);
        return bytes is null ? null : Encoding.UTF8.GetString(bytes);
    }

    public void Clear(string hubKey)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(hubKey);
        _cache.DeleteKv(KeyPrefix + hubKey);
    }

    public void Save<T>(string hubKey, T snapshot)
    {
        var json = JsonSerializer.Serialize(snapshot);
        SaveJson(hubKey, json);
    }

    public T? Load<T>(string hubKey)
    {
        var json = LoadJson(hubKey);
        if (string.IsNullOrWhiteSpace(json))
        {
            return default;
        }

        try
        {
            return JsonSerializer.Deserialize<T>(json);
        }
        catch (JsonException)
        {
            return default;
        }
    }
}
