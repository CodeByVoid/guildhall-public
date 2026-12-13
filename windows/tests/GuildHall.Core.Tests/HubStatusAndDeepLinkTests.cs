// xUnit tests for HubStatusStore (hidden when healthy, >10s unreachable, priority, dynamic window times,
// neutral 8 GB baseline chip), DeepLinkRouter (all P21 guildhall:// targets), GuildL10n (.resw & R22),
// and PKCE S256 OAuth helper.

using GuildHall.Core.Auth;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.Stores;
using Xunit;

namespace GuildHall.Core.Tests;

public sealed class HubStatusAndDeepLinkTests
{
    [Fact]
    public void HubStatusStore_HiddenWhenHealthy_SynthesizesUnreachableAfter10s_AndFormatsDynamicWindow()
    {
        var fakeLocal = new FakeGuildClock(1_797_120_000_000);
        var serverClock = new ServerOffsetClock(fakeLocal);
        var store = new HubStatusStore(serverClock, GuildL10n.Shared);

        // Healthy hub on 8 GB baseline -> indicator is hidden, neutral chip reads "8 GB baseline" / "8 GB 基准"
        store.UpdateConnectionState(new StreamConnectionState(StreamConnectionStatus.Connected));
        store.ApplyServerFrame(new ServerFrame
        {
            HubStatus = new HubStatus
            {
                SentAt = 1_797_120_000_000,
                Profile = new HubProfile
                {
                    Name = ProfileName.Lean,
                    Detected = ProfileName.Lean,
                    MemoryBytes = 8_589_934_592,
                    DiskClass = "small",
                    DisplayKey = "hub.profile.chip.lean",
                    DisplayName = "8 GB baseline",
                },
            },
        });

        Assert.False(store.BuildIndicatorModel(GuildLocale.En).Visible);
        var (enChip, _, enTone) = store.GetProfileChipPresentation(GuildLocale.En);
        var (zhChip, _, zhTone) = store.GetProfileChipPresentation(GuildLocale.ZhHans);
        Assert.Equal("8 GB baseline", enChip);
        Assert.Equal("8 GB 基准", zhChip);
        Assert.Equal(StatusChipTone.Neutral, enTone);
        Assert.Equal(StatusChipTone.Neutral, zhTone);

        // Reconnecting for 9.9 s -> still NOT unreachable
        store.UpdateConnectionState(new StreamConnectionState(StreamConnectionStatus.Reconnecting, ReconnectAttempt: 2, DisconnectedSinceMs: 1_797_120_000_000));
        Assert.False(store.IsUnreachableExceeded(1_797_120_009_900));

        // Reconnecting for 10.1 s -> synthesizes DEGRADED_KIND_HUB_UNREACHABLE at priority #1!
        Assert.True(store.IsUnreachableExceeded(1_797_120_010_100));
        var unreachableModel = store.BuildIndicatorModel(GuildLocale.En, nowMs: 1_797_120_010_100);
        Assert.True(unreachableModel.Visible);
        Assert.Equal("DEGRADED_KIND_HUB_UNREACHABLE", unreachableModel.PrimaryKind);

        // Custom exclusive window 22:00-02:00 (NEVER hardcoded 01:00/05:00!)
        store.UpdateConnectionState(new StreamConnectionState(StreamConnectionStatus.Connected));
        var customStatus = new HubStatus
        {
            SentAt = 1_797_120_000_000,
            Window = new WindowStatus
            {
                Enabled = true,
                Effective = true,
                Active = true,
                Start = "22:00",
                End = "02:00",
                NextEndAt = 1_797_120_000_000 + (90 * 60 * 1000L),
            },
        };
        customStatus.Degraded.Add(new DegradedReason { Kind = DegradedKind.WindowActive, Since = 1_797_120_000_000 });
        store.ApplyServerFrame(new ServerFrame { HubStatus = customStatus });

        // Unaffected non-admin does NOT see window_active indicator (§7.13)
        Assert.False(store.BuildIndicatorModel(GuildLocale.En, isAdminOverride: false).Visible);
        // Admin DOES see window_active indicator with dynamic "02:00"
        var adminWinModel = store.BuildIndicatorModel(GuildLocale.En, isAdminOverride: true);
        Assert.True(adminWinModel.Visible);
        Assert.Contains("02:00", adminWinModel.ChipText);
        Assert.DoesNotContain("01:00", adminWinModel.ChipText);
        Assert.DoesNotContain("05:00", adminWinModel.ChipText);

        // Member affected by window_active sees banner with dynamic {end} and {countdown}
        customStatus.AffectsMe.Add(DegradedKind.WindowActive);
        store.ApplyServerFrame(new ServerFrame { HubStatus = customStatus });
        var bannerEn = store.FormatWindowBanner(GuildLocale.En, nowMs: 1_797_120_000_000);
        var bannerZh = store.FormatWindowBanner(GuildLocale.ZhHans, nowMs: 1_797_120_000_000);
        Assert.NotNull(bannerEn);
        Assert.NotNull(bannerZh);
        Assert.Contains("02:00", bannerEn!);
        Assert.Contains("02:00", bannerZh!);
        Assert.DoesNotContain("01:00", bannerEn);
        Assert.DoesNotContain("05:00", bannerEn);
    }

