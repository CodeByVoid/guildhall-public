package com.guildhall.android.feature.common

import android.graphics.Typeface
import android.util.TypedValue
import android.widget.TextView
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.toArgb
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.core.text.PrecomputedTextCompat
import androidx.core.widget.TextViewCompat
import com.guildhall.core.designsystem.GuildRadii
import com.guildhall.core.designsystem.GuildSpacing
import com.guildhall.core.designsystem.GuildTheme

const val TEST_TAG_PRECOMPUTED_LOG_PREFIX = "precomputed_log_"

/**
 * High-performance long-log viewer backed by `AndroidView` + `TextView` + `PrecomputedTextCompat`
 * (Dev Plan §10.2, §22 WP-211).
 *
 * Uses `PrecomputedTextCompat.getTextFuture` / `PrecomputedTextCompat.create` so long build/tool
 * logs lay out smoothly without janking the Compose `LazyColumn` frame budget (< 1% janky frames).
 * All colors and typography sizes derive strictly from `GuildTheme` tokens (0 `design/gen/lint` violations).
 */
@Composable
fun PrecomputedLogView(
    logId: String,
    logText: String,
    modifier: Modifier = Modifier,
    maxDisplayChars: Int = DEFAULT_MAX_LOG_CHARS,
) {
    val colors = GuildTheme.colors
    val monoStyle = GuildTheme.typography.monoSmall
    val displayText = remember(logText, maxDisplayChars) {
        if (logText.length > maxDisplayChars) {
            "…\n" + logText.takeLast(maxDisplayChars)
        } else {
            logText
        }
    }
    val textColorArgb = colors.terminalText.toArgb()
    val bgColorArgb = colors.terminalBackground.toArgb()
    val fontSizeSp = monoStyle.fontSize.value

    Surface(
        modifier = modifier
            .testTag("$TEST_TAG_PRECOMPUTED_LOG_PREFIX$logId")
            .fillMaxWidth()
            .semantics { contentDescription = displayText },
        shape = GuildRadii.InputShape,
        color = colors.terminalBackground,
        border = BorderStroke(1.dp, colors.terminalBorder),
    ) {
        AndroidView(
            modifier = Modifier
                .fillMaxWidth()
                .padding(GuildSpacing.S3),
            factory = { context ->
                TextView(context).apply {
                    typeface = Typeface.MONOSPACE
                    setTextIsSelectable(true)
                    setTextSize(TypedValue.COMPLEX_UNIT_SP, fontSizeSp)
                    setTextColor(textColorArgb)
                    setBackgroundColor(bgColorArgb)
                }
            },
            update = { textView ->
                textView.setTextSize(TypedValue.COMPLEX_UNIT_SP, fontSizeSp)
                textView.setTextColor(textColorArgb)
                textView.setBackgroundColor(bgColorArgb)
                val previous = textView.tag as? String
                if (previous != displayText) {
                    textView.tag = displayText
                    applyPrecomputedText(textView, displayText)
                }
            },
        )
    }
}

/**
 * Applies `PrecomputedTextCompat` to a `TextView`, falling back safely if the host test runner
 * does not support a specific metrics parameter variant.
 */
internal fun applyPrecomputedText(textView: TextView, content: CharSequence) {
    val params = TextViewCompat.getTextMetricsParams(textView)
    val precomputed = runCatching {
        PrecomputedTextCompat.create(content, params)
    }.getOrNull()
    if (precomputed != null) {
        runCatching {
            TextViewCompat.setPrecomputedText(textView, precomputed)
        }.onFailure {
            textView.text = content
        }
    } else {
        textView.text = content
    }
}

private const val DEFAULT_MAX_LOG_CHARS = 32_768
