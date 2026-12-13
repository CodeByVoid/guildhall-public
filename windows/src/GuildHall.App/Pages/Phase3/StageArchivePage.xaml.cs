// P26 Stage Archive & P6 Release Notes WinUI 3 code-behind (WP-306).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Core.ViewModels.Phase3;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages.Phase3;

/// <summary>P26 Stage Archive &amp; P6 Release Notes page with SHA-256 snapshot verification and Feishu Doc export.</summary>
public sealed partial class StageArchivePage : UserControl
{
    private readonly AppSession _session;
    private readonly StageArchiveViewModel _viewModel;

    public StageArchivePage(AppSession session, string projectId = "prj_core", StageArchiveViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        IStageArchiveServiceClient svc = session.RpcClient is not null
            ? new RpcStageArchiveServiceClient(session.RpcClient)
            : new FakeStageArchiveServiceClient();
        _viewModel = viewModel ?? new StageArchiveViewModel(svc, projectId);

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
        PageTitleText.Text = AdminL10n.Get(locale, "win.p26.title");
        RefreshButton.Content = AdminL10n.Get(locale, "win.admin.refresh");
        CloseStageButton.Content = AdminL10n.Get(locale, "win.p26.closeStage");
        ReopenStageButton.Content = AdminL10n.Get(locale, "win.p26.reopenStage");
        ExportFeishuButton.Content = AdminL10n.Get(locale, "win.p26.exportFeishu");
        NoRemoteBannerText.Text = AdminL10n.Get(locale, "win.p26.noRemoteWarn");
        PublishReleaseNotesButton.Content = AdminL10n.Get(locale, "win.p26.publishReleaseNotes");
        StagesHeading.Text = locale == GuildLocale.ZhHans ? "项目阶段" : "Project stages";
        DocumentsHeading.Text = locale == GuildLocale.ZhHans ? "阶段必填文档" : "Required stage documents";
        ReleaseNotesHeading.Text = locale == GuildLocale.ZhHans ? "P6 版本说明（人工编辑后发布）" : "P6 release notes (human edit before publish)";
        DraftReleaseNotesButton.Content = locale == GuildLocale.ZhHans ? "生成草稿" : "Draft notes";
        PageStateHost.Locale = locale;
        BindState();
    }

    private StageItem? SelectedStage
        => StagesList.SelectedIndex >= 0 && StagesList.SelectedIndex < _viewModel.Stages.Count
            ? _viewModel.Stages[StagesList.SelectedIndex]
            : _viewModel.Stages.FirstOrDefault();

