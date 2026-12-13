// Registry mapping all WP-152..WP-155 workspace route keys and DeepLinkRoute targets
// to their WinUI 3 page types and constructors for ShellPage integration.
// Pages covered: P02 Home, P03 Projects, P04 Project overview, P05 Thread, P06 New thread,
// P07 Run detail, P08 Build workspace, P09 Inbox, P12 Runs history, P16 Search,
// P22 Board, P29 Backlog item, P30 Notifications.

using GuildHall.App.Services;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

/// <summary>Common lifecycle and live-localization interface implemented by every workspace page.</summary>
public interface IWorkspacePage
{
    void RefreshLocalization();
    Task OnNavigatedToAsync(DeepLinkRoute? route);
    Task OnNavigatedFromAsync();
}

/// <summary>Creates the live <see cref="IWorkspaceRpcClient"/> backed by <see cref="AppSession"/>.</summary>
internal static class WorkspaceRpcFactory
{
    public static IWorkspaceRpcClient Create(AppSession session)
    {
        ArgumentNullException.ThrowIfNull(session);
        return session.RpcClient is not null
            ? new GuildWorkspaceRpcClient(session.RpcClient)
            : new FakeWorkspaceRpcClient(callerMemberId: session.CurrentMember?.Id ?? "mem_local");
    }
}

/// <summary>Canonical route keys for all 13 WP-152..WP-155 Windows workspace pages.</summary>
public static class WorkspacePageKeys
{
    public const string Home = "home";
    public const string Projects = "projects";
    public const string ProjectOverview = "project_overview";
    public const string Thread = "thread";
    public const string NewThread = "new_thread";
    public const string RunDetail = "run_detail";
    public const string BuildWorkspace = "build_workspace";
    public const string Inbox = "inbox";
    public const string RunsHistory = "runs_history";
    public const string Search = "search";
    public const string Board = "board";
    public const string BacklogItem = "backlog_item";
    public const string Notifications = "notifications";
}

/// <summary>Metadata entry describing a registered workspace page.</summary>
public sealed record WorkspacePageDescriptor(
    string RouteKey,
    string PageCode,
    string TitleKey,
    string IconKey,
    Type PageType);

