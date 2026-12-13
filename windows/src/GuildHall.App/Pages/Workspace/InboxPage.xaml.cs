// P09 Unified Inbox WinUI 3 page code-behind (WP-155):
// Notifications, read-only Feishu approvals ("Open in Feishu" only — zero Approve, R6),
// Release Manager sign-offs, Ownership transfer 24h countdown, Two-person R30 guard, and Handovers.

using GuildHall.App.Services;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Workspace;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.System;

namespace GuildHall.App.Pages.Workspace;

public sealed record InboxFeishuDisplayRow(string Title, string MetaLine, string FeishuUrl, string OpenInFeishuLabel);

public sealed record InboxSignOffDisplayRow(
    string RequestId,
    string Title,
    string Detail,
    string SignOffLabel,
    string DeclineLabel,
    Visibility ActionsVisibility);

public sealed record InboxTwoPersonDisplayRow(
    string RequestId,
    string Title,
    string Detail,
    string ConfirmLabel,
    Visibility ConfirmVisibility,
    string SelfBlockedNotice,
    Visibility SelfBlockedVisibility);

public sealed record InboxHandoverDisplayRow(string Title, string Summary);

public sealed record InboxNotificationDisplayRow(
    string NotificationId,
    string Title,
    string Detail,
    string MarkReadLabel,
    Visibility MarkReadVisibility,
    string OpenLabel);

