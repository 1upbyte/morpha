package app.morphe.manager.ui.screen.settings.remote

import androidx.compose.foundation.layout.*
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import app.morphe.manager.R
import app.morphe.manager.ui.screen.shared.*
import app.morphe.manager.ui.viewmodel.ConnectionTestState
import app.morphe.manager.ui.viewmodel.RemoteBuilderSettingsViewModel
import com.composables.icons.materialsymbols.MaterialSymbols
import com.composables.icons.materialsymbols.rounded.*
import org.koin.androidx.compose.koinViewModel

@Composable
fun RemoteBuilderSettings(
    onOpenRemoteBuilds: () -> Unit,
    viewModel: RemoteBuilderSettingsViewModel = koinViewModel()
) {
    val autoBuildEnabled by viewModel.prefs.remoteAutoBuildEnabled.getAsState()
    val stripUnusedLibs by viewModel.prefs.stripUnusedNativeLibs.getAsState()
    val catalogUrls by viewModel.prefs.remoteApkCatalogUrls.getAsState()
    val savedUrls by viewModel.savedApkUrls.collectAsStateWithLifecycle()

    var showToken by remember { mutableStateOf(false) }
    var newCatalogInput by remember { mutableStateOf("") }
    var catalogInputError by remember { mutableStateOf<String?>(null) }

    SettingsColumn {
        SettingsSection(
            title = stringResource(R.string.remote_builder_connection_section),
            icon = MaterialSymbols.Rounded.Cloud
        ) {
            SettingsGroup {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(Defaults.SpaceLarge),
                    verticalArrangement = Arrangement.spacedBy(Defaults.SpaceMedium)
                ) {
                    OutlinedTextField(
                        value = viewModel.serverUrlInput,
                        onValueChange = viewModel::onServerUrlChange,
                        label = { Text(stringResource(R.string.remote_builder_server_url_label)) },
                        placeholder = { Text("https://builds.example.com") },
                        singleLine = true,
                        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri),
                        modifier = Modifier.fillMaxWidth()
                    )

                    if (viewModel.isHttpWarningVisible) {
                        Surface(
                            color = MaterialTheme.colorScheme.errorContainer,
                            contentColor = MaterialTheme.colorScheme.onErrorContainer,
                            shape = MaterialTheme.shapes.medium,
                            modifier = Modifier.fillMaxWidth()
                        ) {
                            Row(
                                modifier = Modifier.padding(12.dp),
                                horizontalArrangement = Arrangement.spacedBy(10.dp),
                                verticalAlignment = Alignment.CenterVertically
                            ) {
                                Icon(
                                    imageVector = MaterialSymbols.Rounded.Warning,
                                    contentDescription = null
                                )
                                Text(
                                    text = stringResource(R.string.remote_builder_http_warning),
                                    style = MaterialTheme.typography.bodySmall
                                )
                            }
                        }
                    }

                    OutlinedTextField(
                        value = viewModel.tokenInput,
                        onValueChange = viewModel::onTokenChange,
                        label = { Text(stringResource(R.string.remote_builder_bearer_token_label)) },
                        singleLine = true,
                        visualTransformation = if (showToken) {
                            VisualTransformation.None
                        } else {
                            PasswordVisualTransformation()
                        },
                        trailingIcon = {
                            IconButton(onClick = { showToken = !showToken }) {
                                Icon(
                                    imageVector = if (showToken) {
                                        MaterialSymbols.Rounded.Visibility_off
                                    } else {
                                        MaterialSymbols.Rounded.Visibility
                                    },
                                    contentDescription = null
                                )
                            }
                        },
                        modifier = Modifier.fillMaxWidth()
                    )

                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.spacedBy(8.dp)
                    ) {
                        Button(
                            onClick = viewModel::saveAndTestConnection,
                            enabled = viewModel.testState !is ConnectionTestState.Testing,
                            modifier = Modifier.weight(1f)
                        ) {
                            if (viewModel.testState is ConnectionTestState.Testing) {
                                CircularProgressIndicator(
                                    modifier = Modifier.size(16.dp),
                                    strokeWidth = 2.dp
                                )
                                Spacer(Modifier.width(8.dp))
                            }
                            Text(stringResource(R.string.remote_builder_save_and_test))
                        }
                        OutlinedButton(onClick = onOpenRemoteBuilds) {
                            Text(stringResource(R.string.remote_builds_title))
                        }
                    }

                    when (val state = viewModel.testState) {
                        is ConnectionTestState.Success -> {
                            Text(
                                text = stringResource(R.string.remote_builder_test_success),
                                color = MaterialTheme.colorScheme.primary,
                                style = MaterialTheme.typography.bodySmall,
                                fontWeight = FontWeight.Medium
                            )
                        }
                        is ConnectionTestState.Failure -> {
                            Text(
                                text = state.message,
                                color = MaterialTheme.colorScheme.error,
                                style = MaterialTheme.typography.bodySmall
                            )
                        }
                        else -> Unit
                    }
                }
            }
        }

        SettingsSection(
            title = stringResource(R.string.remote_builder_behavior_section),
            icon = MaterialSymbols.Rounded.Tune
        ) {
            SettingsGroup {
                SettingsSwitchItem(
                    checked = autoBuildEnabled,
                    onToggle = { viewModel.setAutoBuildEnabled(!autoBuildEnabled) },
                    icon = MaterialSymbols.Rounded.Autorenew,
                    title = stringResource(R.string.remote_builder_auto_build_title),
                    subtitle = stringResource(R.string.remote_builder_auto_build_description)
                )

                val abiLabel = viewModel.primaryDeviceAbi.ifBlank { "device ABI" }
                SettingsSwitchItem(
                    checked = stripUnusedLibs,
                    onToggle = { viewModel.setOptimizeArchitecture(!stripUnusedLibs) },
                    icon = MaterialSymbols.Rounded.Layers_clear,
                    title = stringResource(R.string.remote_builder_optimize_arch_title),
                    subtitle = if (stripUnusedLibs) {
                        stringResource(R.string.remote_builder_optimize_arch_on, abiLabel)
                    } else {
                        stringResource(R.string.remote_builder_optimize_arch_off)
                    }
                )
            }
        }

        SettingsSection(
            title = stringResource(R.string.remote_builder_catalogs_section),
            icon = MaterialSymbols.Rounded.Link
        ) {
            SettingsGroup {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(Defaults.SpaceLarge),
                    verticalArrangement = Arrangement.spacedBy(Defaults.SpaceSmall)
                ) {
                    Text(
                        text = stringResource(R.string.remote_builder_catalogs_description),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant
                    )

                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                        verticalAlignment = Alignment.CenterVertically
                    ) {
                        OutlinedTextField(
                            value = newCatalogInput,
                            onValueChange = {
                                newCatalogInput = it
                                catalogInputError = null
                            },
                            label = { Text(stringResource(R.string.remote_builder_catalog_url_label)) },
                            placeholder = { Text("https://example.com/apks.json") },
                            singleLine = true,
                            isError = catalogInputError != null,
                            modifier = Modifier.weight(1f)
                        )
                        FilledTonalButton(
                            onClick = {
                                val err = viewModel.addCatalogUrl(newCatalogInput)
                                if (err == null) {
                                    newCatalogInput = ""
                                    catalogInputError = null
                                } else {
                                    catalogInputError = err
                                }
                            }
                        ) {
                            Text(stringResource(R.string.add))
                        }
                    }

                    catalogInputError?.let { err ->
                        Text(
                            text = err,
                            color = MaterialTheme.colorScheme.error,
                            style = MaterialTheme.typography.bodySmall
                        )
                    }

                    if (catalogUrls.isNotEmpty()) {
                        catalogUrls.sorted().forEach { url ->
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.SpaceBetween
                            ) {
                                Text(
                                    text = url,
                                    style = MaterialTheme.typography.bodySmall,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                    modifier = Modifier.weight(1f)
                                )
                                IconButton(onClick = { viewModel.removeCatalogUrl(url) }) {
                                    Icon(
                                        imageVector = MaterialSymbols.Rounded.Delete,
                                        contentDescription = stringResource(R.string.delete)
                                    )
                                }
                            }
                        }

                        OutlinedButton(
                            onClick = viewModel::refreshCatalogs,
                            enabled = !viewModel.refreshingCatalogs
                        ) {
                            Text(
                                if (viewModel.refreshingCatalogs) {
                                    stringResource(R.string.loading)
                                } else {
                                    stringResource(R.string.remote_builder_refresh_catalogs)
                                }
                            )
                        }
                    }

                    viewModel.catalogStatusMessage?.let { status ->
                        Text(
                            text = status,
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant
                        )
                    }
                }
            }
        }

        if (savedUrls.isNotEmpty()) {
            SettingsSection(
                title = stringResource(R.string.remote_builder_saved_urls_section),
                icon = MaterialSymbols.Rounded.Bookmark
            ) {
                SettingsGroup {
                    Column(
                        modifier = Modifier
                            .fillMaxWidth()
                            .padding(Defaults.SpaceLarge),
                        verticalArrangement = Arrangement.spacedBy(8.dp)
                    ) {
                        savedUrls.forEach { entry ->
                            Row(
                                modifier = Modifier.fillMaxWidth(),
                                verticalAlignment = Alignment.CenterVertically
                            ) {
                                Column(modifier = Modifier.weight(1f)) {
                                    Text(
                                        text = "${entry.packageName} (${entry.version})",
                                        style = MaterialTheme.typography.bodyMedium,
                                        fontWeight = FontWeight.Medium
                                    )
                                    Text(
                                        text = entry.url,
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        maxLines = 1,
                                        overflow = TextOverflow.Ellipsis
                                    )
                                }
                                IconButton(onClick = { viewModel.deleteSavedApkUrl(entry) }) {
                                    Icon(
                                        imageVector = MaterialSymbols.Rounded.Delete,
                                        contentDescription = stringResource(R.string.delete)
                                    )
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}
