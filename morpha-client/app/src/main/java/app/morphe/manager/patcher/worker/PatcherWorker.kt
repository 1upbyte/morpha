/*
 * Copyright 2026 Morphe.
 * https://github.com/MorpheApp/morphe-manager
 *
 * Original hard forked code:
 * https://github.com/Jman-Github/Universal-ReVanced-Manager/blob/597b3173a004f5a9aae54326046dd7fd4c5b7777/app/src/main/java/app/revanced/manager/patcher/worker/PatcherWorker.kt
 *
 * See the included NOTICE file for GPLv3 Section 7 terms that apply to Morphe contributions.
 */

package app.morphe.manager.patcher.worker

import android.content.Context
import android.os.Build
import android.os.PowerManager
import android.util.Log
import androidx.work.ForegroundInfo
import androidx.work.WorkerParameters
import androidx.work.workDataOf
import app.morphe.manager.BuildConfig
import app.morphe.manager.R
import app.morphe.manager.domain.installer.InstallerManager
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.domain.worker.Worker
import app.morphe.manager.domain.worker.WorkerRepository
import app.morphe.manager.notification.OngoingContent
import app.morphe.manager.notification.PatchingNotifications
import app.morphe.manager.patcher.logger.Logger
import app.morphe.manager.patcher.patch.PatchSourceRef
import app.morphe.manager.remote.MorphaApiException
import app.morphe.manager.remote.RemoteBuildRepository
import app.morphe.manager.remote.RemoteBuildRequestBuilder
import app.morphe.manager.remote.RemoteBuildResult
import app.morphe.manager.remote.RemoteJob
import app.morphe.manager.remote.RemoteSigningChecker
import app.morphe.manager.remote.SigningCompatibility
import app.morphe.manager.service.ForegroundWork
import app.morphe.manager.ui.model.SelectedApp
import app.morphe.manager.ui.model.State
import app.morphe.manager.util.CompletionSound
import app.morphe.manager.util.LOG_TAG
import app.morphe.manager.util.Options
import app.morphe.manager.util.PM
import app.morphe.manager.util.PatchSelection
import app.morphe.manager.util.PatchSelectionUtils.restrictTo
import app.morphe.manager.util.truncateForWorkData
import app.morphe.patcher.PatcherTask
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import java.io.File
import kotlin.time.Duration.Companion.milliseconds

typealias ProgressEventHandler = (name: String?, state: State?, message: String?) -> Unit

/** Called from the threads of the patcher, so it must be thread-safe. */
typealias TaskProgressHandler = (task: PatcherTask, done: Long, total: Long) -> Unit

/**
 * Remote-only build worker backed by morpha-server.
 *
 * Performs zero on-device patching and never downloads unpatched APKs. Submits (or reconnects to)
 * a remote job on morpha-server, streams server stages and logs, downloads and SHA-256-verifies
 * the signed APK, and checks signing-certificate compatibility against any existing install.
 */
