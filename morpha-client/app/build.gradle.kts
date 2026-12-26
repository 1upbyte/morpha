import org.gradle.api.tasks.testing.logging.TestExceptionFormat
import org.gradle.api.tasks.testing.logging.TestLogEvent
import org.jetbrains.kotlin.gradle.dsl.JvmTarget
import kotlin.random.Random

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.kotlin.serialization)
    alias(libs.plugins.kotlin.parcelize)
    alias(libs.plugins.compose.compiler)
    alias(libs.plugins.devtools)
    alias(libs.plugins.licensee)
    signing
}

dependencies {
    // AndroidX Core
    implementation(libs.androidx.ktx)
    implementation(libs.runtime.ktx)
    implementation(libs.runtime.compose)
    implementation(libs.splash.screen)
    implementation(libs.activity.compose)
    implementation(libs.work.runtime.ktx)
    implementation(libs.preferences.datastore)

    // Compose
    implementation(platform(libs.compose.bom))
    implementation(libs.compose.ui)
    implementation(libs.compose.ui.preview)
    debugImplementation(libs.compose.ui.tooling)
    implementation(libs.compose.material3)
    implementation(libs.navigation.compose)

    // Haze (blur of what scrolls under floating dialog chrome)
    implementation(libs.haze)
    implementation(libs.haze.blur)

    // Coil (async image loading, network image)
    implementation(libs.coil.compose)
    implementation(libs.coil.appiconloader)
    implementation(libs.appiconloader.iconloaderlib)

    // KotlinX
    implementation(libs.kotlinx.serialization.json)
    implementation(libs.kotlinx.collection.immutable)

    // Room
    implementation(libs.room.runtime)
    implementation(libs.room.ktx)
    ksp(libs.room.compiler)

    // Morphe (metadata & patch inspection only; builds run remotely on morpha-server)
    implementation(project(":patcher-core"))
    implementation(libs.morphe.patcher)
    implementation(libs.xz)

    implementation(libs.androidx.documentfile)

    // HiddenAPI
    compileOnly(libs.hidden.api.stub)
    implementation(libs.hidden.api.bypass)

    // Shizuku / Sui
    implementation(libs.shizuku.api)
    implementation(libs.shizuku.provider)

    // LibSU
    implementation(libs.libsu.core)

    // Koin
    implementation(libs.koin.android)
    implementation(libs.koin.compose)
    implementation(libs.koin.workmanager)

    // Ktor
    implementation(libs.ktor.core)
    implementation(libs.ktor.okhttp)
    implementation(libs.ktor.content.negotiation)
    implementation(libs.ktor.serialization)

    // Reorderable lists
    implementation(libs.reorderable)

    // Icons
    implementation(libs.icons.material.symbols.rounded)
    implementation(libs.icons.material.symbols.rounded.filled)
    implementation(libs.icons.font.awesome.brands)

    // Unit tests
    testImplementation(libs.kotlin.test.junit)
    // Compose UI under Robolectric, for behavior only a composition shows
    testImplementation(libs.compose.ui.test.junit4)
    testImplementation(libs.robolectric)
    // Checks the dependency graph, which only fails at runtime otherwise
    testImplementation(libs.koin.test)
    debugImplementation(libs.compose.ui.test.manifest)
    androidTestImplementation(libs.kotlin.test.junit)
    androidTestImplementation("androidx.test:runner:1.7.0")
    androidTestImplementation("androidx.test:rules:1.7.0")
    androidTestImplementation("androidx.test.ext:junit:1.3.0")
    androidTestImplementation("androidx.room:room-testing:${libs.versions.room.version.get()}")
    androidTestImplementation("com.squareup.okhttp3:mockwebserver:5.5.1")
}

/**
 * Languages Morphe is translated into as language and region pairs, read from the resource folders
 * Crowdin writes, so a new language needs no change anywhere else.
 */
