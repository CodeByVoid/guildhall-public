// RFC 7636 PKCE S256 OAuth helper and loopback redirect listener (`http://127.0.0.1:<port>/callback`)
// for P01 Sign in with Feishu on Windows (Dev Plan §2.2, §8.4, WP-150, WP-151).

using System.Net;
using System.Net.Sockets;
using System.Security.Cryptography;
using System.Text;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;

namespace GuildHall.Core.Auth;

/// <summary>Generated PKCE S256 verifier, challenge, and CSRF state nonce.</summary>
public sealed record PkceChallenge(
    string CodeVerifier,
    string CodeChallenge,
    string State,
    string Method = "S256");

/// <summary>Result received on the local loopback OAuth callback.</summary>
public sealed record LoopbackOAuthCallbackResult(
    string Code,
    string State,
    string? Error = null,
    string? ErrorDescription = null)
{
    public bool IsSuccess => string.IsNullOrEmpty(Error) && !string.IsNullOrEmpty(Code);
}

/// <summary>Generates RFC 7636 PKCE S256 challenges and validates OAuth state.</summary>
public static class PkceOAuthHelper
{
    public static PkceChallenge CreateChallenge()
    {
        Span<byte> verifierBytes = stackalloc byte[32];
        RandomNumberGenerator.Fill(verifierBytes);
        var verifier = Base64UrlEncode(verifierBytes);
        var challenge = ComputeS256Challenge(verifier);

        Span<byte> stateBytes = stackalloc byte[24];
        RandomNumberGenerator.Fill(stateBytes);
        var state = Base64UrlEncode(stateBytes);

        return new PkceChallenge(verifier, challenge, state);
    }

    public static string ComputeS256Challenge(string codeVerifier)
    {
        ArgumentException.ThrowIfNullOrEmpty(codeVerifier);
        var ascii = Encoding.ASCII.GetBytes(codeVerifier);
        var hash = SHA256.HashData(ascii);
        return Base64UrlEncode(hash);
    }

    public static bool ConstantTimeEquals(string? a, string? b)
    {
        if (a is null || b is null)
        {
            return false;
        }

        var ba = Encoding.UTF8.GetBytes(a);
        var bb = Encoding.UTF8.GetBytes(b);
        return CryptographicOperations.FixedTimeEquals(ba, bb);
    }

    public static string Base64UrlEncode(ReadOnlySpan<byte> bytes)
    {
        return Convert.ToBase64String(bytes)
            .TrimEnd('=')
            .Replace('+', '-')
            .Replace('/', '_');
    }

    /// <summary>Appends PKCE query parameters to the authorize URL returned by guildd.</summary>
    public static Uri BuildAuthorizeUri(string authorizeUrl, PkceChallenge pkce)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(authorizeUrl);
        ArgumentNullException.ThrowIfNull(pkce);

        var uri = new Uri(authorizeUrl, UriKind.Absolute);
        var builder = new UriBuilder(uri);
        var existing = builder.Query.TrimStart('?');
        var extra = $"code_challenge={Uri.EscapeDataString(pkce.CodeChallenge)}&code_challenge_method={Uri.EscapeDataString(pkce.Method)}";
        if (!existing.Contains("code_challenge=", StringComparison.Ordinal))
        {
            builder.Query = string.IsNullOrEmpty(existing) ? extra : $"{existing}&{extra}";
        }

        return builder.Uri;
    }
}

/// <summary>
/// Ephemeral loopback HTTP listener bound strictly to <c>http://127.0.0.1:&lt;port&gt;/callback/</c>
/// for receiving the Feishu sign-in redirect on Windows desktop (WP-150 / WP-151).
/// </summary>
public sealed class LoopbackOAuthListener : IDisposable
{
    private readonly HttpListener _listener;
    private bool _disposed;

    private LoopbackOAuthListener(HttpListener listener, int port)
    {
        _listener = listener;
        Port = port;
        RedirectUri = new Uri($"http://127.0.0.1:{port}/callback");
    }

    public int Port { get; }
    public Uri RedirectUri { get; }

    /// <summary>Allocates an available loopback port on <c>127.0.0.1</c> and starts listening.</summary>
    public static LoopbackOAuthListener Start(int? preferredPort = null)
    {
        Exception? lastError = null;
        for (var attempt = 0; attempt < 5; attempt++)
        {
            var port = preferredPort ?? AllocateEphemeralPort();
            var listener = new HttpListener();
            listener.Prefixes.Add($"http://127.0.0.1:{port}/callback/");
            try
            {
                listener.Start();
                return new LoopbackOAuthListener(listener, port);
            }
            catch (HttpListenerException ex)
            {
                listener.Close();
                lastError = ex;
                if (preferredPort.HasValue)
                {
                    break;
                }
            }
        }

        throw new InvalidOperationException("Failed to start loopback OAuth callback listener on 127.0.0.1.", lastError);
    }

