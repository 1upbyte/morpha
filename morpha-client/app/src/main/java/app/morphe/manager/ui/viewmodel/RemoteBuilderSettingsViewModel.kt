package app.morphe.manager.ui.viewmodel

import android.os.Build
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.morphe.manager.data.room.remote.SavedApkUrl
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.notification.UpdateNotificationDelivery
import app.morphe.manager.remote.ApkUrlResolver
import app.morphe.manager.remote.MorphaServerClient
import app.morphe.manager.remote.RemoteCredentialsStore
import app.morphe.manager.remote.isInsecureHttpUrl
import app.morphe.manager.remote.normalizeServerUrl
import app.morphe.manager.remote.validateHttpUrl
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch

sealed interface ConnectionTestState {
    data object Idle : ConnectionTestState
    data object Testing : ConnectionTestState
    data object Success : ConnectionTestState
    data class Failure(val message: String) : ConnectionTestState
}

class RemoteBuilderSettingsViewModel(
    val prefs: PreferencesManager,
    private val credentialsStore: RemoteCredentialsStore,
    private val serverClient: MorphaServerClient,
    private val apkUrlResolver: ApkUrlResolver,
    private val updateDelivery: UpdateNotificationDelivery
) : ViewModel() {

    var serverUrlInput by mutableStateOf(prefs.remoteServerUrl.getBlocking())
        private set

    var tokenInput by mutableStateOf(credentialsStore.getToken())
        private set

    var testState by mutableStateOf<ConnectionTestState>(ConnectionTestState.Idle)
        private set

    var catalogStatusMessage by mutableStateOf<String?>(null)
        private set

    var refreshingCatalogs by mutableStateOf(false)
        private set

    val isHttpWarningVisible: Boolean
        get() = isInsecureHttpUrl(serverUrlInput)

    val primaryDeviceAbi: String
        get() = Build.SUPPORTED_ABIS?.firstOrNull().orEmpty()

    val savedApkUrls: StateFlow<List<SavedApkUrl>> = apkUrlResolver.observeSavedUrls()
        .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyList())

    fun onServerUrlChange(value: String) {
        serverUrlInput = value
        if (testState !is ConnectionTestState.Idle) testState = ConnectionTestState.Idle
    }

    fun onTokenChange(value: String) {
        tokenInput = value
        if (testState !is ConnectionTestState.Idle) testState = ConnectionTestState.Idle
    }

    fun saveAndTestConnection() {
        viewModelScope.launch {
            val normalized = normalizeServerUrl(serverUrlInput)
            val validUrl = validateHttpUrl(normalized)
            if (validUrl == null) {
                testState = ConnectionTestState.Failure("Enter a valid http:// or https:// server URL.")
                return@launch
            }
            val cleanToken = tokenInput.trim()
            if (cleanToken.isEmpty()) {
                testState = ConnectionTestState.Failure("Enter a bearer token.")
                return@launch
            }
            credentialsStore.save(validUrl, cleanToken)
            serverUrlInput = validUrl
            tokenInput = cleanToken
            testState = ConnectionTestState.Testing
            val result = serverClient.healthCheck(validUrl, cleanToken)
            testState = result.fold(
                onSuccess = { ConnectionTestState.Success },
                onFailure = { ConnectionTestState.Failure(it.message ?: "Connection failed") }
            )
        }
    }

    fun saveCredentialsOnly() {
        viewModelScope.launch {
            val normalized = normalizeServerUrl(serverUrlInput)
            credentialsStore.save(normalized, tokenInput.trim())
            serverUrlInput = normalized
        }
    }

    fun setAutoBuildEnabled(enabled: Boolean) {
        viewModelScope.launch {
            prefs.remoteAutoBuildEnabled.update(enabled)
            updateDelivery.sync()
        }
    }

    fun setOptimizeArchitecture(enabled: Boolean) {
        viewModelScope.launch {
            prefs.stripUnusedNativeLibs.update(enabled)
        }
    }

    fun addCatalogUrl(rawUrl: String): String? {
        val valid = validateHttpUrl(rawUrl)
            ?: return "Enter a valid http:// or https:// catalog URL."
        viewModelScope.launch {
            val current = prefs.remoteApkCatalogUrls.get()
            prefs.remoteApkCatalogUrls.update(current + valid)
            refreshCatalogs()
        }
        return null
    }

    fun removeCatalogUrl(url: String) {
        viewModelScope.launch {
            val current = prefs.remoteApkCatalogUrls.get()
            prefs.remoteApkCatalogUrls.update(current - url)
            apkUrlResolver.clearCatalogCache()
        }
    }

    fun refreshCatalogs() {
        if (refreshingCatalogs) return
        viewModelScope.launch {
            refreshingCatalogs = true
            catalogStatusMessage = null
            try {
                val count = apkUrlResolver.refreshCatalogs()
                catalogStatusMessage = "Loaded $count catalog entry(ies)."
            } catch (e: Exception) {
                catalogStatusMessage = e.message ?: "Catalog refresh failed."
            } finally {
                refreshingCatalogs = false
            }
        }
    }

    fun deleteSavedApkUrl(entry: SavedApkUrl) {
        viewModelScope.launch {
            apkUrlResolver.removeSavedUrl(entry.packageName, entry.version)
        }
    }
}
