// Reusable CheckListView for P28 Setup and Admin Test buttons (Dev Plan §7.18, §8.3, WP-151).

using GuildHall.Core.Stores;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.Design.Controls;

/// <summary>Displays ordered check results (pass/fail/warn/running/skipped) from a hub Test RPC.</summary>
public sealed partial class CheckListView : UserControl
{
    public CheckListView()
    {
        InitializeComponent();
    }

    public void SetTestResult(SetupTestSummary? result)
    {
        if (result is null)
        {
            Visibility = Visibility.Collapsed;
            SummaryText.Text = string.Empty;
            ChecksItemsControl.ItemsSource = null;
            return;
        }

        Visibility = Visibility.Visible;
        SummaryText.Text = result.Summary;
        ChecksItemsControl.ItemsSource = result.Checks;
    }
}
