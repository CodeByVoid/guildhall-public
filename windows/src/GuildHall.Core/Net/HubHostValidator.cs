// Strict hub-host-only URL validation (Dev Plan §0.2, §2.1, Master Plan R1).
// Clients talk ONLY to the configured guildd hub origin — never to third-party model vendors or arbitrary hosts.

namespace GuildHall.Core.Net;

/// <summary>
/// Validates and normalizes the configured <c>guildd</c> hub origin and ensures every RPC,
/// WebSocket stream, and crash upload targets strictly that hub host and port.
/// </summary>
public static class HubHostValidator
{
    /// <summary>
    /// Parses and validates a hub base address entered by a member on P01 Sign in.
    /// Allows <c>https://</c> for any Tailscale/LAN host, and <c>http://</c> strictly for
    /// loopback addresses (<c>127.0.0.1</c>, <c>localhost</c>, <c>::1</c>) used in local testing.
    /// </summary>
    public static bool TryValidateHubBaseUri(string? rawInput, out Uri? normalizedUri, out string? error)
    {
        normalizedUri = null;
        error = null;

        if (string.IsNullOrWhiteSpace(rawInput))
        {
            error = "Hub address is required.";
            return false;
        }

        var trimmed = rawInput.Trim();
        if (!trimmed.Contains("://", StringComparison.Ordinal))
        {
            trimmed = "https://" + trimmed;
        }

        if (!Uri.TryCreate(trimmed, UriKind.Absolute, out var uri))
        {
            error = "Hub address is not a valid URI.";
            return false;
        }

        if (!string.IsNullOrEmpty(uri.UserInfo))
        {
            error = "Hub address must not include embedded credentials.";
            return false;
        }

        if (string.IsNullOrEmpty(uri.Host))
        {
            error = "Hub address must specify a hostname.";
            return false;
        }

        var isLoopback = uri.IsLoopback ||
            uri.Host.Equals("localhost", StringComparison.OrdinalIgnoreCase) ||
            uri.Host.Equals("127.0.0.1", StringComparison.Ordinal) ||
            uri.Host.Equals("::1", StringComparison.Ordinal);

        if (uri.Scheme.Equals("https", StringComparison.OrdinalIgnoreCase))
        {
            // Valid Tailscale / private HTTPS hub origin.
        }
        else if (uri.Scheme.Equals("http", StringComparison.OrdinalIgnoreCase) && isLoopback)
        {
            // Valid local loopback fakehub / test origin.
        }
        else
        {
            error = "Hub address must use HTTPS (HTTP is only allowed on loopback for local testing).";
            return false;
        }

        var builder = new UriBuilder(uri.Scheme.ToLowerInvariant(), uri.Host, uri.IsDefaultPort ? -1 : uri.Port);
        normalizedUri = builder.Uri;
        return true;
    }

    /// <summary>Throws <see cref="InvalidOperationException"/> if <paramref name="requestUri"/> does not match <paramref name="hubBaseUri"/>.</summary>
    public static void EnsureSameHubOrigin(Uri hubBaseUri, Uri requestUri)
    {
        ArgumentNullException.ThrowIfNull(hubBaseUri);
        ArgumentNullException.ThrowIfNull(requestUri);

        if (!requestUri.IsAbsoluteUri)
        {
            throw new InvalidOperationException("Request URI must be absolute.");
        }

        var schemeMatches =
            (hubBaseUri.Scheme.Equals("https", StringComparison.OrdinalIgnoreCase) &&
                (requestUri.Scheme.Equals("https", StringComparison.OrdinalIgnoreCase) ||
                 requestUri.Scheme.Equals("wss", StringComparison.OrdinalIgnoreCase))) ||
            (hubBaseUri.Scheme.Equals("http", StringComparison.OrdinalIgnoreCase) &&
                (requestUri.Scheme.Equals("http", StringComparison.OrdinalIgnoreCase) ||
                 requestUri.Scheme.Equals("ws", StringComparison.OrdinalIgnoreCase)));

        if (!schemeMatches ||
            !hubBaseUri.Host.Equals(requestUri.Host, StringComparison.OrdinalIgnoreCase) ||
            hubBaseUri.Port != requestUri.Port)
        {
            throw new InvalidOperationException(
                $"Refused outbound request to '{requestUri.GetLeftPart(UriPartial.Authority)}': clients may only talk to configured hub '{hubBaseUri.GetLeftPart(UriPartial.Authority)}'.");
        }
    }

    /// <summary>Builds the canonical WebSocket stream URI (<c>wss://.../stream</c> or <c>ws://127.0.0.1:.../stream</c>).</summary>
    public static Uri BuildStreamUri(Uri hubBaseUri, string path = "/stream")
    {
        ArgumentNullException.ThrowIfNull(hubBaseUri);
        var wsScheme = hubBaseUri.Scheme.Equals("https", StringComparison.OrdinalIgnoreCase) ? "wss" : "ws";
        var builder = new UriBuilder(hubBaseUri)
        {
            Scheme = wsScheme,
            Path = path.StartsWith('/') ? path : "/" + path,
            Query = string.Empty,
            Fragment = string.Empty,
        };
        var uri = builder.Uri;
        EnsureSameHubOrigin(hubBaseUri, uri);
        return uri;
    }

    /// <summary>Builds a validated absolute HTTP(S) URI on the configured hub origin.</summary>
    public static Uri BuildHubUri(Uri hubBaseUri, string relativePath)
    {
        ArgumentNullException.ThrowIfNull(hubBaseUri);
        ArgumentException.ThrowIfNullOrEmpty(relativePath);

        if (!relativePath.StartsWith('/') && Uri.TryCreate(relativePath, UriKind.Absolute, out var absolute))
        {
            EnsureSameHubOrigin(hubBaseUri, absolute);
            return absolute;
        }

        var normalizedPath = relativePath.StartsWith('/') ? relativePath : "/" + relativePath;
        var uri = new Uri(hubBaseUri, normalizedPath);
        EnsureSameHubOrigin(hubBaseUri, uri);
        return uri;
    }
}