val translations = project.file("src/main/res").listFiles().orEmpty()
    .mapNotNull { Regex("values-([a-z]{2,3})(?:-r([A-Z]{2}))?").matchEntire(it.name) }
    .map { it.groupValues[1] to it.groupValues[2] }
    .sortedWith(compareBy({ it.first }, { it.second }))

/**
 * Locales kept from library resources. Each comes with and without the region, since libraries
 * mostly use the bare one.
 */
val translatedLocales = translations
    .flatMap { (language, region) ->
        // Filipino is still filed under its legacy Tagalog code by some libraries
        listOfNotNull(
            language,
            "$language-r$region".takeIf { region.isNotEmpty() },
            "tl".takeIf { language == "fil" }
        )
    }
    .plus("en")
    .toSet()

/**
 * Translations as BCP 47 tags for the in-app language picker, written as a Java array literal for
 * BuildConfig. Resource folders still name Indonesian, Hebrew and Yiddish by their withdrawn ISO
 * codes, which tags no longer accept.
 */
val translationTags = translations.joinToString(prefix = "{", postfix = "}") { (language, region) ->
    val tagLanguage = mapOf("in" to "id", "iw" to "he", "ji" to "yi")[language] ?: language
    val tag = listOf(tagLanguage, region).filter { it.isNotEmpty() }.joinToString("-")
    "\"$tag\""
}

/** Morpha runs patching remotely on morpha-server; no embedded JVM is packaged. */
val embeddedJvmAbis = "{}"
val embeddedJvmId = ""
val embeddedJvmLauncherLibrary = ""

/** Whether to build without the baseline profile of the app, for scripts/record-baseline-profile.py to record a new one. */
val recordProfile = project.hasProperty("recordProfile")

