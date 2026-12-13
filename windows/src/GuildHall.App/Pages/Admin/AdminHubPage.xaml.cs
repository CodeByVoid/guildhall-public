// P18 Admin · Hub and operations WinUI 3 code-behind (WP-156, WP-186–191, WP-320).

using GuildHall.App.Services;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Windows.System;

namespace GuildHall.App.Pages.Admin;

/// <summary>P18 Admin · Hub and operations with 5 V6 tabs, status strip, Ctrl+F search, and 1 fps P27 wall preview.</summary>
public sealed partial class AdminHubPage : UserControl
{
    private readonly AppSession _session;
    private readonly AdminHubViewModel _viewModel;
    private readonly BuildNodeWizardViewModel _nodeWizard;
    private readonly DispatcherTimer _wallPreviewTimer;

    public AdminHubPage(AppSession session, AdminHubTab? initialTab = null, AdminHubViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var roles = session.IsAdmin ? MemberRoleSet.SuperAdminPreset() : MemberRoleSet.MemberOnlyPreset();
        IAdminHubServiceClient svc = session.RpcClient is not null
            ? new RpcAdminHubServiceClient(session.RpcClient)
            : new FakeAdminHubServiceClient();
        _viewModel = viewModel ?? new AdminHubViewModel(
            svc,
            roles,
            session.CurrentMember?.Id ?? "mem_admin",
            string.IsNullOrEmpty(session.HubAddress) ? "https://hub.example.ts.net" : session.HubAddress,
            initialTab);
        _nodeWizard = _viewModel.CreateBuildNodeWizard();

        _wallPreviewTimer = new DispatcherTimer { Interval = TimeSpan.FromSeconds(1) };
        _wallPreviewTimer.Tick += OnWallPreviewTick;

        InitializeComponent();
        WindowStartCombo.ItemsSource = ExclusiveWindowLogic.StepClockOptions;
        WindowEndCombo.ItemsSource = ExclusiveWindowLogic.StepClockOptions;

        Loaded += OnLoaded;
        Unloaded += (_, _) => _wallPreviewTimer.Stop();
        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadAllTabsAsync(_session.Locale);
        BindAll();
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        PageTitleText.Text = AdminL10n.Get(locale, "win.p18.title");
        InPageSearchBox.PlaceholderText = AdminL10n.Get(locale, "win.admin.searchPlaceholder");
        RefreshButton.Content = AdminL10n.Get(locale, "win.admin.refresh");

        TabHealthButton.Content = AdminL10n.Get(locale, "win.p18.tab.health");
        TabQueueButton.Content = AdminL10n.Get(locale, "win.p18.tab.queue");
        TabStorageButton.Content = AdminL10n.Get(locale, "win.p18.tab.storage");
        TabWallsButton.Content = AdminL10n.Get(locale, "win.p18.tab.walls");
        TabDiagnosticsButton.Content = AdminL10n.Get(locale, "win.p18.tab.diagnostics");

        AlertInboxHeading.Text = AdminL10n.Get(locale, "win.p18.tab.health");
        WindowEnabledToggle.Header = AdminL10n.Get(locale, "win.window.useSwitch");
        SaveWindowButton.Content = AdminL10n.Get(locale, "win.admin.save");
        RunHeavyJobsNowButton.Content = AdminL10n.Get(locale, "win.p18.queue.runHeavyNow");
        CloudRunnersEmptyText.Text = AdminL10n.Get(locale, "win.cloud.empty");
        TestBackupNowButton.Content = AdminL10n.Get(locale, "win.storage.testBackupNow");
        TestRestoreLatestButton.Content = AdminL10n.Get(locale, "win.storage.testRestoreLatest");
        WallsTitleText.Text = AdminL10n.Get(locale, "win.wall.title");
        WallPairNameBox.PlaceholderText = AdminL10n.Get(locale, "win.wall.defaultName");
        if (string.IsNullOrEmpty(WallPairNameBox.Text)) WallPairNameBox.Text = AdminL10n.Get(locale, "win.wall.defaultName");
        PairWallButton.Content = AdminL10n.Get(locale, "win.wall.pair");
        ToggleWallPreviewButton.Content = AdminL10n.Get(locale, "win.wall.preview");
        WallPreviewNotOnHubText.Text = AdminL10n.Get(locale, "win.wall.preview.notOnHub");

        TabStateHost.Locale = locale;
        BindAll();
    }

