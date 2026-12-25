package app.morphe.manager.remote

import android.app.NotificationManager
import android.content.pm.PackageManager
import androidx.activity.ComponentActivity
import androidx.test.core.app.ActivityScenario
import androidx.test.platform.app.InstrumentationRegistry
import androidx.work.WorkInfo
import androidx.work.WorkManager
import app.morphe.manager.data.platform.Filesystem
import app.morphe.manager.data.room.AppDatabase
import app.morphe.manager.data.room.apps.installed.InstallType
import app.morphe.manager.data.room.bundles.PatchBundleEntity
import app.morphe.manager.data.room.bundles.Source
import app.morphe.manager.domain.batch.*
import app.morphe.manager.domain.manager.PreferencesManager
import app.morphe.manager.domain.installer.InstallResult
import app.morphe.manager.domain.installer.SessionInstaller
import app.morphe.manager.domain.repository.InstalledAppRepository
import app.morphe.manager.domain.repository.PatchBundleRepository
import app.morphe.manager.worker.RemoteBuildWatchWorker
import io.ktor.http.Url
import java.io.File
import java.security.MessageDigest
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.Json
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okio.Buffer
import org.junit.After
import org.junit.Before
import org.junit.Test
import org.koin.core.context.GlobalContext
import kotlin.test.*

/** Actual Room, Android Keystore, WorkManager, APK parsing, and notifications on the device. */
class RemoteDeliveryDeviceTest {
    private val instrumentation = InstrumentationRegistry.getInstrumentation()
    private val app get() = instrumentation.targetContext
    private val koin get() = GlobalContext.get()
    private val repository get() = koin.get<RemoteBuildRepository>()
    private val db get() = koin.get<AppDatabase>()
    private val json get() = koin.get<Json>()
    private val id = "0123456789abcdef0123456789abcdef"
    private lateinit var server: MockWebServer
    private lateinit var apk: ByteArray
    private lateinit var result: RemoteBuildResult
    private lateinit var submitted: RemoteBuildRequest
    private val failDownload = AtomicBoolean(false)
    private val downloads = AtomicInteger()
    private val requests = CopyOnWriteArrayList<RemoteBuildRequest>()
    private val stockDownloads = AtomicInteger()

    private fun job() = RemoteJob(id, "succeeded", request = submitted, result = result)
    private fun jsonResponse(body: String) = MockResponse().setHeader("Content-Type", "application/json").setBody(body)

