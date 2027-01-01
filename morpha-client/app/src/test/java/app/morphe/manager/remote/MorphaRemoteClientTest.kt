package app.morphe.manager.remote

import com.sun.net.httpserver.HttpServer
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.OkHttpClient
import java.io.IOException
import java.net.InetSocketAddress
import java.nio.file.Files
import java.security.MessageDigest
import kotlin.test.AfterTest
import kotlin.test.BeforeTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class MorphaRemoteClientTest {
    private lateinit var server: HttpServer
    private lateinit var baseUrl: String
    private val validToken = "a".repeat(32)
    private val jobId = "0123456789abcdef0123456789abcdef"
    private val json = Json {
        encodeDefaults = true
        isLenient = true
        ignoreUnknownKeys = true
    }

    private val sampleApkBytes = "PK\u0003\u0004morpha-signed-apk-fixture-bytes-0123456789".toByteArray()
    private val sampleApkSha256 = MessageDigest.getInstance("SHA-256")
        .digest(sampleApkBytes)
        .joinToString("") { "%02x".format(it) }

    private fun jobJson(status: String = "succeeded", stage: String = "signing") = """
        {
          "id": "$jobId",
          "status": "$status",
          "stage": "$stage",
          "request": {
            "package_name": "com.example.app",
            "version": "1.0",
            "version_code": 100,
            "patch_bundles": [
              {
                "source": "example/patches",
                "version": "2.0",
                "url": "https://example.org/patches.mpp",
                "patches": [{ "name": "Example Patch", "options": { "flag": true } }]
              }
            ],
            "architectures": ["arm64-v8a"],
            "expected_signatures": ["${"b".repeat(64)}"]
          },
          "created_at": 1700000000,
          "updated_at": 1700000050,
          "last_fetch_at": 1700000050,
          "attempts": 1,
          "result": {
            "package_name": "com.example.app",
            "version": "1.0",
            "sha256": "$sampleApkSha256",
            "size": ${sampleApkBytes.size},
            "signing_certificate_sha256": "${"c".repeat(64)}",
            "engine": "morpha-engine-v1",
            "applied_patches": ["Example Patch"],
            "inputs": [
              { "source": "apk", "version": "1.0", "sha256": "${"d".repeat(64)}" }
            ]
          }
        }
    """.trimIndent()

    @BeforeTest
    fun setUp() {
        server = HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0)
        baseUrl = "http://127.0.0.1:${server.address.port}"

        fun checkAuth(auth: String?): Boolean = auth == "Bearer $validToken"

        server.createContext("/healthz") { ex ->
            if (!checkAuth(ex.requestHeaders.getFirst("Authorization"))) {
                val body = """{"error":"unauthorized"}""".toByteArray()
                ex.sendResponseHeaders(401, body.size.toLong())
                ex.responseBody.use { it.write(body) }
            } else {
                val body = """{"status":"ok"}""".toByteArray()
                ex.sendResponseHeaders(200, body.size.toLong())
                ex.responseBody.use { it.write(body) }
            }
        }

        server.createContext("/v1/builds") { ex ->
            if (!checkAuth(ex.requestHeaders.getFirst("Authorization"))) {
                val body = """{"error":"unauthorized"}""".toByteArray()
                ex.sendResponseHeaders(401, body.size.toLong())
                ex.responseBody.use { it.write(body) }
                return@createContext
            }
            val path = ex.requestURI.path
            when {
                path == "/v1/builds" && ex.requestMethod == "POST" -> {
                    ex.requestBody.readBytes()
                    val body = """{"job":${jobJson("queued", "")},"reused":false}""".toByteArray()
                    ex.sendResponseHeaders(202, body.size.toLong())
                    ex.responseBody.use { it.write(body) }
                }
                path == "/v1/builds" && ex.requestMethod == "GET" -> {
                    val body = """{"jobs":[${jobJson()}]}""".toByteArray()
                    ex.sendResponseHeaders(200, body.size.toLong())
                    ex.responseBody.use { it.write(body) }
                }
                path == "/v1/builds/$jobId" -> {
                    val body = jobJson().toByteArray()
                    ex.sendResponseHeaders(200, body.size.toLong())
                    ex.responseBody.use { it.write(body) }
                }
                path == "/v1/builds/$jobId/logs" -> {
                    val full = "line1\nline2\nline3\n".toByteArray()
                    val range = ex.requestHeaders.getFirst("Range")
                    if (range != null && range.startsWith("bytes=")) {
                        val start = range.removePrefix("bytes=").substringBefore('-').toInt()
                        if (start >= full.size) {
                            ex.sendResponseHeaders(416, -1)
                            ex.close()
                            return@createContext
                        }
                        val slice = full.copyOfRange(start, full.size)
                        ex.sendResponseHeaders(206, slice.size.toLong())
                        ex.responseBody.use { it.write(slice) }
                    } else {
                        ex.sendResponseHeaders(200, full.size.toLong())
                        ex.responseBody.use { it.write(full) }
                    }
                }
                path == "/v1/builds/$jobId/apk" -> {
                    val range = ex.requestHeaders.getFirst("Range")
                    if (range != null && range.startsWith("bytes=")) {
                        val start = range.removePrefix("bytes=").substringBefore('-').toInt()
                        if (start >= sampleApkBytes.size) {
                            ex.sendResponseHeaders(416, -1)
                            ex.close()
                            return@createContext
                        }
                        val slice = sampleApkBytes.copyOfRange(start, sampleApkBytes.size)
                        ex.sendResponseHeaders(206, slice.size.toLong())
                        ex.responseBody.use { it.write(slice) }
                    } else {
                        ex.sendResponseHeaders(200, sampleApkBytes.size.toLong())
                        ex.responseBody.use { it.write(sampleApkBytes) }
                    }
                }
                else -> {
                    val body = """{"error":"not found"}""".toByteArray()
                    ex.sendResponseHeaders(404, body.size.toLong())
                    ex.responseBody.use { it.write(body) }
                }
            }
        }

        server.start()
    }

    @AfterTest
    fun tearDown() {
        server.stop(0)
    }

    private fun newClient(token: String = validToken): MorphaServerClient {
        val provider = object : RemoteEndpointProvider {
            override suspend fun currentEndpoint() = RemoteServerEndpoint(baseUrl, token)
        }
        return MorphaServerClient(OkHttpClient(), json, provider)
    }

    @Test
    fun `healthCheck validates bearer token and rejects unauthorized`() = runBlocking {
        val client = newClient()
        assertTrue(client.healthCheck(baseUrl, validToken).isSuccess)

        val bad = client.healthCheck(baseUrl, "wrong-token")
        assertTrue(bad.isFailure)
        val err = bad.exceptionOrNull() as MorphaApiException
        assertEquals(401, err.statusCode)
        assertEquals("unauthorized", err.serverMessage)
    }

    @Test
    fun `submit, poll, list, and incremental Range log tailing work end to end`() = runBlocking {
        val client = newClient()
        val req = RemoteBuildRequest(
            packageName = "com.example.app",
            version = "1.0",
            versionCode = 100L,
            patchBundles = listOf(
                RemoteBundle(
                    source = "example/patches",
                    version = "2.0",
                    url = "https://example.org/patches.mpp",
                    patches = listOf(RemotePatch("Example Patch", mapOf("flag" to JsonPrimitive(true))))
                )
            ),
            architectures = listOf("arm64-v8a"),
            expectedSignatures = listOf("b".repeat(64))
        )

        val submitted = client.submitBuild(req)
        assertFalse(submitted.reused)
        assertEquals(jobId, submitted.job.id)
        assertEquals("queued", submitted.job.status)

        val polled = client.getBuild(jobId)
        assertTrue(polled.isSucceeded)
        assertEquals(listOf("Example Patch"), polled.result?.appliedPatches)

        val listed = client.listBuilds(limit = 10)
        assertEquals(1, listed.jobs.size)

        val chunk1 = client.fetchLogs(jobId, fromOffset = 0L)
        assertTrue(chunk1.available)
        assertEquals("line1\nline2\nline3\n", chunk1.text)
        assertEquals(18L, chunk1.nextOffset)

        val chunk2 = client.fetchLogs(jobId, fromOffset = 6L)
        assertEquals("line2\nline3\n", chunk2.text)
        assertEquals(18L, chunk2.nextOffset)

        val chunkEof = client.fetchLogs(jobId, fromOffset = 18L)
        assertEquals("", chunkEof.text)
        assertEquals(18L, chunkEof.nextOffset)
    }

    @Test
    fun `downloadApk resumes partial file, verifies sha256, and rejects mismatch`() = runBlocking {
        val client = newClient()
        val dir = Files.createTempDirectory("morpha-dl-test").toFile()
        try {
            val dest = dir.resolve("result.apk")
            // Seed partial file with first 10 bytes to exercise Range resume.
            dir.resolve("result.apk.part").writeBytes(sampleApkBytes.copyOfRange(0, 10))

            val downloaded = client.downloadApk(jobId, dest, sampleApkSha256)
            assertEquals(sampleApkBytes.toList(), downloaded.readBytes().toList())

            // Corrupt/oversized .part file triggers HTTP 416 -> auto-retries cleanly from byte 0.
            val staleDest = dir.resolve("stale.apk")
            dir.resolve("stale.apk.part").writeBytes(ByteArray(sampleApkBytes.size + 64) { 0x42 })
            val recovered = client.downloadApk(jobId, staleDest, sampleApkSha256)
            assertEquals(sampleApkBytes.toList(), recovered.readBytes().toList())

            val badDest = dir.resolve("bad.apk")
            assertFailsWith<IOException> {
                client.downloadApk(jobId, badDest, "f".repeat(64))
            }
            assertFalse(badDest.exists())
        } finally {
            dir.deleteRecursively()
        }
    }

    @Test
    fun `encodePatchOptions handles sets as JSON arrays and drops non-finite floats`() {
        val encoded = encodePatchOptions(
            mapOf(
                "tags" to linkedSetOf("alpha", "beta"),
                "badFloat" to Float.NaN,
                "badDouble" to Double.POSITIVE_INFINITY,
                "okDouble" to 1.5
            )
        )
        assertEquals("""["alpha","beta"]""", encoded["tags"].toString())
        assertEquals("1.5", encoded["okDouble"].toString())
        assertFalse("badFloat" in encoded)
        assertFalse("badDouble" in encoded)
    }

    @Test
    fun `encodePatchOptions rejects phone-local file paths early`() {
        val err1 = assertFailsWith<IllegalArgumentException> {
            encodePatchOptions(mapOf("customIcon" to "/storage/emulated/0/Download/icon"))
        }
        assertTrue(err1.message.orEmpty().contains("morpha-server cannot access"))

        val err2 = assertFailsWith<IllegalArgumentException> {
            encodePatchOptions(mapOf("customHeader" to "content://com.android.externalstorage/icon.png"))
        }
        assertTrue(err2.message.orEmpty().contains("customHeader"))
    }

    @Test
    fun `healthCheck rejects non-morpha HTML 200 responses`() = runBlocking {
        server.createContext("/not-morpha/healthz") { ex ->
            val body = "<html><body>Welcome to nginx</body></html>".toByteArray()
            ex.sendResponseHeaders(200, body.size.toLong())
            ex.responseBody.use { it.write(body) }
        }
        val client = newClient()
        val result = client.healthCheck("$baseUrl/not-morpha", validToken)
        assertTrue(result.isFailure)
        assertTrue(result.exceptionOrNull()?.message.orEmpty().contains("morpha-server"))
    }

    @Test
    fun `isSameServerUrl normalizes scheme, host case, default ports, and trailing slashes`() {
        assertTrue(isSameServerUrl("https://builds.example.com", "https://builds.example.com/"))
        assertTrue(isSameServerUrl("HTTPS://Builds.Example.COM:443/", "https://builds.example.com"))
        assertTrue(isSameServerUrl("http://127.0.0.1:80/morpha/", "http://127.0.0.1/morpha"))

        assertFalse(isSameServerUrl("https://staging.example.com", "https://prod.example.com"))
        assertFalse(isSameServerUrl("https://builds.example.com:8443", "https://builds.example.com"))
        assertFalse(isSameServerUrl("http://builds.example.com", "https://builds.example.com"))
        assertFalse(isSameServerUrl("https://builds.example.com/a", "https://builds.example.com/b"))
        assertFalse(isSameServerUrl("", "https://builds.example.com"))
    }
}