    [Theory]
    [InlineData("guildhall://home", DeepLinkKind.Home, null, null, null)]
    [InlineData("guildhall://thread/thr_123?seq=42", DeepLinkKind.Thread, "thr_123", 42L, null)]
    [InlineData("guildhall://project/prj_9", DeepLinkKind.Project, "prj_9", null, null)]
    [InlineData("guildhall://project/prj_9/board", DeepLinkKind.ProjectBoard, "prj_9", null, null)]
    [InlineData("guildhall://item/itm_77", DeepLinkKind.BacklogItem, "itm_77", null, null)]
    [InlineData("guildhall://run/run_88", DeepLinkKind.Run, "run_88", null, null)]
    [InlineData("guildhall://job/job_55", DeepLinkKind.Job, "job_55", null, null)]
    [InlineData("guildhall://inbox", DeepLinkKind.Inbox, null, null, null)]
    [InlineData("guildhall://admin/hub?tab=queue", DeepLinkKind.AdminHub, null, null, "queue")]
    [InlineData("guildhall://alert/alt_10", DeepLinkKind.Alert, "alt_10", null, null)]
    [InlineData("guildhall://admin/people?tab=signing", DeepLinkKind.AdminPeople, null, null, "signing")]
    [InlineData("guildhall://admin/audit", DeepLinkKind.AdminAudit, null, null, null)]
    [InlineData("guildhall://privacy", DeepLinkKind.Privacy, null, null, null)]
    [InlineData("guildhall://setup", DeepLinkKind.Setup, null, null, null)]
    public void DeepLinkRouter_ParsesAndRoundTripsCanonicalGuildhallRoutes(
        string uri,
        DeepLinkKind expectedKind,
        string? expectedId,
        long? expectedSeq,
        string? expectedTab)
    {
        var route = DeepLinkRouter.Parse(uri);
        Assert.NotNull(route);
        Assert.Equal(expectedKind, route!.Kind);
        Assert.Equal(expectedId, route.TargetId);
        Assert.Equal(expectedSeq, route.Seq);
        Assert.Equal(expectedTab, route.Tab);
        Assert.Equal(uri, route.ToCanonicalUriString());
    }

    [Fact]
    public void DeepLinkRouter_RejectsNonGuildhallSchemes()
    {
        Assert.Null(DeepLinkRouter.Parse("https://example.com/thread/1"));
        Assert.Null(DeepLinkRouter.Parse("javascript:alert(1)"));
    }

    [Fact]
    public void GuildL10n_NormalizesZhCnToZhHans_AndLoadsGeneratedReswCatalogs()
    {
        Assert.Equal(GuildLocale.ZhHans, GuildL10n.NormalizeLocale("zh-CN"));
        Assert.Equal(GuildLocale.ZhHans, GuildL10n.NormalizeLocale("zh_CN"));
        Assert.Equal(GuildLocale.ZhHans, GuildL10n.NormalizeLocale("zh-Hans"));
        Assert.Equal("zh-Hans", GuildL10n.LocaleTag(GuildLocale.ZhHans));
        Assert.Equal("en", GuildL10n.LocaleTag(GuildLocale.En));

        Assert.Equal("Unlimited", GuildL10n.Shared.Format(GuildLocale.En, "budget.unlimited"));
        Assert.Equal("不限", GuildL10n.Shared.Format(GuildLocale.ZhHans, "budget.unlimited"));

        // Verify .resw XML loader against generated Strings/{en,zh-Hans}/Resources.resw when present.
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        string? reswRoot = null;
        while (dir is not null)
        {
            var candidate = Path.Combine(dir.FullName, "windows", "src", "GuildHall.Core", "L10n", "Gen", "Strings");
            if (Directory.Exists(candidate))
            {
                reswRoot = candidate;
                break;
            }

            dir = dir.Parent;
        }

        if (reswRoot is not null)
        {
            var l10n = new GuildL10n();
            var loaded = l10n.LoadReswDirectory(reswRoot);
            Assert.Equal(2, loaded);
            Assert.True(l10n.TryGetReswTemplate(GuildLocale.En, "hub.profile.chip.lean", out var enVal));
            Assert.True(l10n.TryGetReswTemplate(GuildLocale.ZhHans, "hub.profile.chip.lean", out var zhVal));
            Assert.Equal("8 GB baseline", enVal);
            Assert.Equal("8 GB 基准", zhVal);
        }
    }

    [Fact]
    public void PkceOAuthHelper_GeneratesRfc7636S256ChallengeAndAppendsToAuthorizeUri()
    {
        var pkce = PkceOAuthHelper.CreateChallenge();
        Assert.True(pkce.CodeVerifier.Length >= 43);
        Assert.Equal("S256", pkce.Method);
        Assert.Equal(PkceOAuthHelper.ComputeS256Challenge(pkce.CodeVerifier), pkce.CodeChallenge);

        var built = PkceOAuthHelper.BuildAuthorizeUri("https://hub.example.ts.net/oauth/feishu?state=abc", pkce);
        Assert.Contains("code_challenge=" + pkce.CodeChallenge, built.Query);
        Assert.Contains("code_challenge_method=S256", built.Query);
    }
}
