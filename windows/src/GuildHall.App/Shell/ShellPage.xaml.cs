// WinUI 3 NavigationView Shell with Ctrl+K command palette, multi-window shared StreamClient
// ref-counted subscriptions, dynamic window banner, and P28 First-run setup host (WP-151).

using GuildHall.App.Pages;
using GuildHall.App.Pages.Admin;
using GuildHall.App.Pages.Workspace;
using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;

namespace GuildHall.App.Shell;

/// <summary>Primary authenticated desktop workspace shell.</summary>
public sealed partial class ShellPage : UserControl
{
    private readonly AppSession _session;
    private readonly WindowManager _windowManager;
    private SetupWizardPage? _setupPage;
    private UserControl? _activePage;
    private StreamSubscriptionHandle? _activeTopicSubscription;
    private string _currentTag = "home";
    private DeepLinkRoute? _lastRoute;

    public ShellPage(AppSession session, WindowManager windowManager)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _windowManager = windowManager ?? throw new ArgumentNullException(nameof(windowManager));

        InitializeComponent();

        _session.HubStatus.PropertyChanged += OnHubStatusChanged;
        RefreshLocalization();
        SelectNavTag("home");
    }

    public void RefreshLocalization()
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        CommandPaletteButton.Content = l10n.Format(locale, "win.app.commandPalette");
        NavHome.Content = l10n.Format(locale, "page.p02.title");
        NavProjects.Content = l10n.Format(locale, "page.p03.title");
        NavInbox.Content = l10n.Format(locale, "page.p09.title");
        NavRuns.Content = l10n.Format(locale, "page.p12.title");
        NavBuilds.Content = l10n.Format(locale, "page.p08.title");
        NavSearch.Content = l10n.Format(locale, "page.p16.title");
        NavNotifications.Content = l10n.Format(locale, "page.p30.title");
        NavBrief.Content = l10n.Format(locale, "page.p23.title");
        NavTeam.Content = l10n.Format(locale, "page.p15.title");
        NavLedger.Content = l10n.Format(locale, "page.p24.title");
        NavDailyLog.Content = l10n.Format(locale, "page.p25.title");
        NavAnalytics.Content = l10n.Format(locale, "page.p14.title");
        NavAutomations.Content = l10n.Format(locale, "page.p10.title");
        NavLibrary.Content = l10n.Format(locale, "page.p13.title");
        NavArchive.Content = l10n.Format(locale, "page.p26.title");
        NavSetup.Content = l10n.Format(locale, "page.p28.title");
        NavAdminHub.Content = l10n.Format(locale, "page.p18.title");
        NavAdminPeople.Content = l10n.Format(locale, "page.p19.title");
        NavAdminAudit.Content = l10n.Format(locale, "page.p20.title");
        NavSettings.Content = l10n.Format(locale, "page.p17.title");

        OpenSetupQuickButton.Content = l10n.Format(locale, "win.shell.openSetup");
        OpenPaletteQuickButton.Content = l10n.Format(locale, "win.app.commandPalette");

        RouteStateHost.Locale = locale;
        UpdateWindowBanner();
        if (_activePage is IWorkspacePage wp)
        {
            wp.RefreshLocalization();
        }
        else
        {
            RenderActiveTag(_currentTag, _lastRoute);
        }

        _setupPage?.RefreshLocalization();
    }

    public void NavigateToDeepLink(DeepLinkRoute route)
    {
        ArgumentNullException.ThrowIfNull(route);
        _lastRoute = route;

        switch (route.Kind)
        {
            case DeepLinkKind.Setup:
                SelectNavTag("setup");
                break;
            case DeepLinkKind.Project or DeepLinkKind.ProjectBoard or DeepLinkKind.BacklogItem:
                SelectNavTag("projects");
                if (!string.IsNullOrEmpty(route.TargetId))
                {
                    _ = SwitchWindowSubscriptionAsync($"project:{route.TargetId}");
                }

                break;
            case DeepLinkKind.Thread:
                SelectNavTag("home");
                if (!string.IsNullOrEmpty(route.TargetId))
                {
                    _ = SwitchWindowSubscriptionAsync($"thread:{route.TargetId}");
                }

                break;
            case DeepLinkKind.Job:
                SelectNavTag("runs");
                if (!string.IsNullOrEmpty(route.TargetId))
                {
                    _ = SwitchWindowSubscriptionAsync($"job:{route.TargetId}");
                }

                break;
            case DeepLinkKind.Inbox:
                SelectNavTag("inbox");
                break;
            case DeepLinkKind.Run:
                SelectNavTag("runs");
                break;
            case DeepLinkKind.AdminHub or DeepLinkKind.Alert:
                SelectNavTag("admin_hub");
                break;
            case DeepLinkKind.AdminPeople or DeepLinkKind.SettingsSigning:
                SelectNavTag("admin_people");
                break;
            case DeepLinkKind.AdminAudit:
                SelectNavTag("admin_audit");
                break;
            case DeepLinkKind.Brief:
                SelectNavTag("morning_brief");
                break;
            case DeepLinkKind.SettingsPrivacy or DeepLinkKind.Privacy:
                SelectNavTag("settings");
                break;
            default:
                SelectNavTag("home");
                break;
        }

        RenderActiveTag(_currentTag, route);
    }

    public async Task DisposeSubscriptionsAsync()
    {
        _session.HubStatus.PropertyChanged -= OnHubStatusChanged;
        if (_activeTopicSubscription is not null)
        {
            await _activeTopicSubscription.DisposeAsync().ConfigureAwait(false);
            _activeTopicSubscription = null;
        }
    }

    private async Task SwitchWindowSubscriptionAsync(string topic)
    {
        if (_activeTopicSubscription is not null)
        {
            await _activeTopicSubscription.DisposeAsync().ConfigureAwait(false);
            _activeTopicSubscription = null;
        }

        if (_session.StreamClient is not null)
        {
            _activeTopicSubscription = await _session.StreamClient.AcquireSubscriptionAsync(topic, 0).ConfigureAwait(false);
        }
    }

    private void SelectNavTag(string tag)
    {
        _currentTag = tag;
        var item = tag switch
        {
            "projects" => NavProjects,
            "inbox" => NavInbox,
            "runs" or "runs_history" => NavRuns,
            "build_workspace" => NavBuilds,
            "search" => NavSearch,
            "notifications" => NavNotifications,
            "morning_brief" => NavBrief,
            "team_dashboard" => NavTeam,
            "ledger" => NavLedger,
            "daily_log" => NavDailyLog,
            "analytics" => NavAnalytics,
            "automations" => NavAutomations,
            "library" => NavLibrary,
            "stage_archive" => NavArchive,
            "setup" or "setup_v6" => NavSetup,
            "admin_hub" => NavAdminHub,
            "admin_people" => NavAdminPeople,
            "admin_audit" => NavAdminAudit,
            "settings" => NavSettings,
            _ => NavHome,
        };
        if (!ReferenceEquals(ShellNav.SelectedItem, item))
        {
            ShellNav.SelectedItem = item;
        }

        RenderActiveTag(tag, _lastRoute);
    }

    private void RenderActiveTag(string tag, DeepLinkRoute? route)
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        if (tag == "setup" && _session.SetupWizard is not null)
        {
            _setupPage ??= new SetupWizardPage(_session, _session.SetupWizard);
            _setupPage.RefreshLocalization();
            MountEmbeddedPage(_setupPage, route);
            return;
        }

        // Resolve live registered WinUI 3 pages across Workspace (WP-152..155) and Admin/Phase2/Phase3 (WP-156, 221, 306).
        UserControl? resolved = null;
        if (route is not null)
        {
            resolved = AdminAndPhase23PageRegistry.TryCreateForDeepLink(route, _session)
                ?? WorkspacePageRegistry.TryCreateForDeepLink(route, _session);
        }

        if (resolved is null)
        {
            var normalizedTag = tag == "runs" ? WorkspacePageKeys.RunsHistory : tag;
            resolved = AdminAndPhase23PageRegistry.TryCreateByRouteKey(normalizedTag, _session, route?.Tab ?? route?.TargetId);
            if (resolved is null && WorkspacePageRegistry.RouteToPageType.ContainsKey(normalizedTag))
            {
                resolved = WorkspacePageRegistry.CreatePage(normalizedTag, _session, route);
            }
        }

        if (resolved is not null)
        {
            MountEmbeddedPage(resolved, route);
            UpdateWindowBanner();
            return;
        }

        _activePage = null;
        EmbeddedPageHost.Visibility = Visibility.Collapsed;
        DefaultWorkspaceScroll.Visibility = Visibility.Visible;

        var titleKey = tag switch
        {
            "projects" => "page.p03.title",
            "inbox" => "page.p09.title",
            "runs" => "page.p12.title",
            "admin_hub" => "page.p18.title",
            "settings" => "page.p17.title",
            _ => "page.p02.title",
        };
        PageTitleText.Text = l10n.Format(locale, titleKey);
        PageSubtitleText.Text = route is not null
            ? route.ToCanonicalUriString()
            : l10n.Format(locale, "win.shell.homeHint", ("hub", _session.HubAddress));

        HomeActionsPanel.Visibility = tag == "home" ? Visibility.Visible : Visibility.Collapsed;

        if (tag == "settings")
        {
            SettingsPrivacyCard.Locale = locale;
            SettingsPrivacyCard.Snapshot = _session.BuildWhatIsRecordedSnapshot();
            SettingsPrivacyCard.Visibility = Visibility.Visible;
        }
        else
        {
            SettingsPrivacyCard.Visibility = Visibility.Collapsed;
        }

        if (tag == "admin_hub" && !_session.IsAdmin)
        {
            RouteStateHost.ReadOnlyReason = l10n.Format(locale, "admin.noAccess");
            RouteStateHost.State = FourStateMode.Empty;
            RouteStateHost.EmptyTitle = l10n.Format(locale, "page.p18.title");
            RouteStateHost.EmptyMessage = l10n.Format(locale, "admin.noAccess");
        }
        else
        {
            RouteStateHost.ReadOnlyReason = string.Empty;
            RouteStateHost.State = FourStateMode.Content;
        }

        UpdateWindowBanner();
    }

    private void MountEmbeddedPage(UserControl page, DeepLinkRoute? route)
    {
        if (_activePage is IWorkspacePage previous && !ReferenceEquals(previous, page))
        {
            _ = previous.OnNavigatedFromAsync();
        }

        _activePage = page;
        DefaultWorkspaceScroll.Visibility = Visibility.Collapsed;
        EmbeddedPageHost.Content = page;
        EmbeddedPageHost.Visibility = Visibility.Visible;

        if (page is IWorkspacePage next)
        {
            next.RefreshLocalization();
            _ = next.OnNavigatedToAsync(route);
        }
    }

    private void UpdateWindowBanner()
    {
        var banner = _session.HubStatus.FormatWindowBanner(_session.Locale);
        if (!string.IsNullOrEmpty(banner))
        {
            WindowBannerText.Text = banner;
            WindowBannerBorder.Visibility = Visibility.Visible;
        }
        else
        {
            WindowBannerBorder.Visibility = Visibility.Collapsed;
        }
    }

    private void OnHubStatusChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
        => DispatcherQueue.TryEnqueue(UpdateWindowBanner);

    private void OnNavigationSelectionChanged(NavigationView sender, NavigationViewSelectionChangedEventArgs args)
    {
        if (args.SelectedItemContainer?.Tag is string tag)
        {
            _lastRoute = null;
            _currentTag = tag;
            RenderActiveTag(tag, null);
        }
    }

    private void OnOpenSetupQuickClicked(object sender, RoutedEventArgs e)
        => SelectNavTag("setup");

    private async void OnCommandPaletteButtonClicked(object sender, RoutedEventArgs e)
        => await ShowCommandPaletteAsync();

    private async void OnCommandPaletteShortcutInvoked(KeyboardAccelerator sender, KeyboardAcceleratorInvokedEventArgs args)
    {
        args.Handled = true;
        await ShowCommandPaletteAsync();
    }

    private async Task ShowCommandPaletteAsync()
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        var items = new List<CommandPaletteItem>
        {
            new("home", l10n.Format(locale, "page.p02.title"), "guildhall://home", "P02", DeepLinkRoute.Home()),
            new("projects", l10n.Format(locale, "page.p03.title"), "guildhall://project", "P03", DeepLinkRoute.Project(string.Empty)),
            new("builds", l10n.Format(locale, "page.p08.title"), "guildhall://job", "P08", DeepLinkRoute.Job(string.Empty)),
            new("inbox", l10n.Format(locale, "page.p09.title"), "guildhall://inbox", "P09", DeepLinkRoute.Inbox()),
            new("runs", l10n.Format(locale, "page.p12.title"), "guildhall://run", "P12", DeepLinkRoute.Run(string.Empty)),
            new("brief", l10n.Format(locale, "page.p23.title"), "guildhall://brief", "P23", DeepLinkRoute.Brief(string.Empty)),
            new("setup", l10n.Format(locale, "page.p28.title"), "guildhall://setup", "P28", DeepLinkRoute.Setup()),
            new("admin", l10n.Format(locale, "page.p18.title"), "guildhall://admin/hub", "P18", DeepLinkRoute.AdminHub()),
            new("admin_people", l10n.Format(locale, "page.p19.title"), "guildhall://admin/people", "P19", DeepLinkRoute.AdminPeople()),
            new("admin_audit", l10n.Format(locale, "page.p20.title"), "guildhall://admin/audit", "P20", DeepLinkRoute.AdminAudit()),
            new("settings", l10n.Format(locale, "page.p17.title"), "guildhall://settings/privacy", "P17", DeepLinkRoute.SettingsPrivacy()),
            new("new_window", l10n.Format(locale, "win.app.newWindow"), "Ctrl+N", "Window", ActionId: "new_window"),
            new("switch_lang", l10n.Format(locale, "win.app.switchLanguage"), l10n.Format(locale, "win.app.languageLabel"), "L10n", ActionId: "toggle_locale"),
        };

        var dialog = new CommandPaletteDialog(items, locale)
        {
            XamlRoot = XamlRoot,
        };
        await dialog.ShowAsync();

        var chosen = dialog.SelectedCommand;
        if (chosen is null)
        {
            return;
        }

        if (chosen.ActionId == "new_window")
        {
            _windowManager.OpenWindow(DeepLinkRoute.Home());
        }
        else if (chosen.ActionId == "toggle_locale")
        {
            _session.ToggleLocale();
        }
        else if (chosen.Route is not null)
        {
            NavigateToDeepLink(chosen.Route);
        }
    }
}
