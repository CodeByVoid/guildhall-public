// Pure net8.0 WP-157 Windows MSIX packaging & .appinstaller model/validator.
// Mirrors backend/internal/signer/windows.go (WP-193, Dev Plan §8.9, §21.7.6, §21.7.8, R45):
// - Identity: <Team>.GuildHall
// - 4-part MSIX version: MAJOR.MINOR.PATCH.<build % 65536>
// - Publisher matching WindowsSigner provider:
//   * none -> appends Windows 11 unsigned OID.2.25.311729368913984317654407730594956997722=1
//   * self_signed_test -> test certificate subject ("Test-signed, internal only")
//   * local_pfx -> CA-issued certificate subject (no warning label)
//   * external -> refused with provider_not_implemented (extension point only in v6)
// - .appinstaller XML generation & schema validation pointing at /updates/win/GuildHall.appinstaller
// - ZERO hardcoded certificates, PFX bytes, or passwords.

using System.Globalization;
using System.Security;
using System.Xml.Linq;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;

namespace GuildHall.Core.ViewModels.Admin;

/// <summary>Result of validating/planning a Windows MSIX release package (WP-157).</summary>
public sealed record WindowsPackagingPlan(
    string IdentityName,
    string Publisher,
    string MsixVersion,
    IReadOnlyList<string> Architectures,
    WindowsSigningProviderKind Provider,
    string DownloadLabelEn,
    string DownloadLabelZh,
    string? SmartScreenNoticeEn,
    string? SmartScreenNoticeZh,
    bool RequiresAllowUnsignedFlag,
    bool SupportsAutoAppInstallerUpdate,
    string AppInstallerUrl,
    string MainBundleUrl);

/// <summary>WP-157 MSIX identity, version, provider gating, and AppInstaller XML generator/validator.</summary>
public static class WindowsPackagingModel
{
    public const string UnsignedPublisherOid = "OID.2.25.311729368913984317654407730594956997722=1";
    public const string DefaultUnsignedSubject = "CN=GuildHall Unsigned";
    public const string DefaultTestCertSubject = "CN=Guild Hall Test, O=Guild Hall";
    public const string AppInstallerNamespace = "http://schemas.microsoft.com/appx/appinstaller/2018";
    public const string AppInstallerRelativePath = "/updates/win/GuildHall.appinstaller";

    public static readonly IReadOnlyList<string> SupportedArchitectures = new[] { "x64", "ARM64" };

    /// <summary>Parses a canonical WindowsSigner provider string; refuses unknown values without silent fallback.</summary>
    public static WindowsSigningProviderKind ParseProvider(string? raw)
    {
        var norm = (raw ?? string.Empty).Trim().ToLowerInvariant();
        return norm switch
        {
            "none" => WindowsSigningProviderKind.None,
            "self_signed_test" => WindowsSigningProviderKind.SelfSignedTest,
            "local_pfx" => WindowsSigningProviderKind.LocalPfx,
            "external" => WindowsSigningProviderKind.External,
            _ => throw new ArgumentException($"Unknown Windows signing provider: '{raw}'.", nameof(raw)),
        };
    }

    /// <summary>Formats canonical MSIX identity <c>&lt;Team&gt;.GuildHall</c>.</summary>
    public static string FormatIdentityName(string teamSlug)
    {
        var clean = new string((teamSlug ?? string.Empty).Trim().Where(static c => char.IsLetterOrDigit(c) || c == '-' || c == '.').ToArray());
        if (string.IsNullOrWhiteSpace(clean))
        {
            throw new ArgumentException("Team identifier is required for MSIX identity <Team>.GuildHall.", nameof(teamSlug));
        }

        return $"{clean}.GuildHall";
    }

    /// <summary>Formats 4-part MSIX version <c>MAJOR.MINOR.PATCH.&lt;build % 65536&gt;</c> (Dev Plan §21.7.6).</summary>
    public static string FormatMsixVersion(string marketingVersion, long buildNumber)
    {
        if (buildNumber < 0)
        {
            throw new ArgumentOutOfRangeException(nameof(buildNumber), "Build number must be non-negative.");
        }

        var raw = (marketingVersion ?? "0.1.0").Trim().TrimStart('v', 'V');
        var suffixIdx = raw.IndexOfAny(new[] { '-', '+' });
        if (suffixIdx >= 0) raw = raw[..suffixIdx];

        var parts = raw.Split('.');
        if (parts.Length < 2 || parts.Length > 4)
        {
            throw new ArgumentException($"Invalid marketing version '{marketingVersion}'.", nameof(marketingVersion));
        }

        var nums = new int[3];
        for (var i = 0; i < 3; i++)
        {
            if (i >= parts.Length)
            {
                nums[i] = 0;
                continue;
            }

            if (!int.TryParse(parts[i], NumberStyles.None, CultureInfo.InvariantCulture, out var parsed) || parsed < 0 || parsed > 65535)
            {
                throw new ArgumentException($"Invalid MSIX version component '{parts[i]}'.", nameof(marketingVersion));
            }

            nums[i] = parsed;
        }

        var rev = buildNumber % 65536L;
        return string.Create(CultureInfo.InvariantCulture, $"{nums[0]}.{nums[1]}.{nums[2]}.{rev}");
    }

