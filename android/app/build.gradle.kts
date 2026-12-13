import java.io.File
import java.util.Properties

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.kotlin.compose)
}

data class ReleaseSigningCredentials(
    val storeFile: File,
    val storePassword: String,
    val keyAlias: String,
    val keyPassword: String,
)

fun resolveConfigValue(vararg keys: String): String? {
    for (key in keys) {
        val fromProp = providers.gradleProperty(key).orNull?.trim()
        if (!fromProp.isNullOrEmpty()) return fromProp
        val fromEnv = providers.environmentVariable(key).orNull?.trim()
        if (!fromEnv.isNullOrEmpty()) return fromEnv
    }
    return null
}

/**
 * Resolves Android upload keystore credentials strictly from an ephemeral RAM-disk
 * `signing.properties` file (`GUILDHALL_ANDROID_SIGNING_PROPERTIES` / `GUILD_SIGNING_PROPERTIES`,
 * Master Plan Part 22.6 & 22.8, WP-120) or direct CI/RAM-disk environment variables
 * (`GUILDHALL_UPLOAD_KEYSTORE*`, WP-214). Never uses hardcoded secrets or fallback passwords;
 * returns `null` when absent so unsigned release builds succeed cleanly.
 */
fun resolveReleaseSigningCredentials(): ReleaseSigningCredentials? {
    val propsPath = resolveConfigValue(
        "GUILDHALL_ANDROID_SIGNING_PROPERTIES",
        "GUILD_SIGNING_PROPERTIES",
    )
    if (propsPath != null) {
        val propsFile = File(propsPath)
        if (propsFile.isFile) {
            val props = Properties()
            propsFile.inputStream().use { props.load(it) }
            val storePath = props.getProperty("storeFile")?.trim().orEmpty()
            val storePassword = props.getProperty("storePassword")?.trim().orEmpty()
            val keyAlias = props.getProperty("keyAlias")?.trim().orEmpty()
            val keyPassword = props.getProperty("keyPassword")?.trim().orEmpty()
            val ksFile = if (storePath.isNotEmpty()) File(storePath) else null
            if (ksFile != null && ksFile.isFile &&
                storePassword.isNotEmpty() && keyAlias.isNotEmpty() && keyPassword.isNotEmpty()
            ) {
                return ReleaseSigningCredentials(
                    storeFile = ksFile,
                    storePassword = storePassword,
                    keyAlias = keyAlias,
                    keyPassword = keyPassword,
                )
            }
        }
    }

    val keystorePath = providers.environmentVariable("GUILDHALL_UPLOAD_KEYSTORE").orNull?.trim()
    val storePassword = providers.environmentVariable("GUILDHALL_UPLOAD_KEYSTORE_PASSWORD").orNull?.trim()
    val keyAlias = providers.environmentVariable("GUILDHALL_UPLOAD_KEY_ALIAS").orNull?.trim()
    val keyPassword = providers.environmentVariable("GUILDHALL_UPLOAD_KEY_PASSWORD").orNull?.trim()

    if (!keystorePath.isNullOrEmpty() &&
        !storePassword.isNullOrEmpty() &&
        !keyAlias.isNullOrEmpty() &&
        !keyPassword.isNullOrEmpty()
    ) {
        val ksFile = File(keystorePath)
        if (ksFile.isFile) {
            return ReleaseSigningCredentials(
                storeFile = ksFile,
                storePassword = storePassword,
                keyAlias = keyAlias,
                keyPassword = keyPassword,
            )
        }
    }

    return null
}

val resolvedApplicationId: String = resolveConfigValue("GUILDHALL_APPLICATION_ID")
    ?: "com.guildhall.android"

val resolvedVersionCode: Int = resolveConfigValue(
    "GUILD_VERSION_CODE",
    "GUILDHALL_BUILD_NUMBER",
    "GUILD_BUILD_NUMBER",
)?.toIntOrNull()?.takeIf { it > 0 } ?: 1

val resolvedVersionName: String = resolveConfigValue(
    "GUILD_VERSION_NAME",
    "GUILDHALL_MARKETING_VERSION",
) ?: "0.1.0"

val releaseSigningCreds: ReleaseSigningCredentials? = resolveReleaseSigningCredentials()