/// <summary>
/// Central registry mapping workspace route keys and <see cref="DeepLinkRoute"/> instances
/// to WinUI 3 <see cref="UserControl"/> pages (P02–P09, P12, P16, P22, P29, P30).
/// </summary>
public static class WorkspacePageRegistry
{
    public static IReadOnlyList<WorkspacePageDescriptor> AllPages { get; } = new[]
    {
        new WorkspacePageDescriptor(WorkspacePageKeys.Home, "P02", "page.p02.title", "GhIconHomePath", typeof(HomePage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.Projects, "P03", "page.p03.title", "GhIconProjectsPath", typeof(ProjectsPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.ProjectOverview, "P04", "page.p04.title", "GhIconProjectsPath", typeof(ProjectOverviewPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.Thread, "P05", "page.p05.title", "GhIconThreadPath", typeof(ThreadPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.NewThread, "P06", "page.p06.title", "GhIconThreadPath", typeof(NewThreadPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.RunDetail, "P07", "page.p07.title", "GhIconRunsPath", typeof(RunDetailPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.BuildWorkspace, "P08", "page.p08.title", "GhIconBuildQueuePath", typeof(BuildWorkspacePage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.Inbox, "P09", "page.p09.title", "GhIconInboxPath", typeof(InboxPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.RunsHistory, "P12", "page.p12.title", "GhIconRunsPath", typeof(RunsHistoryPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.Search, "P16", "page.p16.title", "GhIconSearchPath", typeof(SearchPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.Board, "P22", "page.p22.title", "GhIconBoardPath", typeof(BoardPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.BacklogItem, "P29", "page.p29.title", "GhIconBoardPath", typeof(BacklogItemPage)),
        new WorkspacePageDescriptor(WorkspacePageKeys.Notifications, "P30", "page.p30.title", "GhIconBellPath", typeof(NotificationsPage)),
    };

    public static IReadOnlyDictionary<string, Type> RouteToPageType { get; } =
        AllPages.ToDictionary(static d => d.RouteKey, static d => d.PageType, StringComparer.OrdinalIgnoreCase);

    /// <summary>Resolves a <see cref="DeepLinkRoute"/> into a registered workspace page route key.</summary>
    public static bool TryResolveKey(DeepLinkRoute route, out string routeKey)
    {
        ArgumentNullException.ThrowIfNull(route);
        switch (route.Kind)
        {
            case DeepLinkKind.Home:
                routeKey = WorkspacePageKeys.Home;
                return true;
            case DeepLinkKind.Project:
                routeKey = string.IsNullOrWhiteSpace(route.TargetId)
                    ? WorkspacePageKeys.Projects
                    : WorkspacePageKeys.ProjectOverview;
                return true;
            case DeepLinkKind.Thread:
                routeKey = string.Equals(route.TargetId, "new", StringComparison.OrdinalIgnoreCase)
                    ? WorkspacePageKeys.NewThread
                    : WorkspacePageKeys.Thread;
                return true;
            case DeepLinkKind.Run:
                routeKey = string.IsNullOrWhiteSpace(route.TargetId)
                    ? WorkspacePageKeys.RunsHistory
                    : WorkspacePageKeys.RunDetail;
                return true;
            case DeepLinkKind.Job:
                routeKey = WorkspacePageKeys.BuildWorkspace;
                return true;
            case DeepLinkKind.Inbox:
                routeKey = WorkspacePageKeys.Inbox;
                return true;
            case DeepLinkKind.ProjectBoard:
                routeKey = WorkspacePageKeys.Board;
                return true;
            case DeepLinkKind.BacklogItem:
                routeKey = WorkspacePageKeys.BacklogItem;
                return true;
            default:
                routeKey = string.Empty;
                return false;
        }
    }

    /// <summary>Instantiates the WinUI 3 page for <paramref name="routeKey"/>.</summary>
    public static UserControl CreatePage(
        string routeKey,
        AppSession session,
        DeepLinkRoute? route = null,
        IWorkspaceRpcClient? rpcOverride = null)
    {
        ArgumentNullException.ThrowIfNull(session);
        var key = (routeKey ?? string.Empty).Trim().ToLowerInvariant();
        var targetId = route?.TargetId ?? string.Empty;

        return key switch
        {
            WorkspacePageKeys.Home or "p02" => new HomePage(session, rpcOverride),
            WorkspacePageKeys.Projects or "p03" => new ProjectsPage(session, rpcOverride),
            WorkspacePageKeys.ProjectOverview or "p04" => new ProjectOverviewPage(session, targetId, rpcOverride),
            WorkspacePageKeys.Thread or "p05" => new ThreadPage(session, targetId, rpcOverride),
            WorkspacePageKeys.NewThread or "p06" => new NewThreadPage(session, preselectedProjectId: route?.Tab, rpcOverride: rpcOverride),
            WorkspacePageKeys.RunDetail or "p07" => new RunDetailPage(session, targetId, rpcOverride),
            WorkspacePageKeys.BuildWorkspace or "p08" => new BuildWorkspacePage(session, initialJobId: string.IsNullOrEmpty(targetId) ? null : targetId, rpcOverride: rpcOverride),
            WorkspacePageKeys.Inbox or "p09" => new InboxPage(session, rpcOverride),
            WorkspacePageKeys.RunsHistory or "p12" => new RunsHistoryPage(session, rpcOverride),
            WorkspacePageKeys.Search or "p16" => new SearchPage(session, rpcOverride),
            WorkspacePageKeys.Board or "p22" => new BoardPage(session, targetId, rpcOverride),
            WorkspacePageKeys.BacklogItem or "p29" => new BacklogItemPage(session, targetId, rpcOverride),
            WorkspacePageKeys.Notifications or "p30" => new NotificationsPage(session, rpcOverride),
            _ => throw new ArgumentOutOfRangeException(nameof(routeKey), routeKey, "Unknown workspace page route key."),
        };
    }

    /// <summary>Instantiates the matching workspace page if <paramref name="route"/> maps to a workspace route.</summary>
    public static UserControl? TryCreateForDeepLink(
        DeepLinkRoute route,
        AppSession session,
        IWorkspaceRpcClient? rpcOverride = null)
        => TryResolveKey(route, out var key) ? CreatePage(key, session, route, rpcOverride) : null;
}
