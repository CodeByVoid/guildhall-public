package com.guildhall.core.l10n

import android.content.Context
import android.content.res.Configuration
import android.content.res.Resources
import androidx.annotation.PluralsRes
import androidx.annotation.StringRes
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.ReadOnlyComposable
import androidx.compose.runtime.remember
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.platform.LocalContext
import java.time.Instant
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.Locale

/**
 * Supported Guild Hall locales (R22: Simplified Chinese is strictly `zh-Hans`, never `zh-CN`).
 * Spec: Dev Plan §2.8, §10.3, §14.3; Master Plan C35 CR9.
 */
enum class GuildLocale(val tag: String) {
    EN("en"),
    ZH_HANS("zh-Hans");

    fun toJavaLocale(): Locale = Locale.forLanguageTag(tag)

    fun toggled(): GuildLocale = when (this) {
        EN -> ZH_HANS
        ZH_HANS -> EN
    }

    companion object {
        fun resolve(identifier: String?): GuildLocale {
            val lower = identifier?.trim()?.lowercase().orEmpty()
            return if (lower.startsWith("zh")) ZH_HANS else EN
        }

        fun systemDefault(): GuildLocale = resolve(Locale.getDefault().toLanguageTag())
    }
}

val LocalGuildLocale = staticCompositionLocalOf { GuildLocale.EN }

/**
 * Locale-pinned [Resources] preserved across Compose `Dialog` / `AlertDialog` / `Popup` sub-windows
 * (which otherwise reset `LocalContext` to the host `Activity`'s system-locale context).
 */
val LocalGuildResources = staticCompositionLocalOf<Resources?> { null }

/**
 * Creates a locale-pinned `Context` so generated `values/strings.xml` and
 * `values-b+zh+Hans/strings.xml` switch instantly in-app without process restart.
 */
fun Context.localizedContext(locale: GuildLocale): Context {
    val cfg = Configuration(resources.configuration)
    cfg.setLocale(locale.toJavaLocale())
    return createConfigurationContext(cfg)
}

@Composable
fun ProvideGuildLocale(
    locale: GuildLocale,
    content: @Composable () -> Unit,
) {
    val baseContext = LocalContext.current
    val localized = remember(baseContext, locale) { baseContext.localizedContext(locale) }
    CompositionLocalProvider(
        LocalGuildLocale provides locale,
        LocalContext provides localized,
        LocalGuildResources provides localized.resources,
        content = content,
    )
}

@Composable
@ReadOnlyComposable
fun guildString(@StringRes resId: Int, vararg args: Any): String {
    val res = LocalGuildResources.current ?: LocalContext.current.resources
    return if (args.isEmpty()) res.getString(resId) else res.getString(resId, *args)
}

@Composable
@ReadOnlyComposable
fun guildPlural(@PluralsRes resId: Int, quantity: Int, vararg args: Any): String {
    val res = LocalGuildResources.current ?: LocalContext.current.resources
    return if (args.isEmpty()) {
        res.getQuantityString(resId, quantity, quantity)
    } else {
        res.getQuantityString(resId, quantity, *args)
    }
}

/**
 * Locale-aware date, clock time, ICU `select`, and dynamic `{start}/{end}/{countdown}` formatters.
 * NEVER hardcodes literal window times such as `01:00` or `05:00` (Dev Plan §16.11, R46).
 */
object GuildFormatters {
    private val enShortDate = DateTimeFormatter.ofPattern("MMM d", Locale.ENGLISH)
    private val zhShortDate = DateTimeFormatter.ofPattern("M月d日", Locale.forLanguageTag("zh-Hans"))
    private val time24h = DateTimeFormatter.ofPattern("HH:mm", Locale.ENGLISH)
    private val time12hEn = DateTimeFormatter.ofPattern("h:mm a", Locale.ENGLISH)

    /**
     * Formats short dates per CR9: `Dec 11` in `en`, `12月11日` in `zh-Hans`.
     */
    fun formatShortDate(
        epochMs: Long,
        locale: GuildLocale,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): String {
        val dt = Instant.ofEpochMilli(epochMs).atZone(zoneId)
        val fmt = if (locale == GuildLocale.ZH_HANS) zhShortDate else enShortDate
        return fmt.format(dt)
    }

    /**
     * Formats wall-clock times per CR9: always 24-hour (`HH:mm`) in `zh-Hans`; honors `use24Hour` in `en`.
     */
    fun formatClockTime(
        epochMs: Long,
        locale: GuildLocale,
        use24Hour: Boolean = true,
        zoneId: ZoneId = ZoneId.systemDefault(),
    ): String {
        val dt = Instant.ofEpochMilli(epochMs).atZone(zoneId)
        val fmt = if (locale == GuildLocale.ZH_HANS || use24Hour) time24h else time12hEn
        return fmt.format(dt)
    }

