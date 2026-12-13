package com.guildhall.android

import android.content.Intent
import android.os.Bundle
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.fragment.app.FragmentActivity
import com.guildhall.android.feature.admin.AndroidBiometricEmergencyAuthenticator
import com.guildhall.android.feature.settings.GuildThemePreference
import com.guildhall.android.ui.GuildHallRoot
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.StreamTopic
import com.guildhall.core.net.CustomTabsAuthLauncher
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.core.net.GuildRpcClient

/**
 * Single-activity Jetpack Compose Material 3 entry point (Dev Plan §10.2, WP-210/WP-213).
 * Extends [FragmentActivity] so P18 Level-E emergency actions can launch real `BiometricPrompt`.
 * Handles `guildhall://` deep links in both cold start (`onCreate`) and warm start (`onNewIntent`),
 * including Chrome Custom Tabs Feishu OAuth PKCE callbacks (`guildhall://auth?code=...&state=...`).
 */
class MainActivity : FragmentActivity() {

    private lateinit var controller: AppController
    private lateinit var biometricAuthenticator: AndroidBiometricEmergencyAuthenticator

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()

        val app = application as GuildHallApplication
        var lastRpcClient: GuildRpcClient? = null
        biometricAuthenticator = AndroidBiometricEmergencyAuthenticator(activityProvider = { this })

        controller = AppController(
            rpcClientFactory = { hubBaseUrl, tokenManager ->
                GuildRpcClient(
                    hubBaseUrl = hubBaseUrl,
                    okHttpClient = app.okHttpClient,
                    tokenManager = tokenManager,
                    languageProvider = { controller.uiModel.value.locale.tag },
                ).also { lastRpcClient = it }
            },
            sessionPersistence = app.sessionStore,
            crashReporter = app.crashReporter,
            reauthPublicKeyProvider = { biometricAuthenticator.publicKeySpkiDer() },
            onLaunchCustomTab = { authorizeUrl ->
                CustomTabsAuthLauncher.launch(this, authorizeUrl)
            },
            onSignedInSessionReady = { hubBaseUrl, tokenManager ->
                val client = lastRpcClient ?: return@AppController
                app.attachLiveSession(
                    hubBaseUrl = hubBaseUrl,
                    tokenManager = tokenManager,
                    rpcClient = client,
                    onStreamFrame = { frame -> runOnUiThread { controller.applyStreamFrame(frame) } },
                    onConnectionStateChange = { st -> runOnUiThread { controller.updateConnectionState(st) } },
                )
            },
            onSignedOutSessionClosed = {
                app.detachLiveSession()
            },
        )

        handleIncomingIntent(intent)

        setContent {
            val model by controller.uiModel.collectAsState()
            val darkTheme = when (model.themePreference) {
                GuildThemePreference.SYSTEM -> isSystemInDarkTheme()
                GuildThemePreference.LIGHT -> false
                GuildThemePreference.DARK -> true
            }
            ProvideGuildLocale(locale = model.locale) {
                GuildTheme(darkTheme = darkTheme) {
                    GuildHallRoot(
                        model = model,
                        onHubAddressChange = controller::updateHubAddress,
                        onSignInClick = controller::startFeishuSignIn,
                        onAcknowledgePrivacy = controller::acknowledgePrivacyNotice,
                        onRetryPrivacy = controller::retryPrivacyNotice,
                        onTabSelected = controller::selectTab,
                        onNavigateRoute = { route ->
                            when (route) {
                                is GuildDeepLinkRoute.Thread -> app.subscribeTopic(StreamTopic.thread(route.id))
                                is GuildDeepLinkRoute.Project -> app.subscribeTopic(StreamTopic.project(route.id))
                                is GuildDeepLinkRoute.Job -> app.subscribeTopic(StreamTopic.job(route.id))
                                else -> Unit
                            }
                            controller.navigateRoute(route)
                        },
                        onOpenSetupReadOnly = controller::openSetupReadOnly,
                        onCloseSetupReadOnly = controller::closeSetupReadOnly,
                        onRefreshSetup = controller::refreshSetupProgress,
                        onToggleLocale = controller::setLocale,
                        onToggleCrashReporting = controller::toggleMemberCrashReporting,
                        onSelectTheme = controller::setThemePreference,
                        onSignOut = controller::signOut,
                        threadGateway = controller.threadActionGateway(),
                        newThreadGateway = controller.newThreadGateway(),
                        projectOverviewGateway = controller.projectOverviewGateway(),
                        emergencyAuthenticator = biometricAuthenticator,
                        emergencyAdminGateway = controller.emergencyAdminGateway(),
                        outboxManager = app.outboxManager,
                        onThreadCreated = controller::onThreadCreated,
                        onCancelJob = controller::cancelJob,
                    )
                }
            }
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleIncomingIntent(intent)
    }

    private fun handleIncomingIntent(intent: Intent?) {
        val dataUrl = intent?.dataString ?: return
        controller.handleDeepLink(dataUrl)
    }
}
