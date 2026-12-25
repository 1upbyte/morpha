package app.morphe.manager.ui.screen.remote

import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import app.morphe.manager.R
import app.morphe.manager.data.room.remote.RemoteBuildJob
import app.morphe.manager.remote.SigningCompatibility
import app.morphe.manager.ui.model.navigation.Patcher
import app.morphe.manager.ui.screen.settings.system.InstallerFlowDialogs
import app.morphe.manager.ui.screen.shared.*
import app.morphe.manager.ui.viewmodel.InstallViewModel
import app.morphe.manager.ui.viewmodel.RemoteBuildsViewModel
import com.composables.icons.materialsymbols.MaterialSymbols
import com.composables.icons.materialsymbols.rounded.*
import kotlinx.coroutines.launch
import org.koin.androidx.compose.koinViewModel

@Composable
fun RemoteBuildsScreen(
    onBack: () -> Unit,
    onReconnect: (Patcher.ViewModelParams) -> Unit,
    onOpenRemoteSettings: () -> Unit,
    viewModel: RemoteBuildsViewModel = koinViewModel(),
    installViewModel: InstallViewModel = koinViewModel()
) {
    val jobs by viewModel.jobs.collectAsStateWithLifecycle()
    val signingCompatByJobId by viewModel.signingCompatByJobId.collectAsStateWithLifecycle()
    val isServerConfigured by viewModel.isServerConfiguredFlow.collectAsStateWithLifecycle()
    val coroutineScope = rememberCoroutineScope()
    val installState = installViewModel.installState
    val installStateAtOpen = remember { installState }
    var installConflict by remember { mutableStateOf<InstallViewModel.InstallState.Conflict?>(null) }

    LaunchedEffect(installState) {
        if (installState === installStateAtOpen) return@LaunchedEffect
        viewModel.onInstallStateChanged(installState)
        installConflict = installState as? InstallViewModel.InstallState.Conflict
    }

    InstallerFlowDialogs(installViewModel = installViewModel)

    installConflict?.let { conflict ->
        AlertDialog(
            onDismissRequest = {
                installConflict = null
                installViewModel.resetInstallState()
            },
            icon = { Icon(MaterialSymbols.Rounded.Warning, contentDescription = null) },
            title = { Text(stringResource(R.string.remote_builds_signing_mismatch_title)) },
            text = {
                Text(
                    if (conflict.canUninstall) {
                        "An existing installation of ${conflict.packageName} conflicts with this build. Uninstall it and install the new build?"
                    } else {
                        "Installation conflicted with ${conflict.packageName}, which cannot be uninstalled from Morpha."
                    }
                )
            },
            confirmButton = {
                if (conflict.canUninstall) {
                    TextButton(
                        onClick = {
                            installConflict = null
                            installViewModel.requestUninstall(conflict.packageName, installAfterUninstall = true)
                        }
                    ) {
                        Text(stringResource(R.string.uninstall))
                    }
                } else {
                    TextButton(
                        onClick = {
                            installConflict = null
                            installViewModel.resetInstallState()
                        }
                    ) {
                        Text(stringResource(R.string.close))
                    }
                }
            },
            dismissButton = if (conflict.canUninstall) {
                {
                    TextButton(
                        onClick = {
                            installConflict = null
                            installViewModel.resetInstallState()
                        }
                    ) {
                        Text(stringResource(android.R.string.cancel))
                    }
                }
            } else null
        )
    }

    viewModel.viewingLogsJobId?.let { jobId ->
        AlertDialog(
            onDismissRequest = viewModel::closeLogs,
            title = { Text("Build logs (${jobId.take(8)})") },
            text = {
                if (viewModel.loadingLogs) {
                    Box(
                        modifier = Modifier
                            .fillMaxWidth()
                            .height(120.dp),
                        contentAlignment = Alignment.Center
                    ) {
                        CircularProgressIndicator()
                    }
                } else {
                    Text(
                        text = viewModel.viewingLogsText.orEmpty(),
                        style = MaterialTheme.typography.bodySmall.copy(fontFamily = FontFamily.Monospace),
                        modifier = Modifier
                            .heightIn(max = 360.dp)
                            .verticalScroll(rememberScrollState())
                    )
                }
            },
            confirmButton = {
                TextButton(onClick = viewModel::closeLogs) {
                    Text(stringResource(R.string.close))
                }
            }
        )
    }

    viewModel.signingWarning?.let { (job, mismatch) ->
        AlertDialog(
            onDismissRequest = viewModel::dismissSigningWarning,
            icon = { Icon(MaterialSymbols.Rounded.Warning, contentDescription = null) },
            title = { Text(stringResource(R.string.remote_builds_signing_mismatch_title)) },
            text = {
                Text(
                    text = stringResource(
                        R.string.remote_builds_signing_mismatch_body,
                        mismatch.packageName,
                        mismatch.installedSha256.take(12),
                        mismatch.buildSha256.take(12)
                    )
                )
            },
            confirmButton = {
                TextButton(
                    onClick = {
                        viewModel.downloadAndInstall(
                            job = job,
                            installViewModel = installViewModel,
                            ignoreSigningWarning = true
                        )
                    }
                ) {
                    Text(stringResource(R.string.continue_))
                }
            },
            dismissButton = {
                TextButton(onClick = viewModel::dismissSigningWarning) {
                    Text(stringResource(android.R.string.cancel))
                }
            }
        )
    }

    SubpageScaffold(
        title = stringResource(R.string.remote_builds_title),
        onBack = onBack
    ) {
        Column(
            modifier = Modifier.fillMaxWidth(),
            verticalArrangement = Arrangement.spacedBy(12.dp)
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(8.dp),
                verticalAlignment = Alignment.CenterVertically
            ) {
                FilledTonalButton(
                    onClick = viewModel::syncHistory,
                    enabled = !viewModel.syncing && isServerConfigured
                ) {
                    if (viewModel.syncing) {
                        CircularProgressIndicator(
                            modifier = Modifier.size(16.dp),
                            strokeWidth = 2.dp
                        )
                        Spacer(Modifier.width(8.dp))
                    } else {
                        Icon(MaterialSymbols.Rounded.Refresh, contentDescription = null)
                        Spacer(Modifier.width(6.dp))
                    }
                    Text(stringResource(R.string.remote_builds_sync))
                }
                OutlinedButton(onClick = onOpenRemoteSettings) {
                    Icon(MaterialSymbols.Rounded.Settings, contentDescription = null)
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.remote_builder_title))
                }
            }

            if (!isServerConfigured) {
                Surface(
                    color = MaterialTheme.colorScheme.secondaryContainer,
                    shape = MaterialTheme.shapes.medium,
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Text(
                        text = stringResource(R.string.remote_builds_not_configured),
                        style = MaterialTheme.typography.bodyMedium,
                        modifier = Modifier.padding(16.dp)
                    )
                }
            }

            viewModel.syncError?.let { err ->
                Text(
                    text = err,
                    color = MaterialTheme.colorScheme.error,
                    style = MaterialTheme.typography.bodySmall
                )
            }

            viewModel.actionError?.let { err ->
                Surface(
                    color = MaterialTheme.colorScheme.errorContainer,
                    contentColor = MaterialTheme.colorScheme.onErrorContainer,
                    shape = MaterialTheme.shapes.medium,
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Row(
                        modifier = Modifier.padding(12.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.SpaceBetween
                    ) {
                        Text(
                            text = err,
                            style = MaterialTheme.typography.bodySmall,
                            modifier = Modifier.weight(1f)
                        )
                        TextButton(onClick = viewModel::clearActionError) {
                            Text(stringResource(R.string.close))
                        }
                    }
                }
            }

            viewModel.actionNotice?.let { notice ->
                Surface(
                    color = MaterialTheme.colorScheme.primaryContainer,
                    contentColor = MaterialTheme.colorScheme.onPrimaryContainer,
                    shape = MaterialTheme.shapes.medium,
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Row(
                        modifier = Modifier.padding(12.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.SpaceBetween
                    ) {
                        Text(
                            text = notice,
                            style = MaterialTheme.typography.bodySmall,
                            modifier = Modifier.weight(1f)
                        )
                        TextButton(onClick = viewModel::clearActionNotice) {
                            Text(stringResource(R.string.close))
                        }
                    }
                }
            }

            if (jobs.isEmpty()) {
                Box(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(vertical = 48.dp),
                    contentAlignment = Alignment.Center
                ) {
                    Text(
                        text = stringResource(R.string.remote_builds_empty),
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant
                    )
                }
            } else {
                Column(
                    modifier = Modifier.fillMaxWidth(),
                    verticalArrangement = Arrangement.spacedBy(10.dp)
                ) {
                    jobs.forEach { job ->
                        key(job.jobId) {
                            RemoteBuildJobCard(
                                job = job,
                                displayVersion = viewModel.displayVersion(job),
                                appliedPatches = viewModel.decodeAppliedPatches(job),
                                signingCompat = signingCompatByJobId[job.jobId],
                                busy = viewModel.busyJobId == job.jobId,
                                canRetry = viewModel.canRetry(job),
                                onReconnect = {
                                    coroutineScope.launch {
                                        onReconnect(viewModel.buildReconnectParams(job))
                                    }
                                },
                                onRetry = {
                                    coroutineScope.launch {
                                        onReconnect(viewModel.buildRetryParams(job))
                                    }
                                },
                                onInstall = { viewModel.downloadAndInstall(job, installViewModel) },
                                onViewLogs = { viewModel.openLogs(job.jobId) },
                                onDelete = { viewModel.deleteLocalRecord(job.jobId) }
                            )
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun RemoteBuildJobCard(
    job: RemoteBuildJob,
    displayVersion: String,
    appliedPatches: List<String>,
    signingCompat: SigningCompatibility?,
    busy: Boolean,
    canRetry: Boolean,
    onReconnect: () -> Unit,
    onRetry: () -> Unit,
    onInstall: () -> Unit,
    onViewLogs: () -> Unit,
    onDelete: () -> Unit
) {
    Card(modifier = Modifier.fillMaxWidth()) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(14.dp),
            verticalArrangement = Arrangement.spacedBy(6.dp)
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.SpaceBetween,
                verticalAlignment = Alignment.CenterVertically
            ) {
                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = "${job.packageName} $displayVersion",
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis
                    )
                    Text(
                        text = buildString {
                            append("Job ${job.jobId.take(8)} • ${job.status}")
                            if (job.stage.isNotBlank() && job.isActive) append(" (${job.stage})")
                            if (job.reused) append(" • reused")
                            if (job.autoSubmitted) append(" • auto")
                        },
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant
                    )
                }

                if (!job.isActive) {
                    IconButton(onClick = onDelete) {
                        Icon(
                            imageVector = MaterialSymbols.Rounded.Delete,
                            contentDescription = stringResource(R.string.delete)
                        )
                    }
                }
            }

            if (appliedPatches.isNotEmpty()) {
                Text(
                    text = "Applied (${appliedPatches.size}): ${appliedPatches.joinToString(", ")}",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis
                )
            }

            when (signingCompat) {
                is SigningCompatibility.Matches -> {
                    Text(
                        text = stringResource(R.string.remote_builds_signing_matches),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.primary
                    )
                }
                is SigningCompatibility.Mismatch -> {
                    Text(
                        text = stringResource(R.string.remote_builds_signing_mismatch_short),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error
                    )
                }
                else -> Unit
            }

            job.error?.takeIf { it.isNotBlank() }?.let { err ->
                Text(
                    text = err,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error
                )
            }

            Row(
                modifier = Modifier.fillMaxWidth(),
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                if (job.isActive) {
                    Button(onClick = onReconnect) {
                        Text(stringResource(R.string.remote_builds_reconnect))
                    }
                } else if (job.isSucceeded) {
                    Button(
                        onClick = onInstall,
                        enabled = !busy
                    ) {
                        if (busy) {
                            CircularProgressIndicator(
                                modifier = Modifier.size(16.dp),
                                strokeWidth = 2.dp
                            )
                            Spacer(Modifier.width(6.dp))
                        }
                        Text(stringResource(R.string.install))
                    }
                } else if (canRetry) {
                    Button(onClick = onRetry) {
                        Text(stringResource(R.string.retry))
                    }
                }

                OutlinedButton(onClick = onViewLogs) {
                    Text(stringResource(R.string.remote_builds_logs))
                }
            }
        }
    }
}
