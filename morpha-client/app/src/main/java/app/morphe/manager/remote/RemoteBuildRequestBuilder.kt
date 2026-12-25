package app.morphe.manager.remote

import android.os.Build
import app.morphe.manager.domain.bundles.GitHubPullRequestBundle
import app.morphe.manager.domain.bundles.PatchBundleSource
import app.morphe.manager.domain.bundles.RemotePatchBundle
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.domain.repository.PatchBundleRepository
import app.morphe.manager.util.Options
import app.morphe.manager.util.PatchSelection
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonPrimitive

private val SUPPORTED_REMOTE_ABIS = setOf("arm64-v8a", "armeabi-v7a", "x86", "x86_64")
private val SHA256_HEX_REGEX = Regex("^[a-fA-F0-9]{64}$")

internal fun normalizeOptionalSha256(raw: String?): String? {
    val clean = raw?.trim().orEmpty()
    if (clean.isEmpty()) return null
    return clean.lowercase().takeIf { SHA256_HEX_REGEX.matches(it) }
}

/**
 * Converts Morphe Manager's patch selections, options, and remote patch bundles into the exact
 * [RemoteBuildRequest] contract accepted by morpha-server.
 */
class RemoteBuildRequestBuilder(
    private val patchBundleRepository: PatchBundleRepository,
    private val prefs: PreferencesManager
) {
    suspend fun build(
        packageName: String,
        version: String,
        selectedPatches: PatchSelection,
        options: Options,
        versionCode: Long? = null,
        fallbackVersions: List<String> = emptyList(),
        deviceAbis: List<String> = Build.SUPPORTED_ABIS?.toList().orEmpty()
    ): RemoteBuildRequest = withContext(Dispatchers.IO) {
        val snapshot = patchBundleRepository.awaitSnapshot()
        val sourcesByUid = snapshot.sources.associateBy { it.uid }
        val bundles = mutableListOf<RemoteBundle>()
        val seenPatchNamesLower = mutableSetOf<String>()

        selectedPatches.entries
            .filter { (_, patches) -> patches.isNotEmpty() }
            .sortedBy { it.key }
            .forEach { (uid, patchNames) ->
                val source = sourcesByUid[uid]
                    ?: throw IllegalStateException("Selected patch source (uid=$uid) is no longer available.")
                if (source is GitHubPullRequestBundle) {
                    throw IllegalArgumentException(
                        "GitHub PR patch source \"${source.displayTitle}\" requires authenticated GitHub downloads and cannot be used with remote builds."
                    )
                }
                val remoteSource = source as? RemotePatchBundle
                    ?: throw IllegalArgumentException(
                        "Remote builds require remote patch sources. \"${source.displayTitle}\" is a local-only bundle."
                    )

                val bundleVersion = remoteSource.version?.takeIf { it.isNotBlank() }
                    ?: throw IllegalStateException("Patch source \"${remoteSource.displayTitle}\" has no downloaded version yet.")
                val (resolvedVersion, rawBundleUrl) = remoteSource.resolveDownloadInfo()
                val bundleUrl = validateHttpUrl(rawBundleUrl)
                    ?: throw IllegalStateException("Patch source \"${remoteSource.displayTitle}\" has no valid public download URL.")
                // Only pin the locally-installed .mpp SHA-256 when the resolved download URL
                // matches that exact installed version (avoids false SHA mismatch if upstream updated).
                val effectiveBundleVersion = resolvedVersion?.takeIf { it.isNotBlank() } ?: bundleVersion
                val bundleSha256 = if (resolvedVersion == null || resolvedVersion == bundleVersion) {
                    remoteSource.installedBundleSha256()
                } else {
                    null
                }

                val bundleOptions = options[uid].orEmpty()
                val remotePatches = patchNames
                    .map { it.trim() }
                    .filter { it.isNotEmpty() }
                    .sorted()
                    .map { patchName ->
                        val lower = patchName.lowercase()
                        if (!seenPatchNamesLower.add(lower)) {
                            throw IllegalArgumentException(
                                "Duplicate patch name \"$patchName\" selected across multiple sources."
                            )
                        }
                        val encodedOptions = encodePatchOptions(bundleOptions[patchName])
                        RemotePatch(
                            name = patchName,
                            options = encodedOptions
                        )
                    }

                if (remotePatches.isEmpty()) return@forEach

                bundles += RemoteBundle(
                    source = canonicalBundleSource(remoteSource),
                    version = effectiveBundleVersion,
                    url = bundleUrl,
                    sha256 = bundleSha256,
                    patches = remotePatches
                )
            }

        if (bundles.isEmpty()) {
            throw IllegalArgumentException("Select at least one patch before submitting a remote build.")
        }

        val stripLibs = prefs.stripUnusedNativeLibs.get()
        val compatibleDeviceAbis = deviceAbis.filter { it in SUPPORTED_REMOTE_ABIS }.distinct()
        val architectures = if (stripLibs) {
            val primary = compatibleDeviceAbis.firstOrNull()
            when {
                primary == null -> null
                // Hybrid x86+ARM translation devices (e.g. x86_64 + arm64-v8a Chromebooks/emulators)
                // need their ARM translation ABI included so ARM64-only apps (YouTube Music, Reddit, etc.)
                // can still be resolved and installed.
                primary == "x86_64" || primary == "x86" -> {
                    val armFallback = compatibleDeviceAbis.firstOrNull { it == "arm64-v8a" || it == "armeabi-v7a" }
                    listOfNotNull(primary, armFallback)
                }
                else -> listOf(primary)
            }
        } else {
            // Still send all device-supported ABIs so morpha-server never fetches a foreign-ABI APK
            // (e.g. armeabi-v7a or x86_64 on an arm64-v8a-only device).
            compatibleDeviceAbis.takeIf { it.isNotEmpty() }
        }

        val expectedSignatures = snapshot.appMetadata[packageName]
            ?.signatures
            ?.mapNotNull { normalizeOptionalSha256(it) }
            ?.distinct()
            ?.sorted()
            ?.takeIf { it.isNotEmpty() }

        val cleanFallbacks = fallbackVersions
            .map { it.trim() }
            .filter { it.isNotEmpty() && it != version }
            .distinct()
            .take(16)
            .takeIf { it.isNotEmpty() }

        RemoteBuildRequest(
            packageName = packageName,
            version = version,
            versionCode = versionCode?.takeIf { it > 0L },
            fallbackVersions = cleanFallbacks,
            patchBundles = bundles.sortedBy { it.source },
            architectures = architectures,
            expectedSignatures = expectedSignatures
        )
    }

    private fun canonicalBundleSource(source: PatchBundleSource): String =
        source.patchSourceEntry.ifBlank { source.displayTitle }.take(512)
}

