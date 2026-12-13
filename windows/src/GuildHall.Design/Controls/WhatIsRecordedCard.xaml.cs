// Reusable V6 "What is recorded / never recorded" Privacy Card (Dev Plan §7.16, §8.3, WP-151/WP-185).

using GuildHall.Core.L10n;
using GuildHall.Core.Stores;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;

namespace GuildHall.Design.Controls;

/// <summary>Shared WinUI 3 Privacy Card shown in P17 Settings and reused directly in P24 Ledger.</summary>
public sealed partial class WhatIsRecordedCard : UserControl
{
    public static readonly DependencyProperty SnapshotProperty = DependencyProperty.Register(
        nameof(Snapshot),
        typeof(WhatIsRecordedSnapshot),
        typeof(WhatIsRecordedCard),
        new PropertyMetadata(new WhatIsRecordedSnapshot(), OnInputChanged));

    public static readonly DependencyProperty LocaleProperty = DependencyProperty.Register(
        nameof(Locale),
        typeof(GuildLocale),
        typeof(WhatIsRecordedCard),
        new PropertyMetadata(GuildLocale.En, OnInputChanged));

    public static readonly DependencyProperty CompactProperty = DependencyProperty.Register(
        nameof(Compact),
        typeof(bool),
        typeof(WhatIsRecordedCard),
        new PropertyMetadata(false, OnInputChanged));

    public WhatIsRecordedCard()
    {
        InitializeComponent();
        Loaded += (_, _) => Render();
    }

    public WhatIsRecordedSnapshot Snapshot
    {
        get => (WhatIsRecordedSnapshot)GetValue(SnapshotProperty);
        set => SetValue(SnapshotProperty, value);
    }

    public GuildLocale Locale
    {
        get => (GuildLocale)GetValue(LocaleProperty);
        set => SetValue(LocaleProperty, value);
    }

    public bool Compact
    {
        get => (bool)GetValue(CompactProperty);
        set => SetValue(CompactProperty, value);
    }

    private static void OnInputChanged(DependencyObject d, DependencyPropertyChangedEventArgs e)
    {
        if (d is WhatIsRecordedCard card)
        {
            card.Render();
        }
    }

    private void Render()
    {
        var model = WhatIsRecordedModel.Create(Snapshot ?? new WhatIsRecordedSnapshot(), Locale);
        TitleText.Text = model.Title;
        ActiveTimeChip.Label = model.ActiveTimeBadge;
        ActiveTimeChip.Tone = model.ActiveTimeTone;
        CrashStateChip.Label = model.CrashStateBadge;
        CrashStateChip.Tone = model.CrashStateTone;

        if (!Compact && !string.IsNullOrEmpty(model.LiveNoticeSummary))
        {
            LiveNoticeSummaryText.Text = model.LiveNoticeSummary;
            LiveNoticeSummaryText.Visibility = Visibility.Visible;
        }
        else
        {
            LiveNoticeSummaryText.Visibility = Visibility.Collapsed;
        }

        RecordedHeadingText.Text = model.RecordedHeading;
        RecordedItemsList.ItemsSource = model.RecordedItems.Select(static s => $"• {s}").ToArray();

        NeverHeadingText.Text = model.NeverHeading;
        NeverItemsList.ItemsSource = model.NeverItems.Select(static s => $"• {s}").ToArray();

        if (!string.IsNullOrEmpty(model.AckedFootnote))
        {
            AckedFootnoteText.Text = model.AckedFootnote;
            AckedFootnoteText.Visibility = Visibility.Visible;
        }
        else
        {
            AckedFootnoteText.Visibility = Visibility.Collapsed;
        }
    }
}
