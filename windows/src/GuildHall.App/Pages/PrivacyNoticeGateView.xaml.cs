// Full-screen V6 Privacy Notice Gate code-behind (Dev Plan §7.16, R38, WP-151).

using GuildHall.App.Services;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.App.Pages;

/// <summary>Full-screen blocking Privacy Notice Gate shown before Home until <c>AckPrivacyNotice</c> succeeds.</summary>
public sealed partial class PrivacyNoticeGateView : UserControl
{
    private readonly AppSession _session;
    private readonly PrivacyGateStore _store;

    public PrivacyNoticeGateView(AppSession session, PrivacyGateStore store)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        _store = store ?? throw new ArgumentNullException(nameof(store));

        InitializeComponent();

        _store.PropertyChanged += OnStorePropertyChanged;
        Unloaded += (_, _) => _store.PropertyChanged -= OnStorePropertyChanged;

        Refresh();
    }

    public void Refresh()
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;
        var bodyLocale = _store.EffectiveBodyLocale(locale);

        TitleText.Text = l10n.Format(bodyLocale, "privacy.notice.title");
        AlternateLanguageButton.Content = _store.AlternateLanguageButtonLabel(locale, l10n);

        if (_store.Notice is { } notice)
        {
            var dateStr = notice.PublishedAt > 0
                ? GuildL10n.FormatShortDate(notice.PublishedAt, bodyLocale)
                : "—";
            VersionDateText.Text = l10n.Format(bodyLocale, "privacy.notice.version", ("n", notice.Version), ("date", dateStr));
        }
        else
        {
            VersionDateText.Text = string.Empty;
        }

        LoadingText.Text = l10n.Format(locale, "privacy.notice.loading");
        LoadErrorText.Text = l10n.Format(locale, "privacy.notice.loadError");
        RetryLoadButton.Content = l10n.Format(locale, "common.retry");

        var showLoading = _store.IsLoading && _store.Notice is null;
        var showLoadError = !showLoading && !string.IsNullOrEmpty(_store.LoadError) && _store.Notice is null;

        LoadingPanel.Visibility = showLoading ? Visibility.Visible : Visibility.Collapsed;
        LoadErrorPanel.Visibility = showLoadError ? Visibility.Visible : Visibility.Collapsed;
        NoticeBodyScroll.Visibility = (!showLoading && !showLoadError) ? Visibility.Visible : Visibility.Collapsed;
        AcknowledgeButton.Visibility = (!showLoading && !showLoadError) ? Visibility.Visible : Visibility.Collapsed;

        NoticeBodyText.Text = _store.GetNoticeBody(locale);
        NoticeBodyText.Visibility = string.IsNullOrEmpty(NoticeBodyText.Text) ? Visibility.Collapsed : Visibility.Visible;

        RecordedHeadingText.Text = l10n.Format(bodyLocale, "privacy.notice.recorded");
        RecordedActiveTimeText.Text = "• " + l10n.Format(bodyLocale, "privacy.notice.item.activeTime");
        RecordedPromptsText.Text = "• " + l10n.Format(bodyLocale, "privacy.notice.item.prompts", ("days", _store.PromptRetentionDays));
        RecordedCrashText.Text = "• " + l10n.Format(bodyLocale, "privacy.notice.item.crash");

        NeverHeadingText.Text = l10n.Format(bodyLocale, "privacy.notice.never");
        NeverListText.Text = l10n.Format(bodyLocale, "privacy.notice.never.list");

        ContactAdminText.Text = _store.FormatContactLine(bodyLocale, l10n);

        if (!string.IsNullOrEmpty(_store.AckError))
        {
            AckErrorText.Text = l10n.Format(locale, "privacy.notice.notSaved");
            AckErrorBanner.Visibility = Visibility.Visible;
        }
        else
        {
            AckErrorBanner.Visibility = Visibility.Collapsed;
        }

        AcknowledgeButton.IsEnabled = !_store.IsSubmitting;
        AcknowledgeButton.Content = _store.IsSubmitting
            ? l10n.Format(locale, "common.loading")
            : l10n.Format(locale, "privacy.notice.ack");
    }

    private void OnStorePropertyChanged(object? sender, System.ComponentModel.PropertyChangedEventArgs e)
        => DispatcherQueue.TryEnqueue(Refresh);

    private void OnToggleLanguageClicked(object sender, RoutedEventArgs e)
    {
        _store.ToggleAlternateLanguage();
        Refresh();
    }

    private async void OnRetryLoadClicked(object sender, RoutedEventArgs e)
        => await _store.LoadCurrentNoticeAsync();

    private async void OnAcknowledgeClicked(object sender, RoutedEventArgs e)
        => await _store.AcknowledgeAsync();
}
