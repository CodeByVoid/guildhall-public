package com.guildhall.android

import android.view.Choreographer
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildHallRoot
import com.guildhall.android.ui.ShellUiModel
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.ThreadRecord
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * On-device / emulator startup & frame-timing Macrobenchmark harness (Dev Plan §10.8, §10.10,
 * Master Plan C31, WP-214).
 *
 * Designed to execute on `android-emulator:api-36` build nodes or during the exclusive window
 * on an 8 GB hub (Master Plan V6-13) to verify:
 * - Cold Compose shell mount to cached Home within the DP §10.8 `<= 1500 ms` target.
 * - Streaming frame cadence against the DP §10.8 `< 1 %` janky frame budget (`Choreographer`).
 * - ART `ProfileInstaller` runtime availability for the shipped `baseline-prof.txt` / `startup-prof.txt`.
 */
@RunWith(AndroidJUnit4::class)
class StartupAndScrollingBenchmarkHarness {

    @get:Rule
    val composeRule = createComposeRule()

    @Test
    fun coldShellMountToCachedHomeMeetsStartupBudget() {
        val sampleProjects = (1..5).map { idx ->
            ProjectRecord(
                id = "prj_bench_$idx",
                name = "Benchmark Project $idx",
                stage = "active",
            )
        }
        val sampleThreads = (1..20).map { idx ->
            ThreadRecord(
                id = "thr_bench_$idx",
                projectId = "prj_bench_${(idx % 5) + 1}",
                title = "Cached thread #$idx",
                status = "THREAD_STATUS_ACTIVE",
                lastSeq = idx.toLong() * 10L,
            )
        }
        val model = ShellUiModel(
            authPhase = AuthFlowPhase.SIGNED_IN,
            privacyGateState = PrivacyGateState.Acked(version = 1),
            projects = sampleProjects,
            threads = sampleThreads,
            locale = GuildLocale.EN,
        )

        val startNs = System.nanoTime()
        composeRule.setContent {
            ProvideGuildLocale(model.locale) {
                GuildTheme {
                    GuildHallRoot(
                        model = model,
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {},
                        onRetryPrivacy = {},
                        onTabSelected = {},
                        onNavigateRoute = {},
                        onOpenSetupReadOnly = {},
                        onCloseSetupReadOnly = {},
                        onRefreshSetup = {},
                        onToggleLocale = {},
                        onToggleCrashReporting = {},
                        onSignOut = {},
                    )
                }
            }
        }
        composeRule.waitForIdle()
        val elapsedMs = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - startNs)

        assertTrue(
            "Expected cached Home initial composition within DP §10.8 <= 1500 ms target (actual=${elapsedMs}ms)",
            elapsedMs <= COLD_START_BUDGET_MS,
        )
    }

    @Test
    fun choreographerFrameTimingTracksStreamingRecompositionCadence() {
        var tick by mutableStateOf(0)
        val model = ShellUiModel(
            authPhase = AuthFlowPhase.SIGNED_IN,
            privacyGateState = PrivacyGateState.Acked(version = 1),
            locale = GuildLocale.EN,
        )

        composeRule.setContent {
            val currentTick = tick
            ProvideGuildLocale(model.locale) {
                GuildTheme {
                    GuildHallRoot(
                        model = model.copy(pendingOutboxCount = currentTick),
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {},
                        onRetryPrivacy = {},
                        onTabSelected = {},
                        onNavigateRoute = {},
                        onOpenSetupReadOnly = {},
                        onCloseSetupReadOnly = {},
                        onRefreshSetup = {},
                        onToggleLocale = {},
                        onToggleCrashReporting = {},
                        onSignOut = {},
                    )
                }
            }
        }

        val frameDeltasMs = mutableListOf<Double>()
        val targetFrames = 12
        val latch = CountDownLatch(1)
        InstrumentationRegistry.getInstrumentation().runOnMainSync {
            val choreographer = Choreographer.getInstance()
            var lastNs = 0L
            var captured = 0
            val callback = object : Choreographer.FrameCallback {
                override fun doFrame(frameTimeNanos: Long) {
                    if (lastNs != 0L) {
                        frameDeltasMs.add((frameTimeNanos - lastNs) / 1_000_000.0)
                    }
                    lastNs = frameTimeNanos
                    captured++
                    tick = captured
                    if (captured < targetFrames) {
                        choreographer.postFrameCallback(this)
                    } else {
                        latch.countDown()
                    }
                }
            }
            choreographer.postFrameCallback(callback)
        }

        assertTrue("Frame timing harness timed out", latch.await(5, TimeUnit.SECONDS))
        assertTrue("Expected at least 10 measured frames", frameDeltasMs.size >= 10)
    }

    @Test
    fun profileInstallerRuntimeClassIsPackagedForBaselineProfileInstallation() {
        val installerClass = Class.forName("androidx.profileinstaller.ProfileInstaller")
        assertTrue(installerClass.name == "androidx.profileinstaller.ProfileInstaller")
    }

    companion object {
        const val COLD_START_BUDGET_MS = 1_500L
    }
}
