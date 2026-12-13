// Bilingual localization engine for Windows (Dev Plan §2.8, §8.3, §14.3, R22, R37, WP-151).
// Wraps WP-012 generated L10n.g.cs + .resw XML resource files under L10n/Gen/Strings/{en,zh-Hans}/.
// Rules:
// - Chinese locale id is ALWAYS "zh-Hans" (never "zh-CN", R22).
// - Zero hardcoded exclusive-window times anywhere; always uses {start}, {end}, {countdown}.
// - 24-hour clock in zh-Hans; configurable 12/24-hour preference in en.

using System.Globalization;
using System.Xml.Linq;

namespace GuildHall.Core.L10n;

/// <summary>Parsed XML representation of a WinUI <c>.resw</c> string catalog.</summary>
public sealed class ReswCatalog
{
    private readonly Dictionary<string, string> _byResourceName;
    private readonly Dictionary<string, string> _byCatalogKey;

    public ReswCatalog(
        GuildLocale locale,
        Dictionary<string, string> byResourceName,
        Dictionary<string, string> byCatalogKey)
    {
        Locale = locale;
        _byResourceName = byResourceName;
        _byCatalogKey = byCatalogKey;
    }

    public GuildLocale Locale { get; }
    public int Count => _byResourceName.Count;

    public bool TryGetByKey(string key, out string value)
    {
        if (_byCatalogKey.TryGetValue(key, out value!))
        {
            return true;
        }

        var resourceName = key.Replace(".", "__", StringComparison.Ordinal);
        return _byResourceName.TryGetValue(resourceName, out value!);
    }

    public bool TryGetByResourceName(string resourceName, out string value)
        => _byResourceName.TryGetValue(resourceName, out value!);

    /// <summary>Loads a <c>Resources.resw</c> file from disk.</summary>
    public static ReswCatalog LoadFromFile(string path, GuildLocale locale)
    {
        ArgumentException.ThrowIfNullOrEmpty(path);
        using var stream = File.OpenRead(path);
        return LoadFromStream(stream, locale);
    }

    /// <summary>Loads a <c>Resources.resw</c> document from a stream.</summary>
    public static ReswCatalog LoadFromStream(Stream stream, GuildLocale locale)
    {
        ArgumentNullException.ThrowIfNull(stream);
        var doc = XDocument.Load(stream);
        var byResource = new Dictionary<string, string>(StringComparer.Ordinal);
        var byKey = new Dictionary<string, string>(StringComparer.Ordinal);

        var root = doc.Root;
        if (root is not null)
        {
            foreach (var data in root.Elements("data"))
            {
                var name = data.Attribute("name")?.Value;
                if (string.IsNullOrEmpty(name))
                {
                    continue;
                }

                var val = data.Element("value")?.Value ?? string.Empty;
                var comment = data.Element("comment")?.Value;
                byResource[name] = val;
                if (!string.IsNullOrWhiteSpace(comment))
                {
                    byKey[comment.Trim()] = val;
                }
            }
        }

        return new ReswCatalog(locale, byResource, byKey);
    }
}

/// <summary>
/// Runtime localization service combining WP-012 generated <see cref="L10n"/>,
/// optional loaded <c>.resw</c> catalogs, Windows shell bilingual strings, and dynamic
/// clock / date / countdown formatters.
/// </summary>
public sealed class GuildL10n
{
    public static readonly GuildL10n Shared = new();

    private readonly Dictionary<GuildLocale, ReswCatalog> _reswCatalogs = new();
    private readonly object _gate = new();

