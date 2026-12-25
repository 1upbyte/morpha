package app.morphe.manager.remote

import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonPrimitive
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNull
import kotlin.test.assertTrue

class ApkUrlResolverTest {
    private val json = Json {
        encodeDefaults = true
        isLenient = true
        ignoreUnknownKeys = true
    }

    @Test
    fun `validateHttpUrl accepts http and https and rejects local schemes`() {
        assertEquals("https://example.org/app.apk", validateHttpUrl(" https://example.org/app.apk "))
        assertEquals("http://127.0.0.1:8080", validateHttpUrl("http://127.0.0.1:8080"))
        assertNull(validateHttpUrl("file:///sdcard/app.apk"))
        assertNull(validateHttpUrl("content://com.example/apk"))
        assertNull(validateHttpUrl("not a url"))
        assertNull(validateHttpUrl(""))
    }

    @Test
    fun `isInsecureHttpUrl flags http but not https`() {
        assertTrue(isInsecureHttpUrl("http://10.0.0.5:8080"))
        assertTrue(isInsecureHttpUrl("HTTP://builds.local"))
        assertFalse(isInsecureHttpUrl("https://builds.example.com"))
        assertFalse(isInsecureHttpUrl(""))
    }

    @Test
    fun `normalizeOptionalSha256 validates hex length`() {
        val digest = "A".repeat(64)
        assertEquals("a".repeat(64), normalizeOptionalSha256(" $digest "))
        assertNull(normalizeOptionalSha256(""))
        assertNull(normalizeOptionalSha256("   "))
        assertFailsWith<IllegalArgumentException> {
            normalizeOptionalSha256("abc123")
        }
    }

    @Test
    fun `selectBestCatalogEntry prefers matching device abi then universal`() {
        val raw = """
            {
              "apps": [
                {
                  "package_name": "com.example.app",
                  "version": "2.0",
                  "url": "https://cdn.example.org/app-universal.apk"
                },
                {
                  "package_name": "com.example.app",
                  "version": "2.0",
                  "url": "https://cdn.example.org/app-arm64.apk",
                  "sha256": "${"b".repeat(64)}",
                  "architectures": ["arm64-v8a"]
                },
                {
                  "package_name": "com.example.app",
                  "version": "2.0",
                  "url": "https://cdn.example.org/app-x86_64.apk",
                  "architectures": ["x86_64"]
                }
              ]
            }
        """.trimIndent()

        val entries = parseCatalogJson(raw, json)
        assertEquals(3, entries.size)

        val arm64 = selectBestCatalogEntry(entries, "com.example.app", "2.0", listOf("arm64-v8a", "armeabi-v7a"))
        assertEquals("https://cdn.example.org/app-arm64.apk", arm64?.url)

        val x86 = selectBestCatalogEntry(entries, "com.example.app", "2.0", listOf("x86_64"))
        assertEquals("https://cdn.example.org/app-x86_64.apk", x86?.url)

        val fallback = selectBestCatalogEntry(entries, "com.example.app", "2.0", listOf("armeabi-v7a"))
        assertEquals("https://cdn.example.org/app-universal.apk", fallback?.url)

        assertNull(selectBestCatalogEntry(entries, "com.example.app", "9.9", listOf("arm64-v8a")))
    }

    @Test
    fun `encodePatchOptions converts primitives and lists cleanly`() {
        val encoded = encodePatchOptions(
            mapOf(
                "flag" to true,
                "count" to 42,
                "label" to "custom \"name\"",
                "items" to listOf("a", "b"),
                "ignored" to null
            )
        )
        assertEquals(JsonPrimitive(true), encoded["flag"])
        assertEquals(JsonPrimitive(42), encoded["count"])
        assertEquals(JsonPrimitive("custom \"name\""), encoded["label"])
        assertEquals(JsonArray(listOf(JsonPrimitive("a"), JsonPrimitive("b"))), encoded["items"])
        assertFalse("ignored" in encoded)

        // Ensure patches without options serialize "options":{} (never null) so Morphe CLI parses options.json.
        val patchJson = json.encodeToString(RemotePatch.serializer(), RemotePatch(name = "Test Patch"))
        assertTrue(patchJson.contains("\"options\":{}"), "Expected empty options object, got: $patchJson")
    }
}
