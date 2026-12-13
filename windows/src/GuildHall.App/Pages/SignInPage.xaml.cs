// P01 Sign in page: Feishu PKCE S256 OAuth over local loopback redirect (Dev Plan §2.2, §8.4, WP-151).

using GuildHall.App.Services;
using GuildHall.Core.Core;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Windows.System;

namespace GuildHall.App.Pages;

/// <summary>P01 Sign in with Feishu view using PKCE S256 and <c>http://127.0.0.1:&lt;port&gt;/callback</c>.</summary>
public sealed partial class SignInPage : UserControl
{
    private readonly AppSession _session;
    private CancellationTokenSource? _signInCts;

    public SignInPage(AppSession session)
    {
        _session = session ?? throw new ArgumentNullException(nameof(session));
        InitializeComponent();

        if (!string.IsNullOrEmpty(_session.HubAddress))
        {
            HubAddressBox.Text = _session.HubAddress;
        }

        RefreshLocalization();
    }

    public void RefreshLocalization()
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        TitleText.Text = l10n.Format(locale, "page.p01.title");
        SubtitleText.Text = l10n.Format(locale, "win.signin.subtitle");
        HubAddressLabel.Text = l10n.Format(locale, "signin.hubAddress");
        HubAddressBox.PlaceholderText = l10n.Format(locale, "win.signin.hubPlaceholder");
        SignInButton.Content = l10n.Format(locale, "signin.button");
        CancelButton.Content = l10n.Format(locale, "win.signin.cancel");
    }

    private async void OnSignInClicked(object sender, RoutedEventArgs e)
    {
        var l10n = GuildL10n.Shared;
        var locale = _session.Locale;

        HideError();
        if (!HubHostValidator.TryValidateHubBaseUri(HubAddressBox.Text, out _, out _))
        {
            ShowError(l10n.Format(locale, "win.signin.invalidHub"));
            return;
        }

        _signInCts?.Cancel();
        _signInCts = new CancellationTokenSource(TimeSpan.FromMinutes(5));
        var ct = _signInCts.Token;

        SetBusy(true, l10n.Format(locale, "signin.connecting"));

        try
        {
            var (authorizeUri, pkce, listener, hubUri) = await _session.BeginFeishuLoopbackSignInAsync(HubAddressBox.Text, ct);
            using (listener)
            {
                SetBusy(true, l10n.Format(locale, "win.signin.loopbackWaiting"));
                await Launcher.LaunchUriAsync(authorizeUri);

                var callback = await listener.WaitForCallbackAsync(pkce.State, locale, ct);
                if (!callback.IsSuccess)
                {
                    ShowError(callback.ErrorDescription ?? callback.Error ?? l10n.Format(locale, "error.generic"));
                    return;
                }

                SetBusy(true, l10n.Format(locale, "signin.connecting"));
                await _session.CompleteFeishuSignInAsync(hubUri, callback.Code, pkce, listener.Port, ct);
            }
        }
        catch (OperationCanceledException)
        {
            // User cancelled sign-in.
        }
        catch (GuildRpcException ex)
        {
            ShowError(l10n.Format(locale, ex.LocalizationKey));
        }
        catch (Exception ex)
        {
            ShowError(ex.Message);
        }
        finally
        {
            SetBusy(false, string.Empty);
        }
    }

    private void OnCancelClicked(object sender, RoutedEventArgs e)
    {
        _signInCts?.Cancel();
    }

    private void SetBusy(bool busy, string statusText)
    {
        SignInButton.IsEnabled = !busy;
        HubAddressBox.IsEnabled = !busy;
        CancelButton.Visibility = busy ? Visibility.Visible : Visibility.Collapsed;
        ConnectingPanel.Visibility = busy ? Visibility.Visible : Visibility.Collapsed;
        ConnectingText.Text = statusText;
    }

    private void ShowError(string message)
    {
        ErrorText.Text = message;
        ErrorBanner.Visibility = Visibility.Visible;
    }

    private void HideError()
    {
        ErrorText.Text = string.Empty;
        ErrorBanner.Visibility = Visibility.Collapsed;
    }
}