    // Windows-specific UI strings that supplement the shared WP-012 catalog (always paired en + zh-Hans).
    private static readonly IReadOnlyDictionary<string, (string En, string ZhHans)> WindowsStrings =
        new Dictionary<string, (string, string)>(StringComparer.Ordinal)
        {
            ["win.app.newWindow"] = ("New window", "新建窗口"),
            ["win.app.commandPalette"] = ("Command palette (Ctrl+K)", "命令面板（Ctrl+K）"),
            ["win.app.commandPalette.placeholder"] = ("Jump to a page, thread, project, or action…", "跳转到页面、线程、项目或操作…"),
            ["win.app.commandPalette.empty"] = ("No matching commands", "没有匹配的命令"),
            ["win.app.signOut"] = ("Sign out", "退出登录"),
            ["win.app.switchLanguage"] = ("中文", "English"),
            ["win.app.languageLabel"] = ("Language", "语言"),
            ["win.signin.subtitle"] = ("Connect to your team's Mac mini hub over Tailscale.", "通过 Tailscale 连接到团队的 Mac mini 中枢。"),
            ["win.signin.hubPlaceholder"] = ("https://guildhall.example.ts.net", "https://guildhall.example.ts.net"),
            ["win.signin.loopbackWaiting"] = ("Complete sign-in in your browser…", "请在浏览器中完成飞书登录…"),
            ["win.signin.invalidHub"] = ("Enter a valid HTTPS hub address (or localhost for testing).", "请输入有效的 HTTPS 中枢地址（或用于测试的本地地址）。"),
            ["win.signin.cancel"] = ("Cancel sign-in", "取消登录"),
            ["win.privacy.toggleToZh"] = ("显示中文", "显示中文"),
            ["win.privacy.toggleToEn"] = ("Show in English", "Show in English"),
            ["win.privacy.activeTimeOn"] = ("Active time: On", "活跃时间：已开启"),
            ["win.privacy.activeTimeOff"] = ("Active time: Off", "活跃时间：已关闭"),
            ["win.privacy.activeTimeOffLine"] = ("Active-time tracking is currently turned off by an admin.", "活跃时间统计当前已由管理员关闭。"),
            ["win.privacy.crashOn"] = ("Crash reports: On ({days}d)", "崩溃报告：开启（保留 {days} 天）"),
            ["win.privacy.crashOff"] = ("Crash reports: Off", "崩溃报告：已关闭"),
            ["win.privacy.crashAdminOff"] = ("Crash reports: Off (admin)", "崩溃报告：管理员已关闭"),
            ["win.setup.subtitle"] = ("Configure your Guild Hall hub step by step. You can quit and resume at any time.", "逐步完成百工坊中枢配置。可随时退出并在下次打开时继续。"),
            ["win.setup.resumedBanner"] = ("Resumed from saved progress at step {step}.", "已从上次保存的进度继续（第 {step} 步）。"),
            ["win.setup.coreSection"] = ("Core setup (Steps 1–5)", "基础配置（第 1–5 步）"),
            ["win.setup.v6Section"] = ("Team, storage & policies (Steps 6–13)", "团队、存储与策略（第 6–13 步）"),
            ["win.setup.slotReady"] = ("Registered V6 extension slot ({wp}) — configure now or set up later in Admin.", "已注册 V6 扩展槽位（{wp}）— 可立即配置或稍后在管理页完成。"),
            ["win.setup.testConnection"] = ("Test", "测试连接"),
            ["win.setup.completeStep"] = ("Complete step", "完成此步"),
            ["win.setup.orgName"] = ("Organization name", "组织名称"),
            ["win.setup.orgBilling"] = ("Billing contact", "计费联系人"),
            ["win.setup.orgCompany"] = ("Company organization", "企业组织"),
            ["win.setup.orgProjectName"] = ("Initial project name", "首个项目名称"),
            ["win.setup.orgProjectAdd"] = ("Add project", "添加项目"),
            ["win.setup.orgNameRequired"] = ("Enter an organization name before completing step 1.", "完成第 1 步前请先填写组织名称。"),
            ["win.setup.profileDetected"] = ("Detected hardware profile", "检测到的硬件配置档"),
            ["win.setup.profileOverride"] = ("Override profile (lower caps only)", "手动覆盖配置档（仅允许更低上限）"),
            ["win.setup.providerVendor"] = ("Vendor", "模型厂商"),
            ["win.setup.providerLabel"] = ("Account label", "账号名称"),
            ["win.setup.providerApiKey"] = ("API key (write-only, never saved locally)", "API 密钥（只写，不会保存在本地）"),
            ["win.setup.providerTermsConfirmed"] = ("Vendor terms checked for team use", "已确认厂商条款允许团队使用"),
            ["win.setup.providerAdd"] = ("Save provider account", "保存模型账号"),
            ["win.setup.providerRequired"] = ("Add at least one provider account and confirm vendor terms.", "请至少添加一个模型账号并确认厂商条款。"),
            ["win.setup.toolchainsNote"] = ("Verify pinned toolchains installed on the Mac mini hub.", "验证 Mac mini 中枢上已安装的锁定版本工具链。"),
            ["win.setup.toolchainsRun"] = ("Run toolchain checks", "运行工具链检查"),
            ["win.setup.cleanupNote"] = ("Review disk clean-up policy thresholds (deny list is hard-coded and cannot be removed).", "检查磁盘清理策略阈值（保护列表硬编码，不可移除）。"),
            ["win.setup.budgetsNote"] = ("Every budget defaults to Unlimited. Leave blank for no limit.", "所有预算默认不限。留空即不设上限。"),
            ["win.state.readOnly"] = ("Read-only · {reason}", "只读 · {reason}"),
            ["win.state.emptyTitle"] = ("Nothing here yet", "暂无内容"),
            ["win.shell.homeHint"] = ("Connected to {hub}. Use the sidebar or press Ctrl+K to jump anywhere.", "已连接到 {hub}。使用侧边栏或按 Ctrl+K 快速跳转。"),
            ["win.shell.openSetup"] = ("Open First-run setup (P28)", "打开首次设置（P28）"),
            ["win.shell.hubHealthy"] = ("Hub healthy", "中枢运行正常"),
            ["win.shell.profileChipHint"] = ("Hardware profile", "硬件配置档"),
        };