    /// <summary>Waits for a single redirect callback, validates <paramref name="expectedState"/>, and returns the authorization code.</summary>
    public async Task<LoopbackOAuthCallbackResult> WaitForCallbackAsync(
        string expectedState,
        GuildLocale locale = GuildLocale.En,
        CancellationToken cancellationToken = default)
    {
        ObjectDisposedException.ThrowIf(_disposed, this);
        ArgumentException.ThrowIfNullOrEmpty(expectedState);

        using var reg = cancellationToken.Register(() =>
        {
            try
            {
                if (_listener.IsListening)
                {
                    _listener.Stop();
                }
            }
            catch (ObjectDisposedException)
            {
                // Already disposed.
            }
        });

        HttpListenerContext context;
        try
        {
            context = await _listener.GetContextAsync().ConfigureAwait(false);
        }
        catch (Exception) when (cancellationToken.IsCancellationRequested)
        {
            throw new OperationCanceledException(cancellationToken);
        }

        var query = DeepLinkRouter.ParseQuery(context.Request.Url?.Query);
        query.TryGetValue("code", out var code);
        query.TryGetValue("state", out var state);
        query.TryGetValue("error", out var error);
        query.TryGetValue("error_description", out var errorDescription);

        LoopbackOAuthCallbackResult result;
        if (!string.IsNullOrEmpty(error))
        {
            result = new LoopbackOAuthCallbackResult(string.Empty, state ?? string.Empty, error, errorDescription);
        }
        else if (string.IsNullOrEmpty(code))
        {
            result = new LoopbackOAuthCallbackResult(string.Empty, state ?? string.Empty, "missing_code", "Missing one-time authorization code.");
        }
        else if (!PkceOAuthHelper.ConstantTimeEquals(expectedState, state))
        {
            result = new LoopbackOAuthCallbackResult(string.Empty, state ?? string.Empty, "state_mismatch", "OAuth state verification failed.");
        }
        else
        {
            result = new LoopbackOAuthCallbackResult(code, state ?? string.Empty);
        }

        await WriteBrowserResponseAsync(context.Response, result.IsSuccess, locale).ConfigureAwait(false);
        return result;
    }

    private static async Task WriteBrowserResponseAsync(HttpListenerResponse response, bool success, GuildLocale locale)
    {
        var title = locale == GuildLocale.ZhHans
            ? (success ? "登录成功 · 百工坊" : "登录未完成 · 百工坊")
            : (success ? "Signed in · Guild Hall" : "Sign-in incomplete · Guild Hall");
        var body = locale == GuildLocale.ZhHans
            ? (success ? "你已成功登录百工坊，现在可以关闭此标签页并返回客户端。" : "登录校验未通过，请返回百工坊客户端重试。")
            : (success ? "You are signed in to Guild Hall. You can close this tab and return to the app." : "Sign-in could not be completed. Return to Guild Hall and try again.");

        var html =
            "<!doctype html><html><head><meta charset=\"utf-8\"><meta name=\"color-scheme\" content=\"light dark\">" +
            $"<title>{WebUtility.HtmlEncode(title)}</title>" +
            "<style>body{font-family:system-ui,-apple-system,'Segoe UI',sans-serif;max-width:480px;margin:12vh auto;padding:24px;line-height:1.5;}</style>" +
            $"</head><body><h1>{WebUtility.HtmlEncode(title)}</h1><p>{WebUtility.HtmlEncode(body)}</p></body></html>";

        var bytes = Encoding.UTF8.GetBytes(html);
        response.StatusCode = success ? 200 : 400;
        response.ContentType = "text/html; charset=utf-8";
        response.ContentLength64 = bytes.Length;
        await response.OutputStream.WriteAsync(bytes).ConfigureAwait(false);
        response.OutputStream.Close();
    }

    private static int AllocateEphemeralPort()
    {
        using var tcp = new TcpListener(IPAddress.Loopback, 0);
        tcp.Start();
        var port = ((IPEndPoint)tcp.LocalEndpoint).Port;
        tcp.Stop();
        return port;
    }

    public void Dispose()
    {
        if (_disposed)
        {
            return;
        }

        _disposed = true;
        try
        {
            if (_listener.IsListening)
            {
                _listener.Stop();
            }

            _listener.Close();
        }
        catch (ObjectDisposedException)
        {
            // Ignore double dispose.
        }
    }
}
