// Secure session token storage (Dev Plan §8.2, §8.3, WP-150).
// On Windows targets: stores tokens in Windows.Security.Credentials.PasswordVault.
// Never logs token values or writes secrets into tracked files.

using System.Text.Json;
using System.Text.Json.Serialization;

namespace GuildHall.Core.Auth;

/// <summary>Session credentials persisted for one hub connection.</summary>
public sealed record StoredSessionTokens
{
    [JsonPropertyName("hub_url")]
    public string HubUrl { get; init; } = string.Empty;

    [JsonPropertyName("access_token")]
    public string AccessToken { get; init; } = string.Empty;

    [JsonPropertyName("access_expires_at")]
    public long AccessExpiresAt { get; init; }

    [JsonPropertyName("refresh_token")]
    public string RefreshToken { get; init; } = string.Empty;

    [JsonPropertyName("refresh_expires_at")]
    public long RefreshExpiresAt { get; init; }

    [JsonPropertyName("member_id")]
    public string MemberId { get; init; } = string.Empty;

    [JsonPropertyName("device_id")]
    public string DeviceId { get; init; } = string.Empty;

    [JsonPropertyName("reauth_at")]
    public long? ReauthAt { get; init; }

    public bool HasRefreshToken => !string.IsNullOrEmpty(RefreshToken);
    public bool HasAccessToken => !string.IsNullOrEmpty(AccessToken);

    public bool IsAccessTokenExpiringSoon(long nowMs, long skewMs = 60_000)
        => !HasAccessToken || (AccessExpiresAt > 0 && nowMs + skewMs >= AccessExpiresAt);
}

/// <summary>Abstraction for secure OS credential storage.</summary>
public interface ITokenVault
{
    StoredSessionTokens? Load();
    void Save(StoredSessionTokens tokens);
    void Clear();
}

/// <summary>
/// Windows <c>PasswordVault</c>-backed credential store (Dev Plan §8.2).
/// Compiles directly against <c>Windows.Security.Credentials.PasswordVault</c> when targeting Windows,
/// and provides a safe in-memory fallback when compiled on cross-platform <c>net8.0</c>.
/// </summary>
public sealed class PasswordVaultTokenStore : ITokenVault
{
    public const string DefaultResourceName = "GuildHall.SessionTokens";
    public const string DefaultUserKey = "current";

    private readonly string _resourceName;
    private readonly string _userKey;
    private readonly object _gate = new();
    private StoredSessionTokens? _fallback;

    public PasswordVaultTokenStore(
        string resourceName = DefaultResourceName,
        string userKey = DefaultUserKey)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(resourceName);
        ArgumentException.ThrowIfNullOrWhiteSpace(userKey);
        _resourceName = resourceName;
        _userKey = userKey;
    }

    public StoredSessionTokens? Load()
    {
        lock (_gate)
        {
#if WINDOWS
            try
            {
                var vault = new Windows.Security.Credentials.PasswordVault();
                var cred = vault.Retrieve(_resourceName, _userKey);
                cred.RetrievePassword();
                if (string.IsNullOrWhiteSpace(cred.Password))
                {
                    return null;
                }

                return JsonSerializer.Deserialize<StoredSessionTokens>(cred.Password);
            }
            catch (Exception)
            {
                // PasswordVault throws COMException (ElementNotFound) when no credential is stored.
                return _fallback;
            }
#else
            return _fallback;
#endif
        }
    }

    public void Save(StoredSessionTokens tokens)
    {
        ArgumentNullException.ThrowIfNull(tokens);
        lock (_gate)
        {
            _fallback = tokens;
#if WINDOWS
            var vault = new Windows.Security.Credentials.PasswordVault();
            try
            {
                var existing = vault.Retrieve(_resourceName, _userKey);
                vault.Remove(existing);
            }
            catch (Exception)
            {
                // Ignore if no previous credential exists.
            }

            var payload = JsonSerializer.Serialize(tokens);
            vault.Add(new Windows.Security.Credentials.PasswordCredential(_resourceName, _userKey, payload));
#endif
        }
    }

    public void Clear()
    {
        lock (_gate)
        {
            _fallback = null;
#if WINDOWS
            try
            {
                var vault = new Windows.Security.Credentials.PasswordVault();
                var existing = vault.Retrieve(_resourceName, _userKey);
                vault.Remove(existing);
            }
            catch (Exception)
            {
                // Already absent.
            }
#endif
        }
    }
}

/// <summary>Deterministic in-memory token vault for unit tests.</summary>
public sealed class InMemoryTokenVault : ITokenVault
{
    private readonly object _gate = new();
    private StoredSessionTokens? _tokens;

    public InMemoryTokenVault(StoredSessionTokens? initial = null)
    {
        _tokens = initial;
    }

    public int SaveCount { get; private set; }
    public int ClearCount { get; private set; }

    public StoredSessionTokens? Load()
    {
        lock (_gate)
        {
            return _tokens;
        }
    }

    public void Save(StoredSessionTokens tokens)
    {
        ArgumentNullException.ThrowIfNull(tokens);
        lock (_gate)
        {
            _tokens = tokens;
            SaveCount++;
        }
    }

    public void Clear()
    {
        lock (_gate)
        {
            _tokens = null;
            ClearCount++;
        }
    }
}