/// <summary>P09 Unified Inbox workspace page (WP-155).</summary>
public sealed partial class InboxPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly InboxViewModel _vm;

    public InboxPage(AppSession session, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new InboxViewModel(rpcOverride ?? WorkspaceRpcFactory.Create(session));
        _vm.CurrentMember = session.CurrentMember;
        _vm.IsAdminFallback = session.IsAdmin;

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public InboxViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        _vm.CurrentMember = _session.CurrentMember;
        _vm.IsAdminFallback = _session.IsAdmin;
        await _vm.LoadAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleText.Text = WorkspaceL10n.Format(locale, "page.p09.title");
        UnreadChip.Label = WorkspaceL10n.Format(locale, "inbox.unread.count", ("n", _vm.UnreadCount));
        UnreadChip.Tone = _vm.UnreadCount > 0 ? StatusChipTone.Warning : StatusChipTone.Neutral;

        MarkAllReadButton.Content = WorkspaceL10n.Format(locale, "notifications.markAllRead");
        RefreshButton.Content = WorkspaceL10n.Format(locale, "common.refresh");

        TabAllButton.Content = WorkspaceL10n.Format(locale, "win.inbox.tab.all");
        TabApprovalsButton.Content = WorkspaceL10n.Format(locale, "win.inbox.tab.approvals");
        TabMentionsButton.Content = WorkspaceL10n.Format(locale, "win.inbox.tab.mentions");
        TabHandoversButton.Content = WorkspaceL10n.Format(locale, "win.inbox.tab.handovers");
        TabUnreadButton.Content = WorkspaceL10n.Format(locale, "win.inbox.tab.unread");

        if (!string.IsNullOrEmpty(_vm.ErrorMessage))
        {
            ErrorBannerText.Text = _vm.ErrorMessage;
            ErrorBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            ErrorBannerBorder.Visibility = Visibility.Collapsed;
        }

        // Ownership transfer card
        if (_vm.PendingOwnershipTransfer is { } transfer)
        {
            OwnershipTransferCard.Visibility = Visibility.Visible;
            OwnershipHeadingText.Text = WorkspaceL10n.Format(locale, "win.inbox.ownership.title");
            OwnershipDetailText.Text = $"{transfer.From?.Name ?? transfer.From?.MemberId} → {transfer.To?.Name ?? transfer.To?.MemberId} · {transfer.State}";
            OwnershipCountdownText.Text = _vm.FormatOwnershipCountdown(transfer, locale);
            AcceptOwnershipButton.Content = WorkspaceL10n.Format(locale, "win.inbox.ownership.accept");
            AcceptOwnershipButton.Visibility = _vm.CanAcceptOwnershipTransfer(transfer) ? Visibility.Visible : Visibility.Collapsed;
        }
        else
        {
            OwnershipTransferCard.Visibility = Visibility.Collapsed;
        }

        // Read-only Feishu red-line approvals (R6: Open in Feishu ONLY)
        if (!_vm.FeishuApprovals.IsEmpty)
        {
            FeishuApprovalsCard.Visibility = Visibility.Visible;
            FeishuApprovalsHeadingText.Text = WorkspaceL10n.Format(locale, "thread.signoff.redLineNote");
            var openFeishu = WorkspaceL10n.Format(locale, "win.thread.openInFeishu");
            FeishuApprovalsRepeater.ItemsSource = _vm.FeishuApprovals.Select(a =>
            {
                var stateKey = (a.State ?? string.Empty).ToLowerInvariant() switch
                {
                    "approved" => "win.inbox.feishu.state.approved",
                    "rejected" => "win.inbox.feishu.state.rejected",
                    "expired" => "win.inbox.feishu.state.expired",
                    _ => "win.inbox.feishu.state.requested",
                };
                var stateText = WorkspaceL10n.Format(locale, stateKey);
                return new InboxFeishuDisplayRow(a.Title, $"{stateText} · {a.Summary}", a.FeishuUrl, openFeishu);
            }).ToArray();
        }
        else
        {
            FeishuApprovalsCard.Visibility = Visibility.Collapsed;
        }

        // Release Manager Sign-offs
        if (!_vm.Signoffs.IsEmpty)
        {
            SignoffsCard.Visibility = Visibility.Visible;
            SignoffsHeadingText.Text = WorkspaceL10n.Format(locale, "home.pendingSignoffs");
            var signOffLabel = WorkspaceL10n.Format(locale, "thread.signoff.action");
            var declineLabel = WorkspaceL10n.Format(locale, "thread.signoff.decline");
            var pendingState = ProtoEnumName.Get(SignOffState.Pending);
            SignoffsRepeater.ItemsSource = _vm.Signoffs.Select(s =>
            {
                var actionable = _vm.CanSignOffRelease && (string.IsNullOrEmpty(s.State) || s.State == pendingState);
                var releaseTitle = string.IsNullOrWhiteSpace(s.AppKey)
                    ? s.RequestId
                    : $"{s.AppKey} {s.Version} (#{s.BuildNumber})";
                return new InboxSignOffDisplayRow(
                    s.RequestId,
                    releaseTitle,
                    $"{s.State} · {s.Kind} · {s.JobId}",
                    signOffLabel,
                    declineLabel,
                    actionable ? Visibility.Visible : Visibility.Collapsed);
            }).ToArray();
        }
        else
        {
            SignoffsCard.Visibility = Visibility.Collapsed;
        }

        // Two-Person Confirmations (R30)
        if (!_vm.TwoPersonRequests.IsEmpty)
        {
            TwoPersonCard.Visibility = Visibility.Visible;
            TwoPersonHeadingText.Text = WorkspaceL10n.Format(locale, "win.inbox.tab.approvals");
            var confirmLabel = WorkspaceL10n.Format(locale, "win.inbox.twoPerson.confirm");
            var selfBlocked = WorkspaceL10n.Format(locale, "win.inbox.twoPerson.selfBlocked");
            TwoPersonRepeater.ItemsSource = _vm.TwoPersonRequests.Select(tp =>
            {
                var isSelf = _vm.IsCallerTwoPersonInitiator(tp);
                var canConfirm = _vm.CanConfirmTwoPerson(tp);
                return new InboxTwoPersonDisplayRow(
                    tp.Id,
                    string.IsNullOrWhiteSpace(tp.Action) ? tp.Id : tp.Action,
                    $"{tp.Target} · {tp.State} · {tp.Initiator?.Name ?? tp.Initiator?.MemberId}",
                    confirmLabel,
                    canConfirm ? Visibility.Visible : Visibility.Collapsed,
                    selfBlocked,
                    isSelf ? Visibility.Visible : Visibility.Collapsed);
            }).ToArray();
        }
        else
        {
            TwoPersonCard.Visibility = Visibility.Collapsed;
        }

        // Handovers
        if (!_vm.Handovers.IsEmpty)
        {
            HandoversCard.Visibility = Visibility.Visible;
            HandoversHeadingText.Text = WorkspaceL10n.Format(locale, "win.inbox.tab.handovers");
            HandoversRepeater.ItemsSource = _vm.Handovers.Select(h =>
            {
                var openCount = h.Items.IsEmpty
                    ? h.OpenItems
                    : h.Items.Count(static i => i.ResolvedTo is null && !i.ResolvedAt.HasValue);
                var statusLabel = h.Completed
                    ? WorkspaceL10n.Format(locale, "common.done")
                    : WorkspaceL10n.Format(locale, "win.inbox.tab.handovers");
                return new InboxHandoverDisplayRow(
                    WorkspaceL10n.Format(locale, "win.inbox.handover.heading", ("open", openCount)),
                    $"{h.HandoverId} · {h.MemberId} · {statusLabel}");
            }).ToArray();
        }
        else
        {
            HandoversCard.Visibility = Visibility.Collapsed;
        }

        // Notification Feed
        var unreadEnum = ProtoEnumName.Get(NotificationState.Unread);
        var markReadLabel = WorkspaceL10n.Format(locale, "inbox.markRead");
        var openLabel = WorkspaceL10n.Format(locale, "common.open");
        var rows = _vm.FilteredNotifications.Select(n => new InboxNotificationDisplayRow(
            NotificationId: n.Id,
            Title: string.IsNullOrEmpty(n.TitleKey) ? n.Kind : WorkspaceL10n.Format(locale, n.TitleKey),
            Detail: $"{n.Kind} · {n.State} · {n.Ref}",
            MarkReadLabel: markReadLabel,
            MarkReadVisibility: n.State == unreadEnum ? Visibility.Visible : Visibility.Collapsed,
            OpenLabel: openLabel)).ToArray();

        NotificationsRepeater.ItemsSource = rows;
        InboxStateHost.Locale = locale;
        if (_vm.IsLoading && rows.Length == 0)
        {
            InboxStateHost.State = FourStateMode.Loading;
        }
        else if (!string.IsNullOrEmpty(_vm.ErrorMessage) && rows.Length == 0)
        {
            InboxStateHost.ErrorMessage = _vm.ErrorMessage;
            InboxStateHost.State = FourStateMode.Error;
        }
        else if (rows.Length == 0)
        {
            InboxStateHost.EmptyTitle = WorkspaceL10n.Format(locale, "page.p09.title");
            InboxStateHost.EmptyMessage = WorkspaceL10n.Format(locale, "inbox.empty");
            InboxStateHost.State = FourStateMode.Empty;
        }
        else
        {
            InboxStateHost.State = FourStateMode.Content;
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e) => await _vm.LoadAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await _vm.LoadAsync();
    private async void OnMarkAllReadClicked(object sender, RoutedEventArgs e) => await _vm.MarkAllReadAsync();

    private void OnTabAllClicked(object sender, RoutedEventArgs e) { _vm.ActiveTab = InboxFilterTab.All; RefreshLocalization(); }
    private void OnTabApprovalsClicked(object sender, RoutedEventArgs e) { _vm.ActiveTab = InboxFilterTab.Approvals; RefreshLocalization(); }
    private void OnTabMentionsClicked(object sender, RoutedEventArgs e) { _vm.ActiveTab = InboxFilterTab.Mentions; RefreshLocalization(); }
    private void OnTabHandoversClicked(object sender, RoutedEventArgs e) { _vm.ActiveTab = InboxFilterTab.Handovers; RefreshLocalization(); }
    private void OnTabUnreadClicked(object sender, RoutedEventArgs e) { _vm.ActiveTab = InboxFilterTab.Unread; RefreshLocalization(); }

    private async void OnAcceptOwnershipClicked(object sender, RoutedEventArgs e)
    {
        if (_vm.PendingOwnershipTransfer is { } transfer)
        {
            await _vm.AcceptOwnershipTransferAsync(transfer.Id);
        }
    }

    private async void OnOpenInFeishuClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string url } && Uri.TryCreate(url, UriKind.Absolute, out var uri))
        {
            await Launcher.LaunchUriAsync(uri);
        }
    }

    private async void OnSignOffReleaseClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string reqId } && !string.IsNullOrEmpty(reqId))
        {
            await _vm.SignOffReleaseAsync(reqId, SignOffDecision.SignOff);
        }
    }

    private async void OnDeclineReleaseClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string reqId } && !string.IsNullOrEmpty(reqId))
        {
            await _vm.SignOffReleaseAsync(reqId, SignOffDecision.Decline);
        }
    }

    private async void OnConfirmTwoPersonClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string reqId } && !string.IsNullOrEmpty(reqId))
        {
            await _vm.ConfirmTwoPersonAsync(reqId);
        }
    }

    private async void OnMarkReadClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id } && !string.IsNullOrEmpty(id))
        {
            await _vm.MarkReadAsync(id);
        }
    }

    private void OnOpenNotificationClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button { Tag: string id } && !string.IsNullOrEmpty(id))
        {
            var notif = _vm.Notifications.FirstOrDefault(n => n.Id == id);
            if (notif is not null)
            {
                _session.RouteDeepLink(InboxViewModel.ResolveRoute(notif));
            }
        }
    }
}
