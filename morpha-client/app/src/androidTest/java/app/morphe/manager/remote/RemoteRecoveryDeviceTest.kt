package app.morphe.manager.remote

import android.app.NotificationManager
import android.content.pm.PackageManager
import androidx.test.platform.app.InstrumentationRegistry
import androidx.work.WorkManager
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.worker.RemoteBuildWatchWorker
import java.io.File
import kotlinx.coroutines.runBlocking
import org.junit.Test
import org.koin.core.context.GlobalContext
import kotlin.test.*

/** Run in two different app processes by scripts/test-remote-client.sh. */
class RemoteRecoveryDeviceTest {
    private val app get() = InstrumentationRegistry.getInstrumentation().targetContext
    private val koin get() = GlobalContext.get()
    private val id = "fedcba9876543210fedcba9876543210"

    @Test fun seedQueuedJobBeforeProcessDeath() = runBlocking {
        val endpoint = requireNotNull(InstrumentationRegistry.getArguments().getString("serverUrl"))
        koin.get<RemoteCredentialsStore>().save(endpoint, "recovery-token")
        koin.get<PreferencesManager>().remoteAutoBuildEnabled.update(false)
        val repo = koin.get<RemoteBuildRepository>()
        val request = RemoteBuildRequest(
            packageName = "app.morpha.fixture",
            version = "2.0",
            patchBundles = listOf(RemoteBundle("recovery", "1.0", "https://example.org/patches.mpp",
                patches = listOf(RemotePatch("Integration patch"))))
        )
        val response = repo.submitBuild(request)
        assertEquals(id, response.job.id)
        assertTrue(repo.getJob(id)!!.deliveryPending)
        assertTrue(WorkManager.getInstance(app).getWorkInfosForUniqueWork(RemoteBuildWatchWorker.WORK_NAME).get().any { !it.state.isFinished },
            "Submission did not persist WorkManager observation")
    }

    @Test fun verifyDeliveryAfterProcessDeath() = runBlocking {
        val repo = koin.get<RemoteBuildRepository>()
        val row = assertNotNull(repo.getJob(id), "The job was lost across process death")
        assertFalse(row.deliveryPending, "The restarted production app did not recover pending delivery")
        val file = File(assertNotNull(row.localApkPath))
        assertEquals(repo.decodeResult(row)!!.sha256, sha256File(file))
        assertEquals("app.morpha.fixture", app.packageManager.getPackageArchiveInfo(file.path, PackageManager.GET_SIGNING_CERTIFICATES)?.packageName)
        assertTrue(app.getSystemService(NotificationManager::class.java).activeNotifications.isNotEmpty(), "Recovery did not post a notification")
    }
}
