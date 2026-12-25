package app.morphe.manager.remote

import android.app.Application
import androidx.activity.ComponentActivity
import androidx.compose.material3.MaterialTheme
import androidx.compose.ui.test.*
import androidx.compose.ui.test.junit4.v2.createAndroidComposeRule
import app.morphe.manager.R
import app.morphe.manager.domain.bundles.BundledAppTarget
import app.morphe.manager.ui.screen.remote.RemoteApkUrlDialog
import app.morphe.patcher.patch.AppTarget
import kotlinx.coroutines.CompletableDeferred
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import kotlin.test.assertEquals

@RunWith(RobolectricTestRunner::class)
@Config(application = Application::class, sdk = [35])
class RemoteApkUrlDialogTest {
    @get:Rule val rule = createAndroidComposeRule<ComponentActivity>()
    private val oldUrl = "https://example.org/one.apk"
    private val oldSha = "a".repeat(64)
    private var confirmed = 0

    private fun show(resolve: suspend (String) -> ResolvedApkUrl? = { null }) {
        rule.setContent {
            MaterialTheme {
                RemoteApkUrlDialog(
                    "Fixture", "app.morpha.fixture",
                    listOf("1.0", "2.0", "3.0").map { BundledAppTarget(AppTarget(version = it), 42, "Fixture") },
                    "1.0", oldUrl, oldSha, ApkUrlSource.SAVED, false,
                    resolve, {}, { _, _, _ -> confirmed++ }
                )
            }
        }
    }

    @Test fun changingVersionClearsUrlAndChecksumAndBlocksSubmittingOldBytes() {
        show()
        rule.onNodeWithText("2.0").performClick()
        rule.onNodeWithText(oldUrl).assertDoesNotExist()
        rule.onNodeWithText(oldSha).assertDoesNotExist()
        rule.onNodeWithText(rule.activity.getString(R.string.remote_apk_dialog_start_build)).performClick()
        rule.runOnIdle { assertEquals(0, confirmed) }
    }

    @Test fun editingVersionTextAlsoClearsUrlAndChecksum() {
        show()
        rule.onNode(hasSetTextAction() and hasText("1.0")).performTextReplacement("4.0")
        rule.onNodeWithText(oldUrl).assertDoesNotExist()
        rule.onNodeWithText(oldSha).assertDoesNotExist()
    }

    @Test fun delayedLookupCannotOverwriteTheNextVersion() {
        val delayed = CompletableDeferred<ResolvedApkUrl?>()
        show { version ->
            if (version == "2.0") delayed.await()
            else ResolvedApkUrl("https://example.org/three.apk", source = ApkUrlSource.CATALOG)
        }
        rule.onNodeWithText("2.0").performClick()
        rule.onNodeWithText("3.0").performClick()
        rule.onNodeWithText("https://example.org/three.apk").assertExists()
        delayed.complete(ResolvedApkUrl("https://example.org/two.apk", source = ApkUrlSource.CATALOG))
        rule.waitForIdle()
        rule.onNodeWithText("https://example.org/three.apk").assertExists()
        rule.onNodeWithText("https://example.org/two.apk").assertDoesNotExist()
    }

    @Test fun manualUrlWinsOverLookupAlreadyInFlight() {
        val delayed = CompletableDeferred<ResolvedApkUrl?>()
        show { delayed.await() }
        rule.onNodeWithText("2.0").performClick()
        val label = rule.activity.getString(R.string.remote_apk_dialog_url_label)
        rule.onNode(hasSetTextAction() and hasText(label)).performTextReplacement("https://example.org/manual.apk")
        delayed.complete(ResolvedApkUrl("https://example.org/catalog.apk", source = ApkUrlSource.CATALOG))
        rule.waitForIdle()
        rule.onNodeWithText("https://example.org/manual.apk").assertExists()
        rule.onNodeWithText("https://example.org/catalog.apk").assertDoesNotExist()
    }
}
