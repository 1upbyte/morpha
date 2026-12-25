package app.morphe.manager.remote

import android.os.Build
import android.util.Log
import app.morphe.manager.data.room.remote.SavedApkUrl
import app.morphe.manager.data.room.remote.SavedApkUrlDao
import app.morphe.manager.domain.manager.PreferencesManager
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.Json
import okhttp3.OkHttpClient
import okhttp3.Request
import java.util.concurrent.TimeUnit

private const val TAG = "Morpha ApkUrlResolver"
private const val CATALOG_TTL_MS = 10 * 60_000L

enum class ApkUrlSource {
    SAVED,
    CATALOG
}

data class ResolvedApkUrl(
    val url: String,
    val sha256: String? = null,
    val source: ApkUrlSource
)

/**
 * Resolves direct public HTTP(S) APK URLs for remote builds without ever downloading an APK on
 * the phone.
 *
 * Resolution order:
 * 1. User-remembered URL in [SavedApkUrlDao] for `(packageName, version)`.
 * 2. Optional JSON APK catalog URLs configured in Settings.
 */
class ApkUrlResolver(
    private val savedApkUrlDao: SavedApkUrlDao,
    private val prefs: PreferencesManager,
    private val okHttpClient: OkHttpClient,
    private val json: Json
) {
    private data class CachedCatalog(
        val fetchedAt: Long,
        val entries: List<RemoteCatalogEntry>
    )

    private val catalogMutex = Mutex()
    private val catalogCache = mutableMapOf<String, CachedCatalog>()

    private val catalogClient: OkHttpClient = okHttpClient.newBuilder()
        .connectTimeout(15, TimeUnit.SECONDS)
        .readTimeout(20, TimeUnit.SECONDS)
        .build()

    suspend fun rememberUrl(
        packageName: String,
        version: String,
        url: String,
        sha256: String? = null
    ) {
        val cleanUrl = validateHttpUrl(url)
            ?: throw IllegalArgumentException("Enter a valid direct http:// or https:// APK URL.")
        val cleanSha = normalizeOptionalSha256(sha256)
        savedApkUrlDao.upsert(
            SavedApkUrl(
                packageName = packageName,
                version = version,
                url = cleanUrl,
                sha256 = cleanSha,
                updatedAt = System.currentTimeMillis()
            )
        )
    }

    suspend fun removeSavedUrl(packageName: String, version: String) {
        savedApkUrlDao.delete(packageName, version)
    }

    fun observeSavedUrls() = savedApkUrlDao.getAllFlow()

    suspend fun resolve(
        packageName: String,
        version: String,
        preferredAbis: List<String> = Build.SUPPORTED_ABIS?.toList().orEmpty(),
        forceRefreshCatalogs: Boolean = false
    ): ResolvedApkUrl? = withContext(Dispatchers.IO) {
        savedApkUrlDao.get(packageName, version)?.let { saved ->
            return@withContext ResolvedApkUrl(
                url = saved.url,
                sha256 = saved.sha256,
                source = ApkUrlSource.SAVED
            )
        }

        val catalogUrls = prefs.remoteApkCatalogUrls.get()
        if (catalogUrls.isEmpty()) return@withContext null

        val allEntries = loadCatalogEntries(catalogUrls, forceRefresh = forceRefreshCatalogs)
        selectBestCatalogEntry(allEntries, packageName, version, preferredAbis)?.let { entry ->
            val validUrl = validateHttpUrl(entry.url) ?: return@let null
            ResolvedApkUrl(
                url = validUrl,
                sha256 = entry.sha256?.trim()?.lowercase()?.takeIf { it.length == 64 },
                source = ApkUrlSource.CATALOG
            )
        }
    }

    suspend fun refreshCatalogs(): Int = withContext(Dispatchers.IO) {
        val urls = prefs.remoteApkCatalogUrls.get()
        if (urls.isEmpty()) return@withContext 0
        loadCatalogEntries(urls, forceRefresh = true).size
    }

    suspend fun clearCatalogCache() = catalogMutex.withLock {
        catalogCache.clear()
    }

    private suspend fun loadCatalogEntries(
        catalogUrls: Set<String>,
        forceRefresh: Boolean
    ): List<RemoteCatalogEntry> = catalogMutex.withLock {
        val now = System.currentTimeMillis()
        val result = mutableListOf<RemoteCatalogEntry>()
        for (rawUrl in catalogUrls) {
            val url = validateHttpUrl(rawUrl) ?: continue
            val cached = catalogCache[url]
            if (!forceRefresh && cached != null && now - cached.fetchedAt < CATALOG_TTL_MS) {
                result += cached.entries
                continue
            }
            val fetched = runCatching {
                val req = Request.Builder().url(url).get().build()
                catalogClient.newCall(req).execute().use { resp ->
                    if (!resp.isSuccessful) error("HTTP ${resp.code}")
                    val body = resp.body?.string().orEmpty()
                    parseCatalogJson(body, json)
                }
            }.onFailure {
                Log.w(TAG, "Failed to fetch APK catalog $url", it)
            }.getOrNull()

            if (fetched != null) {
                catalogCache[url] = CachedCatalog(now, fetched)
                result += fetched
            } else if (cached != null) {
                result += cached.entries
            }
        }
        result
    }
}

internal fun normalizeOptionalSha256(raw: String?): String? {
    val trimmed = raw?.trim()?.lowercase().orEmpty()
    if (trimmed.isEmpty()) return null
    require(trimmed.matches(Regex("^[a-f0-9]{64}$"))) {
        "SHA-256 must be 64 hexadecimal characters"
    }
    return trimmed
}

internal fun parseCatalogJson(raw: String, json: Json): List<RemoteCatalogEntry> {
    val trimmed = raw.trim()
    if (trimmed.startsWith("[")) {
        return json.decodeFromString<List<RemoteCatalogEntry>>(trimmed)
    }
    return json.decodeFromString<RemoteCatalogDocument>(trimmed).apps
}

internal fun selectBestCatalogEntry(
    entries: List<RemoteCatalogEntry>,
    packageName: String,
    version: String,
    preferredAbis: List<String>
): RemoteCatalogEntry? {
    val matching = entries.filter { it.packageName == packageName && it.version == version }
    if (matching.isEmpty()) return null

    // Prefer an entry explicitly matching the device's highest-priority ABI.
    for (abi in preferredAbis) {
        matching.firstOrNull { entry ->
            !entry.architectures.isNullOrEmpty() && abi in entry.architectures
        }?.let { return it }
    }

    // Fall back to a universal entry (no architecture restriction).
    matching.firstOrNull { it.architectures.isNullOrEmpty() }?.let { return it }

    return null
}
