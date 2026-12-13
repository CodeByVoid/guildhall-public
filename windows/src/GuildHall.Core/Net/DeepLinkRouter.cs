// Custom URL scheme (`guildhall://`) parser and canonical formatter.
// Spec: Master Plan Part 20 R23, C27 ("Deep links"), Dev Plan §8.4, §14.1 (P21 Feishu touchpoints), WP-151.

using System.Globalization;

namespace GuildHall.Core.Net;

/// <summary>Canonical deep-link route target kinds matching Master Plan C27 and P21.</summary>
public enum DeepLinkKind
{
    Home,
    Thread,
    Project,
    ProjectBoard,
    BacklogItem,
    Run,
    Job,
    Inbox,
    Brief,
    SettingsSigning,
    SettingsPrivacy,
    AdminHub,
    Alert,
    AdminPeople,
    AdminAudit,
    Privacy,
    Setup,
    AuthCallback,
}

/// <summary>Immutable parsed <c>guildhall://</c> deep link.</summary>
public sealed record DeepLinkRoute(
    DeepLinkKind Kind,
    string? TargetId = null,
    long? Seq = null,
    string? Tab = null,
    string? Date = null,
    string? AuthCode = null,
    string? AuthState = null)
{
    public static DeepLinkRoute Home() => new(DeepLinkKind.Home);
    public static DeepLinkRoute Thread(string id, long? seq = null) => new(DeepLinkKind.Thread, TargetId: id, Seq: seq);
    public static DeepLinkRoute Project(string id) => new(DeepLinkKind.Project, TargetId: id);
    public static DeepLinkRoute ProjectBoard(string projectId) => new(DeepLinkKind.ProjectBoard, TargetId: projectId);
    public static DeepLinkRoute BacklogItem(string id) => new(DeepLinkKind.BacklogItem, TargetId: id);
    public static DeepLinkRoute Run(string id) => new(DeepLinkKind.Run, TargetId: id);
    public static DeepLinkRoute Job(string id) => new(DeepLinkKind.Job, TargetId: id);
    public static DeepLinkRoute Inbox() => new(DeepLinkKind.Inbox);
    public static DeepLinkRoute Brief(string? date = null) => new(DeepLinkKind.Brief, Date: date);
    public static DeepLinkRoute SettingsSigning() => new(DeepLinkKind.SettingsSigning);
    public static DeepLinkRoute SettingsPrivacy() => new(DeepLinkKind.SettingsPrivacy);
    public static DeepLinkRoute AdminHub(string? tab = null) => new(DeepLinkKind.AdminHub, Tab: tab);
    public static DeepLinkRoute Alert(string id) => new(DeepLinkKind.Alert, TargetId: id);
    public static DeepLinkRoute AdminPeople(string? tab = null) => new(DeepLinkKind.AdminPeople, Tab: tab);
    public static DeepLinkRoute AdminAudit() => new(DeepLinkKind.AdminAudit);
    public static DeepLinkRoute Privacy() => new(DeepLinkKind.Privacy);
    public static DeepLinkRoute Setup() => new(DeepLinkKind.Setup);
    public static DeepLinkRoute AuthCallback(string code, string? state = null)
        => new(DeepLinkKind.AuthCallback, AuthCode: code, AuthState: state);

    /// <summary>Formats this route as a canonical <c>guildhall://</c> URI string.</summary>
    public string ToCanonicalUriString() => Kind switch
    {
        DeepLinkKind.Home => "guildhall://home",
        DeepLinkKind.Thread => Seq.HasValue
            ? $"guildhall://thread/{Uri.EscapeDataString(TargetId ?? string.Empty)}?seq={Seq.Value.ToString(CultureInfo.InvariantCulture)}"
            : $"guildhall://thread/{Uri.EscapeDataString(TargetId ?? string.Empty)}",
        DeepLinkKind.Project => $"guildhall://project/{Uri.EscapeDataString(TargetId ?? string.Empty)}",
        DeepLinkKind.ProjectBoard => $"guildhall://project/{Uri.EscapeDataString(TargetId ?? string.Empty)}/board",
        DeepLinkKind.BacklogItem => $"guildhall://item/{Uri.EscapeDataString(TargetId ?? string.Empty)}",
        DeepLinkKind.Run => $"guildhall://run/{Uri.EscapeDataString(TargetId ?? string.Empty)}",
        DeepLinkKind.Job => $"guildhall://job/{Uri.EscapeDataString(TargetId ?? string.Empty)}",
        DeepLinkKind.Inbox => "guildhall://inbox",
        DeepLinkKind.Brief => !string.IsNullOrEmpty(Date)
            ? $"guildhall://brief/{Uri.EscapeDataString(Date)}"
            : "guildhall://brief",
        DeepLinkKind.SettingsSigning => "guildhall://settings/signing",
        DeepLinkKind.SettingsPrivacy => "guildhall://settings/privacy",
        DeepLinkKind.AdminHub => !string.IsNullOrEmpty(Tab)
            ? $"guildhall://admin/hub?tab={Uri.EscapeDataString(Tab)}"
            : "guildhall://admin/hub",
        DeepLinkKind.Alert => $"guildhall://alert/{Uri.EscapeDataString(TargetId ?? string.Empty)}",
        DeepLinkKind.AdminPeople => !string.IsNullOrEmpty(Tab)
            ? $"guildhall://admin/people?tab={Uri.EscapeDataString(Tab)}"
            : "guildhall://admin/people",
        DeepLinkKind.AdminAudit => "guildhall://admin/audit",
        DeepLinkKind.Privacy => "guildhall://privacy",
        DeepLinkKind.Setup => "guildhall://setup",
        DeepLinkKind.AuthCallback => !string.IsNullOrEmpty(AuthState)
            ? $"guildhall://auth?code={Uri.EscapeDataString(AuthCode ?? string.Empty)}&state={Uri.EscapeDataString(AuthState)}"
            : $"guildhall://auth?code={Uri.EscapeDataString(AuthCode ?? string.Empty)}",
        _ => "guildhall://home",
    };

    public Uri ToCanonicalUri() => new(ToCanonicalUriString());
}

