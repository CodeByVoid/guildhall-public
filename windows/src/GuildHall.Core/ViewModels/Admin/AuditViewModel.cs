// Pure net8.0 ViewModel, RPC adapter, SHA-256 hash-chain verifier, and CSV/JSON exporter for
// P20 Admin · Audit log (WP-156).
// Strictly immutable / read-only (R5: nobody, owner & super_admin included, can edit, disable,
// or delete audit rows).

using System.Collections.ObjectModel;
using System.Globalization;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;

namespace GuildHall.Core.ViewModels.Admin;

/// <summary>One immutable audit log entry displayed in P20.</summary>
public sealed record AuditRecordItem(
    long Seq,
    long AtMs,
    string Actor,
    string Action,
    string Target,
    string DetailsJson,
    string ClientKind,
    string DeviceId,
    string HashHex)
{
    public static AuditRecordItem FromProto(AuditRecord r) => new(
        r.Seq,
        r.At,
        r.Actor,
        r.Action,
        r.Target,
        r.DetailsJson,
        ProtoEnumName.Get(r.ClientKind),
        r.DeviceId,
        Convert.ToHexString(r.Hash.ToByteArray()).ToLowerInvariant());

    /// <summary>Computes deterministic SHA-256 chain hash over previous hash + canonical fields.</summary>
    public static string ComputeChainedHash(string previousHashHex, long seq, long atMs, string actor, string action, string target, string detailsJson)
    {
        var canonical = string.Create(
            CultureInfo.InvariantCulture,
            $"{previousHashHex}|{seq}|{atMs}|{actor}|{action}|{target}|{detailsJson}");
        var digest = SHA256.HashData(Encoding.UTF8.GetBytes(canonical));
        return Convert.ToHexString(digest).ToLowerInvariant();
    }
}

/// <summary>Query parameters for P20 Audit log.</summary>
public sealed record AuditQueryFilter(
    long? FromMs = null,
    long? ToMs = null,
    string Actor = "",
    IReadOnlyList<string>? Actions = null,
    string Target = "",
    bool IncludeSecurity = false);

/// <summary>Result returned by <see cref="IAuditServiceClient.QueryAuditAsync"/>.</summary>
public sealed record AuditQueryResult(
    IReadOnlyList<AuditRecordItem> Records,
    bool ChainVerified,
    long? MismatchSeq = null);

/// <summary>Export bundle metadata returned by <see cref="IAuditServiceClient.ExportAuditAsync"/>.</summary>
public sealed record AuditExportResult(
    string FileName,
    string Sha256,
    long SizeBytes,
    string ContentType);

/// <summary>Service boundary for P20 Admin · Audit log.</summary>
public interface IAuditServiceClient
{
    Task<AuditQueryResult> QueryAuditAsync(AuditQueryFilter filter, CancellationToken ct = default);
    Task<AuditExportResult> ExportAuditAsync(long? fromMs, long? toMs, CancellationToken ct = default);
}

/// <summary>Live Connect RPC client for P20 Admin · Audit log.</summary>
public sealed class RpcAuditServiceClient : IAuditServiceClient
{
    private readonly GuildRpcClient _rpc;

