package app.morphe.manager.ui.screen.remote

import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import app.morphe.manager.R
import app.morphe.manager.domain.bundles.BundledAppTarget
import app.morphe.manager.remote.ApkUrlSource
import app.morphe.manager.remote.ResolvedApkUrl
import app.morphe.manager.remote.validateHttpUrl
import kotlinx.coroutines.CancellationException

/**
 * Dialog shown before starting a remote build so the user can choose a compatible app version and
 * supply/confirm the direct public HTTP(S) APK URL sent to morpha-server.
 *
 * The phone never downloads the stock APK itself.
 */
@Composable
fun RemoteApkUrlDialog(
    appName: String,
    packageName: String,
    compatibleVersions: List<BundledAppTarget>,
    initialVersion: String,
    initialUrl: String,
    initialSha256: String,
    initialSource: ApkUrlSource?,
    isExpertMode: Boolean,
    onResolveForVersion: suspend (String) -> ResolvedApkUrl?,
    onDismiss: () -> Unit,
    onConfirm: (version: String, url: String, sha256: String?) -> Unit,
    confirmText: String? = null
) {
    val distinctVersions = remember(compatibleVersions) {
        compatibleVersions.mapNotNull { it.target.version }.distinct()
    }

    var selectedVersion by remember(initialVersion) {
        mutableStateOf(initialVersion.ifBlank { distinctVersions.firstOrNull().orEmpty() })
    }
    var urlInput by remember(initialUrl) { mutableStateOf(initialUrl) }
    var shaInput by remember(initialSha256) { mutableStateOf(initialSha256) }
    var resolvedSource by remember(initialSource) { mutableStateOf(initialSource) }
    var validationError by remember { mutableStateOf<String?>(null) }
    var versionChanged by remember { mutableStateOf(false) }
    var inputRevision by remember { mutableIntStateOf(0) }

    fun changeVersion(value: String) {
        if (value == selectedVersion) return
        selectedVersion = value
        urlInput = ""
        shaInput = ""
        resolvedSource = null
        validationError = null
        inputRevision++
        versionChanged = true
    }

    LaunchedEffect(selectedVersion) {
        if (!versionChanged || selectedVersion.isBlank()) return@LaunchedEffect
        val revision = inputRevision
        val resolved = try {
            onResolveForVersion(selectedVersion.trim())
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            validationError = e.message ?: "Could not resolve an APK URL. Enter one manually."
            return@LaunchedEffect
        }
        // Cancellation keeps an older version's lookup from winning. A manual edit made while
        // this lookup was running also takes precedence over its answer.
        if (revision == inputRevision && resolved != null) {
            urlInput = resolved.url
            shaInput = resolved.sha256.orEmpty()
            resolvedSource = resolved.source
        }
    }

    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.remote_apk_dialog_title, appName)) },
        text = {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .verticalScroll(rememberScrollState()),
                verticalArrangement = Arrangement.spacedBy(10.dp)
            ) {
                Text(
                    text = stringResource(R.string.remote_apk_dialog_hint, packageName),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant
                )

                if (distinctVersions.isNotEmpty()) {
                    Text(
                        text = stringResource(R.string.remote_apk_dialog_version_label),
                        style = MaterialTheme.typography.labelMedium,
                        fontWeight = FontWeight.Medium
                    )
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.spacedBy(6.dp)
                    ) {
                        distinctVersions.take(4).forEach { ver ->
                            FilterChip(
                                selected = selectedVersion == ver,
                                onClick = { changeVersion(ver) },
                                label = { Text(ver) }
                            )
                        }
                    }
                }

                OutlinedTextField(
                    value = selectedVersion,
                    onValueChange = ::changeVersion,
                    label = { Text(stringResource(R.string.version)) },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth()
                )

                OutlinedTextField(
                    value = urlInput,
                    onValueChange = {
                        urlInput = it
                        inputRevision++
                        resolvedSource = null
                        validationError = null
                    },
                    label = { Text(stringResource(R.string.remote_apk_dialog_url_label)) },
                    placeholder = { Text("https://example.org/app.apk") },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri),
                    modifier = Modifier.fillMaxWidth()
                )

                resolvedSource?.let { src ->
                    Text(
                        text = when (src) {
                            ApkUrlSource.SAVED -> stringResource(R.string.remote_apk_dialog_source_saved)
                            ApkUrlSource.CATALOG -> stringResource(R.string.remote_apk_dialog_source_catalog)
                        },
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.primary
                    )
                }

                OutlinedTextField(
                    value = shaInput,
                    onValueChange = {
                        shaInput = it
                        inputRevision++
                        validationError = null
                    },
                    label = { Text(stringResource(R.string.remote_apk_dialog_sha_label)) },
                    placeholder = { Text("Optional 64-hex SHA-256") },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth()
                )

                validationError?.let { err ->
                    Text(
                        text = err,
                        color = MaterialTheme.colorScheme.error,
                        style = MaterialTheme.typography.bodySmall
                    )
                }
            }
        },
        confirmButton = {
            Button(
                onClick = {
                    val cleanVersion = selectedVersion.trim()
                    if (cleanVersion.isEmpty()) {
                        validationError = "App version is required."
                        return@Button
                    }
                    val cleanUrl = validateHttpUrl(urlInput)
                    if (cleanUrl == null) {
                        validationError = "Enter a valid direct http:// or https:// APK URL."
                        return@Button
                    }
                    val cleanSha = shaInput.trim().lowercase().ifBlank { null }
                    if (cleanSha != null && !cleanSha.matches(Regex("^[a-f0-9]{64}$"))) {
                        validationError = "SHA-256 must be 64 hexadecimal characters."
                        return@Button
                    }
                    onConfirm(cleanVersion, cleanUrl, cleanSha)
                }
            ) {
                Text(
                    confirmText ?: if (isExpertMode) {
                        stringResource(R.string.remote_apk_dialog_configure_patches)
                    } else {
                        stringResource(R.string.remote_apk_dialog_start_build)
                    }
                )
            }
        },
        dismissButton = {
            TextButton(onClick = onDismiss) {
                Text(stringResource(android.R.string.cancel))
            }
        }
    )
}