/// <summary>Parses and formats <c>guildhall://</c> protocol activation URIs.</summary>
public static class DeepLinkRouter
{
    public const string Scheme = "guildhall";

    public static DeepLinkRoute? Parse(string? uriString)
    {
        if (string.IsNullOrWhiteSpace(uriString))
        {
            return null;
        }

        return Uri.TryCreate(uriString.Trim(), UriKind.Absolute, out var uri) ? Parse(uri) : null;
    }

    public static DeepLinkRoute? Parse(Uri? uri)
    {
        if (uri is null || !uri.Scheme.Equals(Scheme, StringComparison.OrdinalIgnoreCase))
        {
            return null;
        }

        var segments = new List<string>();
        if (!string.IsNullOrEmpty(uri.Host))
        {
            segments.Add(Uri.UnescapeDataString(uri.Host));
        }

        foreach (var part in uri.AbsolutePath.Split('/', StringSplitOptions.RemoveEmptyEntries))
        {
            segments.Add(Uri.UnescapeDataString(part));
        }

        var query = ParseQuery(uri.Query);
        if (segments.Count == 0)
        {
            return DeepLinkRoute.Home();
        }

        var head = segments[0].ToLowerInvariant();
        return head switch
        {
            "home" => DeepLinkRoute.Home(),
            "thread" => segments.Count >= 2 && !string.IsNullOrEmpty(segments[1])
                ? DeepLinkRoute.Thread(
                    segments[1],
                    query.TryGetValue("seq", out var seqRaw) && long.TryParse(seqRaw, NumberStyles.Integer, CultureInfo.InvariantCulture, out var seqVal)
                        ? seqVal
                        : null)
                : DeepLinkRoute.Home(),
            "project" => segments.Count >= 2 && !string.IsNullOrEmpty(segments[1])
                ? (segments.Count >= 3 && segments[2].Equals("board", StringComparison.OrdinalIgnoreCase)
                    ? DeepLinkRoute.ProjectBoard(segments[1])
                    : DeepLinkRoute.Project(segments[1]))
                : DeepLinkRoute.Home(),
            "item" => segments.Count >= 2 && !string.IsNullOrEmpty(segments[1])
                ? DeepLinkRoute.BacklogItem(segments[1])
                : DeepLinkRoute.Home(),
            "run" => segments.Count >= 2 && !string.IsNullOrEmpty(segments[1])
                ? DeepLinkRoute.Run(segments[1])
                : DeepLinkRoute.Home(),
            "job" => segments.Count >= 2 && !string.IsNullOrEmpty(segments[1])
                ? DeepLinkRoute.Job(segments[1])
                : DeepLinkRoute.Home(),
            "inbox" => DeepLinkRoute.Inbox(),
            "brief" => DeepLinkRoute.Brief(segments.Count >= 2 && !string.IsNullOrEmpty(segments[1]) ? segments[1] : null),
            "settings" => (segments.Count >= 2 ? segments[1].ToLowerInvariant() : string.Empty) switch
            {
                "signing" => DeepLinkRoute.SettingsSigning(),
                _ => DeepLinkRoute.SettingsPrivacy(),
            },
            "alert" => segments.Count >= 2 && !string.IsNullOrEmpty(segments[1])
                ? DeepLinkRoute.Alert(segments[1])
                : DeepLinkRoute.AdminHub("health"),
            "admin" => ParseAdmin(segments, query),
            "privacy" => DeepLinkRoute.Privacy(),
            "setup" => DeepLinkRoute.Setup(),
            "auth" => query.TryGetValue("code", out var code) && !string.IsNullOrEmpty(code)
                ? DeepLinkRoute.AuthCallback(code, query.TryGetValue("state", out var state) ? state : null)
                : DeepLinkRoute.Home(),
            _ => DeepLinkRoute.Home(),
        };
    }