    private void BindAll()
    {
        var locale = _session.Locale;

        // Status Strip (ALWAYS visible on all 5 tabs; ProfileChip is ALWAYS Neutral!)
        var strip = _viewModel.BuildStatusStrip(locale);
        StripProfileChip.Label = strip.ProfileLabel;
        StripProfileChip.Tone = StatusChipTone.Neutral;
        StripMemoryChip.Label = strip.MemoryPressureLabel;
        StripMemoryChip.Tone = strip.MemoryPressureTone;
        StripDiskChip.Label = strip.DiskLabel;
        StripDiskChip.Tone = strip.DiskTone;
        StripUpsChip.Label = strip.UpsLabel;
        StripUpsChip.Tone = strip.UpsTone;
        StripAlertsChip.Label = $"C:{strip.CriticalAlerts} W:{strip.WarningAlerts} I:{strip.InfoAlerts}";
        StripAlertsChip.Tone = strip.CriticalAlerts > 0 ? StatusChipTone.Critical : (strip.WarningAlerts > 0 ? StatusChipTone.Warning : StatusChipTone.Neutral);
        StripOnDutyChip.Label = strip.OnDutyLabel;
        StripOnDutyChip.Tone = strip.OnDutyMissingRoster ? StatusChipTone.Warning : StatusChipTone.Info;

        // Active tab panels
        HealthTabPanel.Visibility = _viewModel.SelectedTab == AdminHubTab.Health ? Visibility.Visible : Visibility.Collapsed;
        QueueTabPanel.Visibility = _viewModel.SelectedTab == AdminHubTab.Queue ? Visibility.Visible : Visibility.Collapsed;
        StorageTabPanel.Visibility = _viewModel.SelectedTab == AdminHubTab.Storage ? Visibility.Visible : Visibility.Collapsed;
        WallsTabPanel.Visibility = _viewModel.SelectedTab == AdminHubTab.Walls ? Visibility.Visible : Visibility.Collapsed;
        DiagnosticsTabPanel.Visibility = _viewModel.SelectedTab == AdminHubTab.Diagnostics ? Visibility.Visible : Visibility.Collapsed;

        // 4-State host mapping
        var loadState = _viewModel.GetTabState(_viewModel.SelectedTab);
        TabStateHost.ReadOnlyReason = _viewModel.IsReadOnly ? AdminL10n.Get(locale, "win.admin.readOnlyTooltip") : string.Empty;
        if (loadState.IsError)
        {
            TabStateHost.ErrorMessage = AdminL10n.Get(locale, "win.admin.error", ("section", loadState.SectionName), ("reason", loadState.ErrorReason));
            TabStateHost.State = FourStateMode.Error;
        }
        else if (loadState.ShowsSkeleton)
        {
            TabStateHost.State = FourStateMode.Loading;
        }
        else
        {
            TabStateHost.State = FourStateMode.Content;
        }

        // Tab 1 bindings
        AlertsList.ItemsSource = _viewModel.FilteredAlerts;
        KillSwitchToggleButton.Content = _viewModel.Overview.KillSwitchOn ? "Release kill switch" : "Activate kill switch";
        KillSwitchToggleButton.IsEnabled = _viewModel.IsAdmin;
        KillSwitchStateText.Text = _viewModel.Overview.KillSwitchOn ? $"ON ({_viewModel.Overview.KillSwitchScope})" : "OFF";

        // Tab 2 bindings
        PauseResumeQueueButton.Content = AdminL10n.Get(locale, _viewModel.QueuePaused ? "win.p18.queue.resume" : "win.p18.queue.pause");
        PauseResumeQueueButton.IsEnabled = _viewModel.IsAdmin;
        RunHeavyJobsNowButton.IsEnabled = _viewModel.IsAdmin;
        QueueJobsList.ItemsSource = _viewModel.QueueJobs.Select(j => $"{j.Id} · {j.Kind} · {j.RouteLabel} · #{j.Position}").ToArray();
        BuildNodesList.ItemsSource = _viewModel.BuildNodes.Select(n => $"{n.Name} ({n.Os}) · {n.State} · Disk {n.DiskFreePercent:0.#}%").ToArray();
        CloudRunnersEmptyText.Visibility = _viewModel.CloudRunners.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        CloudRunnersList.ItemsSource = _viewModel.CloudRunners.Select(r => $"{r.Name} ({r.Repository}) · {(r.HasSpendCap ? AdminL10n.FormatMicroUsd(r.SpendCapMicro!.Value) : AdminL10n.Get(locale, "win.cloud.noCap"))} · {r.LastTestSummary}").ToArray();

        WindowEnabledToggle.IsOn = _viewModel.ExclusiveWindowDraft.Enabled;
        WindowEnabledToggle.IsEnabled = _viewModel.IsAdmin;
        WindowStartCombo.SelectedItem = _viewModel.ExclusiveWindowDraft.Start;
        WindowEndCombo.SelectedItem = _viewModel.ExclusiveWindowDraft.End;
        WindowTzText.Text = AdminL10n.Get(locale, "win.window.hubLocalTime", ("tz", _viewModel.ExclusiveWindowDraft.HubTimezoneName));
        WindowNextPreviewText.Text = ExclusiveWindowLogic.NextWindowPreview(_viewModel.ExclusiveWindowDraft, locale);
        WindowDerivedJobsText.Text = ExclusiveWindowLogic.DerivedJobsPreview(_viewModel.ExclusiveWindowValidation, locale);
        var notNeeded = _viewModel.ExclusiveWindowNotNeededTarget(locale);
        WindowNotNeededText.Visibility = notNeeded is not null ? Visibility.Visible : Visibility.Collapsed;
        if (notNeeded is not null) WindowNotNeededText.Text = AdminL10n.Get(locale, "win.window.notNeeded", ("where", notNeeded));
        SaveWindowButton.IsEnabled = _viewModel.IsAdmin;

        // Tab 3 bindings
        var ret = _viewModel.RetentionSummary;
        RetentionSummaryText.Text = $"{AdminL10n.Get(locale, "win.storage.retention.archive")} · Hourly {ret.HourlyCount}, Daily {ret.DailyCount}, Weekly {ret.WeeklyCount}";
        ArchiveCapacityText.Text = AdminL10n.Get(locale, "win.storage.capacity.archive");
        if (_viewModel.LastArchiveTest is { } atest)
        {
            ArchiveTestSummaryText.Text = atest.Summary;
            ArchiveChecksList.ItemsSource = atest.Checks.Select(c => $"{(c.Passed ? "[PASS]" : "[FAIL]")} {AdminL10n.Get(locale, c.ArchiveLocalizationKey)} {c.ErrorText}").ToArray();
        }

        // Tab 4 bindings (Walls + 1 fps P27 Preview)
        ChromeKioskCmdText.Text = _viewModel.ChromeKioskCommand;
        WallsList.ItemsSource = _viewModel.VisibleWalls.Select(w => $"{w.Name} · {w.Kind} · {w.Mode} · {w.Scope} · {w.Status}").ToArray();
        WallOnHubGuidanceCard.Visibility = string.IsNullOrEmpty(_viewModel.WallPairOnHubGuidance) ? Visibility.Collapsed : Visibility.Visible;
        WallOnHubGuidanceText.Text = _viewModel.WallPairOnHubGuidance ?? string.Empty;
        WallPreviewCard.Visibility = _viewModel.IsWallPreviewVisible ? Visibility.Visible : Visibility.Collapsed;
        if (_viewModel.WallPreviewSnapshot is { } snap)
        {
            WallPreviewHeading.Text = $"{AdminL10n.Get(locale, "win.wall.preview")} · Frame #{snap.FrameNumber} · {snap.Mode}";
            WallPreviewBodyText.Text = string.Join("\n", snap.Threads.Select(t => $"[{t.ProjectId}] {t.Title} ({t.Status}) {string.Join(" | ", t.MessageSnippets)}"));
            WallPreviewFooterText.Text = $"{snap.RunningJobLabel} · {AdminL10n.Get(locale, "win.window.footer", ("start", snap.WindowStart), ("end", snap.WindowEnd))}";
        }

        // Tab 5 bindings
        AdminCrashMasterToggle.IsOn = _viewModel.DiagnosticsPolicy.CrashReportsEnabled;
        AdminCrashMasterToggle.IsEnabled = _viewModel.IsAdmin;
        DiagRetentionDaysBox.Text = _viewModel.DiagnosticsPolicy.RetentionDays.ToString(System.Globalization.CultureInfo.InvariantCulture);
        ClientErrorsList.ItemsSource = _viewModel.ClientErrorGroups.Select(g => $"×{g.Count} {g.Sample.ErrorCode} · {g.Sample.FirstStackLine}").ToArray();
    }