    /// <summary>Resolves MSIX Publisher for the selected WindowsSigner provider.</summary>
    public static string ResolvePublisher(WindowsSigningProviderKind provider, string? certificateSubject)
    {
        var subj = (certificateSubject ?? string.Empty).Trim();
        switch (provider)
        {
            case WindowsSigningProviderKind.None:
                if (string.IsNullOrEmpty(subj)) subj = DefaultUnsignedSubject;
                return subj.Contains(UnsignedPublisherOid, StringComparison.Ordinal)
                    ? subj
                    : $"{subj}, {UnsignedPublisherOid}";

            case WindowsSigningProviderKind.SelfSignedTest:
                return string.IsNullOrEmpty(subj) ? DefaultTestCertSubject : subj;

            case WindowsSigningProviderKind.LocalPfx:
                if (string.IsNullOrEmpty(subj))
                {
                    throw new InvalidOperationException("local_pfx requires the certificate Subject from devinfo.");
                }

                return subj;

            case WindowsSigningProviderKind.External:
                throw new NotSupportedException("provider_not_implemented: External signing services are not available in v6.");

            default:
                throw new ArgumentOutOfRangeException(nameof(provider), provider, "Unsupported Windows signing provider.");
        }
    }

    /// <summary>Builds a complete WP-157 packaging plan, enforcing provider gating.</summary>
    public static WindowsPackagingPlan CreatePlan(
        string teamSlug,
        string marketingVersion,
        long buildNumber,
        WindowsSigningProviderKind provider,
        string hubBaseUrl,
        string? certificateSubject = null)
    {
        if (provider == WindowsSigningProviderKind.External)
        {
            throw new NotSupportedException("provider_not_implemented: External signing services are not available in v6.");
        }

        if (!Uri.TryCreate(hubBaseUrl, UriKind.Absolute, out var hubUri) ||
            (!hubUri.Scheme.Equals("https", StringComparison.OrdinalIgnoreCase) && !hubUri.IsLoopback))
        {
            throw new ArgumentException("Hub base URL must be HTTPS (or localhost for testing).", nameof(hubBaseUrl));
        }

        var baseClean = hubBaseUrl.TrimEnd('/');
        var identity = FormatIdentityName(teamSlug);
        var publisher = ResolvePublisher(provider, certificateSubject);
        var msixVersion = FormatMsixVersion(marketingVersion, buildNumber);

        var (labelEn, labelZh, smartEn, smartZh, allowUnsigned, autoUpdate) = provider switch
        {
            WindowsSigningProviderKind.None => (
                AdminL10n.Get(GuildLocale.En, "win.p19.signing.win.none"),
                AdminL10n.Get(GuildLocale.ZhHans, "win.p19.signing.win.none"),
                AdminL10n.Get(GuildLocale.En, "win.p19.signing.win.smartScreen"),
                AdminL10n.Get(GuildLocale.ZhHans, "win.p19.signing.win.smartScreen"),
                true,
                false),
            WindowsSigningProviderKind.SelfSignedTest => (
                AdminL10n.Get(GuildLocale.En, "win.p19.signing.win.selfSigned"),
                AdminL10n.Get(GuildLocale.ZhHans, "win.p19.signing.win.selfSigned"),
                AdminL10n.Get(GuildLocale.En, "win.p19.signing.win.smartScreen"),
                AdminL10n.Get(GuildLocale.ZhHans, "win.p19.signing.win.smartScreen"),
                false,
                true),
            WindowsSigningProviderKind.LocalPfx => (
                string.Empty, // WP-157: production local_pfx shows no warning label!
                string.Empty,
                (string?)null,
                (string?)null,
                false,
                true),
            _ => throw new NotSupportedException("provider_not_implemented"),
        };

        return new WindowsPackagingPlan(
            IdentityName: identity,
            Publisher: publisher,
            MsixVersion: msixVersion,
            Architectures: SupportedArchitectures,
            Provider: provider,
            DownloadLabelEn: labelEn,
            DownloadLabelZh: labelZh,
            SmartScreenNoticeEn: smartEn,
            SmartScreenNoticeZh: smartZh,
            RequiresAllowUnsignedFlag: allowUnsigned,
            SupportsAutoAppInstallerUpdate: autoUpdate,
            AppInstallerUrl: $"{baseClean}{AppInstallerRelativePath}",
            MainBundleUrl: $"{baseClean}/updates/win/GuildHall_{msixVersion}.msixbundle");
    }

