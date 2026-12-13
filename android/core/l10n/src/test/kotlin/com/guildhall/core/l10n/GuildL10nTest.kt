package com.guildhall.core.l10n

import android.content.Context
import androidx.test.core.app.ApplicationProvider
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.time.ZoneOffset
import java.time.ZonedDateTime

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [36])
class GuildL10nTest {
    @Test
    fun localeNormalizesLegacyZhCnToZhHansPerR22() {
        assertEquals(GuildLocale.ZH_HANS, GuildLocale.resolve("zh-CN"))
        assertEquals(GuildLocale.ZH_HANS, GuildLocale.resolve("zh-Hans"))
        assertEquals(GuildLocale.ZH_HANS, GuildLocale.resolve("zh_CN"))
        assertEquals(GuildLocale.EN, GuildLocale.resolve("en-US"))
        assertEquals("zh-Hans", GuildLocale.ZH_HANS.tag)
    }

    @Test
    fun generatedStringsLoadInBothEnAndZhHans() {
        val base = ApplicationProvider.getApplicationContext<Context>()
        val enRes = base.localizedContext(GuildLocale.EN).resources
        val zhRes = base.localizedContext(GuildLocale.ZH_HANS).resources

        assertEquals("I have read this", enRes.getString(R.string.privacy__notice__ack))
        assertEquals("我已阅读", zhRes.getString(R.string.privacy__notice__ack))

        assertEquals("Setup runs on a Mac or Windows computer", enRes.getString(R.string.setup__desktop_only))
        assertEquals("初始设置需在 Mac 或 Windows 电脑上进行", zhRes.getString(R.string.setup__desktop_only))

        // Dynamic window strings NEVER hardcode 01:00 or 05:00.
        val enBefore = enRes.getString(R.string.window__banner__before, "02:00", "25 min")
        val zhBefore = zhRes.getString(R.string.window__banner__before, "02:00", "25 分钟")
        assertTrue(enBefore.contains("02:00"))
        assertTrue(enBefore.contains("25 min"))
        assertFalse(enBefore.contains("01:00"))
        assertFalse(enBefore.contains("05:00"))
        assertTrue(zhBefore.contains("02:00"))
        assertTrue(zhBefore.contains("25 分钟"))

        // ICU select evaluation for hub profile chip.
        val chipTemplateEn = enRes.getString(R.string.hub__profile__chip)
        val chipTemplateZh = zhRes.getString(R.string.hub__profile__chip)
        assertEquals("8 GB baseline", GuildFormatters.formatIcuSelect(chipTemplateEn, mapOf("profile" to "lean")))
        assertEquals("16 GB", GuildFormatters.formatIcuSelect(chipTemplateEn, mapOf("profile" to "standard")))
        assertEquals("24 GB+", GuildFormatters.formatIcuSelect(chipTemplateEn, mapOf("profile" to "plus")))
        assertEquals("8 GB 基准", GuildFormatters.formatIcuSelect(chipTemplateZh, mapOf("profile" to "lean")))
    }

    @Test
    fun formattersFollowCr9DateClockAndCountdownRules() {
        val dec11 = ZonedDateTime.of(2026, 12, 11, 14, 5, 0, 0, ZoneOffset.UTC).toInstant().toEpochMilli()
        assertEquals("Dec 11", GuildFormatters.formatShortDate(dec11, GuildLocale.EN, ZoneOffset.UTC))
        assertEquals("12月11日", GuildFormatters.formatShortDate(dec11, GuildLocale.ZH_HANS, ZoneOffset.UTC))
        assertEquals("14:05", GuildFormatters.formatClockTime(dec11, GuildLocale.ZH_HANS, use24Hour = false, zoneId = ZoneOffset.UTC))
        assertEquals("14:05", GuildFormatters.formatClockTime(dec11, GuildLocale.EN, use24Hour = true, zoneId = ZoneOffset.UTC))
        assertEquals("2:05 PM", GuildFormatters.formatClockTime(dec11, GuildLocale.EN, use24Hour = false, zoneId = ZoneOffset.UTC))

        assertEquals("45s", GuildFormatters.formatCountdown(45, GuildLocale.EN))
        assertEquals("45 秒", GuildFormatters.formatCountdown(45, GuildLocale.ZH_HANS))
        assertEquals("12 min", GuildFormatters.formatCountdown(12 * 60, GuildLocale.EN))
        assertEquals("12 分钟", GuildFormatters.formatCountdown(12 * 60, GuildLocale.ZH_HANS))
        assertEquals("1h 20m", GuildFormatters.formatCountdown(80 * 60, GuildLocale.EN))
        assertEquals("1 小时 20 分钟", GuildFormatters.formatCountdown(80 * 60, GuildLocale.ZH_HANS))

        val formatted = GuildFormatters.formatWindowTemplate(
            template = "Coding turns resume at {end} ({countdown}).",
            start = "02:00",
            end = "06:00",
            countdown = "40 min",
        )
        assertEquals("Coding turns resume at 06:00 (40 min).", formatted)
    }
}