    private void OnSearchShortcutInvoked(KeyboardAccelerator sender, KeyboardAcceleratorInvokedEventArgs args)
    {
        args.Handled = true;
        InPageSearchBox.Focus(FocusState.Programmatic);
    }

    private void OnSearchTextChanged(object sender, TextChangedEventArgs e)
    {
        _viewModel.SearchQuery = InPageSearchBox.Text;
        var groups = _viewModel.SearchAcrossTabs();
        SearchResultsPanel.Visibility = string.IsNullOrWhiteSpace(_viewModel.SearchQuery) ? Visibility.Collapsed : Visibility.Visible;
        SearchSummaryText.Text = groups.Count == 0
            ? AdminL10n.Get(_session.Locale, "win.admin.noResults")
            : string.Join(" · ", groups.Select(g => $"{AdminL10n.Get(_session.Locale, AdminHubViewModel.TabTitleKey(g.Tab))}: {g.Items.Count}{(g.IsStillLoading ? $" ({AdminL10n.Get(_session.Locale, "win.admin.stillLoading")})" : "")}"));
        SearchResultsList.ItemsSource = groups.SelectMany(g => g.Items.Select(i => $"[{g.Tab}] {i.Title} — {i.Subtitle}")).ToArray();
    }

    private void OnSearchKeyDown(object sender, KeyRoutedEventArgs e)
    {
        if (e.Key == VirtualKey.Enter)
        {
            _ = _viewModel.JumpToFirstSearchResult();
            BindAll();
        }
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadTabAsync(_viewModel.SelectedTab, _session.Locale);
        BindAll();
    }

