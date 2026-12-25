package app.morphe.manager.remote

import android.app.Application
import android.os.Build
import android.util.Log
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
 * Never downloads stock APKs on the phone; only submits when a direct public HTTP(S) APK URL is
 * resolved from remembered URLs or configured JSON catalogs.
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
    private val apkUrlResolver: ApkUrlResolver,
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
            val hasPatchUpdate = !patchUpdates[installed.currentPackageName].isNullOrEmpty()
            val recommendedVersion = versionsByPkg[installed.originalPackageName]
                .orEmpty()
                .offered()
                .recommendedEntry()
                ?.target
                ?.version
            val hasNewerAppVersion = recommendedVersion != null &&
                installed.version.isNotBlank() &&
                compareVersions(recommendedVersion, installed.version) > 0

            if (!hasPatchUpdate && !hasNewerAppVersion) continue

            // Prefer the newly supported app version when we have a public URL for it; otherwise
            // rebuild the currently installed version if patches updated for it.
            val candidateVersions = buildList {
                if (hasNewerAppVersion && recommendedVersion != null) add(recommendedVersion)
                if (hasPatchUpdate && installed.version.isNotBlank()) add(installed.version)
            }.distinct()

            var chosenVersion: String? = null
            var resolvedApk: ResolvedApkUrl? = null
            for (ver in candidateVersions) {
                val resolved = apkUrlResolver.resolve(
                    packageName = installed.originalPackageName,
                    version = ver,
                    preferredAbis = deviceAbis
                )
                if (resolved != null) {
                    chosenVersion = ver
                    resolvedApk = resolved
                    break
                }
            }

            if (chosenVersion == null || resolvedApk == null) {
                Log.d(
                    LOG_TAG,
                    "RemoteAutoUpdateCoordinator: update available for ${installed.originalPackageName} " +
                        "($candidateVersions) but no public APK URL is saved or in catalog"
                )
                continue
            }

            if (activeJobs.any { it.packageName == installed.originalPackageName && it.version == chosenVersion }) {
                Log.d(
                    LOG_TAG,
                    "RemoteAutoUpdateCoordinator: active build already exists for ${installed.originalPackageName} $chosenVersion"
                )
                continue
            }

            try {
                val submitted = submitAutoBuildForApp(
                    installed = installed,
                    targetVersion = chosenVersion,
                    resolvedApk = resolvedApk,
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
        resolvedApk: ResolvedApkUrl,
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
            apkUrl = resolvedApk.url,
            apkSha256 = resolvedApk.sha256,
            selectedPatches = selection,
            options = options,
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
}