    @Before fun setUp() = runBlocking {
        WorkManager.getInstance(app).cancelAllWork().result.get()
        db.clearAllTables()
        koin.get<Filesystem>().remoteBuildsDir.listFiles()?.forEach { it.delete() }
        app.getSystemService(NotificationManager::class.java).cancelAll()
        koin.get<PreferencesManager>().remoteAutoBuildEnabled.update(false)
        koin.get<PreferencesManager>().batchInstallPolicy.update(BatchInstallPolicy.SAVE_ONLY)
        apk = instrumentation.context.assets.open("updated.apk").use { it.readBytes() }
        val fixture = File(app.cacheDir, "integration-output.apk").apply { writeBytes(apk) }
        val info = app.packageManager.getPackageArchiveInfo(fixture.path, PackageManager.GET_SIGNING_CERTIFICATES)!!
        val certificate = info.signingInfo!!.apkContentsSigners.single().toByteArray()
        result = RemoteBuildResult("app.morpha.fixture", "2.0", sha256File(fixture), apk.size.toLong(),
            MessageDigest.getInstance("SHA-256").digest(certificate).joinToString("") { "%02x".format(it) },
            "integration", listOf("Integration patch"))
        server = MockWebServer()
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.getHeader("Authorization") != "Bearer integration-token") return MockResponse().setResponseCode(401)
                return when {
                    request.path == "/v1/builds" && request.method == "POST" -> {
                        submitted = json.decodeFromString(request.body.readUtf8())
                        requests += submitted
                        jsonResponse(json.encodeToString(RemoteSubmitResponse(job(), reused = true)))
                    }
                    request.path!!.startsWith("/v1/builds?") -> jsonResponse(json.encodeToString(RemoteJobListResponse(listOf(job()))))
                    request.path == "/v1/builds/$id" -> jsonResponse(json.encodeToString(job()))
                    request.path == "/v1/builds/$id/apk" -> {
                        downloads.incrementAndGet()
                        if (failDownload.getAndSet(false)) MockResponse().setResponseCode(503).setBody("temporarily unavailable")
                        else MockResponse().setBody(Buffer().write(apk))
                    }
                    request.path == "/v1/builds/$id/logs" -> MockResponse().setResponseCode(404)
                    else -> { stockDownloads.incrementAndGet(); MockResponse().setResponseCode(404) }
                }
            }
        }
        server.start()
        koin.get<RemoteCredentialsStore>().save(server.url("/").toString(), "integration-token")
        submitted = RemoteBuildRequest(
            packageName = "app.morpha.fixture",
            version = "2.0",
            patchBundles = listOf(RemoteBundle("integration", "1.0", server.url("/fixture.mpp").toString(), patches = listOf(RemotePatch("Integration patch"))))
        )
    }

    @After fun tearDown() {
        WorkManager.getInstance(app).cancelAllWork().result.get()
        koin.get<BatchPatchCoordinator>().cancel()
        koin.get<BatchPatchCoordinator>().clear()
        server.shutdown()
    }

    private suspend fun awaitCondition(message: String, timeout: Long = 60_000, condition: suspend () -> Boolean) {
        try { withTimeout(timeout) { while (!condition()) delay(100) } }
        catch (e: Exception) { throw AssertionError(message, e) }
    }

    private suspend fun awaitDelivered() {
        awaitCondition("WorkManager did not deliver the completed APK") { repository.getJob(id)?.deliveryPending == false }
        val row = repository.getJob(id)!!
        val file = File(assertNotNull(row.localApkPath))
        assertEquals(result.sha256, sha256File(file))
        assertEquals("app.morpha.fixture", app.packageManager.getPackageArchiveInfo(file.path, 0)?.packageName)
        assertEquals(0, stockDownloads.get(), "The client downloaded a stock APK or patch bundle")
    }

    @Test fun cachedSuccessIsDownloadedAndNotifiedByTheRealWorker() = runBlocking {
        repository.submitBuild(submitted, autoSubmitted = true)
        awaitDelivered()
        assertTrue(app.getSystemService(NotificationManager::class.java).activeNotifications.any {
            it.notification.extras.getCharSequence("android.title").toString().startsWith("Build ready:")
        }, "No completion notification was posted")
        assertEquals(1, downloads.get())
    }

    @Test fun failedDownloadSurvivesHistorySyncAndWorkManagerRetriesIt() = runBlocking {
        failDownload.set(true)
        repository.submitBuild(submitted, autoSubmitted = true)
        awaitCondition("The first download did not fail") {
            downloads.get() == 1 && WorkManager.getInstance(app)
                .getWorkInfosForUniqueWork(RemoteBuildWatchWorker.WORK_NAME).get().any {
                    it.state == WorkInfo.State.ENQUEUED && it.runAttemptCount > 0
                }
        }
        repository.syncHistory()
        assertTrue(repository.getJob(id)!!.deliveryPending)
        assertEquals("succeeded", repository.getJob(id)!!.status)
        awaitDelivered()
        assertEquals(2, downloads.get(), "Expected the persisted WorkManager backoff retry to download the APK")
    }

    @Test fun automaticBuildUpdatesAnAppThroughTheRealPackageInstaller() = runBlocking {
        // Only the initial fixture installation receives shell privileges. The update worker runs
        // with the manager's normal permissions and must meet Android's silent-update rules.
        instrumentation.uiAutomation.executeShellCommand("pm uninstall app.morpha.fixture").use {
            android.os.ParcelFileDescriptor.AutoCloseInputStream(it).readBytes()
        }
        val original = File(app.cacheDir, "integration-original.apk")
        instrumentation.context.assets.open("original.apk").use { input ->
            original.outputStream().use { input.copyTo(it) }
        }
        instrumentation.uiAutomation.adoptShellPermissionIdentity(android.Manifest.permission.INSTALL_PACKAGES)
        try {
            assertIs<InstallResult.Success>(koin.get<SessionInstaller>().installInternal(original))
        } finally {
            instrumentation.uiAutomation.dropShellPermissionIdentity()
        }
        assertEquals("1.0", app.packageManager.getPackageInfo("app.morpha.fixture", 0).versionName)
        assertEquals(app.packageName, app.packageManager.getInstallSourceInfo("app.morpha.fixture").installingPackageName)
        koin.get<PreferencesManager>().remoteAutoBuildEnabled.update(true)
        repository.submitBuild(submitted, autoSubmitted = true)
        awaitCondition("The normal-permission worker did not install and record version 2.0") {
            app.packageManager.getPackageInfo("app.morpha.fixture", 0).versionName == "2.0" &&
                koin.get<InstalledAppRepository>().get("app.morpha.fixture")?.version == "2.0"
        }
        assertNotNull(repository.getJob(id)!!.installedAt)
        awaitDelivered()
    }

    @Test fun batchUsesRealDexMetadataAndSubmitsARemoteBuild() = runBlocking {
        val fs = koin.get<Filesystem>()
        val directory = fs.patchBundlesDir.resolve("42").apply { mkdirs() }
        directory.resolve("patches.jar").setWritable(true)
        instrumentation.context.assets.open("fixture.mpp").use { input ->
            directory.resolve("patches.jar").outputStream().use { input.copyTo(it) }
        }
        directory.resolve("patches.jar").setReadOnly()
        directory.resolve("download-url").writeText("1.0\n${server.url("/fixture.mpp")}")
        db.patchBundleDao().upsert(PatchBundleEntity(42, "Integration patches", versionHash = "1.0",
            source = Source.Remote(Url(server.url("/patches.json").toString())), sortOrder = 0))
        koin.get<PatchBundleRepository>().reload()
        val coordinator = koin.get<BatchPatchCoordinator>()
        coordinator.enqueue(listOf(BatchTarget("app.morpha.fixture")))
        awaitCondition("Batch did not finish resolving real patch metadata") { coordinator.state.value?.phase == BatchPhase.PREFLIGHT }
        val item = coordinator.state.value!!.items.single()
        assertEquals(BatchItemState.READY, item.state, item.toString())
        assertIs<BatchApkSource.Remote>(item.source)
        ActivityScenario.launch(ComponentActivity::class.java).use {
            coordinator.start()
            awaitCondition("Batch did not finish", 90_000) { coordinator.state.value?.phase == BatchPhase.FINISHED }
        }
        assertEquals(1, coordinator.state.value!!.succeeded, coordinator.state.value.toString())
        assertEquals(listOf("Integration patch"), requests.single().patchBundles.single().patches.map { it.name })
        assertNull(requests.single().apk, "Client should let morpha-server fetch the stock APK automatically")
        awaitDelivered()
    }

    @Test fun autoUpdateCoordinatorSubmitsWithoutAnySavedApkUrl() = runBlocking {
        val fs = koin.get<Filesystem>()
        val directory = fs.patchBundlesDir.resolve("42").apply { mkdirs() }
        directory.resolve("patches.jar").setWritable(true)
        instrumentation.context.assets.open("fixture.mpp").use { input ->
            directory.resolve("patches.jar").outputStream().use { input.copyTo(it) }
        }
        directory.resolve("patches.jar").setReadOnly()
        directory.resolve("download-url").writeText("1.0\n${server.url("/fixture.mpp")}")
        db.patchBundleDao().upsert(PatchBundleEntity(42, "Integration patches", versionHash = "1.0",
            source = Source.Remote(Url(server.url("/patches.json").toString())), sortOrder = 0))
        koin.get<PatchBundleRepository>().reload()
        val original = File(app.cacheDir, "integration-original-auto.apk").apply {
            instrumentation.context.assets.open("original.apk").use { input ->
                outputStream().use { input.copyTo(it) }
            }
        }
        koin.get<InstalledAppRepository>().recordPatchedBuild(
            apk = original,
            currentPackageName = "app.morpha.fixture",
            originalPackageName = "app.morpha.fixture",
            isClone = false,
            version = "1.0",
            installType = InstallType.DEFAULT,
            patchSelection = mapOf(42 to setOf("Integration patch"))
        )
        koin.get<PreferencesManager>().remoteAutoBuildEnabled.update(true)
        val count = koin.get<RemoteAutoUpdateCoordinator>().checkAndSubmitUpdates()
        assertEquals(1, count, "Expected auto-update coordinator to submit without any saved APK URL")
        assertEquals("app.morpha.fixture", requests.single().packageName)
        assertEquals("2.0", requests.single().version)
        assertNull(requests.single().apk)
        awaitDelivered()

        // Calling checkAndSubmitUpdates again right away must NOT re-submit or re-notify
        // while the completed build is already delivered and awaiting install.
        val repeatCount = koin.get<RemoteAutoUpdateCoordinator>().checkAndSubmitUpdates()
        assertEquals(0, repeatCount, "Expected already-delivered build not to trigger notification storm")
        assertEquals(1, requests.size)
    }
}
