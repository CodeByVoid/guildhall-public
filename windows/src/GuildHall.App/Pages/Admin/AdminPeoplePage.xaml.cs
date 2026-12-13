// P19 Admin · People, accounts and policies WinUI 3 code-behind (WP-156, WP-184, WP-192–194, WP-198–199, WP-306).

using GuildHall.App.Services;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.ApplicationModel.DataTransfer;

namespace GuildHall.App.Pages.Admin;

/// <summary>P19 Admin · People, accounts and policies page (all 8 V6 tabs).</summary>
public sealed partial class AdminPeoplePage : UserControl
{
    private readonly AppSession _session;
    private readonly AdminPeopleViewModel _viewModel;
    private bool _suppressControls;

    public AdminPeoplePage(AppSession session, AdminPeopleTab initialTab = AdminPeopleTab.Members, AdminPeopleViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var roles = session.IsAdmin ? MemberRoleSet.OwnerPreset() : MemberRoleSet.MemberOnlyPreset();
        IAdminPeopleServiceClient svc = session.RpcClient is not null
            ? new RpcAdminPeopleServiceClient(session.RpcClient)
            : new FakeAdminPeopleServiceClient();
        _viewModel = viewModel ?? new AdminPeopleViewModel(svc, roles, session.CurrentMember?.Id ?? "mem_owner", initialTab: initialTab);

        InitializeComponent();
        Loaded += OnLoaded;
        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadTabAsync(_viewModel.SelectedTab, _session.Locale);
        BindAll();
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        PageTitleText.Text = AdminL10n.Get(locale, "win.p19.title");
        TabMembersBtn.Content = AdminL10n.Get(locale, "win.p19.tab.members");
        TabRolesBtn.Content = AdminL10n.Get(locale, "win.p19.tab.roles");
        TabOnDutyBtn.Content = AdminL10n.Get(locale, "win.p19.tab.onduty");
        TabHandoversBtn.Content = AdminL10n.Get(locale, "win.p19.tab.handovers");
        TabPoliciesBtn.Content = AdminL10n.Get(locale, "win.p19.tab.policies");
        TabProvidersBtn.Content = AdminL10n.Get(locale, "win.p19.tab.providers");
        TabSigningBtn.Content = AdminL10n.Get(locale, "win.p19.tab.signing");
        TabSigningBtn.Visibility = _viewModel.CanViewSigningTab ? Visibility.Visible : Visibility.Collapsed;
        TabBudgetsBtn.Content = AdminL10n.Get(locale, "win.p19.tab.budgets");

        ShowMatrixSubTabBtn.Content = AdminL10n.Get(locale, "win.p19.roles.matrix.title");
        CopyMatrixCsvBtn.Content = AdminL10n.Get(locale, "win.admin.copyCsv");
        OnDutyRoutingText.Text = AdminL10n.Get(locale, "win.p19.onduty.routing");
        HandoversEmptyText.Text = AdminL10n.Get(locale, "win.p19.handovers.empty");
        MergeQueuedToggle.Header = AdminL10n.Get(locale, "win.p19.policies.mergeQueued");
        MergeQueuedHelpText.Text = AdminL10n.Get(locale, "win.p19.policies.mergeQueuedHelp");
        ActiveTimePolicyToggle.Header = AdminL10n.Get(locale, "win.p19.policies.activeTime");
        SaveRetentionButton.Content = AdminL10n.Get(locale, "win.admin.save");
        AutomationPoliciesHeading.Text = AdminL10n.Get(locale, "win.p19.policies.automationTitle");

        CheckAppleButton.Content = AdminL10n.Get(locale, "win.p19.signing.checkAccess");
        ConfirmAppleButton.Content = AdminL10n.Get(locale, "win.admin.confirm");
        WinProvNoneItem.Content = AdminL10n.Get(locale, "win.p19.signing.win.none");
        WinProvSelfSignedItem.Content = AdminL10n.Get(locale, "win.p19.signing.win.selfSigned");
        WinProvLocalPfxItem.Content = AdminL10n.Get(locale, "win.p19.signing.win.localPfx");
        WinProvExternalItem.Content = AdminL10n.Get(locale, "win.p19.signing.win.external");
        WizardAddAppButton.Content = AdminL10n.Get(locale, "win.p19.checklist.addApp");
        WizardAddRmButton.Content = AdminL10n.Get(locale, "win.p19.checklist.addRm");
        WizardRemoveRmButton.Content = AdminL10n.Get(locale, "win.p19.checklist.removeRm");
        BudgetsHeading.Text = AdminL10n.Get(locale, "win.p19.tab.budgets");

        TabStateHost.Locale = locale;
        BindAll();
    }

