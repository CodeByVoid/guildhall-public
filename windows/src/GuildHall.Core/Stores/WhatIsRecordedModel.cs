// Pure cross-platform presentation model for the reusable V6 "What is recorded / never recorded" card
// (Dev Plan §7.16, §8.3, Master Plan R38, WP-151 / WP-185).
// Shown in P17 Settings and reused directly in P24 Ledger. Zero Q17 "until answered" banners.

using System.Globalization;
using GuildHall.Core.L10n;

namespace GuildHall.Core.Stores;

/// <summary>Semantic badge tone shared between Core view models and <c>GuildHall.Design</c> chips.</summary>
public enum StatusChipTone
{
    Neutral,
    Info,
    Success,
    Warning,
    Critical,
    Brand,
}

/// <summary>Live inputs driving <see cref="WhatIsRecordedModel"/>.</summary>
public sealed record WhatIsRecordedSnapshot(
    int NoticeVersion = 1,
    int AckedVersion = 1,
    long? AckedAtMs = null,
    string NoticeTextEn = "",
    string NoticeTextZh = "",
    int PromptRetentionDays = 180,
    bool ActiveTimeEnabled = true,
    bool MemberCrashReportsEnabled = true,
    bool AdminCrashReportsEnabled = true,
    int DiagnosticsRetentionDays = 90)
{
    public bool EffectiveCrashReportsEnabled => MemberCrashReportsEnabled && AdminCrashReportsEnabled;
}

/// <summary>Bilingual rendered projection of the reusable Privacy Card.</summary>
public sealed record WhatIsRecordedModel(
    string Title,
    string RecordedHeading,
    IReadOnlyList<string> RecordedItems,
    string NeverHeading,
    IReadOnlyList<string> NeverItems,
    string ActiveTimeBadge,
    StatusChipTone ActiveTimeTone,
    string CrashStateBadge,
    StatusChipTone CrashStateTone,
    string? AckedFootnote,
    string? LiveNoticeSummary)
{
    public static WhatIsRecordedModel Create(
        WhatIsRecordedSnapshot snapshot,
        GuildLocale locale,
        GuildL10n? l10n = null)
    {
        ArgumentNullException.ThrowIfNull(snapshot);
        var engine = l10n ?? GuildL10n.Shared;

        var title = engine.Format(locale, "privacy.card.title");
        var recordedHeading = engine.Format(locale, "privacy.notice.recorded");
        var neverHeading = engine.Format(locale, "privacy.notice.never");

        string activeLine;
        string activeBadge;
        StatusChipTone activeTone;
        if (snapshot.ActiveTimeEnabled)
        {
            activeLine = engine.Format(locale, "privacy.notice.item.activeTime");
            activeBadge = engine.Format(locale, "win.privacy.activeTimeOn");
            activeTone = StatusChipTone.Success;
        }
        else
        {
            activeLine = engine.Format(locale, "win.privacy.activeTimeOffLine");
            activeBadge = engine.Format(locale, "win.privacy.activeTimeOff");
            activeTone = StatusChipTone.Neutral;
        }

        var promptsLine = engine.Format(
            locale,
            "privacy.notice.item.prompts",
            ("days", snapshot.PromptRetentionDays));

        string crashLine;
        string crashBadge;
        StatusChipTone crashTone;
        if (!snapshot.AdminCrashReportsEnabled)
        {
            crashLine = engine.Format(locale, "diagnostics.crash.adminOff");
            crashBadge = engine.Format(locale, "win.privacy.crashAdminOff");
            crashTone = StatusChipTone.Neutral;
        }
        else if (!snapshot.MemberCrashReportsEnabled)
        {
            crashLine = engine.Format(
                locale,
                "diagnostics.crash.offNote",
                ("days", snapshot.DiagnosticsRetentionDays));
            crashBadge = engine.Format(locale, "win.privacy.crashOff");
            crashTone = StatusChipTone.Neutral;
        }
        else
        {
            crashLine = engine.Format(locale, "privacy.notice.item.crash");
            crashBadge = engine.Format(
                locale,
                "win.privacy.crashOn",
                ("days", snapshot.DiagnosticsRetentionDays));
            crashTone = StatusChipTone.Info;
        }

        var neverList = engine.Format(locale, "privacy.notice.never.list");

        string? ackFootnote = null;
        if (snapshot.AckedVersion > 0)
        {
            var dateStr = snapshot.AckedAtMs is > 0
                ? GuildL10n.FormatShortDate(snapshot.AckedAtMs.Value, locale)
                : "—";
            ackFootnote = engine.Format(
                locale,
                "privacy.card.readOn",
                ("version", snapshot.AckedVersion),
                ("date", dateStr));
        }

        var rawNotice = locale == GuildLocale.ZhHans
            ? (string.IsNullOrEmpty(snapshot.NoticeTextZh) ? snapshot.NoticeTextEn : snapshot.NoticeTextZh)
            : (string.IsNullOrEmpty(snapshot.NoticeTextEn) ? snapshot.NoticeTextZh : snapshot.NoticeTextEn);
        var renderedNotice = string.IsNullOrEmpty(rawNotice)
            ? null
            : rawNotice.Replace("{days}", snapshot.PromptRetentionDays.ToString(CultureInfo.InvariantCulture), StringComparison.Ordinal);

        return new WhatIsRecordedModel(
            Title: title,
            RecordedHeading: recordedHeading,
            RecordedItems: new[] { activeLine, promptsLine, crashLine },
            NeverHeading: neverHeading,
            NeverItems: new[] { neverList },
            ActiveTimeBadge: activeBadge,
            ActiveTimeTone: activeTone,
            CrashStateBadge: crashBadge,
            CrashStateTone: crashTone,
            AckedFootnote: ackFootnote,
            LiveNoticeSummary: renderedNotice);
    }

    public string AllRenderedText
    {
        get
        {
            var parts = new List<string> { Title, RecordedHeading };
            parts.AddRange(RecordedItems);
            parts.Add(NeverHeading);
            parts.AddRange(NeverItems);
            parts.Add(ActiveTimeBadge);
            parts.Add(CrashStateBadge);
            if (!string.IsNullOrEmpty(AckedFootnote)) parts.Add(AckedFootnote);
            if (!string.IsNullOrEmpty(LiveNoticeSummary)) parts.Add(LiveNoticeSummary);
            return string.Join("\n", parts);
        }
    }
}
