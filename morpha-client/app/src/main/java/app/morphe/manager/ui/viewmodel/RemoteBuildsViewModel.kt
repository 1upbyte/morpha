package app.morphe.manager.ui.viewmodel

import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.morphe.manager.data.room.apps.installed.InstallType
import app.morphe.manager.data.room.remote.RemoteBuildJob
import app.morphe.manager.domain.repository.InstalledAppRepository
import app.morphe.manager.remote.RemoteBuildRepository
import app.morphe.manager.remote.RemoteBuildResult
import app.morphe.manager.remote.RemoteCredentialsStore
import app.morphe.manager.remote.RemoteSigningChecker
import app.morphe.manager.remote.SigningCompatibility
import app.morphe.manager.ui.model.SelectedApp
import app.morphe.manager.ui.model.navigation.Patcher
import app.morphe.manager.util.PM
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File

class RemoteBuildsViewModel(
    private val remoteBuildRepository: RemoteBuildRepository,
    private val credentialsStore: RemoteCredentialsStore,
    private val signingChecker: RemoteSigningChecker,
    private val installedAppRepository: InstalledAppRepository,
    private val pm: PM
) : ViewModel() {

    val jobs: StateFlow<List<RemoteBuildJob>> = remoteBuildRepository.observeJobs()
        .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyList())

    var syncing by mutableStateOf(false)
        private set

    var syncError by mutableStateOf<String?>(null)
        private set

    var busyJobId by mutableStateOf<String?>(null)
        private set

    var actionError by mutableStateOf<String?>(null)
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
        get() = credentialsStore.currentEndpointBlocking().isConfigured

    init {
        if (isServerConfigured) {
            syncHistory()
        }
    }

    fun syncHistory() {
        if (syncing) return
        viewModelScope.launch {
            syncing = true
            syncError = null
            try {
                remoteBuildRepository.syncHistory(limit = 50)
            } catch (e: Exception) {
                syncError = e.message ?: "Failed to sync remote builds."
            } finally {
                syncing = false
            }
        }
    }

    fun decodeResult(job: RemoteBuildJob): RemoteBuildResult? =
        remoteBuildRepository.decodeResult(job)

    fun decodeAppliedPatches(job: RemoteBuildJob): List<String> =
        remoteBuildRepository.decodeAppliedPatches(job)

    fun signingCompatibility(job: RemoteBuildJob): SigningCompatibility {
        val cert = job.signingCertSha256 ?: return SigningCompatibility.NotInstalled
        val targetPkg = decodeResult(job)?.packageName ?: job.targetPackageName ?: job.packageName
        return signingChecker.checkInstalledCompatibility(targetPkg, cert)
    }

    fun buildReconnectParams(job: RemoteBuildJob): Patcher.ViewModelParams {
        val selected = remoteBuildRepository.decodeSelectedPatches(job)
        val scope = remoteBuildRepository.decodeSourceScope(job)
        return Patcher.ViewModelParams(
            selectedApp = SelectedApp.Remote(
                packageName = job.packageName,
                version = job.version,
                apkUrl = job.apkUrl,
                apkSha256 = job.apkSha256,
                existingJobId = job.jobId
            ),
            selectedPatches = selected,
            options = emptyMap(),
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

    fun downloadAndInstall(
        job: RemoteBuildJob,
        installViewModel: InstallViewModel,
        ignoreSigningWarning: Boolean = false
    ) {
        if (busyJobId != null) return
        if (!ignoreSigningWarning) {
            val compat = signingCompatibility(job)
            if (compat is SigningCompatibility.Mismatch) {
                signingWarning = job to compat
                return
            }
        }
        signingWarning = null
        actionError = null
        busyJobId = job.jobId
        viewModelScope.launch {
            try {
                val remoteJob = remoteBuildRepository.refreshJob(job.jobId)
                if (!remoteJob.isSucceeded) {
                    actionError = remoteJob.error ?: "Build is not ready (${remoteJob.status})."
                    return@launch
                }
                val apkFile: File = remoteBuildRepository.downloadSignedApk(remoteJob)
                val pkgInfo = withContext(Dispatchers.IO) { pm.getPackageInfo(apkFile) }
                val outputPkg = pkgInfo?.packageName ?: remoteJob.result?.packageName ?: job.packageName
                installViewModel.install(
                    outputFile = apkFile,
                    originalPackageName = job.packageName,
                    onPersistApp = { currentPkg, installType ->
                        withContext(Dispatchers.IO) {
                            val selected = remoteBuildRepository.decodeSelectedPatches(job)
                            val targetPkg = currentPkg ?: outputPkg
                            installedAppRepository.recordPatchedBuild(
                                apk = apkFile,
                                currentPackageName = targetPkg,
                                originalPackageName = job.packageName,
                                isClone = targetPkg != job.packageName,
                                version = job.version,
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
                busyJobId = null
            }
        }
    }

    fun deleteLocalRecord(jobId: String) {
        viewModelScope.launch {
            remoteBuildRepository.deleteLocalRecord(jobId)
        }
    }
}