    private void BindState()
    {
        var locale = _session.Locale;
        var remote = _viewModel.RemoteStatus;
        NoRemoteBanner.Visibility = remote.State == ArchiveRemotePushState.NoRemote ? Visibility.Visible : Visibility.Collapsed;
        RemoteStatusChip.Label = remote.State switch
        {
            ArchiveRemotePushState.Pushed => locale == GuildLocale.ZhHans ? "归档远程已同步" : "Archive remote synced",
            ArchiveRemotePushState.Lagging => locale == GuildLocale.ZhHans ? "归档远程有延迟" : "Archive remote lagging",
            _ => locale == GuildLocale.ZhHans ? "未配置归档远程" : "No archive remote",
        };
        RemoteStatusChip.Tone = remote.State switch
        {
            ArchiveRemotePushState.Pushed => StatusChipTone.Success,
            ArchiveRemotePushState.Lagging => StatusChipTone.Warning,
            _ => StatusChipTone.Neutral,
        };
        RemoteUrlText.Text = remote.RemoteUrl ?? string.Empty;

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

        PageStateHost.State = _viewModel.Stages.Count == 0 ? FourStateMode.Empty : FourStateMode.Content;
        StagesList.ItemsSource = _viewModel.Stages
            .Select(s => $"{s.Stage} · {(s.IsClosed ? "Closed" : "Open")} · {s.Documents.Count(static d => d.IsSatisfied)}/{s.Documents.Count} docs")
            .ToArray();

        if (SelectedStage is { } cur)
        {
            CloseStageButton.IsEnabled = !cur.IsClosed;
            ReopenStageButton.IsEnabled = cur.IsClosed;
            ExportFeishuButton.IsEnabled = true;

            StageDocumentsList.ItemsSource = cur.Documents
                .Select(d => $"{d.Name} {(d.Required ? "(required)" : "(optional)")} · {(d.IsSatisfied ? (d.WaivedBy is not null ? $"Waived by {d.WaivedBy}" : $"SHA256 {d.BlobSha256?[..Math.Min(12, d.BlobSha256.Length)]}…") : "Missing")}")
                .ToArray();

            if (cur.Snapshot is { } snap)
            {
                Sha256Chip.Visibility = Visibility.Visible;
                Sha256Chip.Label = snap.Sha256Verified ? AdminL10n.Get(locale, "win.p26.shaVerified") : AdminL10n.Get(locale, "win.p26.shaMismatch");
                Sha256Chip.Tone = snap.Sha256Verified ? StatusChipTone.Success : StatusChipTone.Critical;
                SnapshotShaText.Text = $"SHA-256: {snap.TarSha256}";
            }
            else
            {
                Sha256Chip.Visibility = Visibility.Collapsed;
                SnapshotShaText.Text = string.Empty;
            }
        }

        FeishuExportStatusText.Visibility = string.IsNullOrEmpty(_viewModel.LastFeishuExportSideEffectId) ? Visibility.Collapsed : Visibility.Visible;
        FeishuExportStatusText.Text = _viewModel.LastFeishuExportSideEffectId is null ? string.Empty : $"Feishu Doc export queued: {_viewModel.LastFeishuExportSideEffectId}";

        if (_viewModel.ReleaseNotesDraft is { } rn)
        {
            ReleaseNotesStateChip.Label = rn.Published ? (locale == GuildLocale.ZhHans ? "已发布" : "Published") : (locale == GuildLocale.ZhHans ? "草稿" : "Draft");
            ReleaseNotesStateChip.Tone = rn.Published ? StatusChipTone.Success : StatusChipTone.Info;
            ReleaseNotesEditorBox.Text = rn.MarkdownBody;
            PublishReleaseNotesButton.IsEnabled = !rn.Published;
        }
        else
        {
            ReleaseNotesStateChip.Label = locale == GuildLocale.ZhHans ? "未生成" : "None";
            ReleaseNotesStateChip.Tone = StatusChipTone.Neutral;
            PublishReleaseNotesButton.IsEnabled = false;
        }
    }

    private void OnStageSelected(object sender, SelectionChangedEventArgs e)
        => BindState();

    private async void OnCloseStageClicked(object sender, RoutedEventArgs e)
    {
        if (SelectedStage is not { } cur) return;
        await _viewModel.CloseStageAsync(cur.Stage);
        BindState();
    }

    private async void OnReopenStageClicked(object sender, RoutedEventArgs e)
    {
        if (SelectedStage is not { } cur) return;
        await _viewModel.ReopenStageAsync(cur.Stage, "Reopened for follow-up update");
        BindState();
    }

    private async void OnExportFeishuClicked(object sender, RoutedEventArgs e)
    {
        if (SelectedStage is not { } cur) return;
        await _viewModel.ExportToFeishuDocAsync(cur.Stage);
        BindState();
    }

    private async void OnDraftReleaseNotesClicked(object sender, RoutedEventArgs e)
    {
        var stage = SelectedStage?.Stage ?? "Release";
        var ver = string.IsNullOrWhiteSpace(VersionLabelBox.Text) ? "v0.1.0" : VersionLabelBox.Text.Trim();
        await _viewModel.DraftReleaseNotesAsync(stage, ver);
        BindState();
    }

    private async void OnPublishReleaseNotesClicked(object sender, RoutedEventArgs e)
    {
        if (_viewModel.ReleaseNotesDraft is null) return;
        _viewModel.ReleaseNotesDraft = _viewModel.ReleaseNotesDraft with { MarkdownBody = ReleaseNotesEditorBox.Text };
        await _viewModel.PublishReleaseNotesAsync();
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
