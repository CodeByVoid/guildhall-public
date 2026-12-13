package com.guildhall.core.net

import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

/**
 * Foreground-only socket lifecycle controller (Dev Plan §10.7, Master Plan C31, WP-210 step 4):
 * - Opens the stream socket ONLY while the app process is in the foreground.
 * - On backgrounding, waits [backgroundGraceMs] (default 30,000 ms) before closing the socket.
 * - Returning to foreground within 30 s cancels the close timer so brief switches do not churn.
 * - Returning to foreground after close immediately reconnects and replays from `lastGoodSeq`.
 */
class ForegroundSocketController(
    private val scope: CoroutineScope,
    private val onConnect: suspend () -> Unit,
    private val onDisconnect: suspend () -> Unit,
    private val backgroundGraceMs: Long = DEFAULT_BACKGROUND_GRACE_MS,
) {
    private val _isForeground = MutableStateFlow(false)
    val isForeground: StateFlow<Boolean> = _isForeground.asStateFlow()

    private val _isSocketActive = MutableStateFlow(false)
    val isSocketActive: StateFlow<Boolean> = _isSocketActive.asStateFlow()

    private var backgroundCloseJob: Job? = null
    private var enabled: Boolean = false

    fun enable() {
        enabled = true
        if (_isForeground.value && !_isSocketActive.value) {
            scope.launch {
                _isSocketActive.value = true
                onConnect()
            }
        }
    }

    fun disable() {
        enabled = false
        backgroundCloseJob?.cancel()
        backgroundCloseJob = null
        if (_isSocketActive.value) {
            _isSocketActive.value = false
            scope.launch { onDisconnect() }
        }
    }

    fun onForeground() {
        _isForeground.value = true
        backgroundCloseJob?.cancel()
        backgroundCloseJob = null
        if (enabled && !_isSocketActive.value) {
            _isSocketActive.value = true
            scope.launch { onConnect() }
        }
    }

    fun onBackground() {
        _isForeground.value = false
        if (!_isSocketActive.value) return
        backgroundCloseJob?.cancel()
        backgroundCloseJob = scope.launch {
            delay(backgroundGraceMs)
            if (!_isForeground.value && _isSocketActive.value) {
                _isSocketActive.value = false
                onDisconnect()
            }
        }
    }

    fun attachToProcessLifecycle(owner: LifecycleOwner = ProcessLifecycleOwner.get()) {
        owner.lifecycle.addObserver(
            object : DefaultLifecycleObserver {
                override fun onStart(owner: LifecycleOwner) {
                    onForeground()
                }

                override fun onStop(owner: LifecycleOwner) {
                    onBackground()
                }
            },
        )
    }

    companion object {
        const val DEFAULT_BACKGROUND_GRACE_MS: Long = 30_000L
    }
}