    public RpcAuditServiceClient(GuildRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public async Task<AuditQueryResult> QueryAuditAsync(AuditQueryFilter filter, CancellationToken ct = default)
    {
        var req = new QueryAuditRequest
        {
            Actor = filter.Actor ?? string.Empty,
            Target = filter.Target ?? string.Empty,
            IncludeSecurity = filter.IncludeSecurity,
            PageSize = 200,
        };
        if (filter.FromMs.HasValue || filter.ToMs.HasValue)
        {
            req.Time = new TimeRange();
            if (filter.FromMs.HasValue) req.Time.From = filter.FromMs.Value;
            if (filter.ToMs.HasValue) req.Time.To = filter.ToMs.Value;
        }

        if (filter.Actions is not null)
        {
            foreach (var action in filter.Actions)
            {
                if (!string.IsNullOrWhiteSpace(action))
                {
                    req.Action.Add(action.Trim());
                }
            }
        }

        var resp = await _rpc.CallAsync(
            "AdminService",
            "QueryAudit",
            req,
            QueryAuditResponse.Parser,
            ct).ConfigureAwait(false);
        var items = resp.Records.Select(AuditRecordItem.FromProto).ToArray();
        return new AuditQueryResult(items, resp.ChainVerified, resp.ChainVerified ? null : items.FirstOrDefault()?.Seq);
    }

    public async Task<AuditExportResult> ExportAuditAsync(long? fromMs, long? toMs, CancellationToken ct = default)
    {
        var req = new ExportAuditRequest { IdempotencyKey = GuildUuidV7.Generate() };
        if (fromMs.HasValue || toMs.HasValue)
        {
            req.Time = new TimeRange();
            if (fromMs.HasValue) req.Time.From = fromMs.Value;
            if (toMs.HasValue) req.Time.To = toMs.Value;
        }

        var resp = await _rpc.CallAsync(
            "AdminService",
            "ExportAudit",
            req,
            ExportAuditResponse.Parser,
            ct).ConfigureAwait(false);
        var blob = resp.Export;
        return new AuditExportResult(
            FileName: string.IsNullOrEmpty(blob?.Name) ? "guildhall-audit.json" : blob.Name,
            Sha256: blob?.Sha256 ?? string.Empty,
            SizeBytes: blob?.SizeBytes ?? 0,
            ContentType: string.IsNullOrEmpty(blob?.ContentType) ? "application/json" : blob.ContentType);
    }
}

/// <summary>In-memory fake audit log with real SHA-256 hash chaining for P20 unit tests.</summary>
public sealed class FakeAuditServiceClient : IAuditServiceClient
{
    public List<AuditRecordItem> Entries { get; } = new();
    public bool ShouldFail { get; set; }
    public bool ForceTamperedChain { get; set; }

    public FakeAuditServiceClient(bool seedDefaults = true)
    {
        if (seedDefaults)
        {
            AppendChained("mem_owner", "setting.changed", "buildq.exclusive_window", "{\"old\":\"23:00-03:00\",\"new\":\"22:00-02:00\"}", "CLIENT_KIND_WINDOWS", "dev_win_main", 1_797_110_000_000);
            AppendChained("mem_owner", "privacy.acked", "v1", "{\"version\":1}", "CLIENT_KIND_WINDOWS", "dev_win_main", 1_797_115_000_000);
            AppendChained("mem_admin", "alert.acked", "alt_01", "{\"note\":\"Investigating\"}", "CLIENT_KIND_WINDOWS", "dev_win_main", 1_797_118_000_000);
        }
    }

    public AuditRecordItem AppendChained(
        string actor,
        string action,
        string target,
        string detailsJson,
        string clientKind = "CLIENT_KIND_WINDOWS",
        string deviceId = "dev_win_main",
        long? atMs = null)
    {
        var seq = Entries.Count + 1L;
        var prevHash = Entries.Count == 0 ? "genesis" : Entries[^1].HashHex;
        var ts = atMs ?? DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        var hash = AuditRecordItem.ComputeChainedHash(prevHash, seq, ts, actor, action, target, detailsJson);
        var item = new AuditRecordItem(seq, ts, actor, action, target, detailsJson, clientKind, deviceId, hash);
        Entries.Add(item);
        return item;
    }

