package app.morphe.manager.remote

import android.content.Context
import android.content.pm.PackageManager
import android.os.Build
import java.security.MessageDigest

sealed interface SigningCompatibility {
    /** App is not currently installed on this device; installing is fresh. */
    data object NotInstalled : SigningCompatibility

    /** Installed app's signing certificate matches the remote build's certificate (safe in-place update). */
    data object Matches : SigningCompatibility

    /** Installed app is signed with a different certificate; in-place update will fail without uninstalling. */
    data class Mismatch(
        val packageName: String,
        val installedSha256: String,
        val buildSha256: String
    ) : SigningCompatibility
}

/**
 * Checks whether a remote build's signing certificate matches the currently installed package on
 * the device so updates preserve app data and signature mismatches are surfaced clearly.
 */
class RemoteSigningChecker(private val context: Context) {

    fun checkInstalledCompatibility(
        packageName: String,
        buildCertificateSha256: String
    ): SigningCompatibility {
        val expected = buildCertificateSha256.trim().lowercase()
        if (expected.isEmpty()) return SigningCompatibility.NotInstalled

        val installedCerts = readInstalledCertSha256(packageName)
        if (installedCerts.isEmpty()) return SigningCompatibility.NotInstalled

        return if (expected in installedCerts) {
            SigningCompatibility.Matches
        } else {
            SigningCompatibility.Mismatch(
                packageName = packageName,
                installedSha256 = installedCerts.first(),
                buildSha256 = expected
            )
        }
    }

    @Suppress("DEPRECATION")
    fun readInstalledCertSha256(packageName: String): Set<String> {
        val pm = context.packageManager
        val info = runCatching {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                pm.getPackageInfo(packageName, PackageManager.GET_SIGNING_CERTIFICATES)
            } else {
                pm.getPackageInfo(packageName, PackageManager.GET_SIGNATURES)
            }
        }.getOrNull() ?: return emptySet()

        val signatures = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            val signingInfo = info.signingInfo ?: return emptySet()
            if (signingInfo.hasMultipleSigners()) {
                signingInfo.apkContentsSigners
            } else {
                signingInfo.signingCertificateHistory
            }
        } else {
            info.signatures
        }.orEmpty()

        return signatures.mapTo(linkedSetOf()) { sig ->
            val digest = MessageDigest.getInstance("SHA-256").digest(sig.toByteArray())
            digest.joinToString("") { "%02x".format(it) }
        }
    }
}