internal fun encodePatchOptions(raw: Map<String, Any?>?): Map<String, JsonElement> {
    if (raw.isNullOrEmpty()) return emptyMap()
    val out = linkedMapOf<String, JsonElement>()
    raw.entries.sortedBy { it.key }.forEach { (key, value) ->
        if (key.isBlank() || value == null) return@forEach
        rejectPhoneLocalPathOption(key, value)
        toJsonElement(value)?.let { out[key] = it }
    }
    return out
}

private val phoneLocalPathPrefixes = listOf(
    "/storage/",
    "/sdcard/",
    "/mnt/sdcard/",
    "/data/user/",
    "/data/data/",
    "content://"
)

private fun rejectPhoneLocalPathOption(key: String, value: Any?) {
    when (value) {
        is String -> {
            val trimmed = value.trim()
            if (phoneLocalPathPrefixes.any { trimmed.startsWith(it, ignoreCase = true) }) {
                throw IllegalArgumentException(
                    "Patch option '$key' points to a file on your phone ($trimmed), which morpha-server cannot access during remote builds. Clear that file option or use a preset/default value."
                )
            }
        }
        is Iterable<*> -> value.forEach { rejectPhoneLocalPathOption(key, it) }
        is Array<*> -> value.forEach { rejectPhoneLocalPathOption(key, it) }
    }
}

internal fun toJsonElement(value: Any?): JsonElement? = when (value) {
    null -> null
    is JsonElement -> value
    is Boolean -> JsonPrimitive(value)
    is Float -> if (value.isFinite()) JsonPrimitive(value) else null
    is Double -> if (value.isFinite()) JsonPrimitive(value) else null
    is Number -> JsonPrimitive(value)
    is String -> JsonPrimitive(value)
    is Iterable<*> -> JsonArray(value.map { item -> toJsonElement(item) ?: JsonNull })
    is Array<*> -> JsonArray(value.map { item -> toJsonElement(item) ?: JsonNull })
    else -> JsonPrimitive(value.toString())
}
