package app.morphe.manager.worker

import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.work.Constraints
import androidx.work.BackoffPolicy
import androidx.work.CoroutineWorker
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import app.morphe.manager.MainActivity
import app.morphe.manager.R
import app.morphe.manager.data.room.apps.installed.InstallType
import app.morphe.manager.data.room.remote.RemoteBuildJob
import app.morphe.manager.domain.installer.InstallResult
import app.morphe.manager.domain.installer.InstallerManager
import app.morphe.manager.domain.installer.SessionInstaller
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.domain.repository.InstalledAppRepository
import app.morphe.manager.notification.NotificationChannels
import app.morphe.manager.remote.MorphaApiException
import app.morphe.manager.remote.RemoteBuildRepository
import app.morphe.manager.remote.RemoteJob
import app.morphe.manager.remote.RemoteSigningChecker
import app.morphe.manager.remote.SigningCompatibility
import app.morphe.manager.util.LOG_TAG
import app.morphe.manager.util.PM
import kotlinx.coroutines.delay
import kotlinx.coroutines.CancellationException
import java.io.File
import java.util.concurrent.TimeUnit
import kotlin.time.Duration.Companion.seconds

/**
 * Watches active remote build jobs in the background after the user closes the app or when
 * [UpdateCheckWorker] automatically submits an update build.
 *
 * When a build finishes:
 * 1. Downloads and SHA-256-verifies the signed APK.
 * 2. Checks signing-certificate compatibility against any existing install.
 * 3. For auto-submitted builds with matching certificates, attempts a silent background update via
 *    Shizuku (if selected and ready) or Android's PackageInstaller session API
 *    (`USER_ACTION_NOT_REQUIRED`).
 * 4. Whenever silent update is not possible (or for manual detached builds), posts a notification
 *    that opens Morpha to install the completed build.
 */
