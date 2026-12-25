package app.morphe.manager.remote

import androidx.room.testing.MigrationTestHelper
import androidx.test.platform.app.InstrumentationRegistry
import app.morphe.manager.data.room.AppDatabase
import app.morphe.manager.data.room.MIGRATION_21_22
import org.junit.Rule
import org.junit.Test
import kotlin.test.assertEquals

class RemoteDeliveryMigrationTest {
    @get:Rule val helper = MigrationTestHelper(InstrumentationRegistry.getInstrumentation(), AppDatabase::class.java)

    @Test fun migrationKeepsQueuedAndUndeliveredSuccessesPending() {
        helper.createDatabase("remote-migration", 21).use { db ->
            for ((id, status, path) in listOf(
                Triple("queued", "queued", null), Triple("cached", "succeeded", null),
                Triple("downloaded", "succeeded", "/data/already.apk"), Triple("failed", "failed", null)
            )) {
                db.execSQL("INSERT INTO remote_build_jobs (job_id,package_name,version,apk_url,status,stage,reused,selected_by_hand,auto_submitted,created_at,updated_at,local_apk_path) VALUES (?,?,?,?,?,'',0,0,0,0,0,?)",
                    arrayOf(id, "app.morpha.fixture", "2.0", "https://example.org/app.apk", status, path))
            }
        }
        helper.runMigrationsAndValidate("remote-migration", 22, true, MIGRATION_21_22).use { db ->
            val states = mutableMapOf<String, Int>()
            db.query("SELECT job_id,delivery_pending FROM remote_build_jobs").use { rows ->
                while (rows.moveToNext()) states[rows.getString(0)] = rows.getInt(1)
            }
            assertEquals(mapOf("queued" to 1, "cached" to 1, "downloaded" to 0, "failed" to 0), states)
        }
    }
}
