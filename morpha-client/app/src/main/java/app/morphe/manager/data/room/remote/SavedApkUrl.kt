package app.morphe.manager.data.room.remote

import androidx.room.ColumnInfo
import androidx.room.Dao
import androidx.room.Entity
import androidx.room.Insert
import androidx.room.OnConflictStrategy
import androidx.room.Query
import kotlinx.coroutines.flow.Flow

@Entity(
    tableName = "saved_apk_urls",
    primaryKeys = ["package_name", "version"]
)
data class SavedApkUrl(
    @ColumnInfo(name = "package_name") val packageName: String,
    @ColumnInfo(name = "version") val version: String,
    @ColumnInfo(name = "url") val url: String,
    @ColumnInfo(name = "sha256") val sha256: String? = null,
    @ColumnInfo(name = "updated_at") val updatedAt: Long = System.currentTimeMillis()
)

@Dao
interface SavedApkUrlDao {
    @Query("SELECT * FROM saved_apk_urls WHERE package_name = :packageName AND version = :version LIMIT 1")
    suspend fun get(packageName: String, version: String): SavedApkUrl?

    @Query("SELECT * FROM saved_apk_urls WHERE package_name = :packageName ORDER BY updated_at DESC LIMIT 1")
    suspend fun getLatestForPackage(packageName: String): SavedApkUrl?

    @Query("SELECT * FROM saved_apk_urls ORDER BY updated_at DESC")
    fun getAllFlow(): Flow<List<SavedApkUrl>>

    @Query("SELECT * FROM saved_apk_urls ORDER BY updated_at DESC")
    suspend fun getAll(): List<SavedApkUrl>

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun upsert(entry: SavedApkUrl)

    @Query("DELETE FROM saved_apk_urls WHERE package_name = :packageName AND version = :version")
    suspend fun delete(packageName: String, version: String)

    @Query("DELETE FROM saved_apk_urls")
    suspend fun deleteAll()
}
