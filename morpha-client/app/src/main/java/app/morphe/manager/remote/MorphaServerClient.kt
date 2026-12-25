package app.morphe.manager.remote

import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.Json
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.security.MessageDigest
import java.util.concurrent.TimeUnit

private val JSON_MEDIA_TYPE = "application/json; charset=utf-8".toMediaType()
private val SHA256_REGEX = Regex("^[a-fA-F0-9]{64}$")

/**
 * HTTP client for morpha-server.
 *
 * Uses a dedicated cache-disabled OkHttp client derived from the app's base client so bearer
 * tokens and authenticated build outputs never enter the shared disk HTTP cache.
 */
class MorphaServerClient(
    baseOkHttpClient: OkHttpClient,
    private val json: Json,
    private val credentialsStore: RemoteEndpointProvider
) {
    private val client: OkHttpClient = baseOkHttpClient.newBuilder()
        .cache(null)
        .connectTimeout(20, TimeUnit.SECONDS)
        .readTimeout(2, TimeUnit.MINUTES)
        .writeTimeout(60, TimeUnit.SECONDS)
        .build()

    private val downloadClient: OkHttpClient = client.newBuilder()
        .readTimeout(10, TimeUnit.MINUTES)
        .build()

    suspend fun healthCheck(baseUrl: String, token: String): Result<Unit> = withContext(Dispatchers.IO) {
        runCatching {
            val cleanUrl = validateHttpUrl(normalizeServerUrl(baseUrl))
                ?: throw MorphaApiException(0, "Enter a valid http:// or https:// server URL.")
            val cleanToken = token.trim()
            if (cleanToken.isEmpty()) {
                throw MorphaApiException(0, "Enter a bearer token.")
            }
            val req = Request.Builder()
                .url("$cleanUrl/healthz")
                .header("Authorization", "Bearer $cleanToken")
                .get()
                .build()
            client.newCall(req).execute().use { resp ->
                val body = resp.body.string()
                if (!resp.isSuccessful) {
                    throw parseApiError(resp.code, body)
                }
                val ok = runCatching {
                    json.decodeFromString<Map<String, String>>(body)["status"] == "ok"
                }.getOrDefault(false)
                if (!ok) {
                    throw MorphaApiException(resp.code, "Unexpected response from server (expected morpha-server /healthz JSON).")
                }
            }
        }
    }

    suspend fun submitBuild(request: RemoteBuildRequest): RemoteSubmitResponse =
        withEndpoint { endpoint ->
            val payload = json.encodeToString(request)
            val httpReq = Request.Builder()
                .url("${endpoint.baseUrl}/v1/builds")
                .header("Authorization", "Bearer ${endpoint.token}")
                .post(payload.toRequestBody(JSON_MEDIA_TYPE))
                .build()
            client.newCall(httpReq).execute().use { resp ->
                val body = resp.body?.string().orEmpty()
                if (resp.code != 200 && resp.code != 202) {
                    throw parseApiError(resp.code, body)
                }
                json.decodeFromString<RemoteSubmitResponse>(body)
            }
        }

    suspend fun listBuilds(limit: Int = 50, before: String? = null): RemoteJobListResponse =
        withEndpoint { endpoint ->
            val clamped = limit.coerceIn(1, 100)
            val query = buildString {
                append("?limit=").append(clamped)
                if (!before.isNullOrBlank()) append("&before=").append(before)
            }
            val httpReq = Request.Builder()
                .url("${endpoint.baseUrl}/v1/builds$query")
                .header("Authorization", "Bearer ${endpoint.token}")
                .get()
                .build()
            client.newCall(httpReq).execute().use { resp ->
                val body = resp.body?.string().orEmpty()
                if (!resp.isSuccessful) {
                    throw parseApiError(resp.code, body)
                }
                json.decodeFromString<RemoteJobListResponse>(body)
            }
        }

    suspend fun getBuild(jobId: String): RemoteJob =
        withEndpoint { endpoint ->
            val httpReq = Request.Builder()
                .url("${endpoint.baseUrl}/v1/builds/$jobId")
                .header("Authorization", "Bearer ${endpoint.token}")
                .get()
                .build()
            client.newCall(httpReq).execute().use { resp ->
                val body = resp.body?.string().orEmpty()
                if (!resp.isSuccessful) {
                    throw parseApiError(resp.code, body)
                }
                json.decodeFromString<RemoteJob>(body)
            }
        }

    suspend fun fetchLogs(jobId: String, fromOffset: Long = 0L): RemoteLogChunk =
        withEndpoint { endpoint ->
            val reqBuilder = Request.Builder()
                .url("${endpoint.baseUrl}/v1/builds/$jobId/logs")
                .header("Authorization", "Bearer ${endpoint.token}")
                .get()
            if (fromOffset > 0L) {
                reqBuilder.header("Range", "bytes=$fromOffset-")
            }
            client.newCall(reqBuilder.build()).execute().use { resp ->
                when (resp.code) {
                    404 -> RemoteLogChunk(text = "", nextOffset = fromOffset, available = false)
                    416 -> RemoteLogChunk(text = "", nextOffset = fromOffset, available = true)
                    200 -> {
                        val bytes = resp.body?.bytes() ?: ByteArray(0)
                        val text = if (fromOffset > 0L && fromOffset < bytes.size) {
                            String(bytes, fromOffset.toInt(), bytes.size - fromOffset.toInt(), Charsets.UTF_8)
                        } else if (fromOffset >= bytes.size) {
                            ""
                        } else {
                            String(bytes, Charsets.UTF_8)
                        }
                        RemoteLogChunk(text = text, nextOffset = bytes.size.toLong(), available = true)
                    }
                    206 -> {
                        val bytes = resp.body?.bytes() ?: ByteArray(0)
                        RemoteLogChunk(
                            text = String(bytes, Charsets.UTF_8),
                            nextOffset = fromOffset + bytes.size.toLong(),
                            available = true
                        )
                    }
                    else -> throw parseApiError(resp.code, resp.body?.string())
                }
            }
        }

    /**
     * Downloads the signed APK for [jobId] to [targetFile], supporting HTTP Range resume and
     * verifying the SHA-256 digest before moving the file into place.
     */
    suspend fun downloadApk(
        jobId: String,
        targetFile: File,
        expectedSha256: String,
        onProgress: (bytesRead: Long, totalBytes: Long?) -> Unit = { _, _ -> }
    ): File = withEndpoint { endpoint ->
        val normalizedExpected = expectedSha256.trim().lowercase()
        require(SHA256_REGEX.matches(normalizedExpected)) {
            "Invalid expected APK SHA-256 digest"
        }

        // Reuse already-downloaded verified file if present.
        if (targetFile.isFile && sha256File(targetFile) == normalizedExpected) {
            val len = targetFile.length()
            onProgress(len, len)
            return@withEndpoint targetFile
        }

        targetFile.parentFile?.mkdirs()
        val partFile = File(targetFile.parentFile, "${targetFile.name}.part")

        for (attempt in 0..1) {
            val existingBytes = if (partFile.isFile) partFile.length() else 0L

            val reqBuilder = Request.Builder()
                .url("${endpoint.baseUrl}/v1/builds/$jobId/apk")
                .header("Authorization", "Bearer ${endpoint.token}")
                .get()
            if (existingBytes > 0L) {
                reqBuilder.header("Range", "bytes=$existingBytes-")
                reqBuilder.header("If-Range", "\"$normalizedExpected\"")
            }

            var retryClean = false
            downloadClient.newCall(reqBuilder.build()).execute().use { resp ->
                when (resp.code) {
                    200, 206 -> {
                        val append = resp.code == 206 && existingBytes > 0L
                        val body = resp.body ?: throw IOException("Empty APK response body")
                        val contentLength = body.contentLength().takeIf { it >= 0L }
                        val totalBytes = contentLength?.let { if (append) existingBytes + it else it }
                        var written = if (append) existingBytes else 0L
                        onProgress(written, totalBytes)

                        body.byteStream().use { input ->
                            FileOutputStream(partFile, append).use { output ->
                                val buffer = ByteArray(64 * 1024)
                                while (true) {
                                    val read = input.read(buffer)
                                    if (read < 0) break
                                    output.write(buffer, 0, read)
                                    written += read
                                    onProgress(written, totalBytes)
                                }
                                output.fd.sync()
                            }
                        }
                    }
                    416 -> {
                        // Range past end; verify whether the partial file is already complete,
                        // otherwise wipe the stale/corrupt .part file and retry cleanly from 0.
                        if (!partFile.isFile) throw parseApiError(resp.code, resp.body?.string())
                        if (sha256File(partFile) != normalizedExpected && attempt == 0) {
                            partFile.delete()
                            retryClean = true
                        }
                    }
                    else -> throw parseApiError(resp.code, resp.body?.string())
                }
            }
            if (retryClean) continue

            val actualDigest = sha256File(partFile)
            if (actualDigest != normalizedExpected) {
                partFile.delete()
                if (existingBytes > 0L && attempt == 0) continue
                throw IOException("Downloaded APK SHA-256 mismatch (expected $normalizedExpected, got $actualDigest)")
            }

            if (targetFile.exists()) targetFile.delete()
            if (!partFile.renameTo(targetFile)) {
                partFile.copyTo(targetFile, overwrite = true)
                partFile.delete()
            }
            return@withEndpoint targetFile
        }
        throw IOException("Failed to download signed APK after clean retry")
    }

    private suspend fun <T> withEndpoint(block: (RemoteServerEndpoint) -> T): T =
        withContext(Dispatchers.IO) {
            val endpoint = credentialsStore.currentEndpoint()
            if (!endpoint.isConfigured) {
                throw MorphaApiException(0, "Remote builder is not configured. Set server URL and token in Settings.")
            }
            val validUrl = validateHttpUrl(endpoint.baseUrl)
                ?: throw MorphaApiException(0, "Invalid remote builder URL: ${endpoint.baseUrl}")
            block(endpoint.copy(baseUrl = validUrl.trimEnd('/')))
        }

    private fun parseApiError(code: Int, rawBody: String?): MorphaApiException {
        val parsed = rawBody?.takeIf { it.isNotBlank() }?.let {
            runCatching { json.decodeFromString<RemoteApiErrorBody>(it).error }.getOrNull()
        }
        val msg = parsed?.takeIf { it.isNotBlank() } ?: when (code) {
            401 -> "Unauthorized: check your bearer token"
            404 -> "Not found on remote builder"
            409 -> "Build is not ready"
            410 -> "Build output has expired on the server"
            else -> rawBody?.take(200)?.ifBlank { "Request failed" } ?: "Request failed"
        }
        return MorphaApiException(code, msg)
    }
}

fun sha256File(file: File): String {
    val md = MessageDigest.getInstance("SHA-256")
    file.inputStream().use { input ->
        val buf = ByteArray(64 * 1024)
        while (true) {
            val n = input.read(buf)
            if (n < 0) break
            md.update(buf, 0, n)
        }
    }
    return md.digest().joinToString("") { "%02x".format(it) }
}
