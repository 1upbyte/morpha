import org.gradle.api.DefaultTask
import org.gradle.api.file.DirectoryProperty
import org.gradle.api.file.RegularFileProperty
import org.gradle.api.tasks.InputFile
import org.gradle.api.tasks.OutputDirectory
import org.gradle.api.tasks.PathSensitive
import org.gradle.api.tasks.PathSensitivity
import org.gradle.api.tasks.TaskAction

abstract class RemoteIntegrationAssetsTask : DefaultTask() {
    @get:InputFile @get:PathSensitive(PathSensitivity.NONE)
    abstract val originalApk: RegularFileProperty
    @get:InputFile @get:PathSensitive(PathSensitivity.NONE)
    abstract val updatedApk: RegularFileProperty
    @get:InputFile @get:PathSensitive(PathSensitivity.NONE)
    abstract val patchBundle: RegularFileProperty
    @get:OutputDirectory abstract val outputDirectory: DirectoryProperty

    @TaskAction fun prepare() {
        val output = outputDirectory.get().asFile.apply { mkdirs() }
        originalApk.get().asFile.copyTo(output.resolve("original.apk"), overwrite = true)
        updatedApk.get().asFile.copyTo(output.resolve("updated.apk"), overwrite = true)
        patchBundle.get().asFile.copyTo(output.resolve("fixture.mpp"), overwrite = true)
    }
}