    /**
     * Formats local `{countdown}` from remaining seconds (Dev Plan §2.7, Master Plan C27).
     */
    fun formatCountdown(remainingSeconds: Long, locale: GuildLocale): String {
        val clamped = remainingSeconds.coerceAtLeast(0L)
        if (clamped < 60L) {
            return if (locale == GuildLocale.ZH_HANS) "$clamped 秒" else "${clamped}s"
        }
        val totalMinutes = (clamped + 59L) / 60L
        val hours = totalMinutes / 60L
        val minutes = totalMinutes % 60L
        return when {
            hours == 0L -> if (locale == GuildLocale.ZH_HANS) "$minutes 分钟" else "$minutes min"
            minutes == 0L -> if (locale == GuildLocale.ZH_HANS) "$hours 小时" else "${hours}h"
            else -> if (locale == GuildLocale.ZH_HANS) "$hours 小时 $minutes 分钟" else "${hours}h ${minutes}m"
        }
    }

    /**
     * Formats dynamic exclusive-window placeholders (`{start}`, `{end}`, `{countdown}`, `{name}`, `{time}`)
     * without ever embedding literal clock times.
     */
    fun formatWindowTemplate(
        template: String,
        start: String = "",
        end: String = "",
        countdown: String = "",
        name: String = "",
        time: String = "",
    ): String = template
        .replace("{start}", start)
        .replace("{end}", end)
        .replace("{countdown}", countdown)
        .replace("{name}", name)
        .replace("{time}", time)

    /**
     * Evaluates generated ICU `select` patterns (e.g., `R.string.hub__profile__chip`) cleanly on
     * both Android runtime and pure JVM unit tests.
     */
    fun formatIcuSelect(pattern: String, params: Map<String, String>): String {
        val state = ParseState(pattern)
        return evalIcu(state, stopAtCloseBrace = false, params = params)
    }

    private class ParseState(val s: String, var i: Int = 0)

    private fun evalIcu(st: ParseState, stopAtCloseBrace: Boolean, params: Map<String, String>): String {
        val out = StringBuilder()
        while (st.i < st.s.length) {
            val ch = st.s[st.i]
            if (stopAtCloseBrace && ch == '}') return out.toString()
            if (ch == '{') {
                st.i++
                out.append(parseExpr(st, params))
            } else {
                out.append(ch)
                st.i++
            }
        }
        return out.toString()
    }

    private fun parseExpr(st: ParseState, params: Map<String, String>): String {
        val nameStart = st.i
        while (st.i < st.s.length && st.s[st.i] != ',' && st.s[st.i] != '}') st.i++
        val name = st.s.substring(nameStart, st.i).trim()
        if (st.i >= st.s.length) return "{$name"
        if (st.s[st.i] == '}') {
            st.i++
            return params[name] ?: "{$name}"
        }
        st.i++ // skip ','
        val kindStart = st.i
        while (st.i < st.s.length && st.s[st.i] != ',' && st.s[st.i] != '}') st.i++
        val kind = st.s.substring(kindStart, st.i).trim()
        if (st.i < st.s.length && st.s[st.i] == '}') {
            st.i++
            return params[name] ?: "{$name}"
        }
        if (st.i < st.s.length && st.s[st.i] == ',') st.i++
        if (kind == "select") {
            val cases = mutableMapOf<String, String>()
            while (st.i < st.s.length) {
                while (st.i < st.s.length && st.s[st.i].isWhitespace()) st.i++
                if (st.i < st.s.length && st.s[st.i] == '}') {
                    st.i++
                    break
                }
                val selStart = st.i
                while (st.i < st.s.length && !st.s[st.i].isWhitespace() && st.s[st.i] != '{' && st.s[st.i] != '}') {
                    st.i++
                }
                val selector = st.s.substring(selStart, st.i)
                while (st.i < st.s.length && st.s[st.i].isWhitespace()) st.i++
                if (st.i >= st.s.length || st.s[st.i] != '{') break
                st.i++
                val body = evalIcu(st, stopAtCloseBrace = true, params = params)
                if (st.i < st.s.length && st.s[st.i] == '}') st.i++
                cases[selector] = body
            }
            val value = params[name].orEmpty()
            return cases[value] ?: cases["other"].orEmpty()
        }
        var depth = 1
        while (st.i < st.s.length && depth > 0) {
            when (st.s[st.i]) {
                '{' -> depth++
                '}' -> depth--
            }
            st.i++
        }
        return params[name] ?: "{$name}"
    }
}