    public Task<AuditQueryResult> QueryAuditAsync(AuditQueryFilter filter, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Audit log unavailable");

        IEnumerable<AuditRecordItem> query = Entries;
        if (!string.IsNullOrWhiteSpace(filter.Actor))
        {
            query = query.Where(e => e.Actor.Contains(filter.Actor, StringComparison.OrdinalIgnoreCase));
        }

        if (!string.IsNullOrWhiteSpace(filter.Target))
        {
            query = query.Where(e => e.Target.Contains(filter.Target, StringComparison.OrdinalIgnoreCase));
        }

        if (filter.Actions is { Count: > 0 })
        {
            var actionSet = new HashSet<string>(filter.Actions, StringComparer.OrdinalIgnoreCase);
            query = query.Where(e => actionSet.Contains(e.Action));
        }

        if (filter.FromMs.HasValue)
        {
            query = query.Where(e => e.AtMs >= filter.FromMs.Value);
        }

        if (filter.ToMs.HasValue)
        {
            query = query.Where(e => e.AtMs <= filter.ToMs.Value);
        }

        if (!filter.IncludeSecurity)
        {
            query = query.Where(e => !e.Action.StartsWith("security.", StringComparison.OrdinalIgnoreCase));
        }

        var list = query.ToArray();
        var (ok, mismatchSeq) = ForceTamperedChain
            ? (false, list.Length > 0 ? list[^1].Seq : 1L)
            : AuditViewModel.VerifyHashChain(Entries);
        return Task.FromResult(new AuditQueryResult(list, ok, mismatchSeq));
    }

    public Task<AuditExportResult> ExportAuditAsync(long? fromMs, long? toMs, CancellationToken ct = default)
    {
        if (ShouldFail) throw new InvalidOperationException("Export unavailable");
        var json = JsonSerializer.Serialize(Entries);
        var bytes = Encoding.UTF8.GetBytes(json);
        var sha = Convert.ToHexString(SHA256.HashData(bytes)).ToLowerInvariant();
        return Task.FromResult(new AuditExportResult("guildhall-audit.json", sha, bytes.LongLength, "application/json"));
    }
}

/// <summary>Immutable read-only ViewModel for P20 Admin · Audit log (WP-156).</summary>
public sealed class AuditViewModel : ObservableObject
{
    private readonly IAuditServiceClient _service;
    private readonly MemberRoleSet _roles;
    private readonly IGuildClock _clock;

    private AuditRecordItem? _selectedRecord;
    private bool _chainVerified = true;
    private long? _mismatchSeq;
    private string _actorFilter = string.Empty;
    private string _actionFilter = string.Empty;
    private string _targetFilter = string.Empty;
    private bool _includeSecurityEvents;
    private int? _timeWindowHours;
    private AuditExportResult? _lastExport;
    private bool _isLoading;
    private bool _isExporting;
    private string? _errorMessage;

    public AuditViewModel(IAuditServiceClient service, MemberRoleSet roles, IGuildClock? clock = null)
    {
        _service = service ?? throw new ArgumentNullException(nameof(service));
        _roles = roles ?? throw new ArgumentNullException(nameof(roles));
        _clock = clock ?? SystemGuildClock.Instance;
    }

    public ObservableCollection<AuditRecordItem> Records { get; } = new();

    public bool IsSuperAdmin => _roles.IsSuperAdmin;
    public bool CanDeleteOrDisableRows => false; // R5 invariant: ALWAYS false for every role incl. owner & super_admin!

    public AuditRecordItem? SelectedRecord
    {
        get => _selectedRecord;
        set => SetProperty(ref _selectedRecord, value);
    }

    public bool ChainVerified
    {
        get => _chainVerified;
        private set => SetProperty(ref _chainVerified, value);
    }

    public long? MismatchSeq
    {
        get => _mismatchSeq;
        private set => SetProperty(ref _mismatchSeq, value);
    }

    public string ActorFilter { get => _actorFilter; set => SetProperty(ref _actorFilter, value); }
    public string ActionFilter { get => _actionFilter; set => SetProperty(ref _actionFilter, value); }
    public string TargetFilter { get => _targetFilter; set => SetProperty(ref _targetFilter, value); }
    public bool IncludeSecurityEvents { get => _includeSecurityEvents; set => SetProperty(ref _includeSecurityEvents, value); }
    public int? TimeWindowHours { get => _timeWindowHours; set => SetProperty(ref _timeWindowHours, value); }

