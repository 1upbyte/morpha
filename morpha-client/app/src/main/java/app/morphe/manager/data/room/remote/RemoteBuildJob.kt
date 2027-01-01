package app.morphe.manager.data.room.remote

import androidx.room.ColumnInfo
import androidx.room.Dao
import androidx.room.Entity
import androidx.room.Insert
import androidx.room.OnConflictStrategy
import androidx.room.PrimaryKey
import androidx.room.Query
import kotlinx.coroutines.flow.Flow

@Entity(tableName = "remote_build_jobs")
data class RemoteBuildJob(
    @PrimaryKey @ColumnInfo(name = "job_id") val jobId: String,
    @ColumnInfo(name = "package_name") val packageName: String,
    @ColumnInfo(name = "version") val version: String,
    @ColumnInfo(name = "apk_url") val apkUrl: String,
    @ColumnInfo(name = "apk_sha256") val apkSha256: String? = null,
    @ColumnInfo(name = "status") val status: String,
    @ColumnInfo(name = "stage") val stage: String = "",
    @ColumnInfo(name = "error") val error: String? = null,
    @ColumnInfo(name = "reused") val reused: Boolean = false,
    @ColumnInfo(name = "result_json") val resultJson: String? = null,
    @ColumnInfo(name = "applied_patches_json") val appliedPatchesJson: String? = null,
    @ColumnInfo(name = "signing_cert_sha256") val signingCertSha256: String? = null,
    @ColumnInfo(name = "local_apk_path") val localApkPath: String? = null,
    @ColumnInfo(name = "selected_patches_json") val selectedPatchesJson: String? = null,
    @ColumnInfo(name = "source_scope_json") val sourceScopeJson: String? = null,
    @ColumnInfo(name = "selected_by_hand") val selectedByHand: Boolean = false,
    @ColumnInfo(name = "target_package_name") val targetPackageName: String? = null,
    @ColumnInfo(name = "auto_submitted") val autoSubmitted: Boolean = false,
    @ColumnInfo(name = "created_at") val createdAt: Long = System.currentTimeMillis(),
    @ColumnInfo(name = "updated_at") val updatedAt: Long = System.currentTimeMillis(),
    @ColumnInfo(name = "installed_at") val installedAt: Long? = null,
    @ColumnInfo(name = "delivery_pending", defaultValue = "0") val deliveryPending: Boolean = false
) {
    val isActive: Boolean get() = status == "queued" || status == "running"
    val isSucceeded: Boolean get() = status == "succeeded"
    val isFailed: Boolean get() = status == "failed"
    val isExpired: Boolean get() = status == "expired"
}

@Dao
interface RemoteBuildJobDao {
    @Query("SELECT * FROM remote_build_jobs ORDER BY updated_at DESC, created_at DESC")
    fun getAllFlow(): Flow<List<RemoteBuildJob>>

    @Query("SELECT * FROM remote_build_jobs")
    suspend fun getAll(): List<RemoteBuildJob>

    @Query("SELECT * FROM remote_build_jobs WHERE status IN ('queued', 'running') ORDER BY updated_at DESC")
    fun getActiveFlow(): Flow<List<RemoteBuildJob>>

    @Query("SELECT * FROM remote_build_jobs WHERE status IN ('queued', 'running') ORDER BY updated_at DESC")
    suspend fun getActive(): List<RemoteBuildJob>

    @Query("SELECT * FROM remote_build_jobs WHERE delivery_pending = 1 ORDER BY created_at")
    suspend fun getPendingDelivery(): List<RemoteBuildJob>

    @Query("UPDATE remote_build_jobs SET delivery_pending = 0 WHERE job_id = :jobId")
    suspend fun markDelivered(jobId: String)

    @Query("SELECT * FROM remote_build_jobs WHERE job_id = :jobId LIMIT 1")
    suspend fun getById(jobId: String): RemoteBuildJob?

    @Query("SELECT * FROM remote_build_jobs WHERE job_id = :jobId LIMIT 1")
    fun getByIdFlow(jobId: String): Flow<RemoteBuildJob?>

    @Query("SELECT * FROM remote_build_jobs WHERE package_name = :packageName ORDER BY updated_at DESC LIMIT 1")
    suspend fun getLatestForPackage(packageName: String): RemoteBuildJob?

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun upsert(job: RemoteBuildJob)

    @Query(
        """
        UPDATE remote_build_jobs
        SET status = :status,
            stage = :stage,
            error = :error,
            result_json = :resultJson,
            applied_patches_json = :appliedPatchesJson,
            signing_cert_sha256 = :signingCertSha256,
            updated_at = :updatedAt
        WHERE job_id = :jobId
        """
    )
    suspend fun updateState(
        jobId: String,
        status: String,
        stage: String,
        error: String?,
        resultJson: String?,
        appliedPatchesJson: String?,
        signingCertSha256: String?,
        updatedAt: Long
    )

    @Query("UPDATE remote_build_jobs SET local_apk_path = :path, updated_at = :updatedAt WHERE job_id = :jobId")
    suspend fun updateLocalApk(jobId: String, path: String?, updatedAt: Long = System.currentTimeMillis())

    @Query("UPDATE remote_build_jobs SET installed_at = :installedAt, updated_at = :installedAt WHERE job_id = :jobId")
    suspend fun markInstalled(jobId: String, installedAt: Long = System.currentTimeMillis())

    @Query("SELECT DISTINCT signing_cert_sha256 FROM remote_build_jobs WHERE signing_cert_sha256 IS NOT NULL AND signing_cert_sha256 != ''")
    suspend fun getKnownSigningCerts(): List<String>

    @Query("DELETE FROM remote_build_jobs WHERE job_id = :jobId")
    suspend fun delete(jobId: String)

    @Query("DELETE FROM remote_build_jobs")
    suspend fun deleteAll()
}
