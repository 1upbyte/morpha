plugins { alias(libs.plugins.android.application) }

android {
    namespace = "app.morpha.fixture"
    compileSdk { version = release(37) { minorApiLevel = 1 } }
    defaultConfig {
        applicationId = "app.morpha.fixture"
        minSdk = 26
        targetSdk = 35
    }
    flavorDimensions += "revision"
    productFlavors {
        create("original") { dimension = "revision"; versionCode = 1; versionName = "1.0" }
        create("updated") { dimension = "revision"; versionCode = 2; versionName = "2.0" }
    }
}