class PatcherWorker(
    context: Context,
    parameters: WorkerParameters,
    private val workerRepository: WorkerRepository,
    private val prefs: PreferencesManager,
    private val pm: PM,
    private val installerManager: InstallerManager,
    private val foregroundWork: ForegroundWork,
    private val requestBuilder: RemoteBuildRequestBuilder,
    private val remoteBuildRepository: RemoteBuildRepository,
    private val signingChecker: RemoteSigningChecker
) : Worker<PatcherWorker.Args>(context, parameters) {

    class Args(
        val input: SelectedApp,
        val output: String,
        val selectedPatches: PatchSelection,
        val options: Options,
        val logger: Logger,
        val onPatchCompleted: suspend () -> Unit,
        val onPatchFailed: (String) -> Unit,
        val onPatchingRestarted: suspend () -> Unit,
        val setInputFile: suspend (File, Boolean, Boolean) -> Unit,
        val onProgress: ProgressEventHandler,
        val onTaskProgress: TaskProgressHandler,
        val patchSources: List<PatchSourceRef> = emptyList(),
        val announceCompletion: Boolean = true,
        val queuePosition: Pair<Int, Int>? = null,
        val useMount: Boolean = false,
        val sourceScope: Set<Int> = emptySet(),
        val selectedByHand: Boolean = false,
        val targetPackageName: String? = null,
        val onRemoteJobId: (String) -> Unit = {},
        val onRemoteTotalPatches: (Int) -> Unit = {},
        val onRemoteBuildResult: (RemoteBuildResult, SigningCompatibility) -> Unit = { _, _ -> }
    ) {
        val packageName get() = input.packageName
    }

    private var queueLabel: String? = null

    @Volatile
    private var progress = progressContent()

    @Volatile
    private var ongoing: ForegroundWork.Hold? = null

    override suspend fun getForegroundInfo() = ForegroundInfo(
        PatchingNotifications.ONGOING_ID,
        PatchingNotifications.ongoing(applicationContext, progress),
        PatchingNotifications.foregroundServiceType
    )

    private fun progressContent(
        stepName: String? = null,
        patchProgress: Pair<Int, Int>? = null,
        contentText: String? = null
    ) = OngoingContent(
        title = stepName ?: applicationContext.getString(R.string.patcher_notification_title),
        text = contentText ?: queueLabel ?: applicationContext.getText(R.string.patcher_notification_text),
        live = true,
        patchProgress = patchProgress
    )

    private fun updateNotification(stepName: String?, contentText: String? = null) {
        val content = progressContent(stepName, null, contentText)
        progress = content
        ongoing?.update(content)
    }

    override suspend fun doWork(): Result {
        try {
            setForeground(getForegroundInfo())
        } catch (e: Exception) {
            Log.w(LOG_TAG, "Failed to promote remote build worker to foreground".logFmt(), e)
        }

        val wakeLock: PowerManager.WakeLock =
            (applicationContext.getSystemService(Context.POWER_SERVICE) as PowerManager)
                .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "$LOG_TAG::RemoteBuild")
                .apply {
                    @Suppress("WakelockTimeout")
                    acquire()
                }

        lateinit var args: Args
        val hold = foregroundWork.hold(progress).also { ongoing = it }
        return try {
            args = workerRepository.claimInput(this)
            queueLabel = args.queuePosition?.let { (position, total) ->
                applicationContext.getString(
                    R.string.batch_patch_progress_counter,
                    position.toString(),
                    total.toString()
                )
            }
            runRemoteBuild(args)
        } finally {
            wakeLock.release()
            hold.close()
        }
    }

    private suspend fun runRemoteBuild(args: Args): Result {
        var succeeded = false
        var autoInstallPending = false
        var currentStepRank = 0

        fun advanceToRank(targetRank: Int, runningLabel: String) {
            while (currentStepRank < targetRank) {
                args.onProgress(null, State.COMPLETED, null)
                currentStepRank++
            }
            args.onProgress(runningLabel, State.RUNNING, null)
            updateNotification(runningLabel)
        }

        return try {
            val remoteInput = args.input as? SelectedApp.Remote
                ?: throw IllegalStateException(
                    "Morpha performs remote builds only. Local on-device patching is disabled."
                )

            args.logger.info(
                "$LOG_WORKER_PREFIX_BUILD " +
                        "$LOG_WORKER_FIELD_MANAGER=${BuildConfig.VERSION_NAME} " +
                        "$LOG_WORKER_FIELD_NATIVE_LIBS=${prefs.stripUnusedNativeLibs.get()}"
            )
            args.logger.info(
                "$LOG_WORKER_PREFIX_STARTED ${System.currentTimeMillis()} " +
                        "$LOG_WORKER_FIELD_PACKAGE=${remoteInput.packageName} " +
                        "$LOG_WORKER_FIELD_VERSION=${remoteInput.version} " +
                        "$LOG_WORKER_FIELD_DEVICE=${Build.MANUFACTURER} " +
                        "$LOG_WORKER_FIELD_MODEL=${Build.MODEL}"
            )
            args.patchSources.forEach { source ->
                args.logger.info(
                    "$LOG_WORKER_PREFIX_SOURCE $LOG_WORKER_FIELD_NAME=\"${source.name}\" " +
                            "$LOG_WORKER_FIELD_VERSION=\"${source.version ?: "?"}\""
                )
            }

            // Step 0: Submit or reconnect to existing remote job.
            val initialJob: RemoteJob = if (!remoteInput.existingJobId.isNullOrBlank()) {
                val jobId = remoteInput.existingJobId
                args.onRemoteJobId(jobId)
                advanceToRank(0, "Reconnecting to remote build $jobId")
                args.logger.info("Reconnecting to remote build $jobId")
                remoteBuildRepository.refreshJob(jobId)
            } else {
                advanceToRank(0, "Submitting build to morpha-server")
                val restrictedOptions = args.options.restrictTo(args.selectedPatches)
                val request = requestBuilder.build(
                    packageName = remoteInput.packageName,
                    version = remoteInput.version,
                    selectedPatches = args.selectedPatches,
                    options = restrictedOptions,
                    versionCode = remoteInput.versionCode,
                    fallbackVersions = remoteInput.fallbackVersions
                )
                args.logger.info("Submitting remote build for ${request.packageName} ${request.version} (${request.patchBundles.sumOf { it.patches.size }} patches)")
                val response = remoteBuildRepository.submitBuild(
                    request = request,
                    selectedPatches = args.selectedPatches,
                    sourceScope = args.sourceScope,
                    selectedByHand = args.selectedByHand,
                    targetPackageName = args.targetPackageName,
                    autoSubmitted = false
                )
                args.onRemoteJobId(response.job.id)
                args.logger.info(
                    if (response.reused) {
                        "Reused existing remote build ${response.job.id} (status=${response.job.status})"
                    } else {
                        "Queued remote build ${response.job.id}"
                    }
                )
                response.job
            }

            var job = initialJob
            var logOffset = 0L
            var lastStage = ""
            val totalRequestedPatches = args.selectedPatches.values.sumOf { it.size }
                .takeIf { it > 0 }
                ?: initialJob.request.patchBundles.sumOf { it.patches.size }
            if (totalRequestedPatches > 0) {
                args.onRemoteTotalPatches(totalRequestedPatches)
            }
            var reportedCompletedPatches = 0
            var reportedDecodePrep = false

            fun isHarmlessCliBoilerplateWarning(trimmed: String): Boolean =
                trimmed.startsWith("WARN: Morphe data root falling back") ||
                    trimmed.startsWith("WARN: Options file is out of date") ||
                    trimmed.startsWith("WARN: Use --options-update") ||
                    (trimmed.startsWith("WARN:  ") && trimmed.contains(" has new options:")) ||
                    trimmed.startsWith("WARN:   Use --options-update")

            suspend fun drainRemoteLogs(jobId: String) {
                runCatching {
                    val chunk = remoteBuildRepository.fetchLogs(jobId, logOffset)
                    if (chunk.available && chunk.nextOffset > logOffset) {
                        logOffset = chunk.nextOffset
                        chunk.text.lineSequence().forEach { line ->
                            if (line.isNotEmpty()) {
                                val trimmed = line.trimStart()
                                when {
                                    trimmed.startsWith("ERROR:") || trimmed.startsWith("SEVERE:") ->
                                        args.logger.error("[server] $line")
                                    (trimmed.startsWith("WARN:") || trimmed.startsWith("WARNING:")) &&
                                        !isHarmlessCliBoilerplateWarning(trimmed) ->
                                        args.logger.warn("[server] $line")
                                    trimmed.startsWith("DEBUG:") ->
                                        args.logger.trace("[server] $line")
                                    else ->
                                        args.logger.info("[server] $line")
                                }
                                // Map Morphe CLI milestones to PatcherTask progress so the UI
                                // progress ring advances smoothly instead of jumping at completion.
                                when {
                                    trimmed.startsWith("INFO: Building instruction indexes") -> {
                                        args.onTaskProgress(PatcherTask.DECODING_DEX, 1, 1)
                                        args.onTaskProgress(PatcherTask.INDEXING_CLASSES, 1, 1)
                                    }
                                    trimmed.startsWith("INFO: Decoding resources") ||
                                        trimmed.startsWith("INFO: Decoding all resources") -> {
                                        args.onTaskProgress(PatcherTask.EXTRACTING_RESOURCES, 1, 1)
                                        args.onTaskProgress(PatcherTask.DECODING_RESOURCES, 1, 1)
                                        reportedDecodePrep = true
                                    }
                                    trimmed.startsWith("INFO: Applied:") ||
                                        (trimmed.startsWith("INFO: ") && trimmed.endsWith(" succeeded")) -> {
                                        if (!reportedDecodePrep) {
                                            args.onTaskProgress(PatcherTask.DECODING_DEX, 1, 1)
                                            args.onTaskProgress(PatcherTask.EXTRACTING_RESOURCES, 1, 1)
                                            args.onTaskProgress(PatcherTask.DECODING_RESOURCES, 1, 1)
                                            args.onTaskProgress(PatcherTask.INDEXING_CLASSES, 1, 1)
                                            reportedDecodePrep = true
                                        }
                                        if (reportedCompletedPatches < totalRequestedPatches) {
                                            reportedCompletedPatches++
                                            args.onPatchCompleted()
                                        }
                                    }
                                    trimmed.startsWith("INFO: Rebuilding APK") -> {
                                        advanceToRank(3, "Rebuilding APK on remote builder")
                                    }
                                    trimmed.startsWith("INFO: Compiling patched dex") -> {
                                        advanceToRank(3, "Compiling DEX on remote builder")
                                        args.onTaskProgress(PatcherTask.COMPILING_DEX, 1, 1)
                                    }
                                    trimmed.startsWith("INFO: Compiling modified resources") -> {
                                        advanceToRank(3, "Compiling resources on remote builder")
                                        args.onTaskProgress(PatcherTask.COMPILING_RESOURCES, 1, 1)
                                    }
                                    trimmed.startsWith("INFO: Writing resource APK") ||
                                        trimmed.startsWith("INFO: Saved to /work/unsigned.apk") -> {
                                        args.onTaskProgress(PatcherTask.WRITING_APK, 1, 1)
                                    }
                                }
                            }
                        }
                    }
                }
            }

            fun reportStage(current: RemoteJob) {
                val stageKey = "${current.status}:${current.stage}"
                if (stageKey == lastStage) return
                lastStage = stageKey
                when {
                    current.status == RemoteJob.STATUS_QUEUED -> {
                        advanceToRank(0, "Queued on remote builder")
                        args.logger.info("Remote build status: queued")
                    }
                    current.stage == RemoteJob.STAGE_DOWNLOADING_APK -> {
                        advanceToRank(1, "Remote builder downloading APK")
                        args.logger.info("Remote stage: downloading_apk")
                    }
                    current.stage == RemoteJob.STAGE_DOWNLOADING_PATCHES -> {
                        advanceToRank(1, "Remote builder downloading patch bundles")
                        args.logger.info("Remote stage: downloading_patches")
                    }
                    current.stage == RemoteJob.STAGE_PATCHING -> {
                        advanceToRank(2, "Patching on remote builder")
                        args.logger.info("Remote stage: patching")
                    }
                    current.stage == RemoteJob.STAGE_SIGNING -> {
                        advanceToRank(3, "Signing on remote builder")
                        args.logger.info("Remote stage: signing")
                    }
                    current.isActive -> {
                        advanceToRank(2, "Running on remote builder")
                    }
                }
            }

            // Poll until terminal state while tailing remote build logs.
            var transientFailures = 0
            while (job.isActive) {
                reportStage(job)
                drainRemoteLogs(job.id)
                delay(POLL_INTERVAL)
                job = try {
                    val refreshed = remoteBuildRepository.refreshJob(job.id)
                    transientFailures = 0
                    refreshed
                } catch (e: CancellationException) {
                    throw e
                } catch (e: MorphaApiException) {
                    if (e.statusCode in 400..499) throw e
                    transientFailures++
                    args.logger.warn("Transient server error (${e.serverMessage}); retrying...")
                    if (transientFailures >= MAX_TRANSIENT_POLL_ERRORS) throw e
                    delay(POLL_RETRY_BACKOFF)
                    job
                } catch (e: Exception) {
                    transientFailures++
                    args.logger.warn("Network interruption while polling (${e.message}); retrying...")
                    if (transientFailures >= MAX_TRANSIENT_POLL_ERRORS) throw e
                    delay(POLL_RETRY_BACKOFF)
                    job
                }
            }

            // Fetch any remaining server logs once terminal.
            drainRemoteLogs(job.id)

            if (job.isFailed) {
                val reason = job.error?.takeIf { it.isNotBlank() } ?: "Remote build failed"
                args.logger.error("Remote build failed: $reason")
                runCatching { remoteBuildRepository.markDelivered(job.id) }
                args.onProgress(null, State.FAILED, reason)
                return Result.failure(workDataOf(FAILURE_MESSAGE_KEY to reason.truncateForWorkData()))
            }

            if (job.isExpired) {
                val reason = job.error?.takeIf { it.isNotBlank() }
                    ?: "Remote build expired on the server before download. Submit a new build."
                args.logger.error(reason)
                runCatching { remoteBuildRepository.markDelivered(job.id) }
                args.onProgress(null, State.FAILED, reason)
                return Result.failure(workDataOf(FAILURE_MESSAGE_KEY to reason.truncateForWorkData()))
            }

            val result = job.result
                ?: throw IllegalStateException("Server reported succeeded without build result metadata.")

            args.logger.info(
                "Remote build succeeded: ${result.packageName} ${result.version}, " +
                        "${result.appliedPatches.size} applied patches, sha256=${result.sha256.take(12)}..."
            )
            val targetCompleted = result.appliedPatches.size.coerceAtMost(totalRequestedPatches)
            repeat((targetCompleted - reportedCompletedPatches).coerceAtLeast(0)) {
                reportedCompletedPatches++
                args.onPatchCompleted()
            }

            // Step 4: Download & verify signed APK from morpha-server (resuming via Range on transient network blips).
            advanceToRank(4, "Downloading & verifying signed APK")
            val outputFile = File(args.output)
            var downloadAttempts = 0
            while (true) {
                try {
                    remoteBuildRepository.downloadSignedApk(
                        job = job,
                        destination = outputFile,
                        onProgress = { read, total ->
                            if (total != null && total > 0L) {
                                val pct = ((read * 100L) / total).toInt().coerceIn(0, 100)
                                updateNotification("Downloading signed APK", "$pct%")
                            }
                        }
                    )
                    break
                } catch (e: CancellationException) {
                    throw e
                } catch (e: MorphaApiException) {
                    if (e.statusCode in 400..499) throw e
                    downloadAttempts++
                    if (downloadAttempts >= MAX_TRANSIENT_DOWNLOAD_RETRIES) throw e
                    args.logger.warn("Transient download error (${e.serverMessage}); resuming...")
                    delay(POLL_RETRY_BACKOFF)
                } catch (e: java.io.IOException) {
                    downloadAttempts++
                    if (downloadAttempts >= MAX_TRANSIENT_DOWNLOAD_RETRIES) throw e
                    args.logger.warn("Network interruption while downloading signed APK (${e.message}); resuming...")
                    delay(POLL_RETRY_BACKOFF)
                }
            }
            args.logger.info("Downloaded and verified signed APK (${outputFile.length()} bytes)")

            // Check signing certificate compatibility against any currently installed package.
            val outputPackageName = pm.getPackageInfo(outputFile)?.packageName ?: result.packageName
            val signingCompat = signingChecker.checkInstalledCompatibility(
                packageName = outputPackageName,
                buildCertificateSha256 = result.signingCertificateSha256
            )
            if (signingCompat is SigningCompatibility.Mismatch) {
                args.logger.warn(
                    "Signing certificate mismatch for $outputPackageName: " +
                            "installed=${signingCompat.installedSha256.take(12)}..., " +
                            "remote=${signingCompat.buildSha256.take(12)}..."
                )
            }
            args.onRemoteBuildResult(result, signingCompat)

            // Mark delivered in the background watch queue since foreground observation handled download.
            runCatching { remoteBuildRepository.markDelivered(job.id) }

            // Mark all steps complete.
            while (currentStepRank <= 4) {
                args.onProgress(null, State.COMPLETED, null)
                currentStepRank++
            }

            autoInstallPending = signingCompat !is SigningCompatibility.Mismatch &&
                    installerManager.autoInstallAllowed(outputPackageName, mount = false)
            succeeded = true
            Result.success()
        } catch (e: CancellationException) {
            Log.i(LOG_TAG, "Remote build observation stopped locally (server job continues)".logFmt())
            throw e
        } catch (e: Exception) {
            if (isStopped) throw CancellationException("Worker stopped", e)
            Log.e(LOG_TAG, "Remote build failed".logFmt(), e)
            val message = e.message?.takeIf { it.isNotBlank() } ?: e.stackTraceToString()
            args.logger.error(message)
            args.onProgress(null, State.FAILED, message)
            Result.failure(workDataOf(FAILURE_MESSAGE_KEY to message.truncateForWorkData()))
        } finally {
            if (!isStopped && args.announceCompletion) {
                CompletionSound.announce(
                    context = applicationContext,
                    prefs = prefs,
                    succeeded = succeeded,
                    postNotification = !(succeeded && autoInstallPending)
                ) { silent ->
                    PatchingNotifications.showPatchResult(applicationContext, succeeded, silent)
                }
            }
        }
    }

    companion object {
        private const val LOG_PREFIX = "[RemoteWorker]"
        private fun String.logFmt() = "$LOG_PREFIX $this"

        private val POLL_INTERVAL = 1500.milliseconds
        private val POLL_RETRY_BACKOFF = 3000.milliseconds
        private const val MAX_TRANSIENT_POLL_ERRORS = 20
        private const val MAX_TRANSIENT_DOWNLOAD_RETRIES = 3

        fun stopCompletionSound() = CompletionSound.stop()

        const val FAILURE_MESSAGE_KEY = "failure_message"

        const val RUNTIME_JVM = "jvm"
        const val RUNTIME_ART = "art"

        const val LOG_WORKER_PREFIX_STARTED = "Patching started at"
        const val LOG_WORKER_PREFIX_SUCCEEDED = "Patching succeeded:"
        const val LOG_WORKER_PREFIX_DEVICE = "Device:"
        const val LOG_WORKER_PREFIX_RUNTIME = "Runtime:"
        const val LOG_WORKER_PREFIX_SOURCE = "Source:"
        const val LOG_WORKER_PREFIX_BUILD = "Build:"

        const val LOG_WORKER_FIELD_PACKAGE = "pkg"
        const val LOG_WORKER_FIELD_INPUT = "input"
        const val LOG_WORKER_FIELD_SPLIT = "split"
        const val LOG_WORKER_FIELD_ARCH = "arch"
        const val LOG_WORKER_FIELD_PATCHES = "patches"
        const val LOG_WORKER_FIELD_DEVICE = "device"
        const val LOG_WORKER_FIELD_MODEL = "model"
        const val LOG_WORKER_FIELD_OUTPUT = "output"
        const val LOG_WORKER_FIELD_NAME = "name"
        const val LOG_WORKER_FIELD_VERSION = "version"
        const val LOG_WORKER_FIELD_MANAGER = "manager"
        const val LOG_WORKER_FIELD_PATCHER = "patcher"
        const val LOG_WORKER_FIELD_NATIVE_LIBS = "nativeLibs"
        const val LOG_WORKER_FIELD_SIZE = "size"
        const val LOG_WORKER_FIELD_MEMORY_LIMIT = "memoryLimit"
        const val LOG_WORKER_FIELD_ELAPSED = "elapsed"
        const val LOG_WORKER_FIELD_ANDROID = "android"
        const val LOG_WORKER_FIELD_API = "api"
        const val LOG_WORKER_FIELD_RAM_AVAIL = "ramAvail"
        const val LOG_WORKER_FIELD_RAM_TOTAL = "ramTotal"
        const val LOG_WORKER_FIELD_STORAGE_AVAIL = "storageAvail"
        const val LOG_WORKER_FIELD_STORAGE_TOTAL = "storageTotal"
    }
}
