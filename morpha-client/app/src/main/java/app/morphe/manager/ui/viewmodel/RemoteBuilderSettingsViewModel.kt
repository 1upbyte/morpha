package app.morphe.manager.ui.viewmodel

import android.os.Build
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.notification.UpdateNotificationDelivery
import app.morphe.manager.remote.MorphaServerClient
import app.morphe.manager.remote.RemoteBuildRepository
import app.morphe.manager.remote.RemoteCredentialsStore
import app.morphe.manager.remote.isInsecureHttpUrl
import app.morphe.manager.remote.isSameServerUrl
import app.morphe.manager.remote.normalizeServerUrl
import app.morphe.manager.remote.validateHttpUrl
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
    private val remoteBuildRepository: RemoteBuildRepository,
    private val updateDelivery: UpdateNotificationDelivery
) : ViewModel() {

    var serverUrlInput by mutableStateOf(prefs.remoteServerUrl.getBlocking())
        private set

    var tokenInput by mutableStateOf(credentialsStore.getToken())
        private set

    var testState by mutableStateOf<ConnectionTestState>(ConnectionTestState.Idle)
        private set

    val isHttpWarningVisible: Boolean
        get() = isInsecureHttpUrl(serverUrlInput)

    val primaryDeviceAbi: String
        get() = Build.SUPPORTED_ABIS?.firstOrNull().orEmpty()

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
            serverUrlInput = validUrl
            tokenInput = cleanToken
            testState = ConnectionTestState.Testing
            val result = serverClient.healthCheck(validUrl, cleanToken)
            testState = result.fold(
                onSuccess = {
                    val previousUrl = normalizeServerUrl(prefs.remoteServerUrl.get())
                    val serverChanged = previousUrl.isNotBlank() && !isSameServerUrl(previousUrl, validUrl)
                    runCatching {
                        if (serverChanged) {
                            remoteBuildRepository.clearLocalServerState()
                        }
                        credentialsStore.save(validUrl, cleanToken)
                    }.fold(
                        onSuccess = {
                            updateDelivery.sync()
                            if (serverChanged) {
                                launch { runCatching { remoteBuildRepository.syncHistory(limit = 50) } }
                            }
                            ConnectionTestState.Success
                        },
                        onFailure = { ConnectionTestState.Failure(it.message ?: "Failed to save credentials") }
                    )
                },
                onFailure = { ConnectionTestState.Failure(it.message ?: "Connection failed") }
            )
        }
    }

    fun saveCredentialsOnly() {
        viewModelScope.launch {
            val normalized = normalizeServerUrl(serverUrlInput)
            val validUrl = validateHttpUrl(normalized) ?: return@launch
            val cleanToken = tokenInput.trim()
            if (cleanToken.isEmpty()) return@launch
            val previousUrl = normalizeServerUrl(prefs.remoteServerUrl.get())
            val serverChanged = previousUrl.isNotBlank() && !isSameServerUrl(previousUrl, validUrl)
            runCatching {
                if (serverChanged) {
                    remoteBuildRepository.clearLocalServerState()
                }
                credentialsStore.save(validUrl, cleanToken)
            }
                .onSuccess {
                    serverUrlInput = validUrl
                    tokenInput = cleanToken
                    updateDelivery.sync()
                    if (serverChanged) {
                        launch { runCatching { remoteBuildRepository.syncHistory(limit = 50) } }
                    }
                }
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
}
