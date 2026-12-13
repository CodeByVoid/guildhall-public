// P28 First-run setup page code-behind: steps 1–5 + pluggable V6 slots 6–13 (WP-151 / WP-197).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages;

/// <summary>Display row in the P28 left-hand step checklist.</summary>
public sealed record SetupStepListRow(
    SetupStepId StepId,
    string StepNumber,
    string Title,
    string StateLabel);

/// <summary>P28 First-run setup wizard page.</summary>
public sealed partial class SetupWizardPage : UserControl
{
    private readonly AppSession _session;
    private readonly SetupWizardStore _store;
    private bool _suppressSelectionChanged;

    public SetupWizardPage(AppSession session, SetupWizardStore store)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _store = store ?? throw new ArgumentNullException(nameof(store));

        InitializeComponent();

        _store.PropertyChanged += OnStorePropertyChanged;
        Loaded += OnLoaded;
        Unloaded += (_, _) => _store.PropertyChanged -= OnStorePropertyChanged;

        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await _store.LoadAndResumeAsync();
        HydrateInputsFromStore();
        RefreshLocalization();
    }

    public void RefreshLocalization()
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        WizardTitleText.Text = l10n.Format(locale, "page.p28.title");
        WizardSubtitleText.Text = l10n.Format(locale, "win.setup.subtitle");

        // Rebuild left checklist rows
        var rows = _store.Registry.OrderedSlots.Select(slot =>
        {
            var prog = _store.GetProgress(slot.StepId);
            return new SetupStepListRow(
                slot.StepId,
                ((int)slot.StepId).ToString(System.Globalization.CultureInfo.InvariantCulture),
                l10n.Format(locale, slot.TitleKey),
                l10n.Format(locale, SetupStepRegistry.StateKeyFor(prog.State)));
        }).ToArray();

        _suppressSelectionChanged = true;
        StepsListView.ItemsSource = rows;
        var selectedIdx = Array.FindIndex(rows, r => r.StepId == _store.SelectedStep);
        if (selectedIdx >= 0)
        {
            StepsListView.SelectedIndex = selectedIdx;
        }

        _suppressSelectionChanged = false;

        // Resumed banner
        if (_store.ResumedAtStep is SetupStepId resumed)
        {
            ResumedBannerText.Text = l10n.Format(locale, "win.setup.resumedBanner", ("step", (int)resumed));
            ResumedBanner.Visibility = Visibility.Visible;
        }
        else
        {
            ResumedBanner.Visibility = Visibility.Collapsed;
        }

        // Global / step error banner
        var currentError = _store.GetProgress(_store.SelectedStep).ValidationError ?? _store.GlobalError;
        if (!string.IsNullOrEmpty(currentError))
        {
            ErrorBannerText.Text = currentError;
            ErrorBanner.Visibility = Visibility.Visible;
        }
        else
        {
            ErrorBanner.Visibility = Visibility.Collapsed;
        }

        // Step 1 labels
        Step1Heading.Text = l10n.Format(locale, "setup.step.organization");
        OrgNameBox.Header = l10n.Format(locale, "win.setup.orgName");
        OrgBillingBox.Header = l10n.Format(locale, "win.setup.orgBilling");
        OrgCompanyCheckBox.Content = l10n.Format(locale, "win.setup.orgCompany");
        NewProjectNameBox.PlaceholderText = l10n.Format(locale, "win.setup.orgProjectName");
        AddProjectButton.Content = l10n.Format(locale, "win.setup.orgProjectAdd");
        Step1CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");
        DraftProjectsList.ItemsSource = _store.DraftProjects.ToArray();

        // Step 2 labels (neutral "8 GB baseline" / "8 GB 基准" chip)
        Step2Heading.Text = l10n.Format(locale, "setup.step.hubProfile");
        Step2DetectedLabel.Text = l10n.Format(locale, "win.setup.profileDetected");
        var profileLabel = l10n.FormatProfileChip(null, _store.DetectedProfile, locale);
        Step2ProfileChip.Label = profileLabel;
        Step2ProfileChip.Tone = StatusChipTone.Neutral;
        var gb = Math.Max(1, (int)Math.Round(_store.ProfileMemoryBytes / 1_073_741_824.0));
        Step2HardwareSummary.Text = l10n.Format(locale, "hub.profile.detected", ("profileName", profileLabel), ("gb", gb));
        Step2CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");

        // Step 3 labels
        Step3Heading.Text = l10n.Format(locale, "setup.step.providers");
        ProviderVendorBox.Header = l10n.Format(locale, "win.setup.providerVendor");
        ProviderLabelBox.Header = l10n.Format(locale, "win.setup.providerLabel");
        ProviderApiKeyBox.Header = l10n.Format(locale, "win.setup.providerApiKey");
        ProviderTermsCheckBox.Content = l10n.Format(locale, "win.setup.providerTermsConfirmed");
        AddProviderButton.Content = l10n.Format(locale, "win.setup.providerAdd");
        TestProviderButton.Content = l10n.Format(locale, "win.setup.testConnection");
        Step3CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");
        ProvidersList.ItemsSource = _store.ProviderAccounts
            .Select(a => $"{a.Label} ({a.Vendor} · {a.Mode})")
            .ToArray();
        Step3CheckList.SetTestResult(_store.GetProgress(SetupStepId.ProviderAccounts).LastTest);

        // Step 4 labels
        Step4Heading.Text = l10n.Format(locale, "setup.step.toolchains");
        Step4Note.Text = l10n.Format(locale, "win.setup.toolchainsNote");
        RunToolchainsTestButton.Content = l10n.Format(locale, "win.setup.toolchainsRun");
        Step4CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");
        Step4CheckList.SetTestResult(_store.GetProgress(SetupStepId.Toolchains).LastTest);

        // Step 5 labels
        Step5Heading.Text = l10n.Format(locale, "setup.step.cleanup");
        Step5Note.Text = l10n.Format(locale, "win.setup.cleanupNote");
        Step5CompleteButton.Content = l10n.Format(locale, "win.setup.completeStep");

        // Active panel switching
        Step1Panel.Visibility = _store.SelectedStep == SetupStepId.Organization ? Visibility.Visible : Visibility.Collapsed;
        Step2Panel.Visibility = _store.SelectedStep == SetupStepId.HubProfile ? Visibility.Visible : Visibility.Collapsed;
        Step3Panel.Visibility = _store.SelectedStep == SetupStepId.ProviderAccounts ? Visibility.Visible : Visibility.Collapsed;
        Step4Panel.Visibility = _store.SelectedStep == SetupStepId.Toolchains ? Visibility.Visible : Visibility.Collapsed;
        Step5Panel.Visibility = _store.SelectedStep == SetupStepId.CleanupPolicy ? Visibility.Visible : Visibility.Collapsed;

        var isExtension = (int)_store.SelectedStep >= 6;
        ExtensionSlotPanel.Visibility = isExtension ? Visibility.Visible : Visibility.Collapsed;
        if (isExtension)
        {
            var slot = _store.Registry.GetSlot(_store.SelectedStep);
            ExtensionSlotHeading.Text = l10n.Format(locale, slot.TitleKey);
            ExtensionSlotDetail.Text = _store.SelectedStep == SetupStepId.Budgets
                ? l10n.Format(locale, "win.setup.budgetsNote")
                : l10n.Format(locale, "win.setup.slotReady", ("wp", slot.OwnerWp));

            if (_store.SelectedStep == SetupStepId.Budgets)
            {
                ExtensionBudgetValueText.Text = _store.FormatBudgetValue(locale, l10n);
                ExtensionBudgetValueText.Visibility = Visibility.Visible;
            }
            else
            {
                ExtensionBudgetValueText.Visibility = Visibility.Collapsed;
            }

            ExtensionSkipButton.Content = l10n.Format(locale, "setup.later");
            ExtensionSkipButton.Visibility = slot.Skippable ? Visibility.Visible : Visibility.Collapsed;
        }
    }

    private void HydrateInputsFromStore()
    {
        OrgNameBox.Text = _store.OrganizationName;
        OrgBillingBox.Text = _store.BillingContact;
        OrgCompanyCheckBox.IsChecked = _store.OrganizationIsCompany;
        CleanupPolicyBox.Text = _store.CleanupPolicyYaml;
    }

    private void OnStorePropertyChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
        => DispatcherQueue.TryEnqueue(RefreshLocalization);

    private void OnStepSelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelectionChanged)
        {
            return;
        }

        if (StepsListView.SelectedItem is SetupStepListRow row)
        {
            _store.SelectedStep = row.StepId;
            RefreshLocalization();
        }
    }

    private void OnAddProjectClicked(object sender, RoutedEventArgs e)
    {
        _store.AddDraftProject(NewProjectNameBox.Text);
        NewProjectNameBox.Text = string.Empty;
        RefreshLocalization();
    }

    private async void OnStep1CompleteClicked(object sender, RoutedEventArgs e)
    {
        _store.OrganizationName = OrgNameBox.Text;
        _store.BillingContact = OrgBillingBox.Text;
        _store.OrganizationIsCompany = OrgCompanyCheckBox.IsChecked == true;
        await _store.CompleteStep1OrganizationAsync(_session.Locale);
        RefreshLocalization();
    }

    private async void OnStep2CompleteClicked(object sender, RoutedEventArgs e)
    {
        await _store.CompleteStep2HubProfileAsync();
        RefreshLocalization();
    }

    private async void OnAddProviderClicked(object sender, RoutedEventArgs e)
    {
        _store.NewProviderVendor = ProviderVendorBox.Text;
        _store.NewProviderLabel = ProviderLabelBox.Text;
        _store.NewProviderApiKey = ProviderApiKeyBox.Password;
        _store.NewProviderTermsConfirmed = ProviderTermsCheckBox.IsChecked == true;
        await _store.AddAndSaveProviderAccountAsync();
        ProviderApiKeyBox.Password = string.Empty;
        ProviderLabelBox.Text = string.Empty;
        RefreshLocalization();
    }

    private async void OnTestProviderClicked(object sender, RoutedEventArgs e)
    {
        var first = _store.ProviderAccounts.FirstOrDefault();
        if (first is not null)
        {
            await _store.TestProviderAccountAsync(first.Id);
            RefreshLocalization();
        }
    }

    private async void OnStep3CompleteClicked(object sender, RoutedEventArgs e)
    {
        await _store.CompleteStep3ProvidersAsync(_session.Locale);
        RefreshLocalization();
    }

    private async void OnRunToolchainsTestClicked(object sender, RoutedEventArgs e)
    {
        await _store.RunStep4ToolchainChecksAsync();
        RefreshLocalization();
    }

    private async void OnStep4CompleteClicked(object sender, RoutedEventArgs e)
    {
        await _store.CompleteStep4ToolchainsAsync();
        RefreshLocalization();
    }

    private async void OnStep5CompleteClicked(object sender, RoutedEventArgs e)
    {
        _store.CleanupPolicyYaml = CleanupPolicyBox.Text;
        await _store.CompleteStep5CleanupAsync();
        RefreshLocalization();
    }

    private async void OnSkipExtensionSlotClicked(object sender, RoutedEventArgs e)
    {
        await _store.SkipStepAsync(_store.SelectedStep);
        RefreshLocalization();
    }
}
