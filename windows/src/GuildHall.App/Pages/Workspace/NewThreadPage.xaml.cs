// P06 New thread WinUI 3 page code-behind (WP-152): Shared vs Private with mandatory D2 notice.

using GuildHall.App.Services;
using GuildHall.Core.Net;
using GuildHall.Core.ViewModels.Workspace;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Workspace;

/// <summary>P06 New thread creation page.</summary>
public sealed partial class NewThreadPage : UserControl, IWorkspacePage
{
    private readonly AppSession _session;
    private readonly NewThreadViewModel _vm;
    private bool _suppressSelection;

    public NewThreadPage(AppSession session, string? preselectedProjectId = null, IWorkspaceRpcClient? rpcOverride = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _vm = new NewThreadViewModel(rpcOverride ?? WorkspaceRpcFactory.Create(session), preselectedProjectId: preselectedProjectId);

        InitializeComponent();

        _vm.PropertyChanged += (_, _) => DispatcherQueue.TryEnqueue(RefreshLocalization);
        Loaded += async (_, _) => await OnNavigatedToAsync(null);
        RefreshLocalization();
    }

    public NewThreadViewModel ViewModel => _vm;

    public async Task OnNavigatedToAsync(DeepLinkRoute? route)
    {
        await _vm.LoadProjectsAsync();
        DispatcherQueue.TryEnqueue(RefreshLocalization);
    }

    public Task OnNavigatedFromAsync() => Task.CompletedTask;

    public void RefreshLocalization()
    {
        var locale = _session.Locale;

        TitleHeadingText.Text = WorkspaceL10n.Format(locale, "thread.new.title");
        SubtitleText.Text = WorkspaceL10n.Format(locale, "win.newThread.subtitle");
        VisibilityLabelText.Text = WorkspaceL10n.Format(locale, "thread.new.visibility");
        SharedRadioButton.Content = WorkspaceL10n.Format(locale, "thread.visibility.shared");
        PrivateRadioButton.Content = WorkspaceL10n.Format(locale, "thread.visibility.private");
        SharedHintText.Text = WorkspaceL10n.Format(locale, "win.newThread.sharedHint");
        SharedHintText.Visibility = _vm.IsPrivateNoticeVisible ? Visibility.Collapsed : Visibility.Visible;

        // Mandatory bilingual D2 Private Thread explanation card
        PrivateNoticeCard.Visibility = _vm.IsPrivateNoticeVisible ? Visibility.Visible : Visibility.Collapsed;
        PrivateBadgeChip.Label = WorkspaceL10n.Format(locale, "win.thread.privateBadge");
        PrivateNoticeTitleText.Text = _vm.GetPrivateNoticeTitle(locale);
        PrivateNoticeLeadText.Text = _vm.GetPrivateNoticeLead(locale);
        PrivateNoticeBodyText.Text = _vm.GetPrivateNoticeBody(locale);

        ProjectLabelText.Text = WorkspaceL10n.Format(locale, "thread.new.project");
        ThreadTitleLabelText.Text = WorkspaceL10n.Format(locale, "page.p05.title");
        ThreadTitleBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.newThread.titlePlaceholder");
        BackendLabelText.Text = WorkspaceL10n.Format(locale, "thread.new.backend");
        InitialPromptLabelText.Text = WorkspaceL10n.Format(locale, "win.newThread.promptLabel");
        InitialPromptBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.newThread.promptPlaceholder");
        BudgetLabelText.Text = WorkspaceL10n.Format(locale, "win.newThread.budgetLabel");
        BudgetBox.PlaceholderText = WorkspaceL10n.Format(locale, "win.newThread.budgetPlaceholder");

        CreateThreadButton.Content = WorkspaceL10n.Format(locale, "thread.new.create");
        CancelButton.Content = WorkspaceL10n.Format(locale, "common.cancel");

        RebuildProjectCombo(locale);
        RebuildBackendCombo(locale);

        var err = _vm.ValidationError ?? _vm.SubmitError;
        if (!string.IsNullOrEmpty(err))
        {
            ErrorBannerText.Text = err;
            ErrorBanner.Visibility = Visibility.Visible;
        }
        else
        {
            ErrorBanner.Visibility = Visibility.Collapsed;
        }
    }

    private void RebuildProjectCombo(Core.L10n.GuildLocale locale)
    {
        _suppressSelection = true;
        ProjectComboBox.Items.Clear();

        if (_vm.Visibility == NewThreadVisibilityChoice.Private)
        {
            ProjectComboBox.Items.Add(new ComboBoxItem { Tag = string.Empty, Content = WorkspaceL10n.Format(locale, "win.newThread.projectNone") });
        }

        foreach (var p in _vm.AvailableProjects)
        {
            ProjectComboBox.Items.Add(new ComboBoxItem { Tag = p.Id, Content = p.Name });
        }

        var selectedIdx = -1;
        for (var i = 0; i < ProjectComboBox.Items.Count; i++)
        {
            if (ProjectComboBox.Items[i] is ComboBoxItem ci && string.Equals(ci.Tag as string, _vm.SelectedProjectId ?? string.Empty, StringComparison.Ordinal))
            {
                selectedIdx = i;
                break;
            }
        }

        ProjectComboBox.SelectedIndex = selectedIdx >= 0 ? selectedIdx : (ProjectComboBox.Items.Count > 0 ? 0 : -1);
        _suppressSelection = false;
    }

    private void RebuildBackendCombo(Core.L10n.GuildLocale locale)
    {
        _suppressSelection = true;
        BackendComboBox.Items.Clear();
        var options = Enum.GetValues<AgentProfileOption>();
        var idx = 0;
        for (var i = 0; i < options.Length; i++)
        {
            BackendComboBox.Items.Add(new ComboBoxItem
            {
                Tag = options[i],
                Content = _vm.GetAgentProfileLabel(options[i], locale),
            });
            if (options[i] == _vm.AgentProfile) idx = i;
        }

        BackendComboBox.SelectedIndex = idx;
        _suppressSelection = false;
    }

    private void OnVisibilityChanged(object sender, RoutedEventArgs e)
    {
        if (PrivateRadioButton is null || SharedRadioButton is null) return;
        _vm.Visibility = PrivateRadioButton.IsChecked == true
            ? NewThreadVisibilityChoice.Private
            : NewThreadVisibilityChoice.Shared;
        RefreshLocalization();
    }

    private void OnProjectSelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (ProjectComboBox.SelectedItem is ComboBoxItem item)
        {
            _vm.SelectedProjectId = item.Tag as string;
        }
    }

    private void OnBackendSelectionChanged(object sender, SelectionChangedEventArgs e)
    {
        if (_suppressSelection) return;
        if (BackendComboBox.SelectedItem is ComboBoxItem { Tag: AgentProfileOption opt })
        {
            _vm.AgentProfile = opt;
        }
    }

    private async void OnCreateThreadClicked(object sender, RoutedEventArgs e)
    {
        _vm.Title = ThreadTitleBox.Text;
        _vm.InitialPrompt = InitialPromptBox.Text;
        _vm.BudgetDollarsText = BudgetBox.Text;
        var created = await _vm.SubmitAsync(_session.Locale);
        if (created is not null)
        {
            _session.RouteDeepLink(DeepLinkRoute.Thread(created.Id));
            return;
        }

        RefreshLocalization();
    }

    private void OnCancelClicked(object sender, RoutedEventArgs e)
        => _session.RouteDeepLink(DeepLinkRoute.Home());
}
