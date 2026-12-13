// Standard 4-state UI host (Content / Loading / Empty / Error + ReadOnly banner)
// matching Dev Plan §7.14, §8.3, WP-151.

using GuildHall.Core.L10n;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.ApplicationModel.DataTransfer;

namespace GuildHall.Design.Controls;

/// <summary>Display mode of <see cref="FourStateHost"/>.</summary>
public enum FourStateMode
{
    Content,
    Loading,
    Empty,
    Error,
}

/// <summary>Reusable 4-state surface wrapper with skeleton loading, empty state, error retry/copy, and read-only banner.</summary>
public sealed partial class FourStateHost : UserControl
{
    public static readonly DependencyProperty StateProperty = DependencyProperty.Register(
        nameof(State),
        typeof(FourStateMode),
        typeof(FourStateHost),
        new PropertyMetadata(FourStateMode.Content, OnStateChanged));

    public static readonly DependencyProperty BodyContentProperty = DependencyProperty.Register(
        nameof(BodyContent),
        typeof(object),
        typeof(FourStateHost),
        new PropertyMetadata(null, OnBodyChanged));

    public static readonly DependencyProperty LocaleProperty = DependencyProperty.Register(
        nameof(Locale),
        typeof(GuildLocale),
        typeof(FourStateHost),
        new PropertyMetadata(GuildLocale.En, OnStateChanged));

    public static readonly DependencyProperty EmptyTitleProperty = DependencyProperty.Register(
        nameof(EmptyTitle),
        typeof(string),
        typeof(FourStateHost),
        new PropertyMetadata(string.Empty, OnStateChanged));

    public static readonly DependencyProperty EmptyMessageProperty = DependencyProperty.Register(
        nameof(EmptyMessage),
        typeof(string),
        typeof(FourStateHost),
        new PropertyMetadata(string.Empty, OnStateChanged));

    public static readonly DependencyProperty ErrorMessageProperty = DependencyProperty.Register(
        nameof(ErrorMessage),
        typeof(string),
        typeof(FourStateHost),
        new PropertyMetadata(string.Empty, OnStateChanged));

    public static readonly DependencyProperty ReadOnlyReasonProperty = DependencyProperty.Register(
        nameof(ReadOnlyReason),
        typeof(string),
        typeof(FourStateHost),
        new PropertyMetadata(string.Empty, OnStateChanged));

    public FourStateHost()
    {
        InitializeComponent();
        Loaded += (_, _) => ApplyState();
    }

    public event EventHandler? RetryRequested;

    public FourStateMode State
    {
        get => (FourStateMode)GetValue(StateProperty);
        set => SetValue(StateProperty, value);
    }

    public object? BodyContent
    {
        get => GetValue(BodyContentProperty);
        set => SetValue(BodyContentProperty, value);
    }

    public GuildLocale Locale
    {
        get => (GuildLocale)GetValue(LocaleProperty);
        set => SetValue(LocaleProperty, value);
    }

    public string EmptyTitle
    {
        get => (string)GetValue(EmptyTitleProperty);
        set => SetValue(EmptyTitleProperty, value);
    }

    public string EmptyMessage
    {
        get => (string)GetValue(EmptyMessageProperty);
        set => SetValue(EmptyMessageProperty, value);
    }

    public string ErrorMessage
    {
        get => (string)GetValue(ErrorMessageProperty);
        set => SetValue(ErrorMessageProperty, value);
    }

    public string ReadOnlyReason
    {
        get => (string)GetValue(ReadOnlyReasonProperty);
        set => SetValue(ReadOnlyReasonProperty, value);
    }

    private static void OnStateChanged(DependencyObject d, DependencyPropertyChangedEventArgs e)
    {
        if (d is FourStateHost host)
        {
            host.ApplyState();
        }
    }

    private static void OnBodyChanged(DependencyObject d, DependencyPropertyChangedEventArgs e)
    {
        if (d is FourStateHost host)
        {
            host.BodyContentPresenter.Content = e.NewValue;
        }
    }

    private void ApplyState()
    {
        var l10n = GuildL10n.Shared;

        BodyContentPresenter.Visibility = State == FourStateMode.Content ? Visibility.Visible : Visibility.Collapsed;
        LoadingPanel.Visibility = State == FourStateMode.Loading ? Visibility.Visible : Visibility.Collapsed;
        EmptyPanel.Visibility = State == FourStateMode.Empty ? Visibility.Visible : Visibility.Collapsed;
        ErrorPanel.Visibility = State == FourStateMode.Error ? Visibility.Visible : Visibility.Collapsed;

        LoadingLabelText.Text = l10n.Format(Locale, "common.loading");
        EmptyTitleText.Text = string.IsNullOrEmpty(EmptyTitle) ? l10n.Format(Locale, "win.state.emptyTitle") : EmptyTitle;
        EmptyMessageText.Text = EmptyMessage ?? string.Empty;

        ErrorTitleText.Text = l10n.Format(Locale, "error.generic");
        ErrorDetailText.Text = ErrorMessage ?? string.Empty;
        RetryButton.Content = l10n.Format(Locale, "common.retry");
        CopyDetailsButton.Content = l10n.Format(Locale, "common.copyDetails");

        if (!string.IsNullOrWhiteSpace(ReadOnlyReason))
        {
            ReadOnlyBannerText.Text = l10n.Format(Locale, "win.state.readOnly", ("reason", ReadOnlyReason));
            ReadOnlyBanner.Visibility = Visibility.Visible;
        }
        else
        {
            ReadOnlyBanner.Visibility = Visibility.Collapsed;
        }
    }

    private void OnRetryClicked(object sender, RoutedEventArgs e)
        => RetryRequested?.Invoke(this, EventArgs.Empty);

    private void OnCopyDetailsClicked(object sender, RoutedEventArgs e)
    {
        var package = new DataPackage();
        package.SetText(ErrorMessage ?? string.Empty);
        Clipboard.SetContent(package);
    }
}