    /// <summary>
    /// Normalizes any incoming BCP-47 / legacy locale tag per R22:
    /// <c>zh-CN</c>, <c>zh_CN</c>, <c>zh-Hans-CN</c>, <c>zh</c> all map to <see cref="GuildLocale.ZhHans"/>.
    /// Never returns or emits <c>zh-CN</c>.
    /// </summary>
    public static GuildLocale NormalizeLocale(string? tag)
    {
        if (string.IsNullOrWhiteSpace(tag))
        {
            return GuildLocale.En;
        }

        var normalized = tag.Trim().Replace('_', '-').ToLowerInvariant();
        if (normalized == "zh" || normalized.StartsWith("zh-", StringComparison.Ordinal))
        {
            return GuildLocale.ZhHans;
        }

        return GuildLocale.En;
    }

    /// <summary>Returns canonical BCP-47 locale tag (<c>"en"</c> or <c>"zh-Hans"</c>; never <c>"zh-CN"</c>).</summary>
    public static string LocaleTag(GuildLocale locale) => L10n.LocaleTag(locale);

    /// <summary>Loads <c>Resources.resw</c> files from a directory containing <c>en/</c> and <c>zh-Hans/</c>.</summary>
    public int LoadReswDirectory(string stringsRootDirectory)
    {
        ArgumentException.ThrowIfNullOrEmpty(stringsRootDirectory);
        var loaded = 0;

        var enPath = Path.Combine(stringsRootDirectory, "en", "Resources.resw");
        if (File.Exists(enPath))
        {
            var cat = ReswCatalog.LoadFromFile(enPath, GuildLocale.En);
            lock (_gate)
            {
                _reswCatalogs[GuildLocale.En] = cat;
            }

            loaded++;
        }

        var zhPath = Path.Combine(stringsRootDirectory, "zh-Hans", "Resources.resw");
        if (File.Exists(zhPath))
        {
            var cat = ReswCatalog.LoadFromFile(zhPath, GuildLocale.ZhHans);
            lock (_gate)
            {
                _reswCatalogs[GuildLocale.ZhHans] = cat;
            }

            loaded++;
        }

        return loaded;
    }

    /// <summary>Registers a pre-loaded <see cref="ReswCatalog"/> (useful in unit tests and packaged WinUI apps).</summary>
    public void RegisterReswCatalog(ReswCatalog catalog)
    {
        ArgumentNullException.ThrowIfNull(catalog);
        lock (_gate)
        {
            _reswCatalogs[catalog.Locale] = catalog;
        }
    }

    /// <summary>Looks up a raw template from a loaded <c>.resw</c> catalog if registered.</summary>
    public bool TryGetReswTemplate(GuildLocale locale, string key, out string template)
    {
        lock (_gate)
        {
            if (_reswCatalogs.TryGetValue(locale, out var catalog) && catalog.TryGetByKey(key, out template))
            {
                return true;
            }
        }

        template = string.Empty;
        return false;
    }

    /// <summary>
    /// Formats a localized string by stable catalog key with named ICU placeholder arguments.
    /// Delegates first to WP-012 generated <see cref="L10n.Format"/>, then checks Windows-specific
    /// bilingual keys, then any loaded <c>.resw</c> catalog.
    /// </summary>
    public string Format(
        GuildLocale locale,
        string key,
        IReadOnlyDictionary<string, object?>? args = null)
    {
        if (string.IsNullOrEmpty(key))
        {
            return string.Empty;
        }

        if (L10n.ResourceNames.ContainsKey(key))
        {
            return L10n.Format(locale, key, args);
        }

        if (WindowsStrings.TryGetValue(key, out var pair))
        {
            var template = locale == GuildLocale.ZhHans ? pair.ZhHans : pair.En;
            return Interpolate(template, args);
        }

        if (TryGetReswTemplate(locale, key, out var reswTemplate))
        {
            return Interpolate(reswTemplate, args);
        }

        return key;
    }

