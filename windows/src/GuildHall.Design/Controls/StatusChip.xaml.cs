// Semantic icon+text StatusChip (never color alone; neutral tone used for "8 GB baseline" / "8 GB 基准").
// Spec: Dev Plan §7.13, §8.3; Master Plan V6-13; WP-151.

using GuildHall.Core.Stores;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Markup;
using Microsoft.UI.Xaml.Media;

namespace GuildHall.Design.Controls;

/// <summary>Compact semantic status / profile chip referencing only generated <c>Tokens.xaml</c> brushes.</summary>
public sealed partial class StatusChip : UserControl
{
    public static readonly DependencyProperty LabelProperty = DependencyProperty.Register(
        nameof(Label),
        typeof(string),
        typeof(StatusChip),
        new PropertyMetadata(string.Empty, OnVisualPropertyChanged));

    public static readonly DependencyProperty ToneProperty = DependencyProperty.Register(
        nameof(Tone),
        typeof(StatusChipTone),
        typeof(StatusChip),
        new PropertyMetadata(StatusChipTone.Neutral, OnVisualPropertyChanged));

    public static readonly DependencyProperty IconKeyProperty = DependencyProperty.Register(
        nameof(IconKey),
        typeof(string),
        typeof(StatusChip),
        new PropertyMetadata(string.Empty, OnVisualPropertyChanged));

    public StatusChip()
    {
        InitializeComponent();
        Loaded += (_, _) => ApplyVisualState();
    }

    public string Label
    {
        get => (string)GetValue(LabelProperty);
        set => SetValue(LabelProperty, value);
    }

    public StatusChipTone Tone
    {
        get => (StatusChipTone)GetValue(ToneProperty);
        set => SetValue(ToneProperty, value);
    }

    public string IconKey
    {
        get => (string)GetValue(IconKeyProperty);
        set => SetValue(IconKeyProperty, value);
    }

    private static void OnVisualPropertyChanged(DependencyObject d, DependencyPropertyChangedEventArgs e)
    {
        if (d is StatusChip chip)
        {
            chip.ApplyVisualState();
        }
    }

    private void ApplyVisualState()
    {
        ChipTextBlock.Text = Label ?? string.Empty;

        var (bgKey, borderKey, fgKey) = Tone switch
        {
            StatusChipTone.Info => ("GhStatusInfoTintBrush", "GhStatusInfoBorderBrush", "GhStatusInfoBrush"),
            StatusChipTone.Success => ("GhStatusSuccessTintBrush", "GhStatusSuccessBorderBrush", "GhStatusSuccessBrush"),
            StatusChipTone.Warning => ("GhStatusWarningTintBrush", "GhStatusWarningBorderBrush", "GhStatusWarningBrush"),
            StatusChipTone.Critical => ("GhStatusCriticalTintBrush", "GhStatusCriticalBorderBrush", "GhStatusCriticalBrush"),
            StatusChipTone.Brand => ("GhBrandPrimaryTintBrush", "GhBrandPrimaryBorderBrush", "GhBrandPrimaryBrush"),
            _ => ("GhChipNeutralBgBrush", "GhChipNeutralBorderBrush", "GhChipNeutralTextBrush"),
        };

        if (GuildThemeDictionary.ResolveBrush(bgKey) is Brush bg)
        {
            ChipBorder.Background = bg;
        }

        if (GuildThemeDictionary.ResolveBrush(borderKey) is Brush border)
        {
            ChipBorder.BorderBrush = border;
        }

        if (GuildThemeDictionary.ResolveBrush(fgKey) is Brush fg)
        {
            ChipTextBlock.Foreground = fg;
            ChipIcon.Foreground = fg;
        }

        if (!string.IsNullOrEmpty(IconKey) && GuildThemeDictionary.ResolveIconPath(IconKey) is string pathData)
        {
            ChipIcon.Data = (Geometry)XamlBindingHelper.ConvertValue(typeof(Geometry), pathData);
            ChipIcon.Visibility = Visibility.Visible;
        }
        else
        {
            ChipIcon.Visibility = Visibility.Collapsed;
        }
    }
}
