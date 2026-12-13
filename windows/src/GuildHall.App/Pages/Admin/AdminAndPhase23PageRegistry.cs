// Central page registry mapping canonical route keys and DeepLinkRoute targets to all
// WP-156 (Admin / Settings / Audit / P28 V6), WP-221 (Phase 2), and WP-306 (Phase 3) WinUI 3 pages.
// Coordinator wires this registry into ShellPage after parallel branches merge (zero file overlap).

using GuildHall.App.Pages.Phase2;
using GuildHall.App.Pages.Phase3;
using GuildHall.App.Services;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Admin;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Admin;

/// <summary>Descriptor for a registered Admin / Phase 2 / Phase 3 WinUI 3 page.</summary>
public sealed record RegisteredPageDescriptor(
    string RouteKey,
    string PageCode,
    Type PageType,
    bool RequiresAdminOrLead,
    Func<AppSession, string?, UserControl> Factory);

/// <summary>Registry for all WP-156, WP-221, and WP-306 pages owned by this package.</summary>
public static class AdminAndPhase23PageRegistry
{
    public const string RouteSettings = "settings";
    public const string RouteAdminHub = "admin_hub";
    public const string RouteAdminPeople = "admin_people";
    public const string RouteAdminAudit = "admin_audit";
    public const string RouteSetupV6 = "setup_v6";
    public const string RouteAnalytics = "analytics";
    public const string RouteTeamDashboard = "team_dashboard";
    public const string RouteMorningBrief = "morning_brief";
    public const string RouteLedger = "ledger";
    public const string RouteDailyLog = "daily_log";
    public const string RouteAutomations = "automations";
    public const string RouteAutomationBuilder = "automation_builder";
    public const string RouteLibrary = "library";
    public const string RouteStageArchive = "stage_archive";

    public static IReadOnlyDictionary<string, RegisteredPageDescriptor> All { get; } =
        new Dictionary<string, RegisteredPageDescriptor>(StringComparer.OrdinalIgnoreCase)
        {
            // WP-156 + V6 Admin Parity
            [RouteSettings] = new(RouteSettings, "P17", typeof(SettingsPage), false, static (s, _) => new SettingsPage(s)),
            [RouteAdminHub] = new(RouteAdminHub, "P18", typeof(AdminHubPage), true, static (s, tab) => new AdminHubPage(s, ParseAdminHubTab(tab))),
            [RouteAdminPeople] = new(RouteAdminPeople, "P19", typeof(AdminPeoplePage), true, static (s, tab) => new AdminPeoplePage(s, ParseAdminPeopleTab(tab))),
            [RouteAdminAudit] = new(RouteAdminAudit, "P20", typeof(AuditLogPage), true, static (s, _) => new AuditLogPage(s)),
            [RouteSetupV6] = new(RouteSetupV6, "P28", typeof(SetupWizardV6ExtensionView), true, static (s, _) => new SetupWizardV6ExtensionView(s)),

            // WP-221 Phase 2
            [RouteAnalytics] = new(RouteAnalytics, "P14", typeof(AnalyticsPage), false, static (s, _) => new AnalyticsPage(s)),
            [RouteTeamDashboard] = new(RouteTeamDashboard, "P15", typeof(TeamDashboardPage), true, static (s, _) => new TeamDashboardPage(s)),
            [RouteMorningBrief] = new(RouteMorningBrief, "P23", typeof(MorningBriefPage), false, static (s, date) => new MorningBriefPage(s, date)),
            [RouteLedger] = new(RouteLedger, "P24", typeof(LedgerPage), false, static (s, _) => new LedgerPage(s)),
            [RouteDailyLog] = new(RouteDailyLog, "P25", typeof(DailyLogPage), false, static (s, date) => new DailyLogPage(s, "prj_core", date)),

            // WP-306 Phase 3
            [RouteAutomations] = new(RouteAutomations, "P10", typeof(AutomationsPage), false, static (s, _) => new AutomationsPage(s)),
            [RouteAutomationBuilder] = new(RouteAutomationBuilder, "P11", typeof(AutomationBuilderPage), false, static (s, _) => new AutomationBuilderPage(s)),
            [RouteLibrary] = new(RouteLibrary, "P13", typeof(LibraryPage), false, static (s, _) => new LibraryPage(s)),
            [RouteStageArchive] = new(RouteStageArchive, "P26", typeof(StageArchivePage), false, static (s, proj) => new StageArchivePage(s, string.IsNullOrWhiteSpace(proj) ? "prj_core" : proj)),
        };

    /// <summary>Creates the WinUI 3 page matching a canonical route key, or null if handled elsewhere.</summary>
    public static UserControl? TryCreateByRouteKey(string routeKey, AppSession session, string? parameter = null)
    {
        ArgumentNullException.ThrowIfNull(session);
        return All.TryGetValue(routeKey, out var descriptor) ? descriptor.Factory(session, parameter) : null;
    }

    /// <summary>Resolves a <see cref="DeepLinkRoute"/> owned by Admin / Phase 2 / Phase 3 into a page instance.</summary>
    public static UserControl? TryCreateForDeepLink(DeepLinkRoute route, AppSession session)
    {
        ArgumentNullException.ThrowIfNull(route);
        ArgumentNullException.ThrowIfNull(session);

        return route.Kind switch
        {
            DeepLinkKind.SettingsPrivacy => new SettingsPage(session),
            DeepLinkKind.SettingsSigning => new AdminPeoplePage(session, AdminPeopleTab.Signing),
            DeepLinkKind.AdminHub => new AdminHubPage(session, ParseAdminHubTab(route.Tab)),
            DeepLinkKind.Alert => new AdminHubPage(session, AdminHubTab.Health),
            DeepLinkKind.AdminPeople => new AdminPeoplePage(session, ParseAdminPeopleTab(route.Tab)),
            DeepLinkKind.AdminAudit => new AuditLogPage(session),
            DeepLinkKind.Brief => new MorningBriefPage(session, route.Date),
            DeepLinkKind.Setup => new SetupWizardV6ExtensionView(session),
            _ => null,
        };
    }

    public static AdminHubTab? ParseAdminHubTab(string? tabSlug) => (tabSlug ?? string.Empty).Trim().ToLowerInvariant() switch
    {
        "health" or "alerts" or "health_and_alerts" => AdminHubTab.Health,
        "queue" or "nodes" or "queue_and_nodes" => AdminHubTab.Queue,
        "storage" or "archive" or "backups" => AdminHubTab.Storage,
        "walls" => AdminHubTab.Walls,
        "diagnostics" or "diag" => AdminHubTab.Diagnostics,
        _ => null,
    };

    public static AdminPeopleTab ParseAdminPeopleTab(string? tabSlug) => (tabSlug ?? string.Empty).Trim().ToLowerInvariant() switch
    {
        "roles" => AdminPeopleTab.Roles,
        "onduty" or "on-duty" or "on_duty" => AdminPeopleTab.OnDuty,
        "handovers" => AdminPeopleTab.Handovers,
        "policies" => AdminPeopleTab.Policies,
        "providers" or "models" => AdminPeopleTab.Providers,
        "signing" or "devinfo" => AdminPeopleTab.Signing,
        "budgets" => AdminPeopleTab.Budgets,
        _ => AdminPeopleTab.Members,
    };
}
