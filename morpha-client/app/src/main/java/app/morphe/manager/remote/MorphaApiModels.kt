package app.morphe.manager.remote

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement

@Serializable
data class RemoteInput(
    val url: String,
    val sha256: String? = null
)

@Serializable
data class RemotePatch(
    val name: String,
    val options: Map<String, JsonElement> = emptyMap()
)

@Serializable
data class RemoteBundle(
    val source: String,
    val version: String,
    val url: String,
    val sha256: String? = null,
    val patches: List<RemotePatch>
)

@Serializable
data class RemoteBuildRequest(
    @SerialName("package_name") val packageName: String,
    val version: String,
    val apk: RemoteInput,
    @SerialName("patch_bundles") val patchBundles: List<RemoteBundle>,
    val architectures: List<String>? = null
)

@Serializable
data class RemoteInputRecord(
    val source: String,
    val version: String,
    val sha256: String
)

@Serializable
data class RemoteBuildResult(
    @SerialName("package_name") val packageName: String,
    val version: String,
    val sha256: String,
    val size: Long,
    @SerialName("signing_certificate_sha256") val signingCertificateSha256: String,
    val engine: String,
    @SerialName("applied_patches") val appliedPatches: List<String> = emptyList(),
    val inputs: List<RemoteInputRecord> = emptyList()
)

@Serializable
data class RemoteJob(
    val id: String,
    val status: String,
    val stage: String = "",
    val request: RemoteBuildRequest,
    @SerialName("created_at") val createdAt: Long = 0L,
    @SerialName("updated_at") val updatedAt: Long = 0L,
    @SerialName("last_fetch_at") val lastFetchAt: Long = 0L,
    val attempts: Int = 0,
    val error: String? = null,
    val result: RemoteBuildResult? = null
) {
    val isActive: Boolean get() = status == STATUS_QUEUED || status == STATUS_RUNNING
    val isSucceeded: Boolean get() = status == STATUS_SUCCEEDED
    val isFailed: Boolean get() = status == STATUS_FAILED
    val isExpired: Boolean get() = status == STATUS_EXPIRED
    val isTerminal: Boolean get() = !isActive

    companion object {
        const val STATUS_QUEUED = "queued"
        const val STATUS_RUNNING = "running"
        const val STATUS_SUCCEEDED = "succeeded"
        const val STATUS_FAILED = "failed"
        const val STATUS_EXPIRED = "expired"

        const val STAGE_DOWNLOADING_APK = "downloading_apk"
        const val STAGE_DOWNLOADING_PATCHES = "downloading_patches"
        const val STAGE_PATCHING = "patching"
        const val STAGE_SIGNING = "signing"
    }
}

@Serializable
data class RemoteSubmitResponse(
    val job: RemoteJob,
    val reused: Boolean
)

@Serializable
data class RemoteJobListResponse(
    val jobs: List<RemoteJob> = emptyList(),
    @SerialName("next_cursor") val nextCursor: String? = null
)

@Serializable
data class RemoteApiErrorBody(
    val error: String = ""
)

@Serializable
data class RemoteCatalogDocument(
    val apps: List<RemoteCatalogEntry> = emptyList()
)

@Serializable
data class RemoteCatalogEntry(
    @SerialName("package_name") val packageName: String,
    val version: String,
    val url: String,
    val sha256: String? = null,
    val architectures: List<String>? = null
)

data class RemoteLogChunk(
    val text: String,
    val nextOffset: Long,
    val available: Boolean
)

class MorphaApiException(
    val statusCode: Int,
    val serverMessage: String,
    cause: Throwable? = null
) : Exception(
    if (statusCode > 0) "HTTP $statusCode: $serverMessage" else serverMessage,
    cause
)
