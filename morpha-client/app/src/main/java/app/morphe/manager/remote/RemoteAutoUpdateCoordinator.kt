package app.morphe.manager.remote

import android.app.Application
import android.os.Build
import android.util.Log
import app.morphe.manager.data.room.apps.installed.InstallType
import app.morphe.manager.data.room.apps.installed.InstalledApp
import app.morphe.manager.data.room.apps.installed.trackingKey
import app.morphe.manager.domain.bundles.AppPatchUpdateChecker
import app.morphe.manager.domain.bundles.AppVersionCatalog
import app.morphe.manager.domain.bundles.offered
import app.morphe.manager.domain.bundles.recommendedEntry
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.domain.repository.InstalledAppRepository
import app.morphe.manager.domain.repository.PatchBundleRepository
import app.morphe.manager.domain.selection.SavedPatchConfiguration
import app.morphe.manager.patcher.patch.ApkArchitectureResolver
import app.morphe.manager.patcher.patch.installerTypeFor
import app.morphe.manager.util.LOG_TAG
import app.morphe.manager.worker.RemoteBuildWatchWorker
import app.morphe.patcher.patch.InstallerType
import app.morphe.patcher.patch.compareVersions
import kotlinx.coroutines.flow.first

/**
 * Evaluates tracked apps for patch or app-version updates and automatically submits remote builds
 * to morpha-server when opt-out automatic updates are enabled.
 *
 * The server resolves and downloads stock APKs directly; this phone never downloads stock APKs.
 */