    private void BindAll()
    {
        var locale = _session.Locale;
        ActionErrorBanner.Visibility = string.IsNullOrEmpty(_viewModel.ActionError) ? Visibility.Collapsed : Visibility.Visible;
        ActionErrorText.Text = _viewModel.ActionError ?? string.Empty;

        MembersPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Members ? Visibility.Visible : Visibility.Collapsed;
        RolesPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Roles ? Visibility.Visible : Visibility.Collapsed;
        OnDutyPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.OnDuty ? Visibility.Visible : Visibility.Collapsed;
        HandoversPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Handovers ? Visibility.Visible : Visibility.Collapsed;
        PoliciesPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Policies ? Visibility.Visible : Visibility.Collapsed;
        ProvidersPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Providers ? Visibility.Visible : Visibility.Collapsed;
        SigningPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Signing ? Visibility.Visible : Visibility.Collapsed;
        BudgetsPanel.Visibility = _viewModel.SelectedTab == AdminPeopleTab.Budgets ? Visibility.Visible : Visibility.Collapsed;

        var st = _viewModel.GetTabState(_viewModel.SelectedTab);
        TabStateHost.ReadOnlyReason = _viewModel.IsTabReadOnly(_viewModel.SelectedTab) ? AdminL10n.Get(locale, "win.admin.readOnlyTooltip") : string.Empty;
        TabStateHost.State = st.IsError ? FourStateMode.Error : (st.ShowsSkeleton ? FourStateMode.Loading : FourStateMode.Content);
        if (st.IsError) TabStateHost.ErrorMessage = AdminL10n.Get(locale, "win.admin.error", ("section", st.SectionName), ("reason", st.ErrorReason));

        MembersList.ItemsSource = _viewModel.VisibleMembers.Select(m => $"{m.Name} · {m.Status} · {m.DepartmentName}").ToArray();
        RoleGrantsList.ItemsSource = _viewModel.RoleGrants.Select(g => $"{g.MemberName} · {g.Role} · {g.Scope}").ToArray();
        EffectivePermissionsList.ItemsSource = _viewModel.EffectivePermissions.Select(p => $"{p.PermissionId} · {(p.Allowed ? AdminL10n.Get(locale, "win.p19.roles.allowed") : AdminL10n.Get(locale, "win.p19.roles.notAllowed"))} · {p.FormattedSource(locale)}").ToArray();
        RoleGrantsList.Visibility = _viewModel.RolesSubTab == RolesSubTab.Grants ? Visibility.Visible : Visibility.Collapsed;
        EffectivePermissionsList.Visibility = _viewModel.RolesSubTab == RolesSubTab.WhoCanDoWhat ? Visibility.Visible : Visibility.Collapsed;

        OnDutyNowText.Text = _viewModel.OnDutyNow.RosterConfigured
            ? $"Primary: {_viewModel.OnDutyNow.PrimaryName} · Backup: {_viewModel.OnDutyNow.BackupName}"
            : AdminL10n.Get(locale, "win.p19.onduty.empty");
        OnDutyErrorsText.Text = string.Join("\n", _viewModel.OnDutyFieldErrors.Select(e => e.Message));

        HandoversEmptyText.Visibility = _viewModel.Handovers.Count == 0 ? Visibility.Visible : Visibility.Collapsed;
        HandoversList.ItemsSource = _viewModel.Handovers.Select(h => $"{h.MemberName} · {AdminL10n.Get(locale, "win.p19.handovers.progress", ("done", h.DoneCount), ("total", h.TotalCount))}").ToArray();

        _suppressControls = true;
        MergeQueuedToggle.IsOn = _viewModel.Policies.MergeQueuedSameSender;
        ActiveTimePolicyToggle.IsOn = _viewModel.Policies.ActiveTimeEnabled;
        PromptRetentionBox.Text = _viewModel.Policies.PromptRetentionDays.ToString(System.Globalization.CultureInfo.InvariantCulture);
        AutomationPoliciesList.ItemsSource = _viewModel.Policies.AutomationPolicies.Select(r => $"{r.ProjectName} · Max {r.MaxAutonomyLevel} · Confirmer {r.ApproverRole} · Kill switch {r.KillSwitchScope}").ToArray();
        ProvidersList.ItemsSource = _viewModel.ProviderAccounts.Select(a => $"{a.Label} ({a.Vendor}) · Terms={(a.TermsChecked ? a.TermsCheckedOn : "pending")}").ToArray();
        BindingsList.ItemsSource = _viewModel.ModelBindings.Select(b => $"{b.ScopeKind}:{b.ScopeId} · {b.Role} -> {b.Backend}/{b.Model}").ToArray();

        if (_viewModel.Signing is { } sig)
        {
            AppleStatusText.Text = $"Apple ({sig.Apple.TeamId}): {sig.Apple.Status}";
            ConfirmAppleButton.IsEnabled = sig.Apple.CanConfirm;
            PlayStatusText.Text = $"Google Play ({sig.GooglePlay.DeveloperAccountId}): {sig.GooglePlay.Status}";
            PlayInternalToggle.IsOn = sig.GooglePlay.PlayInternalEnabled;
            PlayInternalErrorText.Text = _viewModel.PlayInternalError ?? string.Empty;
            WindowsExpiryInfoText.Text = sig.WindowsSigning.IsInformationalExpiry
                ? AdminL10n.Get(locale, "win.p19.signing.noProductionCert")
                : $"Certificate expires: {sig.WindowsSigning.CertExpiresAtMs}";
            WindowsSigningResultText.Text = sig.WindowsSigning.LastTest?.Summary ?? string.Empty;
            MirrorDriftText.Text = string.Join("\n", _viewModel.FormattedMirrorDriftLines(locale));
            var activeRun = sig.Checklists.FirstOrDefault();
            ChecklistStepsList.ItemsSource = activeRun?.Steps.Select(s => $"[{s.Status}] {s.TitleEn} — {s.Command}").ToArray() ?? Array.Empty<string>();
        }

        BudgetsList.ItemsSource = _viewModel.RenderedBudgetAuditStrings(locale);
        _suppressControls = false;
    }