    private static DeepLinkRoute ParseAdmin(List<string> segments, Dictionary<string, string> query)
    {
        var sub = segments.Count >= 2 ? segments[1].ToLowerInvariant() : "hub";
        query.TryGetValue("tab", out var tab);
        var normTab = string.IsNullOrWhiteSpace(tab) ? null : tab.ToLowerInvariant();

        return sub switch
        {
            "hub" or "p18" => DeepLinkRoute.AdminHub(normTab),
            "nodes" => DeepLinkRoute.AdminHub("queue"),
            "walls" => DeepLinkRoute.AdminHub("walls"),
            "people" => DeepLinkRoute.AdminPeople(normTab),
            "p19" => DeepLinkRoute.AdminPeople(
                segments.Count >= 3 && !string.IsNullOrEmpty(segments[2])
                    ? segments[2].ToLowerInvariant()
                    : normTab),
            "signing" => DeepLinkRoute.AdminPeople("signing"),
            "audit" or "p20" => DeepLinkRoute.AdminAudit(),
            _ => DeepLinkRoute.AdminHub(),
        };
    }

    internal static Dictionary<string, string> ParseQuery(string? queryString)
    {
        var result = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        if (string.IsNullOrEmpty(queryString))
        {
            return result;
        }

        var trimmed = queryString.StartsWith('?') ? queryString[1..] : queryString;
        foreach (var pair in trimmed.Split('&', StringSplitOptions.RemoveEmptyEntries))
        {
            var idx = pair.IndexOf('=');
            if (idx <= 0)
            {
                continue;
            }

            var k = Uri.UnescapeDataString(pair[..idx].Replace('+', ' '));
            var v = Uri.UnescapeDataString(pair[(idx + 1)..].Replace('+', ' '));
            result[k] = v;
        }

        return result;
    }
}