class RemoteAutoUpdateCoordinator(
    private val app: Application,
    private val prefs: PreferencesManager,
    private val credentialsStore: RemoteCredentialsStore,
    private val installedAppRepository: InstalledAppRepository,
    private val patchBundleRepository: PatchBundleRepository,
    private val appPatchUpdateChecker: AppPatchUpdateChecker,
    private val versionCatalog: AppVersionCatalog,
    private val savedConfiguration: SavedPatchConfiguration,
    private val requestBuilder: RemoteBuildRequestBuilder,
    private val remoteBuildRepository: RemoteBuildRepository
) {
    /**
     * Checks tracked apps and submits remote builds for any with available updates and a resolvable
     * public APK URL. Returns the number of remote builds submitted or reused.
     */
    suspend fun checkAndSubmitUpdates(): Int {
        if (!prefs.remoteAutoBuildEnabled.get()) {
            Log.d(LOG_TAG, "RemoteAutoUpdateCoordinator: auto-build disabled by user, skipping")
            return 0
        }
        if (!credentialsStore.currentEndpoint().isConfigured) {
            Log.d(LOG_TAG, "RemoteAutoUpdateCoordinator: morpha-server not configured, skipping")
            return 0
        }

        val installedApps = installedAppRepository.getAll().first()
        if (installedApps.isEmpty()) return 0

        val patchUpdates = appPatchUpdateChecker.offered(installedApps)
        val versionsByPkg = versionCatalog.loadedCompatibleVersions()
        val activeJobs = remoteBuildRepository.getActiveJobs()
        val deviceAbis = Build.SUPPORTED_ABIS?.toList().orEmpty()
        val arch = ApkArchitectureResolver.of(deviceAbis)

        var submittedCount = 0

        for (installed in installedApps) {
            if (installed.installType == InstallType.MOUNT) {
                Log.d(LOG_TAG, "RemoteAutoUpdateCoordinator: skipping root-mount app ${installed.originalPackageName}")
                continue
            }
            val hasPatchUpdate = !patchUpdates[installed.currentPackageName].isNullOrEmpty()
            val offeredTargets = versionsByPkg[installed.originalPackageName]
                .orEmpty()
                .offered()
            val recommendedEntry = offeredTargets.recommendedEntry()
            val recommendedVersion = recommendedEntry?.target?.version
            val hasNewerAppVersion = recommendedVersion != null &&
                installed.version.isNotBlank() &&
                compareVersions(recommendedVersion, installed.version) > 0

            if (!hasPatchUpdate && !hasNewerAppVersion) continue

            val installedStillOffered = installed.version.isNotBlank() &&
                offeredTargets.any { it.target.version == installed.version }
            val chosenVersion = when {
                hasNewerAppVersion -> recommendedVersion
                hasPatchUpdate && installedStillOffered -> installed.version
                hasPatchUpdate && recommendedVersion != null &&
                    (installed.version.isBlank() || compareVersions(recommendedVersion, installed.version) >= 0) ->
                    recommendedVersion
                hasPatchUpdate && installed.version.isNotBlank() -> installed.version
                else -> recommendedVersion
            } ?: continue

            val targetEntry = offeredTargets.firstOrNull { it.target.version == chosenVersion }
                ?: recommendedEntry
            val targetVersionCode = targetEntry?.abiBuild(Build.SUPPORTED_ABIS)?.versionCode?.toLong()
            val fallbackVersions = offeredTargets
                .asSequence()
                .filter { !it.target.isExperimental }
                .mapNotNull { it.target.version }
                .filter { ver ->
                    if (ver == chosenVersion) return@filter false
                    if (installed.version.isBlank()) return@filter true
                    val cmp = compareVersions(ver, installed.version)
                    // When updating for a newer app version without patch changes, never fall back
                    // to the already-installed version (which would loop re-delivering the same build).
                    if (hasNewerAppVersion && !hasPatchUpdate) cmp > 0 else cmp >= 0
                }
                .distinct()
                .toList()

            if (activeJobs.any {
                    it.packageName == installed.originalPackageName &&
                        it.version == chosenVersion &&
                        (it.targetPackageName == null || it.targetPackageName == installed.currentPackageName)
                }
            ) {
                Log.d(
                    LOG_TAG,
                    "RemoteAutoUpdateCoordinator: active build already exists for ${installed.originalPackageName} $chosenVersion"
                )
                continue
            }

            // Avoid retry storms when an identical auto-submitted build recently failed (e.g. APKPure
            // doesn't carry the new version yet) or already succeeded and awaits user install.
            val latest = remoteBuildRepository.getLatestForPackage(installed.originalPackageName)
            if (latest != null && latest.version == chosenVersion) {
                if (latest.isFailed && System.currentTimeMillis() - latest.updatedAt < FAILED_RETRY_COOLDOWN_MS) {
                    Log.d(
                        LOG_TAG,
                        "RemoteAutoUpdateCoordinator: cooling down after recent failure for ${installed.originalPackageName} $chosenVersion"
                    )
                    continue
                }
                if (latest.isSucceeded && !latest.deliveryPending && latest.installedAt == null) {
                    Log.d(
                        LOG_TAG,
                        "RemoteAutoUpdateCoordinator: build ${latest.jobId} already ready for ${installed.originalPackageName} $chosenVersion"
                    )
                    continue
                }
            }

            try {
                val submitted = submitAutoBuildForApp(
                    installed = installed,
                    targetVersion = chosenVersion,
                    targetVersionCode = targetVersionCode,
                    fallbackVersions = fallbackVersions,
                    arch = arch,
                    deviceAbis = deviceAbis
                )
                if (submitted) submittedCount++
            } catch (e: Exception) {
                Log.w(
                    LOG_TAG,
                    "RemoteAutoUpdateCoordinator: failed to auto-submit build for ${installed.originalPackageName}",
                    e
                )
            }
        }

        // Every submission schedules durable delivery in RemoteBuildRepository.
        return submittedCount
    }

    private suspend fun submitAutoBuildForApp(
        installed: InstalledApp,
        targetVersion: String,
        targetVersionCode: Long?,
        fallbackVersions: List<String>,
        arch: app.morphe.patcher.patch.ApkArchitecture,
        deviceAbis: List<String>
    ): Boolean {
        val scopedBundles = patchBundleRepository.scopedBundleInfoFlow(
            packageName = installed.originalPackageName,
            version = targetVersion,
            versionCode = null
        ).first()
        if (scopedBundles.isEmpty()) return false

        val configKey = installed.trackingKey
        val savedSelection = savedConfiguration.selection(
            configurationKey = configKey,
            bundles = scopedBundles,
            installerType = installerTypeFor(useMount = false),
            apkArchitecture = arch
        )?.patches
        val fallbackSelection = installed.selectionPayload?.bundles
            ?.associate { it.bundleUid to it.patches.toSet() }
            ?.filterValues { it.isNotEmpty() }
            .orEmpty()
        val selection = savedSelection?.takeIf { it.isNotEmpty() } ?: fallbackSelection
        if (selection.isEmpty()) return false

        val options = savedConfiguration.options(configKey, scopedBundles)
        val request = requestBuilder.build(
            packageName = installed.originalPackageName,
            version = targetVersion,
            selectedPatches = selection,
            options = options,
            versionCode = targetVersionCode,
            fallbackVersions = fallbackVersions,
            deviceAbis = deviceAbis
        )

        val response = remoteBuildRepository.submitBuild(
            request = request,
            selectedPatches = selection,
            sourceScope = selection.keys,
            selectedByHand = false,
            targetPackageName = installed.currentPackageName,
            autoSubmitted = true
        )
        Log.i(
            LOG_TAG,
            "RemoteAutoUpdateCoordinator: submitted auto-build ${response.job.id} " +
                "(reused=${response.reused}) for ${installed.originalPackageName} $targetVersion"
        )
        return true
    }

    companion object {
        private const val FAILED_RETRY_COOLDOWN_MS = 6 * 60 * 60_000L
    }
}