android {
    namespace = "com.guildhall.android"
    compileSdk = 37

    defaultConfig {
        applicationId = resolvedApplicationId
        minSdk = 29
        targetSdk = 36
        versionCode = resolvedVersionCode
        versionName = resolvedVersionName

        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"

        buildConfigField("String", "BASE_APPLICATION_ID", "\"$resolvedApplicationId\"")
        buildConfigField("boolean", "RELEASE_SIGNING_CONFIGURED", "${releaseSigningCreds != null}")
    }

    val releaseSigningConfig = releaseSigningCreds?.let { creds ->
        signingConfigs.create("release") {
            storeFile = creds.storeFile
            storePassword = creds.storePassword
            keyAlias = creds.keyAlias
            keyPassword = creds.keyPassword
            enableV1Signing = true
            enableV2Signing = true
            enableV3Signing = true
        }
    }

    buildTypes {
        debug {
            applicationIdSuffix = ".debug"
            versionNameSuffix = "-debug"
            isMinifyEnabled = false
            isShrinkResources = false
        }
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro",
            )
            // Clean unsigned fallback when RAM-disk / env-var signing credentials are absent.
            signingConfig = releaseSigningConfig
        }
        create("staging") {
            initWith(getByName("release"))
            applicationIdSuffix = ".staging"
            versionNameSuffix = "-staging"
            isMinifyEnabled = true
            isShrinkResources = true
            matchingFallbacks += listOf("release", "debug")
            signingConfig = releaseSigningConfig ?: signingConfigs.getByName("debug")
        }
    }

    buildFeatures {
        compose = true
        buildConfig = true
    }

    packaging {
        resources {
            excludes += setOf(
                "META-INF/AL2.0",
                "META-INF/LGPL2.1",
                "META-INF/LICENSE",
                "META-INF/LICENSE.txt",
                "META-INF/LICENSE.md",
                "META-INF/LICENSE-notice.md",
                "META-INF/NOTICE",
                "META-INF/NOTICE.txt",
                "META-INF/DEPENDENCIES",
                "META-INF/androidx/**/LICENSE.txt",
                "google/protobuf/*.proto",
                "src/google/protobuf/*.proto",
                "DebugProbesKt.bin",
            )
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    testOptions {
        unitTests.isIncludeAndroidResources = true
    }
}

dependencies {
    implementation(project(":core:model"))
    implementation(project(":core:net"))
    implementation(project(":core:data"))
    implementation(project(":core:designsystem"))
    implementation(project(":core:l10n"))

    implementation(platform(libs.androidx.compose.bom))
    implementation(libs.androidx.compose.ui)
    implementation(libs.androidx.compose.ui.graphics)
    implementation(libs.androidx.compose.foundation)
    implementation(libs.androidx.compose.material3)
    implementation(libs.androidx.compose.material3.windowsize)
    implementation(libs.androidx.compose.ui.tooling.preview)
    debugImplementation(libs.androidx.compose.ui.tooling)

    implementation(libs.androidx.core.ktx)
    implementation(libs.androidx.activity.compose)
    implementation(libs.androidx.lifecycle.runtime.ktx)
    implementation(libs.androidx.lifecycle.runtime.compose)
    implementation(libs.androidx.lifecycle.viewmodel.compose)
    implementation(libs.androidx.lifecycle.process)
    implementation(libs.androidx.navigation.compose)
    implementation(libs.androidx.browser)
    implementation(libs.androidx.biometric)
    implementation(libs.androidx.work.runtime.ktx)
    implementation(libs.androidx.profileinstaller)

    testImplementation(libs.junit)
    testImplementation(libs.kotlinx.coroutines.test)
    testImplementation(libs.robolectric)
    testImplementation(libs.androidx.test.core)
    testImplementation(libs.androidx.compose.ui.test.junit4)
    debugImplementation(libs.androidx.compose.ui.test.manifest)

    androidTestImplementation(platform(libs.androidx.compose.bom))
    androidTestImplementation(libs.androidx.compose.ui.test.junit4)
    androidTestImplementation(libs.androidx.test.core)
    androidTestImplementation(libs.androidx.test.ext.junit)
    androidTestImplementation(libs.androidx.test.runner)
}