class RemoteBuildWatchWorker(
    context: Context,
    params: WorkerParameters,
    private val prefs: PreferencesManager,
    private val remoteBuildRepository: RemoteBuildRepository,
    private val signingChecker: RemoteSigningChecker,
    private val installerManager: InstallerManager,
    private val sessionInstaller: SessionInstaller,
    private val installedAppRepository: InstalledAppRepository,
    private val pm: PM
) : CoroutineWorker(context, params) {

    override suspend fun doWork(): Result {
        isRunning = true
        try {
            val activeJobs = remoteBuildRepository.getPendingDelivery()
            if (activeJobs.isEmpty()) return Result.success()

            Log.d(LOG_TAG, "RemoteBuildWatchWorker: watching ${activeJobs.size} active remote build(s)")
            val deadline = System.currentTimeMillis() + MAX_WATCH_WINDOW_MS

            while (System.currentTimeMillis() < deadline) {
                val pending = remoteBuildRepository.getPendingDelivery()
                if (pending.isEmpty()) return Result.success()

                var retryNeeded = false
                for (tracked in pending) {
                    try {
                        val remote = remoteBuildRepository.refreshJob(tracked.jobId)
                        if (remote.isTerminal) {
                            handleCompletedJob(tracked, remote)
                            remoteBuildRepository.markDelivered(remote.id)
                        }
                    } catch (e: CancellationException) {
                        throw e
                    } catch (e: MorphaApiException) {
                        if (e.statusCode == 404 || e.statusCode == 410) {
                            remoteBuildRepository.markUnavailable(tracked.jobId, e.message.orEmpty())
                            notifyBuildStatus(tracked.jobId, "${tracked.packageName} build unavailable", e.message.orEmpty())
                        } else {
                            retryNeeded = true
                        }
                    } catch (e: Exception) {
                        Log.w(LOG_TAG, "RemoteBuildWatchWorker: completion will be retried", e)
                        retryNeeded = true
                    }
                }

                if (retryNeeded) return Result.retry()
                if (remoteBuildRepository.getPendingDelivery().isEmpty()) return Result.success()
                delay(WATCH_POLL_INTERVAL)
            }

            // Still running on the server after the watch window; reschedule to check again.
            return Result.retry()
        } finally {
            isRunning = false
        }
    }

    private suspend fun handleCompletedJob(tracked: RemoteBuildJob, remote: RemoteJob) {
        if (remote.isFailed || remote.isExpired) {
            val detail = remote.error?.takeIf { it.isNotBlank() } ?: "Build ${remote.status}"
            notifyBuildStatus(
                jobId = remote.id,
                title = "${tracked.packageName} remote build failed",
                text = detail
            )
            return
        }

        val result = checkNotNull(remote.result) { "Completed build ${remote.id} has no result metadata" }
        val apkFile = try {
            remoteBuildRepository.downloadSignedApk(remote)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            Log.e(LOG_TAG, "Failed to download completed build ${remote.id}", e)
            if (runAttemptCount >= 2) {
                notifyBuildStatus(
                    jobId = remote.id,
                    title = "${tracked.packageName} ${tracked.version} ready on server",
                    text = "Tap to open Morpha and download/install."
                )
            }
            throw e
        }

        val pkgInfo = pm.getPackageInfo(apkFile)
        val outputPackage = pkgInfo?.packageName ?: result.packageName
        val compat = signingChecker.checkInstalledCompatibility(outputPackage, result.signingCertificateSha256)

        if (compat is SigningCompatibility.Mismatch) {
            notifyBuildStatus(
                jobId = remote.id,
                title = "${tracked.packageName} ready (signing key differs)",
                text = "Existing install uses a different certificate. Open Morpha to review before installing."
            )
            return
        }

        // Attempt silent background update ONLY when an existing install matches the signing cert,
        // so background auto-update never silently re-installs an app the user uninstalled.
        val displayVersion = pkgInfo?.versionName?.takeIf { it.isNotBlank() } ?: result.version
        if (compat is SigningCompatibility.Matches &&
            tracked.autoSubmitted &&
            prefs.remoteAutoBuildEnabled.get()
        ) {
            val installedType = trySilentBackgroundInstall(apkFile, outputPackage, tracked)
            if (installedType != null) {
                remoteBuildRepository.markInstalled(remote.id)
                recordInstalledBuild(apkFile, outputPackage, displayVersion, tracked, installedType)
                notifyBuildStatus(
                    jobId = remote.id,
                    title = "Updated $outputPackage $displayVersion",
                    text = "Patched remotely and updated automatically."
                )
                return
            }
        }

        notifyBuildStatus(
            jobId = remote.id,
            title = "Build ready: $outputPackage $displayVersion",
            text = "Tap to install your remotely patched app."
        )
    }

    private suspend fun trySilentBackgroundInstall(
        apkFile: File,
        targetPackage: String,
        tracked: RemoteBuildJob
    ): InstallType? {
        val token = installerManager.getPreferredToken()
        return try {
            when (token) {
                InstallerManager.Token.Shizuku,
                InstallerManager.Token.ShizukuPlayStore -> {
                    val status = installerManager.shizukuStatus()
                    if (!status.running || !status.permissionGranted) {
                        return null
                    }
                    val res = if (token == InstallerManager.Token.ShizukuPlayStore) {
                        sessionInstaller.installShizukuAsPlayStore(apkFile, targetPackage)
                    } else {
                        sessionInstaller.installShizuku(apkFile, targetPackage)
                    }
                    if (res is InstallResult.Success) InstallType.SHIZUKU else null
                }

                InstallerManager.Token.Internal -> {
                    if (!sessionInstaller.canUpdateSilently(targetPackage)) {
                        return null
                    }
                    val res = sessionInstaller.installInternal(apkFile, silentOnly = true)
                    if (res is InstallResult.Success) InstallType.DEFAULT else null
                }

                else -> null
            }
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            Log.w(LOG_TAG, "Silent background update unavailable for ${tracked.packageName}; falling back to notification", e)
            null
        }
    }

    private suspend fun recordInstalledBuild(
        apkFile: File,
        outputPackage: String,
        installedVersion: String,
        tracked: RemoteBuildJob,
        installType: InstallType
    ) {
        runCatching {
            val selection = remoteBuildRepository.decodeSelectedPatches(tracked)
            val isClone = installedAppRepository.get(outputPackage)?.isClone
                ?: (outputPackage != tracked.packageName && !outputPackage.startsWith("app.morphe.android."))
            installedAppRepository.recordPatchedBuild(
                apk = apkFile,
                currentPackageName = outputPackage,
                originalPackageName = tracked.packageName,
                isClone = isClone,
                version = installedVersion,
                installType = installType,
                patchSelection = selection
            )
        }.onFailure {
            Log.w(LOG_TAG, "Failed to record auto-updated app ${tracked.packageName}", it)
        }
    }

    private fun notifyBuildStatus(jobId: String, title: String, text: String) {
        NotificationChannels.create(applicationContext)
        val intent = Intent(applicationContext, MainActivity::class.java).apply {
            action = MainActivity.ACTION_OPEN_REMOTE_BUILDS
            putExtra(MainActivity.EXTRA_REMOTE_JOB_ID, jobId)
            flags = Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP
        }
        val pendingIntent = PendingIntent.getActivity(
            applicationContext,
            jobId.hashCode(),
            intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val notification = NotificationCompat.Builder(applicationContext, NotificationChannels.PATCHING_RESULTS)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(title)
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText(text))
            .setAutoCancel(true)
            .setContentIntent(pendingIntent)
            .build()
        val manager = applicationContext.getSystemService(NotificationManager::class.java)
        manager?.notify(NOTIFICATION_BASE_ID + (jobId.hashCode() and 0x7FFF), notification)
    }

    companion object {
        internal const val WORK_NAME = "morpha_remote_build_watch"
        private const val NOTIFICATION_BASE_ID = 42_000
        private const val MAX_WATCH_WINDOW_MS = 8 * 60_000L
        private val WATCH_POLL_INTERVAL = 5.seconds

        @Volatile
        private var isRunning: Boolean = false

        fun schedule(context: Context, delaySeconds: Long = 0L) {
            val constraints = Constraints.Builder()
                .setRequiredNetworkType(NetworkType.CONNECTED)
                .build()
            val builder = OneTimeWorkRequestBuilder<RemoteBuildWatchWorker>()
                .setConstraints(constraints)
                .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS)
            if (delaySeconds > 0L) {
                builder.setInitialDelay(delaySeconds, TimeUnit.SECONDS)
            }
            // If a watcher is actively running in this process, append so we never interrupt an
            // in-flight APK download and still close the race if it is about to exit. Otherwise
            // replace any stale exponentially-backed-off or force-stopped work so new builds and
            // app restarts recover immediately instead of queuing behind an old backoff timer.
            val policy = if (isRunning) {
                ExistingWorkPolicy.APPEND_OR_REPLACE
            } else {
                ExistingWorkPolicy.REPLACE
            }
            WorkManager.getInstance(context).enqueueUniqueWork(
                WORK_NAME,
                policy,
                builder.build()
            )
        }
    }
}
