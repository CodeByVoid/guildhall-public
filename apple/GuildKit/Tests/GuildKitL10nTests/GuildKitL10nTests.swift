import Foundation
import Testing
@testable import GuildKitL10n

@Suite("GuildKitL10n")
struct GuildKitL10nTests {
    @Test("Loads generated Localizable.xcstrings with all 731 keys in en and zh-Hans")
    func loadsCatalog() {
        let l10n = GuildL10n.shared
        #expect(l10n.keyCount >= 731)
        #expect(l10n.string("hub.profile.chip.lean", locale: .en) == "8 GB baseline")
        #expect(l10n.string("hub.profile.chip.lean", locale: .zhHans) == "8 GB 基准")
        #expect(l10n.unlimitedLabel(locale: .en) == "Unlimited")
        #expect(l10n.unlimitedLabel(locale: .zhHans) == "不限")
    }

    @Test("Window banners format dynamic placeholders without hardcoded clock times")
    func windowPlaceholders() {
        let l10n = GuildL10n.shared
        let enBefore = l10n.windowBannerBefore(start: "22:00", countdown: "28 min", locale: .en)
        #expect(enBefore.contains("22:00"))
        #expect(enBefore.contains("28 min"))
        let zhBefore = l10n.windowBannerBefore(start: "22:00", countdown: "28 分钟", locale: .zhHans)
        #expect(zhBefore.contains("22:00"))
        #expect(zhBefore.contains("28 分钟"))
        let active = l10n.hubStatusWindowActive(end: "02:00", locale: .en)
        #expect(active.contains("02:00"))
    }

    @Test("Plural and date/countdown formatting")
    func pluralsAndDates() {
        let l10n = GuildL10n.shared
        #expect(l10n.plural("admin.alerts.count", count: 0, locale: .en) == "No active alerts")
        #expect(l10n.plural("admin.alerts.count", count: 1, locale: .en) == "1 active alert")
        #expect(l10n.plural("admin.alerts.count", count: 3, locale: .en) == "3 active alerts")

        let utc = TimeZone(secondsFromGMT: 0)!
        // 2026-12-11 08:30:00 UTC -> 1796977800000 ms
        let ms: Int64 = 1_796_977_800_000
        #expect(GuildL10n.formatShortDate(unixMs: ms, locale: .en, timeZone: utc) == "Dec 11")
        #expect(GuildL10n.formatShortDate(unixMs: ms, locale: .zhHans, timeZone: utc) == "12月11日")
        #expect(GuildL10n.formatClockTime(unixMs: ms, locale: .en, use24Hour: true, timeZone: utc) == "08:30")
        #expect(GuildL10n.formatCountdown(remainingSeconds: 1800, locale: .en) == "30 min")
        #expect(GuildL10n.formatCountdown(remainingSeconds: 5400, locale: .zhHans) == "1 小时 30 分钟")
    }

    @Test("Locale resolution strictly maps zh* to zh-Hans (R22)")
    func localeResolution() {
        #expect(GuildLocale.resolve("zh-CN") == .zhHans)
        #expect(GuildLocale.resolve("zh_Hans_CN") == .zhHans)
        #expect(GuildLocale.resolve("en-US") == .en)
    }
}