    private async void OnTabClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string tag)
        {
            _viewModel.SelectedTab = tag switch
            {
                "roles" => AdminPeopleTab.Roles,
                "onduty" => AdminPeopleTab.OnDuty,
                "handovers" => AdminPeopleTab.Handovers,
                "policies" => AdminPeopleTab.Policies,
                "providers" => AdminPeopleTab.Providers,
                "signing" => AdminPeopleTab.Signing,
                "budgets" => AdminPeopleTab.Budgets,
                _ => AdminPeopleTab.Members,
            };
            await _viewModel.LoadTabAsync(_viewModel.SelectedTab, _session.Locale);
            BindAll();
        }
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadTabAsync(_viewModel.SelectedTab, _session.Locale);
        BindAll();
    }

    private void OnMemberSearchChanged(object sender, TextChangedEventArgs e)
    {
        _viewModel.MemberSearchQuery = MemberSearchBox.Text;
        BindAll();
    }

    private async void OnSearchFeishuClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.SearchFeishuCandidatesAsync(MemberSearchBox.Text);
        BindAll();
    }

    private void OnShowGrantsClicked(object sender, RoutedEventArgs e) { _viewModel.RolesSubTab = RolesSubTab.Grants; BindAll(); }
    private void OnShowMatrixClicked(object sender, RoutedEventArgs e) { _viewModel.RolesSubTab = RolesSubTab.WhoCanDoWhat; BindAll(); }

    private void OnCopyMatrixCsvClicked(object sender, RoutedEventArgs e)
    {
        var pkg = new DataPackage();
        pkg.SetText(_viewModel.ExportWhoCanDoWhatCsv(_session.Locale));
        Clipboard.SetContent(pkg);
    }

    private async void OnSendTestAlertClicked(object sender, RoutedEventArgs e)
    {
        _ = await _viewModel.SendOnDutyTestAlertAsync();
        BindAll();
    }

    private async void OnMergeQueuedToggled(object sender, RoutedEventArgs e)
    {
        if (_suppressControls) return;
        _viewModel.StageMergeQueuedChange(MergeQueuedToggle.IsOn, _session.Locale);
        await ConfirmPendingChangeIfPresentAsync();
    }

    private async void OnSaveRetentionClicked(object sender, RoutedEventArgs e)
    {
        if (int.TryParse(PromptRetentionBox.Text, out var days))
        {
            _viewModel.StagePromptRetentionChange(days, _session.Locale);
            await ConfirmPendingChangeIfPresentAsync();
        }
    }

    private async Task ConfirmPendingChangeIfPresentAsync()
    {
        if (_viewModel.PendingAuditedChange is not { } pending) { BindAll(); return; }
        var locale = _session.Locale;
        var dialog = new ContentDialog
        {
            Title = pending.FieldLabel,
            Content = pending.ConfirmationText,
            PrimaryButtonText = AdminL10n.Get(locale, "win.admin.confirm"),
            CloseButtonText = AdminL10n.Get(locale, "win.admin.cancel"),
            XamlRoot = XamlRoot,
        };
        if (await dialog.ShowAsync() == ContentDialogResult.Primary)
        {
            await _viewModel.CommitPendingAuditedChangeAsync();
        }

        BindAll();
    }

    private async void OnCheckAppleClicked(object sender, RoutedEventArgs e)
    {
        if (_viewModel.Signing is { } sig)
        {
            await _viewModel.SaveAndCheckAppleAsync(sig.Apple);
            BindAll();
        }
    }

    private async void OnConfirmAppleClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.ConfirmAppleAccountAsync();
        BindAll();
    }

    private async void OnPlayInternalToggled(object sender, RoutedEventArgs e)
    {
        if (_suppressControls) return;
        await _viewModel.SetPlayInternalTestingAsync(PlayInternalToggle.IsOn, _session.Locale);
        BindAll();
    }

    private async void OnWindowsProviderSelected(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressControls || WindowsProviderCombo.SelectedItem is not ComboBoxItem item || item.Tag is not string tag) return;
        var kind = tag switch
        {
            "self_signed_test" => WindowsSigningProviderKind.SelfSignedTest,
            "local_pfx" => WindowsSigningProviderKind.LocalPfx,
            _ => WindowsSigningProviderKind.None,
        };
        _viewModel.StageWindowsSigningProviderChange(kind, string.Empty, string.Empty, string.Empty, _session.Locale);
        await ConfirmPendingChangeIfPresentAsync();
    }

    private async void OnTestWindowsSigningClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.TestWindowsSigningAsync();
        BindAll();
    }

    private async void OnTestDevinfoRemoteClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.TestDevinfoRemoteAsync();
        BindAll();
    }

    private async void OnStartAddAppChecklistClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.StartChecklistWizardAsync(ChecklistKind.AddApp, "demo-app");
        BindAll();
    }

    private async void OnStartAddRmChecklistClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.StartChecklistWizardAsync(ChecklistKind.AddReleaseManager, "mem_lin");
        BindAll();
    }

    private async void OnStartRemoveRmChecklistClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.StartChecklistWizardAsync(ChecklistKind.RemoveReleaseManager, "mem_lin");
        BindAll();
    }
}
