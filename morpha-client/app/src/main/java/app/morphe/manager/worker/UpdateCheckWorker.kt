/*
 * Copyright 2026 Morphe.
 * https://github.com/MorpheApp/morphe-manager
 */

package app.morphe.manager.worker

import android.content.Context
import android.util.Log
import androidx.work.*
import app.morphe.manager.BuildConfig
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.domain.repository.ManagerUpdateRepository
import app.morphe.manager.domain.repository.PatchBundleRepository
import app.morphe.manager.notification.UpdateNotifications
import app.morphe.manager.remote.RemoteAutoUpdateCoordinator
import app.morphe.manager.util.LOG_TAG
import app.morphe.manager.util.normalizeVersion
import java.util.concurrent.TimeUnit

/**
 * WorkManager worker that periodically checks for updates in the background.
 *
 * Checks for:
 * - Patch bundle updates (downloading updated remote bundle metadata when auto-build is enabled)
 * - Outdated tracked apps -> automatically submits remote builds on morpha-server when opt-out
 *   [PreferencesManager.remoteAutoBuildEnabled] is enabled, then hands off watching/installing to
 *   [RemoteBuildWatchWorker].
 */
class UpdateCheckWorker(
    context: Context,
    params: WorkerParameters,
    private val prefs: PreferencesManager,
    private val managerUpdateRepository: ManagerUpdateRepository,
    private val patchBundleRepository: PatchBundleRepository,
    private val notificationManager: UpdateNotifications,
    private val remoteAutoUpdateCoordinator: RemoteAutoUpdateCoordinator
) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val notificationsEnabled = prefs.backgroundUpdateNotifications.get()
        val autoBuildEnabled = prefs.remoteAutoBuildEnabled.get()
        if (!notificationsEnabled && !autoBuildEnabled) {
            Log.d(LOG_TAG, "UpdateCheckWorker: both notifications and auto-build disabled, skipping")
            return Result.success()
        }

        Log.d(LOG_TAG, "UpdateCheckWorker: starting background update check (autoBuild=$autoBuildEnabled)")

        return try {
            if (notificationsEnabled) {
                checkForManagerUpdate()
            }
            if (autoBuildEnabled) {
                // Pull fresh remote patch bundle metadata so update detection & auto-builds use
                // the latest patch release and compatible versions.
                runCatching { patchBundleRepository.updateCheckAndAwait(reportUpToDate = false) }
                val submitted = remoteAutoUpdateCoordinator.checkAndSubmitUpdates()
                Log.d(LOG_TAG, "UpdateCheckWorker: auto-submitted $submitted remote build(s)")
            } else if (notificationsEnabled) {
                checkForBundleUpdate()
            }
            Log.d(LOG_TAG, "UpdateCheckWorker: background update check completed")
            Result.success()
        } catch (e: Exception) {
            Log.e(LOG_TAG, "UpdateCheckWorker: failed to check for updates", e)
            Result.retry()
        }
    }

    private suspend fun checkForManagerUpdate() {
        val update = runCatching {
            managerUpdateRepository.refresh()
        }.getOrNull() ?: return

        val newVersion = update.version.normalizeVersion()
        Log.d(LOG_TAG, "UpdateCheckWorker: manager update available (${BuildConfig.VERSION_NAME} -> $newVersion)")
        notificationManager.showManagerUpdateNotification(newVersion)
    }

    private suspend fun checkForBundleUpdate() {
        val update = patchBundleRepository.checkForBundleUpdatesQuiet()

        if (update != null) {
            Log.d(LOG_TAG, "UpdateCheckWorker: patch bundle update available (${update.version})")
            notificationManager.showBundleUpdateNotification(update.version, update.bundleUid)
        } else {
            Log.d(LOG_TAG, "UpdateCheckWorker: patch bundles are up to date")
        }
    }

    companion object {
        const val WORK_NAME = "morphe_update_check"

        fun schedule(
            context: Context,
            interval: ScheduleInterval = ScheduleInterval.DAILY,
            reschedule: Boolean = false
        ) {
            val constraints = Constraints.Builder()
                .setRequiredNetworkType(NetworkType.CONNECTED)
                .build()

            val request = PeriodicWorkRequestBuilder<UpdateCheckWorker>(
                interval.minutes, TimeUnit.MINUTES
            )
                .setConstraints(constraints)
                .setInitialDelay(interval.minutes, TimeUnit.MINUTES)
                .build()

            val policy = if (reschedule) {
                ExistingPeriodicWorkPolicy.UPDATE
            } else {
                ExistingPeriodicWorkPolicy.KEEP
            }

            WorkManager.getInstance(context).enqueueUniquePeriodicWork(
                WORK_NAME,
                policy,
                request
            )

            Log.d(LOG_TAG, "UpdateCheckWorker: periodic update check scheduled (every ${interval.minutes}m / ${interval.name}, policy=$policy)")
        }

        fun cancel(context: Context) {
            WorkManager.getInstance(context).cancelUniqueWork(WORK_NAME)
            Log.d(LOG_TAG, "UpdateCheckWorker: periodic update check cancelled")
        }
    }
}
