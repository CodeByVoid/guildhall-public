// WP-155 pure cross-platform ViewModels for P09 Inbox, P16 Search, P22 Board,
// P29 Backlog item, and P30 Notifications (with AppNotificationManager bridge interface).
// Spec: Dev Plan §8.4, §8.7, §14.1, §22 WP-155 (parity with WP-144); Master Plan D2, R6, R29, R30, R31.

using System.Collections.Immutable;
using System.Text.Json;
using CommunityToolkit.Mvvm.ComponentModel;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;
using ProtoBacklogItem = GuildHall.Core.Gen.V1.BacklogItem;

namespace GuildHall.Core.ViewModels.Workspace;

// ============================================================================
// P09 Inbox
// ============================================================================

public enum InboxFilterTab
{
    All,
    Approvals,
    Mentions,
    Handovers,
    Unread,
}

/// <summary>ViewModel for P09 Unified Inbox (WP-155): notifications, read-only Feishu approvals (zero Approve), SignOffRelease, OwnershipTransfer, TwoPerson (R30), Handovers.</summary>
public sealed class InboxViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly IGuildClock _clock;

    private ImmutableArray<NotificationRecord> _notifications = ImmutableArray<NotificationRecord>.Empty;
    private ImmutableArray<FeishuApprovalCardRecord> _feishuApprovals = ImmutableArray<FeishuApprovalCardRecord>.Empty;
    private ImmutableArray<SignOffRequestRecord> _signoffs = ImmutableArray<SignOffRequestRecord>.Empty;
    private ImmutableArray<TwoPersonRequestRecord> _twoPersonRequests = ImmutableArray<TwoPersonRequestRecord>.Empty;
    private ImmutableArray<HandoverRecord> _handovers = ImmutableArray<HandoverRecord>.Empty;
    private OwnershipTransferRecord? _pendingOwnershipTransfer;
    private MemberRecord? _currentMember;
    private bool _isAdminFallback;
    private InboxFilterTab _activeTab = InboxFilterTab.All;
    private bool _isLoading;
    private string? _busyItemId;
    private string? _errorMessage;

    public InboxViewModel(IWorkspaceRpcClient rpc, IGuildClock? clock = null)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _clock = clock ?? SystemGuildClock.Instance;
    }

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        set
        {
            if (SetProperty(ref _currentMember, value))
            {
                OnPropertyChanged(nameof(RoleSet));
                OnPropertyChanged(nameof(CanSignOffRelease));
            }
        }
    }

    public bool IsAdminFallback
    {
        get => _isAdminFallback;
        set => SetProperty(ref _isAdminFallback, value);
    }

    public WorkspaceRoleSet RoleSet => WorkspaceRoleSet.FromMember(_currentMember, _isAdminFallback);
    public bool CanSignOffRelease => RoleSet.IsReleaseManager || RoleSet.IsOwner;

    public InboxFilterTab ActiveTab
    {
        get => _activeTab;
        set
        {
            if (SetProperty(ref _activeTab, value))
            {
                OnPropertyChanged(nameof(FilteredNotifications));
            }
        }
    }

    public ImmutableArray<NotificationRecord> Notifications => _notifications;
    public ImmutableArray<FeishuApprovalCardRecord> FeishuApprovals => _feishuApprovals;
    public ImmutableArray<SignOffRequestRecord> Signoffs => _signoffs;
    public ImmutableArray<TwoPersonRequestRecord> TwoPersonRequests => _twoPersonRequests;
    public ImmutableArray<HandoverRecord> Handovers => _handovers;
    public OwnershipTransferRecord? PendingOwnershipTransfer => _pendingOwnershipTransfer;

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public string? BusyItemId
    {
        get => _busyItemId;
        private set => SetProperty(ref _busyItemId, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public int UnreadCount
    {
        get
        {
            var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
            return _notifications.Count(n => n.State == unreadEnum);
        }
    }

    public IReadOnlyList<NotificationRecord> FilteredNotifications
    {
        get
        {
            var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
            IEnumerable<NotificationRecord> seq = _notifications.OrderByDescending(static n => n.At).ThenBy(static n => n.Id, StringComparer.Ordinal);
            return _activeTab switch
            {
                InboxFilterTab.Unread => seq.Where(n => n.State == unreadEnum).ToArray(),
                InboxFilterTab.Approvals => seq.Where(static n => IsApprovalKind(n.Kind)).ToArray(),
                InboxFilterTab.Mentions => seq.Where(static n => IsMentionKind(n.Kind)).ToArray(),
                InboxFilterTab.Handovers => seq.Where(static n => IsHandoverKind(n.Kind)).ToArray(),
                _ => seq.ToArray(),
            };
        }
    }

    /// <summary>R6 invariant: Feishu red-line approval cards NEVER show an "Approve" button; only "Open in Feishu".</summary>
    public static IReadOnlyList<string> GetFeishuApprovalActionLabels(GuildLocale locale)
        => new[] { WorkspaceL10n.Format(locale, "win.thread.openInFeishu") };

    public bool CanAcceptOwnershipTransfer(OwnershipTransferRecord transfer, long? nowMs = null)
    {
        var pending = ProtoEnumName.Get(OwnershipTransferState.Pending);
        if (!string.IsNullOrEmpty(transfer.State) && transfer.State != pending) return false;
        var now = nowMs ?? _clock.UtcNowMs();
        if (transfer.ExpiresAt > 0 && now > transfer.ExpiresAt) return false;
        return !string.IsNullOrEmpty(_currentMember?.Id) && transfer.To?.MemberId == _currentMember.Id;
    }

    public string FormatOwnershipCountdown(OwnershipTransferRecord transfer, GuildLocale locale, long? nowMs = null)
    {
        if (transfer.ExpiresAt <= 0) return string.Empty;
        var remSec = (transfer.ExpiresAt - (nowMs ?? _clock.UtcNowMs())) / 1000L;
        if (remSec <= 0) return WorkspaceL10n.Format(locale, "win.inbox.ownership.expired");
        var formatted = GuildL10n.Shared.FormatCountdown(remSec, locale);
        return WorkspaceL10n.Format(locale, "win.inbox.ownership.countdown", ("countdown", formatted));
    }

    /// <summary>R30 invariant: initiator can NEVER self-confirm their own two-person action.</summary>
    public bool CanConfirmTwoPerson(TwoPersonRequestRecord req)
    {
        var pending = ProtoEnumName.Get(TwoPersonState.Pending);
        if (!string.IsNullOrEmpty(req.State) && req.State != pending) return false;
        var meId = _currentMember?.Id ?? string.Empty;
        if (string.IsNullOrEmpty(meId) || req.Initiator?.MemberId == meId) return false;
        return req.NeedsSuperAdmin
            ? (RoleSet.IsSuperAdmin || RoleSet.IsOwner)
            : (RoleSet.IsAdmin || RoleSet.IsReleaseManager || RoleSet.IsSuperAdmin);
    }

    public bool IsCallerTwoPersonInitiator(TwoPersonRequestRecord req)
        => !string.IsNullOrEmpty(_currentMember?.Id) && req.Initiator?.MemberId == _currentMember.Id;

    public static DeepLinkRoute ResolveRoute(NotificationRecord notification)
    {
        if (!string.IsNullOrWhiteSpace(notification.Link) && DeepLinkRouter.Parse(notification.Link) is { } parsed)
        {
            return parsed;
        }

        var r = notification.Ref ?? string.Empty;
        if (r.StartsWith("thr_", StringComparison.Ordinal))
        {
            long? seq = notification.Params.TryGetValue("seq", out var seqRaw) && long.TryParse(seqRaw, out var v) ? v : null;
            return DeepLinkRoute.Thread(r, seq);
        }

        if (r.StartsWith("run_", StringComparison.Ordinal)) return DeepLinkRoute.Run(r);
        if (r.StartsWith("job_", StringComparison.Ordinal)) return DeepLinkRoute.Job(r);
        if (r.StartsWith("bkl_", StringComparison.Ordinal)) return DeepLinkRoute.BacklogItem(r);
        if (r.StartsWith("alr_", StringComparison.Ordinal)) return DeepLinkRoute.Alert(r);
        if (r.StartsWith("prj_", StringComparison.Ordinal)) return DeepLinkRoute.Project(r);
        return DeepLinkRoute.Inbox();
    }

    public void SeedState(
        IEnumerable<NotificationRecord>? notifications = null,
        IEnumerable<FeishuApprovalCardRecord>? feishuApprovals = null,
        IEnumerable<SignOffRequestRecord>? signoffs = null,
        IEnumerable<TwoPersonRequestRecord>? twoPerson = null,
        IEnumerable<HandoverRecord>? handovers = null,
        OwnershipTransferRecord? pendingTransfer = null)
    {
        if (notifications is not null) _notifications = notifications.ToImmutableArray();
        if (feishuApprovals is not null) _feishuApprovals = feishuApprovals.ToImmutableArray();
        if (signoffs is not null) _signoffs = signoffs.ToImmutableArray();
        if (twoPerson is not null) _twoPersonRequests = twoPerson.ToImmutableArray();
        if (handovers is not null) _handovers = handovers.ToImmutableArray();
        if (pendingTransfer is not null) _pendingOwnershipTransfer = pendingTransfer;
        OnPropertyChanged(string.Empty);
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (notifs, _, _) = await _rpc.ListNotificationsAsync(ct).ConfigureAwait(false);
            _notifications = notifs.ToImmutableArray();

            if (RoleSet.IsAdmin || RoleSet.IsReleaseManager || RoleSet.IsSuperAdmin)
            {
                var tp = await _rpc.ListTwoPersonActionsAsync(ct).ConfigureAwait(false);
                _twoPersonRequests = tp.ToImmutableArray();
            }

            if (!string.IsNullOrEmpty(_currentMember?.Id))
            {
                var h = await _rpc.GetHandoverAsync(_currentMember.Id, ct).ConfigureAwait(false);
                if (h is not null)
                {
                    _handovers = ProtoConverters.Upsert(_handovers, h, x => x.HandoverId == h.HandoverId);
                }
            }

            OnPropertyChanged(string.Empty);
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

    public async Task MarkReadAsync(string notificationId, CancellationToken ct = default)
    {
        BusyItemId = notificationId;
        ErrorMessage = null;
        try
        {
            await _rpc.MarkNotificationsReadAsync(new[] { notificationId }, ct).ConfigureAwait(false);
            var readState = ProtoEnumName.Get(NotificationState.Read);
            _notifications = _notifications
                .Select(n => n.Id == notificationId ? n with { State = readState } : n)
                .ToImmutableArray();
            OnPropertyChanged(nameof(Notifications));
            OnPropertyChanged(nameof(FilteredNotifications));
            OnPropertyChanged(nameof(UnreadCount));
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            BusyItemId = null;
        }
    }

    public async Task MarkAllReadAsync(CancellationToken ct = default)
    {
        BusyItemId = "__all__";
        ErrorMessage = null;
        try
        {
            await _rpc.MarkAllNotificationsReadAsync(ct).ConfigureAwait(false);
            var readState = ProtoEnumName.Get(NotificationState.Read);
            _notifications = _notifications.Select(n => n with { State = readState }).ToImmutableArray();
            OnPropertyChanged(nameof(Notifications));
            OnPropertyChanged(nameof(FilteredNotifications));
            OnPropertyChanged(nameof(UnreadCount));
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            BusyItemId = null;
        }
    }

    public async Task<SignOffRequestRecord?> SignOffReleaseAsync(string requestId, SignOffDecision decision, string note = "", CancellationToken ct = default)
    {
        if (!CanSignOffRelease) return null;
        BusyItemId = requestId;
        ErrorMessage = null;
        try
        {
            var updated = await _rpc.SignOffReleaseAsync(requestId, decision, note, ct).ConfigureAwait(false);
            _signoffs = ProtoConverters.Upsert(_signoffs, updated, s => s.RequestId == updated.RequestId);
            OnPropertyChanged(nameof(Signoffs));
            return updated;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            BusyItemId = null;
        }
    }

    public async Task<OwnershipTransferRecord?> AcceptOwnershipTransferAsync(string transferId, CancellationToken ct = default)
    {
        BusyItemId = transferId;
        ErrorMessage = null;
        try
        {
            var updated = await _rpc.AcceptOwnershipTransferAsync(transferId, ct).ConfigureAwait(false);
            _pendingOwnershipTransfer = updated;
            OnPropertyChanged(nameof(PendingOwnershipTransfer));
            return updated;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            BusyItemId = null;
        }
    }

    public async Task<TwoPersonRequestRecord?> ConfirmTwoPersonAsync(string requestId, CancellationToken ct = default)
    {
        BusyItemId = requestId;
        ErrorMessage = null;
        try
        {
            var updated = await _rpc.ConfirmTwoPersonActionAsync(requestId, ct).ConfigureAwait(false);
            _twoPersonRequests = ProtoConverters.Upsert(_twoPersonRequests, updated, r => r.Id == updated.Id);
            OnPropertyChanged(nameof(TwoPersonRequests));
            return updated;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
        finally
        {
            BusyItemId = null;
        }
    }

    private static bool IsApprovalKind(string kind)
        => kind.Contains("signoff", StringComparison.OrdinalIgnoreCase)
            || kind.Contains("approval", StringComparison.OrdinalIgnoreCase)
            || kind.Contains("two_person", StringComparison.OrdinalIgnoreCase);

    private static bool IsMentionKind(string kind)
        => kind.Contains("tag", StringComparison.OrdinalIgnoreCase)
            || kind.Contains("mention", StringComparison.OrdinalIgnoreCase)
            || kind.Contains("needs_input", StringComparison.OrdinalIgnoreCase)
            || kind.Contains("reply", StringComparison.OrdinalIgnoreCase);

    private static bool IsHandoverKind(string kind)
        => kind.Contains("handover", StringComparison.OrdinalIgnoreCase)
            || kind.Contains("ownership", StringComparison.OrdinalIgnoreCase);
}

// ============================================================================
// P16 Search
// ============================================================================

public enum SearchKindFilter
{
    All,
    Threads,
    Messages,
    Projects,
    BacklogItems,
    Commands,
}

public enum SearchVisibilityFilter
{
    All,
    SharedOnly,
    MyPrivateOnly,
}

public sealed record SearchResultRow(
    string Id,
    SearchKindFilter Kind,
    string Title,
    string Subtitle,
    string Snippet,
    string ProjectId,
    string IconKey,
    bool IsPrivate,
    long TimestampMs,
    DeepLinkRoute Route);

/// <summary>ViewModel for P16 Search &amp; Command Palette with strict D2 private-thread isolation.</summary>
public sealed class SearchViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private MemberRecord? _currentMember;
    private ImmutableArray<ProjectRecord> _projects = ImmutableArray<ProjectRecord>.Empty;
    private ImmutableArray<ThreadRecord> _threads = ImmutableArray<ThreadRecord>.Empty;
    private ImmutableArray<BacklogItemRecord> _backlogItems = ImmutableArray<BacklogItemRecord>.Empty;
    private ImmutableArray<SearchHitRecord> _remoteHits = ImmutableArray<SearchHitRecord>.Empty;
    private ImmutableArray<PaletteCommandRecord> _remoteCommands = ImmutableArray<PaletteCommandRecord>.Empty;

    private string _query = string.Empty;
    private SearchKindFilter _kindFilter = SearchKindFilter.All;
    private SearchVisibilityFilter _visibilityFilter = SearchVisibilityFilter.All;
    private string _selectedProjectId = string.Empty;
    private int _selectedIndex;
    private bool _isSearching;
    private string? _errorMessage;

    public SearchViewModel(IWorkspaceRpcClient rpc)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public MemberRecord? CurrentMember
    {
        get => _currentMember;
        set => SetProperty(ref _currentMember, value);
    }

    public string Query
    {
        get => _query;
        set { if (SetProperty(ref _query, value)) SelectedIndex = 0; }
    }

    public SearchKindFilter KindFilter
    {
        get => _kindFilter;
        set { if (SetProperty(ref _kindFilter, value)) SelectedIndex = 0; }
    }

    public SearchVisibilityFilter VisibilityFilter
    {
        get => _visibilityFilter;
        set { if (SetProperty(ref _visibilityFilter, value)) SelectedIndex = 0; }
    }

    public string SelectedProjectId
    {
        get => _selectedProjectId;
        set { if (SetProperty(ref _selectedProjectId, value)) SelectedIndex = 0; }
    }

    public int SelectedIndex
    {
        get => _selectedIndex;
        set => SetProperty(ref _selectedIndex, Math.Max(0, value));
    }

    public bool IsSearching
    {
        get => _isSearching;
        private set => SetProperty(ref _isSearching, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public void SeedLocalIndex(
        IEnumerable<ProjectRecord>? projects = null,
        IEnumerable<ThreadRecord>? threads = null,
        IEnumerable<BacklogItemRecord>? backlog = null)
    {
        if (projects is not null) _projects = projects.ToImmutableArray();
        if (threads is not null) _threads = threads.ToImmutableArray();
        if (backlog is not null) _backlogItems = backlog.ToImmutableArray();
        OnPropertyChanged(string.Empty);
    }

    public async Task ExecuteSearchAsync(CancellationToken ct = default)
    {
        IsSearching = true;
        ErrorMessage = null;
        try
        {
            var scopes = WireScopesFor(_kindFilter);
            var hits = await _rpc.SearchAsync(_query, scopes, _selectedProjectId, limit: 40, ct).ConfigureAwait(false);
            var cmds = await _rpc.ListCommandsAsync(ct).ConfigureAwait(false);
            _remoteHits = hits.ToImmutableArray();
            _remoteCommands = cmds.ToImmutableArray();
            OnPropertyChanged(string.Empty);
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsSearching = false;
        }
    }

    public IReadOnlyList<SearchResultRow> GetResults(GuildLocale locale)
    {
        var callerId = _currentMember?.Id ?? string.Empty;
        var privateVis = ProtoEnumName.Get(ThreadVisibility.Private);
        var byId = new Dictionary<string, SearchResultRow>(StringComparer.Ordinal);

        foreach (var p in _projects)
        {
            byId[$"project:{p.Id}"] = new SearchResultRow(
                Id: $"project:{p.Id}",
                Kind: SearchKindFilter.Projects,
                Title: p.Name,
                Subtitle: string.IsNullOrEmpty(p.Stage) ? p.Id : $"{p.Stage} · {p.Id}",
                Snippet: string.Join(", ", p.RepositoryIds),
                ProjectId: p.Id,
                IconKey: "GhIconProjectsPath",
                IsPrivate: false,
                TimestampMs: p.CreatedAt,
                Route: DeepLinkRoute.Project(p.Id));
        }

        foreach (var t in _threads)
        {
            var isPrivate = t.Visibility == privateVis;
            // Strict D2 privacy guard: NEVER return another member's private thread.
            if (isPrivate && !string.IsNullOrEmpty(callerId) && !string.IsNullOrEmpty(t.CreatorId) && t.CreatorId != callerId)
            {
                continue;
            }

            byId[$"thread:{t.Id}"] = new SearchResultRow(
                Id: $"thread:{t.Id}",
                Kind: SearchKindFilter.Threads,
                Title: string.IsNullOrEmpty(t.Title) ? t.Id : t.Title,
                Subtitle: t.Branch,
                Snippet: t.Status,
                ProjectId: t.ProjectId,
                IconKey: isPrivate ? "GhIconLockPath" : "GhIconThreadPath",
                IsPrivate: isPrivate,
                TimestampMs: t.UpdatedAt,
                Route: DeepLinkRoute.Thread(t.Id));
        }

        foreach (var b in _backlogItems)
        {
            byId[$"backlog:{b.Id}"] = new SearchResultRow(
                Id: $"backlog:{b.Id}",
                Kind: SearchKindFilter.BacklogItems,
                Title: string.IsNullOrEmpty(b.Key) ? b.Title : $"{b.Key} · {b.Title}",
                Subtitle: b.Card?.Column ?? "todo",
                Snippet: b.FieldsJson,
                ProjectId: b.ProjectId,
                IconKey: "GhIconBoardPath",
                IsPrivate: false,
                TimestampMs: b.UpdatedAt,
                Route: DeepLinkRoute.BacklogItem(b.Id));
        }

        foreach (var cmd in _remoteCommands)
        {
            byId[$"command:{cmd.Id}"] = new SearchResultRow(
                Id: $"command:{cmd.Id}",
                Kind: SearchKindFilter.Commands,
                Title: WorkspaceL10n.Format(locale, cmd.TitleKey),
                Subtitle: cmd.Shortcut,
                Snippet: cmd.Link,
                ProjectId: string.Empty,
                IconKey: "GhIconSearchPath",
                IsPrivate: false,
                TimestampMs: 0,
                Route: DeepLinkRouter.Parse(cmd.Link) ?? DeepLinkRoute.Home());
        }

        foreach (var hit in _remoteHits)
        {
            if (hit.IsPrivate && !string.IsNullOrEmpty(callerId) && !string.IsNullOrEmpty(hit.CreatorId) && hit.CreatorId != callerId)
            {
                continue;
            }

            var kind = MapRemoteKind(hit.Kind);
            var route = kind switch
            {
                SearchKindFilter.Threads => DeepLinkRoute.Thread(hit.Id),
                SearchKindFilter.Messages => DeepLinkRoute.Thread(string.IsNullOrEmpty(hit.ThreadId) ? hit.Id : hit.ThreadId),
                SearchKindFilter.Projects => DeepLinkRoute.Project(hit.Id),
                SearchKindFilter.BacklogItems => DeepLinkRoute.BacklogItem(hit.Id),
                _ => DeepLinkRoute.Home(),
            };
            var id = $"{hit.Kind}:{hit.Id}";
            if (!byId.ContainsKey(id))
            {
                byId[id] = new SearchResultRow(
                    Id: id,
                    Kind: kind,
                    Title: hit.Title,
                    Subtitle: hit.Kind,
                    Snippet: hit.Snippet,
                    ProjectId: hit.ProjectId,
                    IconKey: hit.IsPrivate ? "GhIconLockPath" : "GhIconSearchPath",
                    IsPrivate: hit.IsPrivate,
                    TimestampMs: hit.At,
                    Route: route);
            }
        }

        var tokens = (_query ?? string.Empty).Trim().ToLowerInvariant().Split(' ', StringSplitOptions.RemoveEmptyEntries);
        return byId.Values
            .Where(r => _kindFilter == SearchKindFilter.All || r.Kind == _kindFilter)
            .Where(r => string.IsNullOrEmpty(_selectedProjectId) || r.ProjectId == _selectedProjectId || r.Kind == SearchKindFilter.Commands)
            .Where(r => _visibilityFilter switch
            {
                SearchVisibilityFilter.SharedOnly => !r.IsPrivate,
                SearchVisibilityFilter.MyPrivateOnly => r.IsPrivate,
                _ => true,
            })
            .Where(r =>
            {
                if (tokens.Length == 0) return true;
                var hay = $"{r.Title} {r.Subtitle} {r.Snippet} {r.ProjectId}".ToLowerInvariant();
                return tokens.All(tok => hay.Contains(tok, StringComparison.Ordinal));
            })
            .OrderByDescending(static r => r.TimestampMs)
            .ThenBy(static r => r.Title, StringComparer.OrdinalIgnoreCase)
            .ToArray();
    }

    public void MoveSelectionDown(int totalCount)
    {
        if (totalCount <= 0) { SelectedIndex = 0; return; }
        SelectedIndex = Math.Min(totalCount - 1, SelectedIndex + 1);
    }

    public void MoveSelectionUp()
        => SelectedIndex = Math.Max(0, SelectedIndex - 1);

    private static IReadOnlyList<string> WireScopesFor(SearchKindFilter kind) => kind switch
    {
        SearchKindFilter.Threads => new[] { "thread" },
        SearchKindFilter.Messages => new[] { "message" },
        SearchKindFilter.Projects => new[] { "project" },
        SearchKindFilter.BacklogItems => new[] { "backlog_item" },
        SearchKindFilter.Commands => new[] { "command" },
        _ => Array.Empty<string>(),
    };

    private static SearchKindFilter MapRemoteKind(string kind) => (kind ?? string.Empty).ToLowerInvariant() switch
    {
        "thread" => SearchKindFilter.Threads,
        "message" => SearchKindFilter.Messages,
        "project" => SearchKindFilter.Projects,
        "backlog_item" => SearchKindFilter.BacklogItems,
        _ => SearchKindFilter.Commands,
    };
}

// ============================================================================
// P22 Board & P29 Backlog Item (Shared Sync/Conflict Engine)
// ============================================================================

public enum BacklogSyncBadgeKind
{
    Synced,
    Pending,
    LocalOnly,
    ChangedInFeishu,
    Conflict,
}

public sealed record BacklogSyncBadgeModel(
    BacklogSyncBadgeKind Kind,
    string Label,
    StatusChipTone Tone);

public sealed record ConflictFieldEntry(
    string Field,
    string LocalValue,
    string RemoteValue,
    string BaseValue,
    bool IsResolved = false,
    string? ResolvedValue = null);

public sealed record BoardConflictSession(
    string ItemId,
    string ItemKey,
    string ItemTitle,
    bool IsVersionConflict,
    long LocalVersion,
    long ServerVersion,
    ImmutableArray<ConflictFieldEntry> Fields)
{
    public bool HasUnresolvedFields => Fields.Any(static f => !f.IsResolved);
}

public sealed record StructuredBaseField(string Key, string Value);

public sealed record ParsedBacklogFields(
    string Title,
    string Priority,
    string Assignee,
    string Description,
    ImmutableArray<StructuredBaseField> CustomFields,
    bool FeishuChangedUnreviewed,
    ImmutableArray<string> FeishuChangedFields,
    ImmutableArray<string> LinkedThreadIds,
    ImmutableArray<string> HistoryLines);

public static class BacklogFieldsHelper
{
    public static readonly ImmutableArray<string> DefaultColumns = ImmutableArray.Create("todo", "in_progress", "review", "done");

    public static string ColumnLabel(string column, GuildLocale locale) => column switch
    {
        "todo" => WorkspaceL10n.Format(locale, "board.column.todo"),
        "in_progress" => WorkspaceL10n.Format(locale, "board.column.inProgress"),
        "review" => WorkspaceL10n.Format(locale, "board.column.review"),
        "done" => WorkspaceL10n.Format(locale, "board.column.done"),
        _ => column,
    };

    public static ParsedBacklogFields Parse(BacklogItemRecord item)
    {
        var priority = "P2";
        var assignee = string.Empty;
        var description = string.Empty;
        var feishuChanged = false;
        var changedFields = ImmutableArray.CreateBuilder<string>();
        var linkedThreads = ImmutableArray.CreateBuilder<string>();
        var history = ImmutableArray.CreateBuilder<string>();
        var custom = ImmutableArray.CreateBuilder<StructuredBaseField>();

        if (!string.IsNullOrWhiteSpace(item.FieldsJson))
        {
            try
            {
                using var doc = JsonDocument.Parse(item.FieldsJson);
                if (doc.RootElement.ValueKind == JsonValueKind.Object)
                {
                    foreach (var prop in doc.RootElement.EnumerateObject())
                    {
                        switch (prop.Name)
                        {
                            case "priority":
                                priority = prop.Value.ToString();
                                break;
                            case "assignee":
                                assignee = prop.Value.ToString();
                                break;
                            case "description":
                                description = prop.Value.ToString();
                                break;
                            case "feishu_changed":
                            case "changed_in_feishu":
                                feishuChanged = prop.Value.ValueKind == JsonValueKind.True;
                                break;
                            case "feishu_changed_fields":
                                if (prop.Value.ValueKind == JsonValueKind.Array)
                                {
                                    foreach (var el in prop.Value.EnumerateArray()) changedFields.Add(el.ToString());
                                    if (changedFields.Count > 0) feishuChanged = true;
                                }

                                break;
                            case "linked_threads":
                                if (prop.Value.ValueKind == JsonValueKind.Array)
                                {
                                    foreach (var el in prop.Value.EnumerateArray()) linkedThreads.Add(el.ToString());
                                }

                                break;
                            case "history":
                                if (prop.Value.ValueKind == JsonValueKind.Array)
                                {
                                    foreach (var el in prop.Value.EnumerateArray()) history.Add(el.ToString());
                                }

                                break;
                            case "title":
                                break;
                            default:
                                custom.Add(new StructuredBaseField(prop.Name, prop.Value.ToString()));
                                break;
                        }
                    }
                }
            }
            catch (JsonException)
            {
                // Keep defaults for malformed fixture JSON.
            }
        }

        return new ParsedBacklogFields(
            Title: item.Title,
            Priority: priority,
            Assignee: assignee,
            Description: description,
            CustomFields: custom.ToImmutable(),
            FeishuChangedUnreviewed: feishuChanged,
            FeishuChangedFields: changedFields.ToImmutable(),
            LinkedThreadIds: linkedThreads.ToImmutable(),
            HistoryLines: history.ToImmutable());
    }

    public static BacklogSyncBadgeKind ResolveSyncBadgeKind(BacklogItemRecord item)
    {
        if (!item.Conflicts.IsEmpty || item.SyncState == ProtoEnumName.Get(SyncState.Conflict))
            return BacklogSyncBadgeKind.Conflict;

        var parsed = Parse(item);
        if (parsed.FeishuChangedUnreviewed)
            return BacklogSyncBadgeKind.ChangedInFeishu;

        if (item.SyncState == ProtoEnumName.Get(SyncState.Pending))
            return BacklogSyncBadgeKind.Pending;
        if (item.SyncState == ProtoEnumName.Get(SyncState.LocalOnly))
            return BacklogSyncBadgeKind.LocalOnly;
        return BacklogSyncBadgeKind.Synced;
    }

    public static BacklogSyncBadgeModel GetSyncBadge(BacklogItemRecord item, GuildLocale locale)
    {
        var kind = ResolveSyncBadgeKind(item);
        return kind switch
        {
            BacklogSyncBadgeKind.Conflict => new BacklogSyncBadgeModel(kind, WorkspaceL10n.Format(locale, "win.board.sync.conflict"), StatusChipTone.Critical),
            BacklogSyncBadgeKind.ChangedInFeishu => new BacklogSyncBadgeModel(kind, WorkspaceL10n.Format(locale, "win.board.sync.feishuChanged"), StatusChipTone.Warning),
            BacklogSyncBadgeKind.Pending => new BacklogSyncBadgeModel(kind, WorkspaceL10n.Format(locale, "win.board.sync.pending"), StatusChipTone.Info),
            BacklogSyncBadgeKind.LocalOnly => new BacklogSyncBadgeModel(kind, WorkspaceL10n.Format(locale, "win.board.sync.localOnly"), StatusChipTone.Neutral),
            _ => new BacklogSyncBadgeModel(kind, WorkspaceL10n.Format(locale, "win.board.sync.synced"), StatusChipTone.Success),
        };
    }

    public static BoardConflictSession FromFeishuConflicts(BacklogItemRecord item)
    {
        var fields = item.Conflicts.Select(static c => new ConflictFieldEntry(
            Field: c.Field,
            LocalValue: c.LocalJson.Trim().Trim('"'),
            RemoteValue: c.RemoteJson.Trim().Trim('"'),
            BaseValue: c.BaseJson.Trim().Trim('"'))).ToImmutableArray();

        return new BoardConflictSession(
            ItemId: item.Id,
            ItemKey: item.Key,
            ItemTitle: item.Title,
            IsVersionConflict: false,
            LocalVersion: item.Version,
            ServerVersion: item.Version,
            Fields: fields);
    }

    public static BoardConflictSession FromVersionConflict(
        BacklogItemRecord localItem,
        GuildRpcException ex,
        string? attemptedColumn = null,
        string? attemptedTitle = null)
    {
        BacklogItemRecord? serverItem = null;
        if (ex.TryDecodeCurrentEntity(ProtoBacklogItem.Parser, out var proto) && proto is not null)
        {
            serverItem = WorkspaceProtoMapper.FromBacklogItem(proto);
        }

        var fields = ImmutableArray.CreateBuilder<ConflictFieldEntry>();
        var serverCol = serverItem?.Card?.Column ?? localItem.Card?.Column ?? "todo";
        if (!string.IsNullOrEmpty(attemptedColumn) && !string.Equals(attemptedColumn, serverCol, StringComparison.Ordinal))
        {
            fields.Add(new ConflictFieldEntry("column", attemptedColumn, serverCol, localItem.Card?.Column ?? "todo"));
        }

        var serverTitle = serverItem?.Title ?? localItem.Title;
        if (!string.IsNullOrEmpty(attemptedTitle) && !string.Equals(attemptedTitle, serverTitle, StringComparison.Ordinal))
        {
            fields.Add(new ConflictFieldEntry("title", attemptedTitle, serverTitle, localItem.Title));
        }

        if (fields.Count == 0)
        {
            fields.Add(new ConflictFieldEntry(
                "version",
                $"v{localItem.Version} ({attemptedColumn ?? localItem.Title})",
                $"v{serverItem?.Version ?? (localItem.Version + 1)} ({serverTitle})",
                $"v{localItem.Version}"));
        }

        return new BoardConflictSession(
            ItemId: localItem.Id,
            ItemKey: localItem.Key,
            ItemTitle: serverTitle,
            IsVersionConflict: true,
            LocalVersion: localItem.Card?.Version ?? localItem.Version,
            ServerVersion: serverItem?.Card?.Version ?? serverItem?.Version ?? (localItem.Version + 1),
            Fields: fields.ToImmutable());
    }
}

public enum BoardFilterMode
{
    All,
    FeishuChanged,
    Conflicts,
}

/// <summary>ViewModel for P22 Project Board: Kanban columns, drag/keyboard move with expected_version, Feishu review &amp; optimistic conflict banner.</summary>
public sealed class BoardViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private ImmutableArray<BacklogItemRecord> _items = ImmutableArray<BacklogItemRecord>.Empty;
    private string _searchQuery = string.Empty;
    private BoardFilterMode _filterMode = BoardFilterMode.All;
    private string? _selectedItemId;
    private string _newCardTitle = string.Empty;
    private string _newCardColumn = "todo";
    private BoardConflictSession? _activeConflict;
    private bool _isLoading;
    private bool _isMoving;
    private string? _errorMessage;

    public BoardViewModel(string projectId, IWorkspaceRpcClient rpc)
    {
        ProjectId = projectId ?? string.Empty;
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public string ProjectId { get; }
    public ImmutableArray<BacklogItemRecord> Items => _items;

    public string SearchQuery
    {
        get => _searchQuery;
        set { if (SetProperty(ref _searchQuery, value)) OnPropertyChanged(nameof(FilteredItems)); }
    }

    public BoardFilterMode FilterMode
    {
        get => _filterMode;
        set { if (SetProperty(ref _filterMode, value)) OnPropertyChanged(nameof(FilteredItems)); }
    }

    public string? SelectedItemId
    {
        get => _selectedItemId;
        set => SetProperty(ref _selectedItemId, value);
    }

    public string NewCardTitle
    {
        get => _newCardTitle;
        set => SetProperty(ref _newCardTitle, value);
    }

    public string NewCardColumn
    {
        get => _newCardColumn;
        set => SetProperty(ref _newCardColumn, value);
    }

    public BoardConflictSession? ActiveConflict
    {
        get => _activeConflict;
        private set
        {
            if (SetProperty(ref _activeConflict, value))
            {
                OnPropertyChanged(nameof(HasActiveConflict));
            }
        }
    }

    public bool HasActiveConflict => _activeConflict is not null;

    public bool IsLoading
    {
        get => _isLoading;
        private set => SetProperty(ref _isLoading, value);
    }

    public bool IsMoving
    {
        get => _isMoving;
        private set => SetProperty(ref _isMoving, value);
    }

    public string? ErrorMessage
    {
        get => _errorMessage;
        private set => SetProperty(ref _errorMessage, value);
    }

    public int FeishuChangedCount => _items.Count(i => BacklogFieldsHelper.ResolveSyncBadgeKind(i) == BacklogSyncBadgeKind.ChangedInFeishu);
    public int ConflictCount => _items.Count(i => BacklogFieldsHelper.ResolveSyncBadgeKind(i) == BacklogSyncBadgeKind.Conflict);

    public IReadOnlyList<string> Columns
    {
        get
        {
            var list = new List<string>(BacklogFieldsHelper.DefaultColumns);
            foreach (var item in _items)
            {
                var col = item.Card?.Column ?? "todo";
                if (!string.IsNullOrEmpty(col) && !list.Contains(col, StringComparer.Ordinal))
                {
                    list.Add(col);
                }
            }

            return list;
        }
    }

    public IReadOnlyList<BacklogItemRecord> FilteredItems
    {
        get
        {
            var q = (_searchQuery ?? string.Empty).Trim();
            return _items
                .Where(item =>
                {
                    var badge = BacklogFieldsHelper.ResolveSyncBadgeKind(item);
                    if (_filterMode == BoardFilterMode.FeishuChanged && badge != BacklogSyncBadgeKind.ChangedInFeishu) return false;
                    if (_filterMode == BoardFilterMode.Conflicts && badge != BacklogSyncBadgeKind.Conflict) return false;
                    if (string.IsNullOrEmpty(q)) return true;
                    return item.Title.Contains(q, StringComparison.OrdinalIgnoreCase)
                        || item.Key.Contains(q, StringComparison.OrdinalIgnoreCase)
                        || item.FieldsJson.Contains(q, StringComparison.OrdinalIgnoreCase);
                })
                .OrderBy(static i => i.Card?.SortKey ?? i.Id, StringComparer.Ordinal)
                .ThenBy(static i => i.Id, StringComparer.Ordinal)
                .ToArray();
        }
    }

    public IReadOnlyList<BacklogItemRecord> GetItemsInColumn(string column)
        => FilteredItems.Where(i => string.Equals(i.Card?.Column ?? "todo", column, StringComparison.Ordinal)).ToArray();

    public void SeedItems(IEnumerable<BacklogItemRecord> items)
    {
        _items = items.ToImmutableArray();
        if (string.IsNullOrEmpty(_selectedItemId)) _selectedItemId = _items.FirstOrDefault()?.Id;
        OnPropertyChanged(string.Empty);
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var loaded = await _rpc.ListBacklogItemsAsync(ProjectId, ct: ct).ConfigureAwait(false);
            _items = loaded.ToImmutableArray();
            if (string.IsNullOrEmpty(_selectedItemId)) _selectedItemId = _items.FirstOrDefault()?.Id;
            OnPropertyChanged(string.Empty);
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

    public async Task<BacklogItemRecord?> CreateCardAsync(CancellationToken ct = default)
    {
        var trimmed = (_newCardTitle ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(trimmed)) return null;

        ErrorMessage = null;
        try
        {
            var created = await _rpc.CreateBacklogItemAsync(ProjectId, trimmed, "{}", _newCardColumn, ct).ConfigureAwait(false);
            _items = ProtoConverters.Upsert(_items, created, i => i.Id == created.Id);
            NewCardTitle = string.Empty;
            SelectedItemId = created.Id;
            OnPropertyChanged(nameof(Items));
            OnPropertyChanged(nameof(FilteredItems));
            return created;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return null;
        }
    }

    /// <summary>Moves a card across columns with optimistic <c>expected_version</c>, surfacing a side-by-side conflict session on <c>aborted/version_conflict</c>.</summary>
    public async Task<bool> MoveCardAsync(string itemId, string targetColumn, string beforeId = "", CancellationToken ct = default)
    {
        var item = _items.FirstOrDefault(i => i.Id == itemId);
        if (item is null) return false;

        IsMoving = true;
        ErrorMessage = null;
        try
        {
            var expectedVersion = item.Card?.Version ?? Math.Max(1L, item.Version);
            var updatedCard = await _rpc.MoveBoardCardAsync(item.Id, targetColumn, beforeId, expectedVersion, ct).ConfigureAwait(false);
            var updatedItem = item with
            {
                Card = updatedCard,
                SyncState = item.SyncState == ProtoEnumName.Get(SyncState.Conflict)
                    ? item.SyncState
                    : ProtoEnumName.Get(SyncState.Pending),
            };
            _items = ProtoConverters.Upsert(_items, updatedItem, i => i.Id == updatedItem.Id);
            OnPropertyChanged(nameof(Items));
            OnPropertyChanged(nameof(FilteredItems));
            return true;
        }
        catch (GuildRpcException ex) when (ex.IsVersionConflict)
        {
            ActiveConflict = BacklogFieldsHelper.FromVersionConflict(item, ex, attemptedColumn: targetColumn);
            ErrorMessage = ex.Message;
            return false;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
        finally
        {
            IsMoving = false;
        }
    }

    public void OpenFeishuConflict(BacklogItemRecord item)
        => ActiveConflict = BacklogFieldsHelper.FromFeishuConflicts(item);

    public async Task<bool> ResolveConflictFieldAsync(string field, SyncChoice choice, CancellationToken ct = default)
    {
        if (_activeConflict is not { } session) return false;
        ErrorMessage = null;
        try
        {
            BacklogItemRecord updated;
            if (session.IsVersionConflict)
            {
                var entry = session.Fields.FirstOrDefault(f => string.Equals(f.Field, field, StringComparison.Ordinal));
                if (choice == SyncChoice.Local && entry is not null && string.Equals(field, "column", StringComparison.Ordinal))
                {
                    var card = await _rpc.MoveBoardCardAsync(session.ItemId, entry.LocalValue, string.Empty, session.ServerVersion, ct).ConfigureAwait(false);
                    var latest = await _rpc.GetBacklogItemAsync(session.ItemId, ct).ConfigureAwait(false);
                    updated = latest with { Card = card };
                }
                else
                {
                    updated = await _rpc.GetBacklogItemAsync(session.ItemId, ct).ConfigureAwait(false);
                }
            }
            else
            {
                updated = await _rpc.ResolveSyncConflictAsync(session.ItemId, field, choice, ct).ConfigureAwait(false);
            }

            _items = ProtoConverters.Upsert(_items, updated, i => i.Id == updated.Id);
            var nextFields = session.Fields
                .Select(f => string.Equals(f.Field, field, StringComparison.Ordinal)
                    ? f with { IsResolved = true, ResolvedValue = choice == SyncChoice.Remote ? f.RemoteValue : f.LocalValue }
                    : f)
                .ToImmutableArray();
            var nextSession = session with { Fields = nextFields };
            ActiveConflict = nextSession.HasUnresolvedFields ? nextSession : null;
            OnPropertyChanged(nameof(Items));
            OnPropertyChanged(nameof(FilteredItems));
            OnPropertyChanged(nameof(ConflictCount));
            return true;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
    }

    public async Task MarkFeishuChangeReviewedAsync(string itemId, CancellationToken ct = default)
    {
        var item = _items.FirstOrDefault(i => i.Id == itemId);
        if (item is null) return;
        ErrorMessage = null;
        try
        {
            var patch = JsonSerializer.Serialize(new Dictionary<string, object?> { ["feishu_changed"] = false, ["feishu_changed_fields"] = Array.Empty<string>() });
            var updated = await _rpc.UpdateBacklogItemAsync(item.Id, item.Version, patch, ct).ConfigureAwait(false);
            _items = ProtoConverters.Upsert(_items, updated, i => i.Id == updated.Id);
            OnPropertyChanged(nameof(Items));
            OnPropertyChanged(nameof(FilteredItems));
            OnPropertyChanged(nameof(FeishuChangedCount));
        }
        catch (GuildRpcException ex) when (ex.IsVersionConflict)
        {
            ActiveConflict = BacklogFieldsHelper.FromVersionConflict(item, ex);
            ErrorMessage = ex.Message;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
    }

    public void DismissConflict() => ActiveConflict = null;
}

/// <summary>ViewModel for P29 Backlog Item detail &amp; structured Base editor (WP-155).</summary>
public sealed class BacklogItemViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private BacklogItemRecord? _item;
    private string _titleDraft = string.Empty;
    private string _columnDraft = "todo";
    private string _priorityDraft = "P2";
    private string _assigneeDraft = string.Empty;
    private string _descriptionDraft = string.Empty;
    private ImmutableArray<StructuredBaseField> _customFields = ImmutableArray<StructuredBaseField>.Empty;
    private ImmutableArray<string> _linkedThreadIds = ImmutableArray<string>.Empty;
    private ImmutableArray<string> _historyLines = ImmutableArray<string>.Empty;
    private BoardConflictSession? _activeConflict;
    private long? _savedVersionBanner;
    private bool _isLoading;
    private bool _isSaving;
    private string? _errorMessage;

    public BacklogItemViewModel(string itemId, IWorkspaceRpcClient rpc)
    {
        ItemId = itemId ?? string.Empty;
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
    }

    public string ItemId { get; }
    public BacklogItemRecord? Item => _item;
    public ImmutableArray<StructuredBaseField> CustomFields => _customFields;
    public ImmutableArray<string> LinkedThreadIds => _linkedThreadIds;
    public ImmutableArray<string> HistoryLines => _historyLines;

    public string TitleDraft { get => _titleDraft; set => SetProperty(ref _titleDraft, value); }
    public string ColumnDraft { get => _columnDraft; set => SetProperty(ref _columnDraft, value); }
    public string PriorityDraft { get => _priorityDraft; set => SetProperty(ref _priorityDraft, value); }
    public string AssigneeDraft { get => _assigneeDraft; set => SetProperty(ref _assigneeDraft, value); }
    public string DescriptionDraft { get => _descriptionDraft; set => SetProperty(ref _descriptionDraft, value); }

    public BoardConflictSession? ActiveConflict
    {
        get => _activeConflict;
        private set => SetProperty(ref _activeConflict, value);
    }

    public long? SavedVersionBanner
    {
        get => _savedVersionBanner;
        private set => SetProperty(ref _savedVersionBanner, value);
    }

    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public bool IsSaving { get => _isSaving; private set => SetProperty(ref _isSaving, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public bool HasFeishuRemoteChange => _item is not null && BacklogFieldsHelper.ResolveSyncBadgeKind(_item) == BacklogSyncBadgeKind.ChangedInFeishu;
    public bool HasSyncConflict => _item is not null && BacklogFieldsHelper.ResolveSyncBadgeKind(_item) == BacklogSyncBadgeKind.Conflict;

    public BacklogSyncBadgeModel? GetSyncBadge(GuildLocale locale)
        => _item is not null ? BacklogFieldsHelper.GetSyncBadge(_item, locale) : null;

    public void Hydrate(BacklogItemRecord loaded)
    {
        _item = loaded;
        var parsed = BacklogFieldsHelper.Parse(loaded);
        _titleDraft = parsed.Title;
        _columnDraft = loaded.Card?.Column ?? "todo";
        _priorityDraft = parsed.Priority;
        _assigneeDraft = parsed.Assignee;
        _descriptionDraft = parsed.Description;
        _customFields = parsed.CustomFields;
        _linkedThreadIds = parsed.LinkedThreadIds;
        _historyLines = parsed.HistoryLines;
        OnPropertyChanged(string.Empty);
    }

    public void AddOrUpdateCustomField(string key, string value)
    {
        var k = (key ?? string.Empty).Trim();
        if (string.IsNullOrEmpty(k)) return;
        _customFields = ProtoConverters.Upsert(_customFields, new StructuredBaseField(k, value?.Trim() ?? string.Empty), f => f.Key == k);
        OnPropertyChanged(nameof(CustomFields));
    }

    public void RemoveCustomField(string key)
    {
        _customFields = ProtoConverters.RemoveWhere(_customFields, f => f.Key == key);
        OnPropertyChanged(nameof(CustomFields));
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        if (string.IsNullOrWhiteSpace(ItemId)) return;
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var loaded = await _rpc.GetBacklogItemAsync(ItemId, ct).ConfigureAwait(false);
            Hydrate(loaded);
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

    public async Task<bool> SaveChangesAsync(CancellationToken ct = default)
    {
        if (_item is not { } current || _isSaving) return false;
        IsSaving = true;
        SavedVersionBanner = null;
        ErrorMessage = null;
        try
        {
            var title = string.IsNullOrWhiteSpace(_titleDraft) ? current.Title : _titleDraft.Trim();
            var map = new Dictionary<string, object?>(StringComparer.Ordinal)
            {
                ["title"] = title,
                ["priority"] = _priorityDraft.Trim(),
                ["assignee"] = _assigneeDraft.Trim(),
                ["description"] = _descriptionDraft.Trim(),
            };
            foreach (var cf in _customFields) map[cf.Key] = cf.Value;

            var patchJson = JsonSerializer.Serialize(map);
            var updated = await _rpc.UpdateBacklogItemAsync(current.Id, current.Version, patchJson, ct).ConfigureAwait(false);
            var prevCol = updated.Card?.Column ?? current.Card?.Column ?? "todo";
            if (!string.Equals(_columnDraft, prevCol, StringComparison.Ordinal))
            {
                var movedCard = await _rpc.MoveBoardCardAsync(updated.Id, _columnDraft, string.Empty, updated.Card?.Version ?? updated.Version, ct).ConfigureAwait(false);
                updated = updated with { Card = movedCard };
            }

            Hydrate(updated);
            SavedVersionBanner = updated.Version;
            return true;
        }
        catch (GuildRpcException ex) when (ex.IsVersionConflict)
        {
            ActiveConflict = BacklogFieldsHelper.FromVersionConflict(current, ex, attemptedColumn: _columnDraft, attemptedTitle: _titleDraft);
            ErrorMessage = ex.Message;
            return false;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
            return false;
        }
        finally
        {
            IsSaving = false;
        }
    }

    public async Task ResolveConflictAsync(string field, SyncChoice choice, CancellationToken ct = default)
    {
        if (_activeConflict is not { } session) return;
        ErrorMessage = null;
        try
        {
            var updated = session.IsVersionConflict
                ? await _rpc.GetBacklogItemAsync(session.ItemId, ct).ConfigureAwait(false)
                : await _rpc.ResolveSyncConflictAsync(session.ItemId, field, choice, ct).ConfigureAwait(false);
            Hydrate(updated);
            ActiveConflict = null;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
    }
}

// ============================================================================
// P30 Notifications (Focus Hold + Windows AppNotificationManager Bridge)
// ============================================================================

public enum FocusHoldPreset
{
    ThirtyMinutes,
    OneHour,
    TwoHours,
    UntilTomorrow,
    Clear,
}

public enum NotificationHistoryFilter
{
    All,
    Unread,
    Held,
    Critical,
}

public enum LocalNotificationSeverity
{
    Normal,
    Warning,
    Critical,
}

public enum LocalNotificationDeliveryResult
{
    Delivered,
    HeldByFocus,
    SuppressedByPreference,
}

public sealed record LocalNotificationPayload(
    string Id,
    string Kind,
    LocalNotificationSeverity Severity,
    string Title,
    string Body,
    string DeepLink,
    long TimestampMs);

/// <summary>Platform notification bridge implemented via Windows App SDK <c>AppNotificationManager</c> in <c>GuildHall.App</c>.</summary>
public interface ILocalNotificationBridge
{
    bool IsSupported { get; }
    Task PostAsync(LocalNotificationPayload payload, CancellationToken ct = default);
}

/// <summary>Deterministic in-memory local notification collector for unit tests.</summary>
public sealed class InMemoryLocalNotificationBridge : ILocalNotificationBridge
{
    public bool IsSupported => true;
    public List<LocalNotificationPayload> Posted { get; } = new();

    public Task PostAsync(LocalNotificationPayload payload, CancellationToken ct = default)
    {
        Posted.Add(payload);
        return Task.CompletedTask;
    }
}

/// <summary>ViewModel for P30 Notifications: Focus Hold, P0/critical bypass, per-category preferences, and history.</summary>
public sealed class NotificationsViewModel : ObservableObject
{
    private readonly IWorkspaceRpcClient _rpc;
    private readonly ILocalNotificationBridge _localBridge;
    private readonly IGuildClock _clock;
    private readonly TimeZoneInfo _timeZone;

    private ImmutableArray<NotificationRecord> _notifications = ImmutableArray<NotificationRecord>.Empty;
    private ImmutableArray<NotificationPreferenceRecord> _preferences = NotificationPreferenceRecord.Defaults;
    private long? _focusUntilMs;
    private NotificationHistoryFilter _historyFilter = NotificationHistoryFilter.All;
    private bool _isLoading;
    private bool _isSavingPreferences;
    private bool _preferencesSavedBanner;
    private string? _errorMessage;

    public NotificationsViewModel(
        IWorkspaceRpcClient rpc,
        ILocalNotificationBridge? localBridge = null,
        IGuildClock? clock = null,
        TimeZoneInfo? timeZone = null)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _localBridge = localBridge ?? new InMemoryLocalNotificationBridge();
        _clock = clock ?? SystemGuildClock.Instance;
        _timeZone = timeZone ?? TimeZoneInfo.Local;
    }

    public ImmutableArray<NotificationRecord> Notifications => _notifications;
    public ImmutableArray<NotificationPreferenceRecord> Preferences => _preferences;
    public long? FocusUntilMs => _focusUntilMs;

    public NotificationHistoryFilter HistoryFilter
    {
        get => _historyFilter;
        set
        {
            if (SetProperty(ref _historyFilter, value))
            {
                OnPropertyChanged(nameof(FilteredNotifications));
            }
        }
    }

    public bool IsLoading { get => _isLoading; private set => SetProperty(ref _isLoading, value); }
    public bool IsSavingPreferences { get => _isSavingPreferences; private set => SetProperty(ref _isSavingPreferences, value); }
    public bool PreferencesSavedBanner { get => _preferencesSavedBanner; private set => SetProperty(ref _preferencesSavedBanner, value); }
    public string? ErrorMessage { get => _errorMessage; private set => SetProperty(ref _errorMessage, value); }

    public int UnreadCount
    {
        get
        {
            var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
            return _notifications.Count(n => n.State == unreadEnum);
        }
    }

    public IReadOnlyList<NotificationRecord> FilteredNotifications
    {
        get
        {
            var unread = ProtoEnumName.Get(NotificationState.Unread);
            var held = ProtoEnumName.Get(NotificationState.Held);
            IEnumerable<NotificationRecord> seq = _notifications.OrderByDescending(static n => n.At).ThenBy(static n => n.Id, StringComparer.Ordinal);
            return _historyFilter switch
            {
                NotificationHistoryFilter.Unread => seq.Where(n => n.State == unread).ToArray(),
                NotificationHistoryFilter.Held => seq.Where(n => n.State == held).ToArray(),
                NotificationHistoryFilter.Critical => seq.Where(static n => ClassifySeverity(n) == LocalNotificationSeverity.Critical).ToArray(),
                _ => seq.ToArray(),
            };
        }
    }

    public bool IsFocusHoldActive(long? nowMs = null)
        => _focusUntilMs.HasValue && _focusUntilMs.Value > (nowMs ?? _clock.UtcNowMs());

    public string FormatFocusStatus(GuildLocale locale, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        if (!_focusUntilMs.HasValue || _focusUntilMs.Value <= now)
        {
            return WorkspaceL10n.Format(locale, "win.notifications.focus.inactiveBadge");
        }

        var clockStr = GuildL10n.FormatClockTime(_focusUntilMs.Value, locale, clock24H: true, _timeZone);
        var remSec = Math.Max(0L, (_focusUntilMs.Value - now) / 1000L);
        var countdown = GuildL10n.Shared.FormatCountdown(remSec, locale);
        return WorkspaceL10n.Format(locale, "win.notifications.focus.activeBadge", ("time", clockStr), ("countdown", countdown));
    }

    public long ComputeFocusTargetMs(FocusHoldPreset preset, long? nowMs = null)
    {
        var now = nowMs ?? _clock.UtcNowMs();
        return preset switch
        {
            FocusHoldPreset.ThirtyMinutes => now + (30L * 60_000L),
            FocusHoldPreset.OneHour => now + (60L * 60_000L),
            FocusHoldPreset.TwoHours => now + (120L * 60_000L),
            FocusHoldPreset.UntilTomorrow => ComputeTomorrowMorningMs(now),
            _ => 0L,
        };
    }

    public async Task ApplyFocusPresetAsync(FocusHoldPreset preset, long? nowMs = null, CancellationToken ct = default)
    {
        ErrorMessage = null;
        try
        {
            var targetMs = ComputeFocusTargetMs(preset, nowMs);
            _focusUntilMs = await _rpc.UpdateFocusUntilAsync(targetMs, ct).ConfigureAwait(false);
            OnPropertyChanged(nameof(FocusUntilMs));
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
    }

    /// <summary>
    /// Evaluates Focus Hold + user delivery preferences and posts via <see cref="ILocalNotificationBridge"/>
    /// (Windows <c>AppNotificationManager</c>). P0 / critical notifications always bypass Focus Hold!
    /// </summary>
    public async Task<LocalNotificationDeliveryResult> DispatchIncomingNotificationAsync(
        NotificationRecord notification,
        GuildLocale locale,
        long? nowMs = null,
        CancellationToken ct = default)
    {
        ArgumentNullException.ThrowIfNull(notification);
        var severity = ClassifySeverity(notification);
        var now = nowMs ?? _clock.UtcNowMs();

        if (severity != LocalNotificationSeverity.Critical)
        {
            var pref = _preferences.FirstOrDefault(p => string.Equals(p.Kind, notification.Kind, StringComparison.OrdinalIgnoreCase));
            if (pref is { Push: false })
            {
                return LocalNotificationDeliveryResult.SuppressedByPreference;
            }

            if (IsFocusHoldActive(now))
            {
                return LocalNotificationDeliveryResult.HeldByFocus;
            }
        }

        var title = !string.IsNullOrEmpty(notification.TitleKey)
            ? WorkspaceL10n.Format(locale, notification.TitleKey)
            : notification.Kind;
        var body = notification.Params.TryGetValue("body", out var b) ? b : notification.Ref;
        var payload = new LocalNotificationPayload(
            Id: notification.Id,
            Kind: notification.Kind,
            Severity: severity,
            Title: title,
            Body: body,
            DeepLink: string.IsNullOrEmpty(notification.Link) ? InboxViewModel.ResolveRoute(notification).ToCanonicalUriString() : notification.Link,
            TimestampMs: notification.At);

        await _localBridge.PostAsync(payload, ct).ConfigureAwait(false);
        return LocalNotificationDeliveryResult.Delivered;
    }

    public void TogglePreference(string kind, bool? push = null, bool? feishu = null, bool? inApp = null)
    {
        PreferencesSavedBanner = false;
        var existing = _preferences.FirstOrDefault(p => string.Equals(p.Kind, kind, StringComparison.OrdinalIgnoreCase));
        var updated = existing is not null
            ? existing with
            {
                Push = push ?? existing.Push,
                Feishu = feishu ?? existing.Feishu,
                InApp = inApp ?? existing.InApp,
            }
            : new NotificationPreferenceRecord(kind, push ?? true, feishu ?? true, inApp ?? true);
        _preferences = ProtoConverters.Upsert(_preferences, updated, p => string.Equals(p.Kind, kind, StringComparison.OrdinalIgnoreCase));
        OnPropertyChanged(nameof(Preferences));
    }

    public async Task SavePreferencesAsync(CancellationToken ct = default)
    {
        IsSavingPreferences = true;
        PreferencesSavedBanner = false;
        ErrorMessage = null;
        try
        {
            var saved = await _rpc.UpdateNotificationPreferencesAsync(_preferences, ct).ConfigureAwait(false);
            if (saved.Count > 0) _preferences = saved.ToImmutableArray();
            PreferencesSavedBanner = true;
            OnPropertyChanged(nameof(Preferences));
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            ErrorMessage = ex.Message;
        }
        finally
        {
            IsSavingPreferences = false;
        }
    }

    public async Task LoadAsync(CancellationToken ct = default)
    {
        IsLoading = true;
        ErrorMessage = null;
        try
        {
            var (notifs, _, prefs) = await _rpc.ListNotificationsAsync(ct).ConfigureAwait(false);
            _notifications = notifs.ToImmutableArray();
            if (prefs.Count > 0) _preferences = prefs.ToImmutableArray();
            OnPropertyChanged(string.Empty);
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

    public async Task MarkReadAsync(string id, CancellationToken ct = default)
    {
        await _rpc.MarkNotificationsReadAsync(new[] { id }, ct).ConfigureAwait(false);
        var readEnum = ProtoEnumName.Get(NotificationState.Read);
        _notifications = _notifications.Select(n => n.Id == id ? n with { State = readEnum } : n).ToImmutableArray();
        OnPropertyChanged(nameof(Notifications));
        OnPropertyChanged(nameof(FilteredNotifications));
        OnPropertyChanged(nameof(UnreadCount));
    }

    public async Task MarkAllReadAsync(CancellationToken ct = default)
    {
        await _rpc.MarkAllNotificationsReadAsync(ct).ConfigureAwait(false);
        var readEnum = ProtoEnumName.Get(NotificationState.Read);
        _notifications = _notifications.Select(n => n with { State = readEnum }).ToImmutableArray();
        OnPropertyChanged(nameof(Notifications));
        OnPropertyChanged(nameof(FilteredNotifications));
        OnPropertyChanged(nameof(UnreadCount));
    }

    public static LocalNotificationSeverity ClassifySeverity(NotificationRecord notification)
    {
        if (notification.Params.TryGetValue("severity", out var sev) &&
            string.Equals(sev, "critical", StringComparison.OrdinalIgnoreCase))
        {
            return LocalNotificationSeverity.Critical;
        }

        if (notification.Params.TryGetValue("priority", out var prio) &&
            string.Equals(prio, "p0", StringComparison.OrdinalIgnoreCase))
        {
            return LocalNotificationSeverity.Critical;
        }

        var kind = (notification.Kind ?? string.Empty).ToLowerInvariant();
        if (kind.Contains("critical", StringComparison.Ordinal)
            || kind.Contains("ups_", StringComparison.Ordinal)
            || kind.Contains("kill_switch", StringComparison.Ordinal))
        {
            return LocalNotificationSeverity.Critical;
        }

        if (kind.Contains("alert", StringComparison.Ordinal) || kind.Contains("signoff", StringComparison.Ordinal))
        {
            return LocalNotificationSeverity.Warning;
        }

        return LocalNotificationSeverity.Normal;
    }

    private long ComputeTomorrowMorningMs(long nowMs)
    {
        var localNow = TimeZoneInfo.ConvertTime(DateTimeOffset.FromUnixTimeMilliseconds(nowMs), _timeZone);
        var tomorrowNine = new DateTime(localNow.Year, localNow.Month, localNow.Day, 9, 0, 0, DateTimeKind.Unspecified).AddDays(1);
        var offset = _timeZone.GetUtcOffset(tomorrowNine);
        return new DateTimeOffset(tomorrowNine, offset).ToUnixTimeMilliseconds();
    }
}
