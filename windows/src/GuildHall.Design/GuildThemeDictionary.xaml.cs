// Code-behind for GuildThemeDictionary wrapping WP-011 generated Tokens.xaml & Icons.xaml.

using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Media;

namespace GuildHall.Design;

/// <summary>Merged WinUI 3 resource dictionary exposing all Guild Hall semantic tokens and icons.</summary>
public sealed partial class GuildThemeDictionary : ResourceDictionary
{
    public GuildThemeDictionary()
    {
        InitializeComponent();
    }

    /// <summary>Resolves a theme brush safely from Application resources.</summary>
    public static Brush? ResolveBrush(string resourceKey)
    {
        if (Application.Current?.Resources.TryGetValue(resourceKey, out var value) == true && value is Brush brush)
        {
            return brush;
        }

        return null;
    }

    /// <summary>Resolves an SVG path data string from generated <c>Icons.xaml</c>.</summary>
    public static string? ResolveIconPath(string iconKey)
    {
        if (Application.Current?.Resources.TryGetValue(iconKey, out var value) == true && value is string path)
        {
            return path;
        }

        return null;
    }
}
