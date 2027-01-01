package app.morphe.manager.ui.viewmodel

import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.morphe.manager.data.room.remote.RemoteBuildJob
import app.morphe.manager.domain.repository.InstalledAppRepository
import app.morphe.manager.domain.repository.PatchBundleRepository
import app.morphe.manager.domain.repository.PatchOptionsRepository
import app.morphe.manager.remote.RemoteBuildRepository
import app.morphe.manager.remote.RemoteBuildResult
import app.morphe.manager.remote.RemoteCredentialsStore
import app.morphe.manager.remote.RemoteSigningChecker
import app.morphe.manager.remote.SigningCompatibility
import app.morphe.manager.remote.sha256File
import app.morphe.manager.ui.model.SelectedApp
import app.morphe.manager.ui.model.navigation.Patcher
import app.morphe.manager.ui.model.patchDeclaresPackageName
import app.morphe.manager.ui.model.producesClone
import app.morphe.manager.util.Options
import app.morphe.manager.util.PM
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File

class RemoteBuildsViewModel(
    private val remoteBuildRepository: RemoteBuildRepository,
    private val credentialsStore: RemoteCredentialsStore,
    private val signingChecker: RemoteSigningChecker,
    private val installedAppRepository: InstalledAppRepository,
    private val patchBundleRepository: PatchBundleRepository,
    private val patchOptionsRepository: PatchOptionsRepository,
    private val pm: PM
) : ViewModel() {

    private val signingRefreshTrigger = MutableStateFlow(0L)
    private var syncJob: Job? = null
    private var syncGeneration: Long = 0L

    val jobs: StateFlow<List<RemoteBuildJob>> = remoteBuildRepository.observeJobs()
        .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyList())

    /** Cached off-main-thread signing compatibility per succeeded job ID. */
    val signingCompatByJobId: StateFlow<Map<String, SigningCompatibility>> =
        combine(jobs, signingRefreshTrigger) { list, _ -> list }
            .map { list ->
                withContext(Dispatchers.IO) {
                    list.filter { it.isSucceeded }
                        .associate { it.jobId to signingCompatibility(it) }
                }
            }
            .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyMap())

    val isServerConfiguredFlow: StateFlow<Boolean> = credentialsStore.endpointFlow
        .map { it.isConfigured }
        .distinctUntilChanged()
        .stateIn(viewModelScope, SharingStarted.Eagerly, credentialsStore.currentEndpointBlocking().isConfigured)

    var syncing by mutableStateOf(false)
        private set

    var syncError by mutableStateOf<String?>(null)
        private set

    var busyJobId by mutableStateOf<String?>(null)
        private set

    var actionError by mutableStateOf<String?>(null)
        private set

    var actionNotice by mutableStateOf<String?>(null)
        private set

    var viewingLogsJobId by mutableStateOf<String?>(null)
        private set

    var viewingLogsText by mutableStateOf<String?>(null)
        private set

    var loadingLogs by mutableStateOf(false)
        private set

    var signingWarning by mutableStateOf<Pair<RemoteBuildJob, SigningCompatibility.Mismatch>?>(null)
        private set

    val isServerConfigured: Boolean
        get() = isServerConfiguredFlow.value

    init {
        viewModelScope.launch {
            credentialsStore.endpointFlow
                .distinctUntilChanged()
                .collect { endpoint ->
                    if (endpoint.isConfigured) {
                        syncHistory(force = true)
                    } else {
                        syncGeneration++
                        syncJob?.cancel()
                        syncing = false
                        syncError = null
                    }
                }
        }
    }

    fun syncHistory(force: Boolean = false) {
        if (syncing && !force) return
        syncJob?.cancel()
        val generation = ++syncGeneration
        syncJob = viewModelScope.launch {
            syncing = true
            syncError = null
            try {
                remoteBuildRepository.syncHistory(limit = 50)
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (syncGeneration == generation) {
                    syncError = e.message ?: "Failed to sync remote builds."
                }
            } finally {
                if (syncGeneration == generation) {
                    syncing = false
                }
            }
        }
    }

    fun decodeResult(job: RemoteBuildJob): RemoteBuildResult? =
        remoteBuildRepository.decodeResult(job)

    fun decodeAppliedPatches(job: RemoteBuildJob): List<String> =
        remoteBuildRepository.decodeAppliedPatches(job)

    fun displayVersion(job: RemoteBuildJob): String =
        decodeResult(job)?.version?.takeIf { it.isNotBlank() } ?: job.version

    fun signingCompatibility(job: RemoteBuildJob): SigningCompatibility {
        val cert = job.signingCertSha256 ?: return SigningCompatibility.NotInstalled
        val localPkg = job.localApkPath
            ?.takeIf { it.isNotBlank() }
            ?.let(::File)
            ?.takeIf { it.isFile }
            ?.let { pm.getPackageInfo(it)?.packageName }
        val targetPkg = localPkg ?: decodeResult(job)?.packageName ?: job.targetPackageName ?: job.packageName
        return signingChecker.checkInstalledCompatibility(targetPkg, cert)
    }

    private suspend fun loadSavedOptions(job: RemoteBuildJob): Options = withContext(Dispatchers.IO) {
        val bundlePatches = patchBundleRepository.allBundlesInfoFlow.first()
            .mapValues { (_, info) -> info.patches.associateBy { it.name } }
        val targetKey = job.targetPackageName?.takeIf { it.isNotBlank() } ?: job.packageName
        patchOptionsRepository.getAllOptionsForPackage(targetKey, bundlePatches)
            .ifEmpty {
                if (targetKey != job.packageName) {
                    patchOptionsRepository.getAllOptionsForPackage(job.packageName, bundlePatches)
                } else emptyMap()
            }
    }

    suspend fun buildReconnectParams(job: RemoteBuildJob): Patcher.ViewModelParams {
        val selected = remoteBuildRepository.decodeSelectedPatches(job)
        val scope = remoteBuildRepository.decodeSourceScope(job)
        val options = loadSavedOptions(job)
        return Patcher.ViewModelParams(
            selectedApp = SelectedApp.Remote(
                packageName = job.packageName,
                version = job.version,
                existingJobId = job.jobId
            ),
            selectedPatches = selected,
            options = options,
            selectedByHand = job.selectedByHand,
            sourceScope = scope,
            targetPackageName = job.targetPackageName
        )
    }

    fun canRetry(job: RemoteBuildJob): Boolean =
        (job.isFailed || job.isExpired) && remoteBuildRepository.decodeSelectedPatches(job).isNotEmpty()

    suspend fun buildRetryParams(job: RemoteBuildJob): Patcher.ViewModelParams {
        val selected = remoteBuildRepository.decodeSelectedPatches(job)
        val scope = remoteBuildRepository.decodeSourceScope(job)
        val options = loadSavedOptions(job)
        return Patcher.ViewModelParams(
            selectedApp = SelectedApp.Remote(
                packageName = job.packageName,
                version = job.version,
                existingJobId = null
            ),
            selectedPatches = selected,
            options = options,
            selectedByHand = job.selectedByHand,
            sourceScope = scope,
            targetPackageName = job.targetPackageName
        )
    }

    fun openLogs(jobId: String) {
        viewingLogsJobId = jobId
        viewingLogsText = null
        loadingLogs = true
        viewModelScope.launch {
            try {
                val chunk = remoteBuildRepository.fetchLogs(jobId, fromOffset = 0L)
                viewingLogsText = if (!chunk.available || chunk.text.isBlank()) {
                    "(No build logs available yet on server.)"
                } else {
                    chunk.text
                }
            } catch (e: Exception) {
                viewingLogsText = "Failed to fetch logs: ${e.message}"
            } finally {
                loadingLogs = false
            }
        }
    }

    fun closeLogs() {
        viewingLogsJobId = null
        viewingLogsText = null
    }

    fun dismissSigningWarning() {
        signingWarning = null
    }

    fun clearActionError() {
        actionError = null
    }

    fun clearActionNotice() {
        actionNotice = null
    }

    fun onInstallStateChanged(state: InstallViewModel.InstallState) {
        when (state) {
            is InstallViewModel.InstallState.Installed -> {
                busyJobId = null
                actionError = null
                actionNotice = "Installed ${state.packageName}"
                signingRefreshTrigger.value++
            }
            is InstallViewModel.InstallState.Error -> {
                busyJobId = null
                actionError = state.message
            }
            is InstallViewModel.InstallState.Conflict -> {
                busyJobId = null
            }
            is InstallViewModel.InstallState.Ready -> {
                busyJobId = null
            }
            is InstallViewModel.InstallState.Installing -> Unit
        }
    }

    fun downloadAndInstall(
        job: RemoteBuildJob,
        installViewModel: InstallViewModel,
        ignoreSigningWarning: Boolean = false
    ) {
        if (busyJobId != null) return
        signingWarning = null
        actionError = null
        actionNotice = null
        busyJobId = job.jobId
        viewModelScope.launch {
            var installStarted = false
            try {
                if (!ignoreSigningWarning) {
                    val compat = withContext(Dispatchers.IO) { signingCompatibility(job) }
                    if (compat is SigningCompatibility.Mismatch) {
                        signingWarning = job to compat
                        return@launch
                    }
                }
                // Reuse already-downloaded, SHA-256-verified local APK so installing works offline
                // and even after morpha-server expires the remote output.
                val expectedSha = decodeResult(job)?.sha256
                val cachedLocal = job.localApkPath?.let(::File)?.takeIf { file ->
                    file.isFile && (expectedSha.isNullOrBlank() || withContext(Dispatchers.IO) {
                        runCatching { sha256File(file).equals(expectedSha, ignoreCase = true) }.getOrDefault(false)
                    })
                }
                val apkFile: File = if (cachedLocal != null) {
                    cachedLocal
                } else {
                    val remoteJob = remoteBuildRepository.refreshJob(job.jobId)
                    if (!remoteJob.isSucceeded) {
                        actionError = remoteJob.error ?: "Build is not ready (${remoteJob.status})."
                        return@launch
                    }
                    remoteBuildRepository.downloadSignedApk(remoteJob)
                }
                val pkgInfo = withContext(Dispatchers.IO) { pm.getPackageInfo(apkFile) }
                val outputPkg = pkgInfo?.packageName ?: decodeResult(job)?.packageName ?: job.packageName
                val actualVersion = pkgInfo?.versionName?.takeIf { it.isNotBlank() } ?: displayVersion(job)
                val selected = remoteBuildRepository.decodeSelectedPatches(job)
                val bundles = patchBundleRepository.scopedBundleInfoFlow(
                    packageName = job.packageName,
                    version = actualVersion,
                    versionCode = null
                ).first()
                installStarted = true
                installViewModel.install(
                    outputFile = apkFile,
                    originalPackageName = job.packageName,
                    onPersistApp = { currentPkg, installType ->
                        withContext(Dispatchers.IO) {
                            val targetPkg = currentPkg ?: outputPkg
                            val isClone = producesClone(
                                originalPackageName = job.packageName,
                                resultPackageName = targetPkg,
                                selection = selected,
                                declaresPackageName = bundles::patchDeclaresPackageName
                            )
                            installedAppRepository.recordPatchedBuild(
                                apk = apkFile,
                                currentPackageName = targetPkg,
                                originalPackageName = job.packageName,
                                isClone = isClone,
                                version = actualVersion,
                                installType = installType,
                                patchSelection = selected
                            )
                            remoteBuildRepository.markInstalled(job.jobId)
                            true
                        }
                    },
                    autoUninstallOnConflict = false
                )
            } catch (e: Exception) {
                actionError = e.message ?: "Failed to download or install remote build."
            } finally {
                if (!installStarted) {
                    busyJobId = null
                }
            }
        }
    }

    fun deleteLocalRecord(jobId: String) {
        viewModelScope.launch {
            remoteBuildRepository.deleteLocalRecord(jobId)
        }
    }
}
