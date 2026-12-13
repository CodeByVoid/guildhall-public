// P20 Admin · Audit log WinUI 3 code-behind (WP-156).

using GuildHall.App.Services;
using GuildHall.Core.Stores;
using GuildHall.Core.ViewModels.Admin;
using GuildHall.Design.Controls;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.ApplicationModel.DataTransfer;

namespace GuildHall.App.Pages.Admin;

/// <summary>P20 Admin · Audit log viewer (immutable, read-only, hash-chain verified).</summary>
public sealed partial class AuditLogPage : UserControl
{
    private readonly AppSession _session;
    private readonly AuditViewModel _viewModel;

    public AuditLogPage(AppSession session, AuditViewModel? viewModel = null)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        var roles = session.IsAdmin ? MemberRoleSet.SuperAdminPreset() : MemberRoleSet.MemberOnlyPreset();
        IAuditServiceClient svc = session.RpcClient is not null
            ? new RpcAuditServiceClient(session.RpcClient)
            : new FakeAuditServiceClient();
        _viewModel = viewModel ?? new AuditViewModel(svc, roles);

        InitializeComponent();
        Loaded += OnLoaded;
        RefreshLocalization();
    }

    private async void OnLoaded(object sender, RoutedEventArgs e) => await RunQueryAsync();

    public void RefreshLocalization()
    {
        var locale = _session.Locale;
        PageTitleText.Text = AdminL10n.Get(locale, "win.p20.title");
        ImmutableNoteText.Text = AdminL10n.Get(locale, "win.p20.immutableNote");
        ExportCsvButton.Content = AdminL10n.Get(locale, "win.admin.exportCsv");
        ExportJsonButton.Content = AdminL10n.Get(locale, "win.admin.exportJson");
        QueryButton.Content = AdminL10n.Get(locale, "win.admin.refresh");
        IncludeSecurityCheckBox.Visibility = _viewModel.IsSuperAdmin ? Visibility.Visible : Visibility.Collapsed;
        StateHost.Locale = locale;
        BindState();
    }

    private async Task RunQueryAsync()
    {
        _viewModel.ActorFilter = ActorFilterBox.Text;
        _viewModel.ActionFilter = ActionFilterBox.Text;
        _viewModel.TargetFilter = TargetFilterBox.Text;
        _viewModel.IncludeSecurityEvents = IncludeSecurityCheckBox.IsChecked == true;
        StateHost.State = FourStateMode.Loading;
        await _viewModel.QueryAsync();
        BindState();
    }

    private void BindState()
    {
        var locale = _session.Locale;
        ChainVerifyChip.Label = _viewModel.ChainStatusText(locale);
        ChainVerifyChip.Tone = _viewModel.ChainVerified ? StatusChipTone.Success : StatusChipTone.Critical;

        if (!string.IsNullOrEmpty(_viewModel.ErrorMessage))
        {
            StateHost.ErrorMessage = _viewModel.ErrorMessage;
            StateHost.State = FourStateMode.Error;
            return;
        }

        AuditListView.ItemsSource = _viewModel.Records.ToArray();
        StateHost.State = _viewModel.Records.Count == 0 ? FourStateMode.Empty : FourStateMode.Content;
    }

    private async void OnQueryClicked(object sender, RoutedEventArgs e) => await RunQueryAsync();
    private async void OnRetryRequested(object? sender, EventArgs e) => await RunQueryAsync();

    private void OnRecordSelected(object sender, SelectionChangedEventArgs e)
    {
        if (AuditListView.SelectedItem is AuditRecordItem rec)
        {
            _viewModel.SelectedRecord = rec;
            DetailTitleText.Text = $"#{rec.Seq} · {rec.Action}";
            DetailHashText.Text = $"SHA-256: {rec.HashHex}";
            DetailJsonText.Text = rec.DetailsJson;
        }
    }

    private void OnExportCsvClicked(object sender, RoutedEventArgs e)
    {
        var csv = _viewModel.ExportCsvSnapshot();
        var pkg = new DataPackage();
        pkg.SetText(csv);
        Clipboard.SetContent(pkg);
        ExportFeedbackText.Text = $"CSV copied ({_viewModel.Records.Count} rows, chain verified={_viewModel.ChainVerified}).";
    }

    private async void OnExportJsonClicked(object sender, RoutedEventArgs e)
    {
        var json = _viewModel.ExportJsonSnapshot();
        var pkg = new DataPackage();
        pkg.SetText(json);
        Clipboard.SetContent(pkg);
        var hubExport = await _viewModel.ExportFromHubAsync();
        ExportFeedbackText.Text = hubExport is not null
            ? $"JSON copied & exported ({hubExport.FileName}, SHA-256 {hubExport.Sha256[..Math.Min(12, hubExport.Sha256.Length)]})."
            : "JSON copied to clipboard.";
    }
}
