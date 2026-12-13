// P13 Library & P12 Prompt Statistics WinUI 3 code-behind (WP-306).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase3;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase3;

/// <summary>P13 Library &amp; P12 Prompt Stats page (templates CRUD, agents, skills, D2 private-excluded stats).</summary>
public sealed partial class LibraryPage : UserControl
{
    private readonly AppSession _session;
    private readonly LibraryViewModel _viewModel;
    private string _activeSection = "templates";

    public LibraryPage(AppSession session, LibraryViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        ILibraryServiceClient svc = session.RpcClient is not null
            ? new RpcLibraryServiceClient(session.RpcClient)
            : new FakeLibraryServiceClient();
        _viewModel = viewModel ?? new LibraryViewModel(svc);

        InitializeComponent();
        Loaded += OnLoaded;
        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        PageTitleText.Text = AdminL10n.Get(locale, "win.p13.title");
        P12NoticeText.Text = AdminL10n.Get(locale, "win.p13.p12Notice");
        RefreshButton.Content = AdminL10n.Get(locale, "win.admin.refresh");
        TabTemplatesButton.Content = locale == GuildLocale.ZhHans ? "模板" : "Templates";
        TabAgentsButton.Content = locale == GuildLocale.ZhHans ? "智能体" : "Agents";
        TabSkillsButton.Content = locale == GuildLocale.ZhHans ? "技能" : "Skills";
        TemplatesHeading.Text = locale == GuildLocale.ZhHans ? "提示词与工作流模板" : "Prompt and workflow templates";
        AgentsHeading.Text = locale == GuildLocale.ZhHans ? "可用智能体" : "Available agents";
        SkillsHeading.Text = locale == GuildLocale.ZhHans ? "已安装技能" : "Installed skills";
        CreateTemplateButton.Content = AdminL10n.Get(locale, "win.admin.save");
        NewTemplateNameBox.PlaceholderText = locale == GuildLocale.ZhHans ? "模板名称" : "Template name";
        NewTemplateBodyBox.PlaceholderText = locale == GuildLocale.ZhHans ? "提示词正文" : "Prompt template body";
        PromptStatsHeading.Text = locale == GuildLocale.ZhHans ? "P12 提示词统计（仅共享线程）" : "P12 prompt statistics (shared only)";
        PromptStatsThreadsHeading.Text = locale == GuildLocale.ZhHans ? "最近共享线程" : "Recent shared threads";
        PageStateHost.Locale = locale;
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        TemplatesPanel.Visibility = _activeSection == "templates" ? Visibility.Visible : Visibility.Collapsed;
        AgentsPanel.Visibility = _activeSection == "agents" ? Visibility.Visible : Visibility.Collapsed;
        SkillsPanel.Visibility = _activeSection == "skills" ? Visibility.Visible : Visibility.Collapsed;

        if (!string.IsNullOrEmpty(_viewModel.ErrorMessage))
        {
            PageStateHost.State = FourStateMode.Error;
            PageStateHost.ErrorMessage = _viewModel.ErrorMessage;
            return;
        }

        if (_viewModel.IsLoading)
        {
            PageStateHost.State = FourStateMode.Loading;
            return;
        }

        PageStateHost.State = FourStateMode.Content;
        TemplatesList.ItemsSource = _viewModel.Templates
            .Select(t => $"{t.Name} (v{t.Version}) · reused {t.ReuseCount}× · {(int)Math.Round(t.SuccessRate * 100)}% ok")
            .ToArray();
        AgentsList.ItemsSource = _viewModel.Agents
            .Select(a => $"{a.Name} ({a.Backend}/{a.Role}) · {(a.Available ? "available" : "offline")} — {a.Description}")
            .ToArray();
        SkillsList.ItemsSource = _viewModel.Skills
            .Select(s => $"{s.Name} [{s.Source}] — {s.Description}")
            .ToArray();

        if (_viewModel.SelectedPromptStats is { } stats)
        {
            PromptStatsSummaryText.Text = $"Reused {stats.ReuseCount}× · Success {stats.SuccessCount}/{stats.ReuseCount} ({(int)Math.Round(stats.SuccessRate * 100)}%) · Private threads excluded: {stats.PrivateThreadsExcluded}";
            PromptStatsSharedThreadsList.ItemsSource = stats.RecentSharedThreadIds.ToArray();
        }
        else
        {
            PromptStatsSummaryText.Text = locale == GuildLocale.ZhHans ? "选择一个模板查看 P12 共享线程统计。" : "Select a template to inspect P12 shared-thread stats.";
            PromptStatsSharedThreadsList.ItemsSource = Array.Empty<string>();
        }
    }

    private void OnSectionTabClicked(object sender, RoutedEventArgs e)
    {
        if (sender is Button btn && btn.Tag is string tag)
        {
            _activeSection = tag;
            BindState();
        }
    }

    private async void OnTemplateSelected(object sender, SelectionChangedEventArgs e)
    {
        if (TemplatesList.SelectedIndex >= 0 && TemplatesList.SelectedIndex < _viewModel.Templates.Count)
        {
            await _viewModel.LoadPromptStatsAsync(_viewModel.Templates[TemplatesList.SelectedIndex].Id);
            BindState();
        }
    }

    private async void OnCreateTemplateClicked(object sender, RoutedEventArgs e)
    {
        if (string.IsNullOrWhiteSpace(NewTemplateNameBox.Text) || string.IsNullOrWhiteSpace(NewTemplateBodyBox.Text)) return;
        await _viewModel.CreateTemplateAsync(LibraryTemplateKind.Prompt, NewTemplateNameBox.Text.Trim(), "", NewTemplateBodyBox.Text.Trim(), Array.Empty<string>());
        NewTemplateNameBox.Text = string.Empty;
        NewTemplateBodyBox.Text = string.Empty;
        BindState();
    }

    private async void OnRefreshClicked(object sender, RoutedEventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }

    private async void OnRetryRequested(object? sender, EventArgs e)
    {
        await _viewModel.LoadAsync();
        BindState();
    }
}
