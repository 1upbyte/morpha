plugins { alias(libs.plugins.kotlin.jvm) }
dependencies { implementation(libs.morphe.patcher) }
java {
    sourceCompatibility = JavaVersion.VERSION_17
    targetCompatibility = JavaVersion.VERSION_17
}
kotlin { compilerOptions { jvmTarget = org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17 } }
tasks.jar {
    manifest.attributes("Name" to "Integration patches", "Version" to "1.0", "Patcher-Version" to "2.9.1")
}
val dexFile = layout.buildDirectory.file("fixture-dex.zip")
val dexFixture = tasks.register<Exec>("dexFixture") {
    dependsOn(tasks.jar)
    inputs.file(tasks.jar.flatMap { it.archiveFile })
    outputs.file(dexFile)
    doFirst {
        val sdk = System.getenv("ANDROID_HOME") ?: error("ANDROID_HOME is required for Android integration tests")
        commandLine("$sdk/build-tools/36.0.0/d8", "--min-api", "26", "--output", dexFile.get().asFile, tasks.jar.get().archiveFile.get().asFile)
    }
}
tasks.register<Zip>("fixtureBundle") {
    dependsOn(dexFixture)
    archiveFileName.set("fixture.mpp")
    destinationDirectory.set(layout.buildDirectory.dir("fixtures"))
    from(tasks.jar.flatMap { it.archiveFile }.map { zipTree(it) })
    from(dexFile.map { zipTree(it) })
}
