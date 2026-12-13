package com.guildhall.core.data.outbox

import android.content.Context
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import java.util.concurrent.TimeUnit

/**
 * WorkManager hourly outbox retry worker (Dev Plan §10.2, §10.7, Master Plan C31, WP-210 step 4):
 * - Runs with `NetworkType.CONNECTED` and exponential backoff starting at 30 seconds.
 * - No persistent background service or background WebSocket.
 */
class OutboxRetryWorker(
    appContext: Context,
    workerParams: WorkerParameters,
) : CoroutineWorker(appContext, workerParams) {

    override suspend fun doWork(): Result {
        val delegate = flushDelegate ?: return Result.success()
        val outcome = runCatching { delegate() }.getOrElse { return Result.retry() }
        return if (outcome.remainingCount > 0 && outcome.failedClientMsgId != null) {
            Result.retry()
        } else {
            Result.success()
        }
    }

    companion object {
        const val PERIODIC_WORK_NAME = "guildhall_outbox_hourly_retry"
        const val IMMEDIATE_WORK_NAME = "guildhall_outbox_immediate_retry"
        const val BACKOFF_DELAY_SECONDS = 30L

        @Volatile
        var flushDelegate: (suspend () -> OutboxFlushResult)? = null

        fun buildHourlyRequest() = PeriodicWorkRequestBuilder<OutboxRetryWorker>(1L, TimeUnit.HOURS)
            .setConstraints(
                Constraints.Builder()
                    .setRequiredNetworkType(NetworkType.CONNECTED)
                    .build(),
            )
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, BACKOFF_DELAY_SECONDS, TimeUnit.SECONDS)
            .build()

        fun buildImmediateRequest() = OneTimeWorkRequestBuilder<OutboxRetryWorker>()
            .setConstraints(
                Constraints.Builder()
                    .setRequiredNetworkType(NetworkType.CONNECTED)
                    .build(),
            )
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, BACKOFF_DELAY_SECONDS, TimeUnit.SECONDS)
            .build()

        fun scheduleHourly(context: Context) {
            WorkManager.getInstance(context.applicationContext).enqueueUniquePeriodicWork(
                PERIODIC_WORK_NAME,
                ExistingPeriodicWorkPolicy.KEEP,
                buildHourlyRequest(),
            )
        }

        fun enqueueImmediate(context: Context) {
            WorkManager.getInstance(context.applicationContext).enqueueUniqueWork(
                IMMEDIATE_WORK_NAME,
                ExistingWorkPolicy.REPLACE,
                buildImmediateRequest(),
            )
        }
    }
}