    /// <summary>Convenience overload accepting tuple argument pairs.</summary>
    public string Format(GuildLocale locale, string key, params (string Name, object? Value)[] args)
    {
        if (args.Length == 0)
        {
            return Format(locale, key, (IReadOnlyDictionary<string, object?>?)null);
        }

        var map = new Dictionary<string, object?>(args.Length, StringComparer.Ordinal);
        foreach (var (name, value) in args)
        {
            map[name] = value;
        }

        return Format(locale, key, map);
    }

    /// <summary>Interpolates simple <c>{name}</c> placeholders deterministically.</summary>
    public static string Interpolate(string template, IReadOnlyDictionary<string, object?>? args)
    {
        if (string.IsNullOrEmpty(template) || args is null || args.Count == 0)
        {
            return template;
        }

        var result = template;
        foreach (var (name, value) in args)
        {
            var token = "{" + name + "}";
            var replacement = value is null
                ? string.Empty
                : Convert.ToString(value, CultureInfo.InvariantCulture) ?? string.Empty;
            result = result.Replace(token, replacement, StringComparison.Ordinal);
        }

        return result;
    }

    /// <summary>
    /// Formats a UTC millisecond timestamp as a clock time in the hub time zone.
    /// Chinese (<c>zh-Hans</c>) always uses 24-hour time (Dev Plan §7.13); English follows <paramref name="clock24H"/>.
    /// </summary>
    public static string FormatClockTime(
        long unixMs,
        GuildLocale locale,
        bool clock24H = true,
        TimeZoneInfo? hubTimeZone = null)
    {
        var utc = DateTimeOffset.FromUnixTimeMilliseconds(unixMs);
        var tz = hubTimeZone ?? TimeZoneInfo.Local;
        var local = TimeZoneInfo.ConvertTime(utc, tz);

        if (locale == GuildLocale.ZhHans || clock24H)
        {
            return local.ToString("HH:mm", CultureInfo.InvariantCulture);
        }

        return local.ToString("h:mm tt", CultureInfo.InvariantCulture);
    }

    /// <summary>Formats a UTC millisecond timestamp as a localized short date.</summary>
    public static string FormatShortDate(
        long unixMs,
        GuildLocale locale,
        TimeZoneInfo? hubTimeZone = null)
    {
        var utc = DateTimeOffset.FromUnixTimeMilliseconds(unixMs);
        var tz = hubTimeZone ?? TimeZoneInfo.Local;
        var local = TimeZoneInfo.ConvertTime(utc, tz);

        return locale == GuildLocale.ZhHans
            ? local.ToString("yyyy-MM-dd", CultureInfo.InvariantCulture)
            : local.ToString("MMM d, yyyy", CultureInfo.InvariantCulture);
    }

    /// <summary>
    /// Formats a dynamic remaining duration using catalog keys <c>window.countdown.hours</c>
    /// and <c>window.countdown.minutes</c>. Never hardcodes window clock times.
    /// </summary>
    public string FormatCountdown(long remainingSeconds, GuildLocale locale)
    {
        var clamped = Math.Max(0L, remainingSeconds);
        var totalMinutes = (clamped + 59L) / 60L;
        if (totalMinutes <= 0)
        {
            totalMinutes = 1;
        }

        var hours = totalMinutes / 60L;
        var minutes = totalMinutes % 60L;

        if (hours > 0)
        {
            return Format(locale, "window.countdown.hours", ("h", hours), ("m", minutes));
        }

        return Format(locale, "window.countdown.minutes", ("m", totalMinutes));
    }

    /// <summary>Formats a hardware profile display name neutrally (e.g. "8 GB baseline" / "8 GB 基准").</summary>
    public string FormatProfileChip(string? displayKey, string? profileName, GuildLocale locale)
    {
        if (!string.IsNullOrWhiteSpace(displayKey) && L10n.ResourceNames.ContainsKey(displayKey))
        {
            return Format(locale, displayKey);
        }

        var key = (profileName ?? string.Empty).ToLowerInvariant() switch
        {
            "lean" or "profile_name_lean" => "hub.profile.chip.lean",
            "standard" or "profile_name_standard" => "hub.profile.chip.standard",
            "plus" or "profile_name_plus" => "hub.profile.chip.plus",
            _ => "hub.profile.chip.lean",
        };
        return Format(locale, key);
    }
}
