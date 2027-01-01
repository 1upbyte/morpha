package app.morphe.manager.remote

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import android.util.Log
import app.morphe.manager.domain.manager.PreferencesManager
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.combine
import java.net.URI
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

private const val TAG = "Morpha Credentials"
private const val KEYSTORE_PROVIDER = "AndroidKeyStore"
private const val KEY_ALIAS = "morpha_remote_bearer_token_v1"
private const val PREFS_NAME = "morpha_remote_secrets"
private const val KEY_ENCRYPTED_TOKEN = "encrypted_token"
private const val GCM_TAG_BITS = 128

data class RemoteServerEndpoint(
    val baseUrl: String,
    val token: String
) {
    val isConfigured: Boolean get() = baseUrl.isNotBlank() && token.isNotBlank()
    val isInsecureHttp: Boolean get() = isInsecureHttpUrl(baseUrl)
}

interface RemoteEndpointProvider {
    suspend fun currentEndpoint(): RemoteServerEndpoint
}

/**
 * Stores the morpha-server bearer token encrypted with an Android Keystore AES-256-GCM key,
 * paired with the configured server URL from [PreferencesManager].
 */
class RemoteCredentialsStore(
    context: Context,
    private val prefs: PreferencesManager
) : RemoteEndpointProvider {
    private val sharedPrefs = context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
    private val _tokenFlow = MutableStateFlow(readStoredToken())
    val tokenFlow: StateFlow<String> = _tokenFlow.asStateFlow()

    val endpointFlow: Flow<RemoteServerEndpoint> = combine(
        prefs.remoteServerUrl.flow,
        tokenFlow
    ) { url, token ->
        RemoteServerEndpoint(
            baseUrl = normalizeServerUrl(url),
            token = token.trim()
        )
    }

    override suspend fun currentEndpoint(): RemoteServerEndpoint = RemoteServerEndpoint(
        baseUrl = normalizeServerUrl(prefs.remoteServerUrl.get()),
        token = _tokenFlow.value.trim()
    )

    fun currentEndpointBlocking(): RemoteServerEndpoint = RemoteServerEndpoint(
        baseUrl = normalizeServerUrl(prefs.remoteServerUrl.getBlocking()),
        token = _tokenFlow.value.trim()
    )

    fun getToken(): String = _tokenFlow.value

    suspend fun save(baseUrl: String, token: String) {
        val normalizedUrl = normalizeServerUrl(baseUrl)
        val trimmedToken = token.trim()
        prefs.remoteServerUrl.update(normalizedUrl)
        setToken(trimmedToken)
    }

    fun setToken(token: String) {
        val trimmed = token.trim()
        if (trimmed.isEmpty()) {
            sharedPrefs.edit().remove(KEY_ENCRYPTED_TOKEN).apply()
            _tokenFlow.value = ""
            return
        }
        val encrypted = encryptToken(trimmed)
        sharedPrefs.edit().putString(KEY_ENCRYPTED_TOKEN, encrypted).apply()
        _tokenFlow.value = trimmed
    }

    fun clearToken() = setToken("")

    private fun readStoredToken(): String {
        val raw = sharedPrefs.getString(KEY_ENCRYPTED_TOKEN, null) ?: return ""
        return decryptToken(raw)
    }

    private fun getOrCreateSecretKey(): SecretKey {
        val keyStore = KeyStore.getInstance(KEYSTORE_PROVIDER).apply { load(null) }
        val existing = keyStore.getKey(KEY_ALIAS, null) as? SecretKey
        if (existing != null) return existing

        val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, KEYSTORE_PROVIDER)
        val spec = KeyGenParameterSpec.Builder(
            KEY_ALIAS,
            KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT
        )
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build()
        generator.init(spec)
        return generator.generateKey()
    }

    private fun encryptToken(plainText: String): String {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, getOrCreateSecretKey())
        val iv = cipher.iv
        val cipherText = cipher.doFinal(plainText.toByteArray(Charsets.UTF_8))
        return Base64.encodeToString(iv, Base64.NO_WRAP) + ":" +
                Base64.encodeToString(cipherText, Base64.NO_WRAP)
    }

    private fun decryptToken(stored: String): String {
        val parts = stored.split(':', limit = 2)
        if (parts.size != 2) return ""
        return runCatching {
            val iv = Base64.decode(parts[0], Base64.NO_WRAP)
            val cipherText = Base64.decode(parts[1], Base64.NO_WRAP)
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.DECRYPT_MODE, getOrCreateSecretKey(), GCMParameterSpec(GCM_TAG_BITS, iv))
            String(cipher.doFinal(cipherText), Charsets.UTF_8)
        }.onFailure {
            Log.w(TAG, "Failed to decrypt stored server token; clearing unreadable entry", it)
            sharedPrefs.edit().remove(KEY_ENCRYPTED_TOKEN).apply()
        }.getOrDefault("")
    }
}

fun normalizeServerUrl(raw: String): String {
    val trimmed = raw.trim().trimEnd('/')
    if (trimmed.isEmpty()) return ""
    return trimmed
}

fun isSameServerUrl(first: String, second: String): Boolean {
    val normA = normalizeServerUrl(first)
    val normB = normalizeServerUrl(second)
    if (normA == normB) return true
    if (normA.isEmpty() || normB.isEmpty()) return false
    val uriA = runCatching { URI(normA) }.getOrNull() ?: return false
    val uriB = runCatching { URI(normB) }.getOrNull() ?: return false
    val schemeA = uriA.scheme?.lowercase() ?: return false
    val schemeB = uriB.scheme?.lowercase() ?: return false
    val hostA = uriA.host?.lowercase() ?: return false
    val hostB = uriB.host?.lowercase() ?: return false
    val portA = uriA.port.takeIf { it != -1 } ?: defaultPortForScheme(schemeA)
    val portB = uriB.port.takeIf { it != -1 } ?: defaultPortForScheme(schemeB)
    val pathA = (uriA.rawPath ?: "").trimEnd('/')
    val pathB = (uriB.rawPath ?: "").trimEnd('/')
    return schemeA == schemeB && hostA == hostB && portA == portB && pathA == pathB
}

private fun defaultPortForScheme(scheme: String): Int = when (scheme) {
    "http" -> 80
    "https" -> 443
    else -> -1
}

fun validateHttpUrl(raw: String): String? {
    val trimmed = raw.trim()
    if (trimmed.isEmpty()) return null
    val uri = runCatching { URI(trimmed) }.getOrNull() ?: return null
    val scheme = uri.scheme?.lowercase() ?: return null
    if (scheme != "http" && scheme != "https") return null
    if (uri.host.isNullOrBlank()) return null
    return trimmed
}

fun isInsecureHttpUrl(raw: String): Boolean {
    val uri = runCatching { URI(raw.trim()) }.getOrNull() ?: return false
    return uri.scheme?.equals("http", ignoreCase = true) == true
}
