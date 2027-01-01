package app.morphe.manager.remote

import android.app.Application
import androidx.work.WorkManager
import app.morphe.manager.data.platform.Filesystem
import app.morphe.manager.data.room.remote.RemoteBuildJob
import app.morphe.manager.data.room.remote.RemoteBuildJobDao
import app.morphe.manager.util.PatchSelection
import app.morphe.manager.worker.RemoteBuildWatchWorker
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.withContext
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.Json
import java.io.File

/**
 * Coordinates remote build submission, status/history sync, log fetching, and verified signed APK
 * downloads between [MorphaServerClient] and local Room persistence ([RemoteBuildJobDao]).
 */
class RemoteBuildRepository(
    private val client: MorphaServerClient,
    private val jobDao: RemoteBuildJobDao,
    private val fs: Filesystem,
    private val json: Json,
    private val app: Application
) {
    private val downloadMutex = Mutex()
    fun observeJobs(): Flow<List<RemoteBuildJob>> = jobDao.getAllFlow()

    fun observeActiveJobs(): Flow<List<RemoteBuildJob>> = jobDao.getActiveFlow()

    fun observeJob(jobId: String): Flow<RemoteBuildJob?> = jobDao.getByIdFlow(jobId)

    suspend fun getJob(jobId: String): RemoteBuildJob? = jobDao.getById(jobId)

    suspend fun getActiveJobs(): List<RemoteBuildJob> = jobDao.getActive()

    suspend fun getLatestForPackage(packageName: String): RemoteBuildJob? =
        jobDao.getLatestForPackage(packageName)

    suspend fun getPendingDelivery(): List<RemoteBuildJob> = jobDao.getPendingDelivery()

    suspend fun markDelivered(jobId: String) = jobDao.markDelivered(jobId)

    suspend fun markUnavailable(jobId: String, message: String) {
        jobDao.getById(jobId)?.let {
            jobDao.upsert(it.copy(status = RemoteJob.STATUS_EXPIRED, error = message, deliveryPending = false))
        }
    }

    suspend fun submitBuild(
        request: RemoteBuildRequest,
        selectedPatches: PatchSelection = emptyMap(),
        sourceScope: Set<Int> = emptySet(),
        selectedByHand: Boolean = false,
        targetPackageName: String? = null,
        autoSubmitted: Boolean = false
    ): RemoteSubmitResponse {
        val response = client.submitBuild(request)
        val existing = jobDao.getById(response.job.id)
        val entity = toEntity(
            job = response.job,
            reused = response.reused,
            existing = existing,
            selectedPatches = selectedPatches,
            sourceScope = sourceScope,
            selectedByHand = selectedByHand,
            targetPackageName = targetPackageName,
            autoSubmitted = autoSubmitted
        )
        val alreadyDeliveredTerminal = response.reused &&
            existing != null &&
            !existing.deliveryPending &&
            response.job.isTerminal
        val shouldDeliver = !alreadyDeliveredTerminal
        jobDao.upsert(entity.copy(deliveryPending = shouldDeliver))
        // Persist the job before enqueuing durable observation. App startup also recovers any
        // pending row left between these operations by process death.
        if (shouldDeliver) {
            RemoteBuildWatchWorker.schedule(app)
        }
        return response
    }

    suspend fun refreshJob(jobId: String): RemoteJob {
        val remote = client.getBuild(jobId)
        val existing = jobDao.getById(jobId)
        if (existing != null) {
            updateRemoteState(remote)
        } else {
            jobDao.upsert(toEntity(job = remote, reused = false, existing = null))
        }
        return remote
    }

    suspend fun syncHistory(limit: Int = 50): List<RemoteJob> {
        val remoteList = client.listBuilds(limit = limit).jobs
        for (remote in remoteList) {
            val existing = jobDao.getById(remote.id)
            if (existing == null) {
                jobDao.upsert(toEntity(job = remote, reused = false, existing = null))
            } else {
                // Update only server-owned columns; a concurrent delivery must not be put back
                // in the queue (or a new submission removed) by a stale history snapshot.
                updateRemoteState(remote)
            }
        }
        return remoteList
    }

    private suspend fun updateRemoteState(remote: RemoteJob) = jobDao.updateState(
        jobId = remote.id,
        status = remote.status,
        stage = remote.stage,
        error = remote.error,
        resultJson = remote.result?.let { json.encodeToString(it) },
        appliedPatchesJson = remote.result?.appliedPatches?.let { json.encodeToString(it) },
        signingCertSha256 = remote.result?.signingCertificateSha256,
        updatedAt = remote.updatedAt.takeIf { it > 0L }?.times(1000L) ?: System.currentTimeMillis()
    )

    suspend fun fetchLogs(jobId: String, fromOffset: Long = 0L): RemoteLogChunk =
        client.fetchLogs(jobId, fromOffset)

    fun localApkFileFor(jobId: String): File = fs.remoteBuildsDir.resolve("$jobId.apk")

    suspend fun downloadSignedApk(
        job: RemoteJob,
        destination: File = localApkFileFor(job.id),
        onProgress: (bytesRead: Long, totalBytes: Long?) -> Unit = { _, _ -> }
    ): File = downloadMutex.withLock {
        val result = job.result ?: throw IllegalStateException("Build ${job.id} has no result metadata yet.")
        val canonical = localApkFileFor(job.id)
        val file = client.downloadApk(
            jobId = job.id,
            targetFile = canonical,
            expectedSha256 = result.sha256,
            onProgress = onProgress
        )
        jobDao.updateLocalApk(job.id, canonical.absolutePath)
        pruneCachedApks(keepJobId = job.id)
        if (destination.absolutePath != canonical.absolutePath) {
            withContext(Dispatchers.IO) {
                destination.parentFile?.mkdirs()
                file.copyTo(destination, overwrite = true)
            }
        }
        destination
    }

    /**
     * Bounds on-device remote APK cache growth over long-running auto-update use while preserving
     * the current job, any undelivered jobs, and the most recent downloaded APKs for offline reinstall.
     */
    private suspend fun pruneCachedApks(keepJobId: String, maxCachedApks: Int = 8) = withContext(Dispatchers.IO) {
        runCatching {
            val dir = fs.remoteBuildsDir
            val files = dir.listFiles { f -> f.isFile && f.name.endsWith(".apk") } ?: return@runCatching
            if (files.size <= maxCachedApks) return@runCatching
            val protectedNames = buildSet {
                add("$keepJobId.apk")
                jobDao.getPendingDelivery().forEach { add("${it.jobId}.apk") }
            }
            files.sortedByDescending { it.lastModified() }
                .drop(maxCachedApks)
                .filterNot { it.name in protectedNames }
                .forEach { old ->
                    old.delete()
                    File("${old.path}.part").delete()
                }
        }
    }

    suspend fun markInstalled(jobId: String) {
        jobDao.markInstalled(jobId)
        jobDao.markDelivered(jobId)
    }

    suspend fun deleteLocalRecord(jobId: String) {
        val existing = jobDao.getById(jobId)
        existing?.localApkPath?.let { path ->
            runCatching { File(path).delete() }
            runCatching { File("$path.part").delete() }
        }
        val canonical = localApkFileFor(jobId)
        runCatching { canonical.delete() }
        runCatching { File("${canonical.path}.part").delete() }
        jobDao.delete(jobId)
    }

    /**
     * Clears server-specific build history, pending watchers, and cached remote APKs when the user
     * switches to a different morpha-server URL. Tracked installed apps, patch sources, selections,
     * and options are preserved intact.
     */
    suspend fun clearLocalServerState() = downloadMutex.withLock {
        runCatching {
            WorkManager.getInstance(app).cancelUniqueWork(RemoteBuildWatchWorker.WORK_NAME)
        }
        val existingJobs = jobDao.getAll()
        withContext(Dispatchers.IO) {
            existingJobs.forEach { job ->
                job.localApkPath?.let { path ->
                    runCatching { File(path).delete() }
                    runCatching { File("$path.part").delete() }
                }
            }
            fs.remoteBuildsDir.listFiles()?.forEach { file ->
                if (file.isFile && (file.name.endsWith(".apk") || file.name.endsWith(".apk.part"))) {
                    runCatching { file.delete() }
                }
            }
        }
        jobDao.deleteAll()
    }

    fun decodeResult(entity: RemoteBuildJob): RemoteBuildResult? =
        entity.resultJson?.let { raw ->
            runCatching { json.decodeFromString<RemoteBuildResult>(raw) }.getOrNull()
        }

    fun decodeAppliedPatches(entity: RemoteBuildJob): List<String> =
        entity.appliedPatchesJson?.let { raw ->
            runCatching { json.decodeFromString<List<String>>(raw) }.getOrNull()
        }.orEmpty()

    fun decodeSelectedPatches(entity: RemoteBuildJob): PatchSelection =
        entity.selectedPatchesJson?.let { raw ->
            runCatching {
                json.decodeFromString<Map<Int, Set<String>>>(raw)
            }.getOrNull()
        }.orEmpty()

    fun decodeSourceScope(entity: RemoteBuildJob): Set<Int> =
        entity.sourceScopeJson?.let { raw ->
            runCatching { json.decodeFromString<Set<Int>>(raw) }.getOrNull()
        }.orEmpty()

    private fun toEntity(
        job: RemoteJob,
        reused: Boolean,
        existing: RemoteBuildJob?,
        selectedPatches: PatchSelection = emptyMap(),
        sourceScope: Set<Int> = emptySet(),
        selectedByHand: Boolean = existing?.selectedByHand ?: false,
        targetPackageName: String? = existing?.targetPackageName,
        autoSubmitted: Boolean = existing?.autoSubmitted ?: false
    ): RemoteBuildJob {
        val createdAtMs = job.createdAt.takeIf { it > 0L }?.times(1000L)
            ?: existing?.createdAt
            ?: System.currentTimeMillis()
        val updatedAtMs = job.updatedAt.takeIf { it > 0L }?.times(1000L)
            ?: System.currentTimeMillis()
        val encodedSelection = selectedPatches.takeIf { it.isNotEmpty() }
            ?.let { json.encodeToString(it) }
            ?: existing?.selectedPatchesJson
        val encodedScope = sourceScope.takeIf { it.isNotEmpty() }
            ?.let { json.encodeToString(it) }
            ?: existing?.sourceScopeJson

        return RemoteBuildJob(
            jobId = job.id,
            packageName = job.request.packageName,
            version = job.request.version,
            apkUrl = job.request.apk?.url.orEmpty(),
            apkSha256 = job.request.apk?.sha256,
            status = job.status,
            stage = job.stage,
            error = job.error,
            reused = reused,
            resultJson = job.result?.let { json.encodeToString(it) } ?: existing?.resultJson,
            appliedPatchesJson = job.result?.appliedPatches?.let { json.encodeToString(it) }
                ?: existing?.appliedPatchesJson,
            signingCertSha256 = job.result?.signingCertificateSha256 ?: existing?.signingCertSha256,
            localApkPath = existing?.localApkPath?.takeIf { File(it).isFile },
            selectedPatchesJson = encodedSelection,
            sourceScopeJson = encodedScope,
            selectedByHand = selectedByHand,
            targetPackageName = targetPackageName,
            autoSubmitted = autoSubmitted,
            createdAt = createdAtMs,
            updatedAt = updatedAtMs,
            installedAt = existing?.installedAt,
            deliveryPending = existing?.deliveryPending ?: false
        )
    }
}