android {
    namespace = "app.morphe.manager"
    compileSdk {
        version = release(37) { minorApiLevel = 1 }
    }

    defaultConfig {
        applicationId = "app.morpha.manager"
        testInstrumentationRunner = "app.morphe.manager.remote.RemoteIntegrationRunner"
        minSdk = 26

        versionName = version.toString()

        // VersionCode derived from current time (1-minute intervals) + offset.
        val nowMillis = System.currentTimeMillis()
        val timestampVersionCode = (nowMillis / (60 * 1000)).toInt()
        val versionCodeOffset = 10010100
        versionCode = timestampVersionCode + versionCodeOffset

        buildConfigField("String[]", "TRANSLATIONS", translationTags)

        buildConfigField("String[]", "EMBEDDED_JVM_ABIS", embeddedJvmAbis)
        buildConfigField("String", "EMBEDDED_JVM_ID", "\"$embeddedJvmId\"")
        buildConfigField("String", "EMBEDDED_JVM_LAUNCHER_LIBRARY", "\"$embeddedJvmLauncherLibrary\"")

        val morphaRepo = (
            providers.gradleProperty("morphaRepo").orNull
                ?: System.getenv("MORPHA_REPO")
                ?: "1upbyte/morpha"
            ).trim().ifEmpty { "1upbyte/morpha" }
        val morphaReleaseJsonPath = (
            providers.gradleProperty("morphaReleaseJsonPath").orNull
                ?: System.getenv("MORPHA_RELEASE_JSON_PATH")
                ?: "morpha-client/app-release.json"
            ).trim().trimStart('/').ifEmpty { "morpha-client/app-release.json" }
        val morphaChangelogPath = (
            providers.gradleProperty("morphaChangelogPath").orNull
                ?: System.getenv("MORPHA_CHANGELOG_PATH")
                ?: "morpha-client/CHANGELOG.md"
            ).trim().trimStart('/').ifEmpty { "morpha-client/CHANGELOG.md" }
        buildConfigField("String", "MANAGER_REPO", "\"${morphaRepo.replace("\"", "\\\"")}\"")
        buildConfigField("String", "MANAGER_RELEASE_JSON_PATH", "\"${morphaReleaseJsonPath.replace("\"", "\\\"")}\"")
        buildConfigField("String", "MANAGER_CHANGELOG_PATH", "\"${morphaChangelogPath.replace("\"", "\\\"")}\"")

        vectorDrawables.useSupportLibrary = true
    }

    buildTypes {
        debug {
            applicationIdSuffix = ".debug"
            buildConfigField("long", "BUILD_ID", "${Random.nextLong()}L")
        }

        release {
            if (!project.hasProperty("noProguard")) {
                isMinifyEnabled = true
                isShrinkResources = true
                proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
            }

            val keystoreFile = file("keystore.jks")

            signingConfig = if (project.hasProperty("signAsDebug") || !keystoreFile.exists()) {
                signingConfigs.getByName("debug")
            } else {
                signingConfigs.create("release") {
                    storeFile = keystoreFile
                    storePassword = System.getenv("KEYSTORE_PASSWORD")
                    keyAlias = System.getenv("KEYSTORE_ENTRY_ALIAS")
                    keyPassword = System.getenv("KEYSTORE_ENTRY_PASSWORD")
                }
            }

            buildConfigField("long", "BUILD_ID", "0L")
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    // Unit tests run on the JVM, where android.util.Log is only a stub
    testOptions.unitTests.isReturnDefaultValues = true
    // Robolectric reads the merged manifest and resources to start the activity a Compose test runs in
    testOptions.unitTests.isIncludeAndroidResources = true

    dependenciesInfo {
        includeInApk = false
        includeInBundle = false
    }

    packaging {
        resources.excludes.addAll(
            listOf(
                // Build junk
                "/prebuilt/**",
                "/smali.properties",
                "/baksmali.properties",
                "/properties/apktool.properties",

                // Kotlin / debug metadata
                "/META-INF/*.version",
                "/META-INF/*.kotlin_module",
                "/kotlin-tooling-metadata.json",
                "/DebugProbesKt.bin",

                // Specific META-INF junk
                "/META-INF/DEPENDENCIES",
                "/META-INF/INDEX.LIST",

                // Crypto optional metadata
                "/org/bouncycastle/pqc/**.properties",
                "/org/bouncycastle/x509/**.properties",

                // ANTLR tool templates and grammar tokens; smali only needs the runtime at patch time
                "/org/antlr/codegen/**",
                "/org/antlr/tool/**",
                "/com/android/tools/smali/smali/*.tokens",

                // Mocking agent resources whose classes R8 already strips
                "/org/mockito/**",
                "/win32-x86/**",
                "/win32-x86-64/**"
            )
        )

        jniLibs {
            useLegacyPackaging = true
        }
    }

    androidResources {
        // The embedded JVM comes packed already, so deflating it again only slows down unpacking it
        noCompress += "xz"

        // Libraries ship strings in far more languages than Morphe has, which only bloat resources.arsc
        @Suppress("UnstableApiUsage")
        localeFilters += translatedLocales

        // Lists the translations for the per-app language setting of Android 13+ from the same
        // resource folders, with the default locale taken from res/resources.properties
        @Suppress("UnstableApiUsage")
        generateLocaleConfig = true
    }

    // A profile recorded from an app that has one would keep every rule of it for good
    @Suppress("UnstableApiUsage")
    if (recordProfile) sourceSets.named("main") { baselineProfiles.directories.clear() }

    buildFeatures {
        compose = true
        aidl = true
        buildConfig = true
    }

    lint {
        lintConfig = file("lint.xml")
        disable += setOf("MissingTranslation")
        // Morphe ships as an APK, never as a bundle split by language
        disable += setOf("AppBundleLocaleChanges")
        // Crowdin drops a removed string from the translations only on its next sync
        warning += setOf("ExtraTranslation")
        baseline = file("lint-baseline.xml")
    }
}

// These fixtures are only built and packaged for instrumentation tests.
val prepareRemoteIntegrationFixtures = tasks.register<RemoteIntegrationAssetsTask>("prepareRemoteIntegrationFixtures") {
    dependsOn(":integration-test-app:assembleOriginalDebug", ":integration-test-app:assembleUpdatedDebug", ":integration-test-patches:fixtureBundle")
    originalApk.set(project(":integration-test-app").layout.buildDirectory.file("outputs/apk/original/debug/integration-test-app-original-debug.apk"))
    updatedApk.set(project(":integration-test-app").layout.buildDirectory.file("outputs/apk/updated/debug/integration-test-app-updated-debug.apk"))
    patchBundle.set(project(":integration-test-patches").layout.buildDirectory.file("fixtures/fixture.mpp"))
    outputDirectory.set(layout.buildDirectory.dir("generated/remoteIntegrationAssets"))
}
androidComponents.onVariants(androidComponents.selector().withBuildType("debug")) { variant ->
    variant.androidTest?.sources?.assets?.apply {
        addGeneratedSourceDirectory(prepareRemoteIntegrationFixtures, RemoteIntegrationAssetsTask::outputDirectory)
        addStaticSourceDirectory("$projectDir/schemas")
    }
}

// APK output file name
base.archivesName.set(provider {
    "${rootProject.name}-$version"
})

ksp {
    arg("room.schemaLocation", "$projectDir/schemas")
}

kotlin {
    compilerOptions {
        jvmTarget = JvmTarget.JVM_17
        freeCompilerArgs.addAll(
            "-opt-in=kotlin.time.ExperimentalTime"
        )
    }
}

/**
 * The license each URL stands for that a dependency names its license by rather than by an SPDX
 * identifier. The licenses page shows that license for it, see [LicensesAssetsTask].
 */
val licensesByUrl = mapOf(
    "http://antlr.org/license.html" to "ANTLR-BSD",
    "http://www.antlr.org/license.html" to "ANTLR-BSD",
    "https://developer.android.com/studio/terms.html" to "ASDKL",
    "https://www.bouncycastle.org/licence.html" to "Bouncy-Castle",
    "https://github.com/composablehorizons/composeicons/blob/main/LICENSE" to "MIT",
    "https://github.com/RikkaApps/Shizuku-API/blob/master/LICENSE" to "MIT",
    "https://opensource.org/license/mit" to "MIT",
    "https://tukaani.org/xz/xz-java-0bsd.txt" to "0BSD",
)

// A dependency under any other license fails the build, as the app could not be shipped with it
licensee {
    listOf("0BSD", "Apache-2.0", "BSD-3-Clause").forEach(::allow)
    licensesByUrl.forEach { (url, license) -> allowUrl(url) { because(license) } }
    ignoreDependencies("app.morphe") { because("Morphe, listed as the manager itself") }
    // JitPack builds come without a license, so these are listed by hand in licenses/licenses.json
    ignoreDependencies("com.github.MorpheApp", "ARSCLib") { because("Apache-2.0, listed by hand") }
    ignoreDependencies("com.github.topjohnwu.libsu", "core") { because("Apache-2.0, listed by hand") }
}

tasks {
    whenTaskAdded {
        if (name.startsWith("lintVital")) {
            enabled = false
        }
    }

    // CI logs are all anyone reads of a failed run, so a failure prints its whole message there
    withType<Test>().configureEach {
        testLogging {
            events(TestLogEvent.FAILED)
            exceptionFormat = TestExceptionFormat.FULL
        }
        // Robolectric sets up the shared memory of Android 16 through the JDK's own internals
        jvmArgs("--add-exports=java.base/jdk.internal.access=ALL-UNNAMED")
    }
}

/**
 * Launcher icons on offer, the one place they are defined. Each is a background with a mark over it.
 * The launcher only shows icons the manifest declares, so the build generates from this an
 * activity-alias per icon, the adaptive icon it shows and the catalog the app picks from.
 *
 * Backgrounds are listed in picker order. A background's drawable is ic_launcher_background_<id>
 * and its name settings_appearance_app_icon_<id>; a mark's name is
 * settings_appearance_app_icon_mark_<id>.
 *
 * The launcher remembers an icon by its alias, MainActivity_<Background>, plus _<Mark> for any mark
 * but the background's base one. Released ids and base marks must therefore never change, or users
 * of that icon would lose it on update. A background's color can change freely.
 */
val launcherIconMarks = linkedMapOf(
    "color" to "ic_launcher_foreground",
    "white" to "ic_launcher_foreground_white",
    "black" to "ic_launcher_foreground_black"
)

val launcherIconBackgrounds = listOf(
    // id to (base mark, other marks that read on it). A mark reads when it keeps a contrast of
    // about 2.5:1 against the background, the brand mark about 2:1 at its weaker end
    "default" to ("color" to listOf("black")),
    "light_2" to ("color" to listOf("black")),
    "light_3" to ("color" to listOf("black")),
    "light_4" to ("color" to listOf("black")),
    "light_5" to ("color" to listOf("black")),
    "light_6" to ("color" to listOf("black")),
    "light_7" to ("color" to listOf("black")),
    "dark_1" to ("white" to listOf("black")),
    "accent_1" to ("white" to listOf("black")),
    "accent_4" to ("white" to listOf("black")),
    "dark_3" to ("white" to listOf("black")),
    "dark_4" to ("white" to emptyList()),
    "dark_5" to ("white" to listOf("black")),
    "dark_2" to ("color" to listOf("white")),
    "accent_2" to ("white" to listOf("color")),
    "accent_3" to ("black" to listOf("color"))
)

val generateLauncherIcons = tasks.register<GenerateLauncherIconsTask>("generateLauncherIcons") {
    group = "build"
    description = "Generates the launcher icon aliases, adaptive icons and app catalog."
    marks.set(launcherIconMarks)
    backgrounds.set(launcherIconBackgrounds.map { (id, marks) -> listOf(id, marks.first) + marks.second })
    resDirectory.set(layout.buildDirectory.dir("generated/launcherIcons/res"))
    kotlinDirectory.set(layout.buildDirectory.dir("generated/launcherIcons/kotlin"))
    manifestFile.set(layout.buildDirectory.file("generated/launcherIcons/AndroidManifest.xml"))
}

androidComponents {
    onVariants { variant ->
        variant.sources.res?.addGeneratedSourceDirectory(generateLauncherIcons, GenerateLauncherIconsTask::resDirectory)
        variant.sources.kotlin?.addGeneratedSourceDirectory(generateLauncherIcons, GenerateLauncherIconsTask::kotlinDirectory)
        variant.sources.manifests.addGeneratedManifestFile(generateLauncherIcons, GenerateLauncherIconsTask::manifestFile)

        val variantName = variant.name.replaceFirstChar(Char::uppercase)
        val licensesAssets = tasks.register<LicensesAssetsTask>("${variant.name}LicensesAssets") {
            group = "build"
            description = "Lays out the libraries the $variantName build ships and their licenses as assets."
            report.from(tasks.named("licenseeAndroid$variantName"))
            extras.set(layout.projectDirectory.file("licenses/licenses.json"))
            texts.set(layout.projectDirectory.dir("licenses/texts"))
            notice.set(rootProject.layout.projectDirectory.file("NOTICE"))
            licenseUrls.set(licensesByUrl)
        }
        variant.sources.assets?.addGeneratedSourceDirectory(licensesAssets, LicensesAssetsTask::outputDirectory)

        // ART never compiles a debuggable app, so the Android Gradle plugin builds no profile for one
        if (!variant.debuggable && !recordProfile) {
            val embeddedProfileAssets = tasks.register<EmbeddedProfileAssetsTask>("${variant.name}EmbeddedProfileAssets") {
                group = "build"
                description = "Lays out the baseline profile of the $variantName build as an asset ART compiles it with."
                // Only there once the variant has its tasks
                compiledProfile.from(provider { tasks.named("compile${variantName}ArtProfile") })
            }
            variant.sources.assets?.addGeneratedSourceDirectory(embeddedProfileAssets, EmbeddedProfileAssetsTask::outputDirectory)
        }
    }
}
