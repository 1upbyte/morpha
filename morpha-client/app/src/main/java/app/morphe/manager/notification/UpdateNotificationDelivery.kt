/*
 * Copyright 2026 Morphe.
 * https://github.com/MorpheApp/morphe-manager
 */

package app.morphe.manager.notification

import android.app.Application
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.worker.UpdateCheckWorker

/**
 * Schedules periodic background update checks via [UpdateCheckWorker].
 *
 * Morpha uses WorkManager directly (without Firebase Cloud Messaging) so both update notifications
 * and automatic remote builds run reliably across all devices.
 */
class UpdateNotificationDelivery(
    private val app: Application,
    private val prefs: PreferencesManager
) {
    /** Morpha always schedules WorkManager checks rather than relying on upstream FCM topics. */
    val hasGms: Boolean = false

    suspend fun sync(reschedule: Boolean = false) {
        val enabled = prefs.backgroundUpdateNotifications.get() || prefs.remoteAutoBuildEnabled.get()
        if (enabled) {
            UpdateCheckWorker.schedule(app, prefs.updateCheckInterval.get(), reschedule = reschedule)
        } else {
            UpdateCheckWorker.cancel(app)
        }
    }
}