    /// <summary>Renders a valid <c>GuildHall.appinstaller</c> XML document from a template or plan.</summary>
    public static string RenderAppInstallerXml(WindowsPackagingPlan plan, string? templateContent = null)
    {
        ArgumentNullException.ThrowIfNull(plan);
        string xml;
        if (!string.IsNullOrWhiteSpace(templateContent))
        {
            xml = templateContent
                .Replace("{{APPINSTALLER_URI}}", SecurityElement.Escape(plan.AppInstallerUrl), StringComparison.Ordinal)
                .Replace("{{VERSION}}", SecurityElement.Escape(plan.MsixVersion), StringComparison.Ordinal)
                .Replace("{{IDENTITY_NAME}}", SecurityElement.Escape(plan.IdentityName), StringComparison.Ordinal)
                .Replace("{{PUBLISHER}}", SecurityElement.Escape(plan.Publisher), StringComparison.Ordinal)
                .Replace("{{MAIN_BUNDLE_URI}}", SecurityElement.Escape(plan.MainBundleUrl), StringComparison.Ordinal)
                .Replace("{{SIGNING_PROVIDER}}", SecurityElement.Escape(plan.Provider.ToString()), StringComparison.Ordinal);
        }
        else
        {
            XNamespace ns = AppInstallerNamespace;
            var doc = new XDocument(
                new XDeclaration("1.0", "utf-8", null),
                new XElement(
                    ns + "AppInstaller",
                    new XAttribute("Uri", plan.AppInstallerUrl),
                    new XAttribute("Version", plan.MsixVersion),
                    new XElement(
                        ns + "MainBundle",
                        new XAttribute("Name", plan.IdentityName),
                        new XAttribute("Publisher", plan.Publisher),
                        new XAttribute("Version", plan.MsixVersion),
                        new XAttribute("Uri", plan.MainBundleUrl)),
                    new XElement(
                        ns + "UpdateSettings",
                        new XElement(
                            ns + "OnLaunch",
                            new XAttribute("HoursBetweenUpdateChecks", "0"),
                            new XAttribute("ShowPrompt", "true"),
                            new XAttribute("UpdateBlocksActivation", "false")),
                        new XElement(ns + "AutomaticBackgroundTask"),
                        new XElement(ns + "ForceUpdateFromAnyVersion", "true"))));
            xml = doc.ToString();
        }

        ValidateAppInstallerXml(xml);
        return xml;
    }

    /// <summary>Validates that an <c>.appinstaller</c> XML document is well-formed and conforms to WP-157.</summary>
    public static void ValidateAppInstallerXml(string xml)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(xml);
        var doc = XDocument.Parse(xml);
        var root = doc.Root ?? throw new InvalidOperationException("Missing AppInstaller root element.");
        if (root.Name.LocalName != "AppInstaller")
        {
            throw new InvalidOperationException($"Expected root 'AppInstaller', got '{root.Name.LocalName}'.");
        }

        var uri = root.Attribute("Uri")?.Value ?? string.Empty;
        if (!uri.EndsWith(AppInstallerRelativePath, StringComparison.Ordinal))
        {
            throw new InvalidOperationException($"AppInstaller Uri must end with '{AppInstallerRelativePath}', got '{uri}'.");
        }

        var ns = root.Name.Namespace;
        var main = root.Element(ns + "MainBundle") ?? root.Element(ns + "MainPackage")
            ?? throw new InvalidOperationException("AppInstaller must contain MainBundle or MainPackage.");

        if (string.IsNullOrWhiteSpace(main.Attribute("Name")?.Value) ||
            string.IsNullOrWhiteSpace(main.Attribute("Publisher")?.Value) ||
            string.IsNullOrWhiteSpace(main.Attribute("Version")?.Value) ||
            string.IsNullOrWhiteSpace(main.Attribute("Uri")?.Value))
        {
            throw new InvalidOperationException("MainBundle/MainPackage requires Name, Publisher, Version, and Uri.");
        }

        if (root.Element(ns + "UpdateSettings")?.Element(ns + "OnLaunch") is null)
        {
            throw new InvalidOperationException("AppInstaller must define UpdateSettings/OnLaunch.");
        }
    }
}