    private async void OnRetryTabRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadTabAsync(_viewModel.SelectedTab, _session.Locale);
        BindAll();
    }

    private void OnTabButtonClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string tag)
        {
            _viewModel.SelectedTab = tag switch
            {
                "queue" => AdminHubTab.Queue,
                "storage" => AdminHubTab.Storage,
                "walls" => AdminHubTab.Walls,
                "diagnostics" => AdminHubTab.Diagnostics,
                _ => AdminHubTab.Health,
            };
            BindAll();
        }
    }

    private void OnAlertFilterClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string tag)
        {
            _viewModel.AlertStateFilter = tag switch
            {
                "acked" => AlertInboxStateFilter.Acknowledged,
                "resolved" => AlertInboxStateFilter.Resolved,
                "mine" => AlertInboxStateFilter.Mine,
                _ => AlertInboxStateFilter.Open,
            };
            BindAll();
        }
    }

    private async void OnAckAlertClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string id)
        {
            await _viewModel.AcknowledgeAlertAsync(id);
            BindAll();
        }
    }

    private async void OnResolveAlertClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string id)
        {
            await _viewModel.ResolveAlertAsync(id, "Resolved from P18");
            BindAll();
        }
    }

    private async void OnToggleKillSwitchClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.SetKillSwitchAsync(!_viewModel.Overview.KillSwitchOn, "all", false, "P18 toggle");
        BindAll();
    }

    private async void OnPauseResumeQueueClicked(object sender, RoutedEventArgs e)
    {
        if (_viewModel.QueuePaused) await _viewModel.ResumeQueueAsync();
        else await _viewModel.PauseQueueAsync("Paused from P18");
        BindAll();
    }

    private async void OnRunHeavyNowClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.RunHeavyJobsNowAsync("Manual start from P18");
        BindAll();
    }

    private async void OnSaveExclusiveWindowClicked(object sender, RoutedEventArgs e)
    {
        _viewModel.ExclusiveWindowDraft = _viewModel.ExclusiveWindowDraft with
        {
            Enabled = WindowEnabledToggle.IsOn,
            Start = WindowStartCombo.SelectedItem as string ?? _viewModel.ExclusiveWindowDraft.Start,
            End = WindowEndCombo.SelectedItem as string ?? _viewModel.ExclusiveWindowDraft.End,
        };
        await _viewModel.SaveExclusiveWindowAsync(_session.Locale);
        WindowValidationText.Text = _viewModel.ActionError ?? string.Empty;
        BindAll();
    }

    private async void OnWizardGenerateTokenClicked(object sender, RoutedEventArgs e)
    {
        _nodeWizard.NodeName = string.IsNullOrWhiteSpace(WizardNodeNameBox.Text) ? "win-builder-02" : WizardNodeNameBox.Text;
        _nodeWizard.SelectedOs = (WizardOsCombo.SelectedItem as ComboBoxItem)?.Tag as string switch
        {
            "macos" => NodeOs.Macos,
            "linux" => NodeOs.Linux,
            _ => NodeOs.Windows,
        };
        var res = await _nodeWizard.GenerateInstallTokenAsync();
        if (res is not null)
        {
            WizardInstallCmdText.Text = $"{res.InstallCommand}\nRunbook: {res.RunbookLink}";
        }
    }

    private async void OnWizardPollClicked(object sender, RoutedEventArgs e)
    {
        var ok = await _nodeWizard.PollNodeConnectionAsync();
        WizardStatusText.Text = ok ? "All node checks passed (connected, toolchain, clock <= 2s, disk)." : "Waiting for node checks…";
    }

    private async void OnWizardSmokeClicked(object sender, RoutedEventArgs e)
    {
        _ = await _nodeWizard.RunSmokeJobAsync();
        WizardStatusText.Text = _nodeWizard.SmokeLog;
        await _viewModel.LoadTabAsync(AdminHubTab.Queue, _session.Locale);
        BindAll();
    }

    private async void OnSaveCloudRunnerClicked(object sender, RoutedEventArgs e)
    {
        if (string.IsNullOrWhiteSpace(CloudRunnerNameBox.Text)) return;
        await _viewModel.SaveCloudRunnerAsync(new AdminCloudRunnerSaveInput(
            null,
            CloudRunnerNameBox.Text.Trim(),
            CloudRunnerProvider.GithubActions,
            CloudRunnerRepoBox.Text.Trim(),
            new[] { "windows" },
            CloudRunnerTokenBox.Password,
            string.Empty,
            SpendCapMicro: null, // Default "No cap"
            0));
        CloudRunnerTokenBox.Password = string.Empty;
        BindAll();
    }

    private async void OnSaveArchiveRemoteClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.SaveArchiveRemoteAsync(ArchiveRemoteUrlBox.Text.Trim(), GitAuthKind.SshDeployKey, null, true, ArchiveLayout.SingleRepo, "", "archive/{project}", null);
        BindAll();
    }

    private async void OnTestArchiveRemoteClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.TestArchiveRemoteAsync(useSaved: false, ArchiveRemoteUrlBox.Text.Trim(), GitAuthKind.SshDeployKey);
        BindAll();
    }

    private async void OnTestBackupNowClicked(object sender, RoutedEventArgs e)
    {
        var target = _viewModel.BackupTargets.FirstOrDefault();
        if (target is not null)
        {
            var res = await _viewModel.RunBackupTestNowAsync(target.Id);
            BackupDrillStatusText.Text = res?.Summary ?? string.Empty;
        }
    }

    private async void OnTestRestoreLatestClicked(object sender, RoutedEventArgs e)
    {
        var target = _viewModel.BackupTargets.FirstOrDefault();
        if (target is not null)
        {
            var drill = await _viewModel.RunRestoreDrillAsync(target.Id);
            BackupDrillStatusText.Text = drill?.Summary ?? string.Empty;
        }
    }

    private async void OnPairWallClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.PairWallDeviceAsync(new WallPairInput(
            WallPairCodeBox.Text.Trim(),
            string.IsNullOrWhiteSpace(WallPairNameBox.Text) ? AdminL10n.Get(_session.Locale, "win.wall.defaultName") : WallPairNameBox.Text.Trim(),
            "all_shared",
            WallMode.Full), _session.Locale);
        BindAll();
    }

    private async void OnToggleWallPreviewClicked(object sender, RoutedEventArgs e)
    {
        _viewModel.IsWallPreviewVisible = !_viewModel.IsWallPreviewVisible;
        if (_viewModel.IsWallPreviewVisible)
        {
            await _viewModel.RefreshWallPreviewFrameAsync();
            _wallPreviewTimer.Start();
        }
        else
        {
            _wallPreviewTimer.Stop();
        }

        BindAll();
    }

    private async void OnWallPreviewTick(object? sender, object e)
    {
        await _viewModel.RefreshWallPreviewFrameAsync();
        BindAll();
    }

    private async void OnSaveDiagnosticsPolicyClicked(object sender, RoutedEventArgs e)
    {
        if (int.TryParse(DiagRetentionDaysBox.Text, out var days))
        {
            await _viewModel.SaveDiagnosticsPolicyAsync(AdminCrashMasterToggle.IsOn, days);
            DiagActionStatusText.Text = _viewModel.ActionError ?? "Diagnostics policy saved.";
            BindAll();
        }
    }

    private async void OnExportHubLogsClicked(object sender, RoutedEventArgs e)
    {
        var exp = await _viewModel.ExportHubLogsAsync();
        DiagActionStatusText.Text = exp is not null ? $"Exported {exp.FileName} ({exp.SizeBytes} B)." : string.Empty;
    }
}