    public AuditExportResult? LastExport
    {
        get => _lastExport;
        private set => SetProperty(ref _lastExport, value);
    }

    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public bool IsExporting { get => _isExporting; private set => SetProperty(ref _isExporting, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public string ChainStatusText(GuildLocale locale)
        => ChainVerified
            ? AdminL10n.Get(locale, "win.p20.verifyOk")
            : AdminL10n.Get(locale, "win.p20.verifyFailed", ("seq", MismatchSeq ?? 0));

    /// <summary>Verifies an ordered sequence of chained audit records locally via SHA-256.</summary>
    public static (bool Verified, long? MismatchSeq) VerifyHashChain(IReadOnlyList<AuditRecordItem> records)
    {
        ArgumentNullException.ThrowIfNull(records);
        var prev = "genesis";
        foreach (var rec in records.OrderBy(static r => r.Seq))
        {
            var expected = AuditRecordItem.ComputeChainedHash(
                prev,
                rec.Seq,
                rec.AtMs,
                rec.Actor,
                rec.Action,
                rec.Target,
                rec.DetailsJson);
            if (!string.Equals(expected, rec.HashHex, StringComparison.OrdinalIgnoreCase))
            {
                return (false, rec.Seq);
            }

            prev = rec.HashHex;
        }

        return (true, null);
    }

    public async Task QueryAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            long? fromMs = TimeWindowHours.HasValue
                ? _clock.UtcNowMs() - (TimeWindowHours.Value * 3_600_000L)
                : null;
            var actions = ActionFilter
                .Split(',', StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries);

            var res = await _service.QueryAuditAsync(
                new AuditQueryFilter(
                    FromMs: fromMs,
                    ToMs: null,
                    Actor: ActorFilter.Trim(),
                    Actions: actions,
                    Target: TargetFilter.Trim(),
                    IncludeSecurity: IsSuperAdmin && IncludeSecurityEvents),
                ct).ConfigureAwait(false);

            Records.Clear();
            foreach (var rec in res.Records)
            {
                Records.Add(rec);
            }

            ChainVerified = res.ChainVerified;
            MismatchSeq = res.MismatchSeq;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsLoading = false;
        }
    }

    public async Task<AuditExportResult?> ExportFromHubAsync(CancellationToken ct = default)
    {
        IsExporting = true;
        ErrorMessage = null;
        try
        {
            long? fromMs = TimeWindowHours.HasValue
                ? _clock.UtcNowMs() - (TimeWindowHours.Value * 3_600_000L)
                : null;
            LastExport = await _service.ExportAuditAsync(fromMs, null, ct).ConfigureAwait(false);
            return LastExport;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            IsExporting = false;
        }
    }

    /// <summary>Renders an RFC 4180 verified CSV snapshot of the loaded audit rows.</summary>
    public string ExportCsvSnapshot()
    {
        var sb = new StringBuilder();
        sb.AppendLine("seq,at_ms,actor,action,target,client_kind,device_id,hash,details_json");
        foreach (var r in Records)
        {
            sb.Append(r.Seq.ToString(CultureInfo.InvariantCulture)).Append(',')
              .Append(r.AtMs.ToString(CultureInfo.InvariantCulture)).Append(',')
              .Append(AdminL10n.CsvEscape(r.Actor)).Append(',')
              .Append(AdminL10n.CsvEscape(r.Action)).Append(',')
              .Append(AdminL10n.CsvEscape(r.Target)).Append(',')
              .Append(AdminL10n.CsvEscape(r.ClientKind)).Append(',')
              .Append(AdminL10n.CsvEscape(r.DeviceId)).Append(',')
              .Append(AdminL10n.CsvEscape(r.HashHex)).Append(',')
              .AppendLine(AdminL10n.CsvEscape(r.DetailsJson));
        }

        return sb.ToString();
    }

    /// <summary>Renders a verified JSON bundle including chain verification metadata.</summary>
    public string ExportJsonSnapshot()
    {
        var payload = new
        {
            chain_verified = ChainVerified,
            mismatch_seq = MismatchSeq,
            count = Records.Count,
            records = Records,
        };
        return JsonSerializer.Serialize(payload, new JsonSerializerOptions { WriteIndented = true });
    }
}
