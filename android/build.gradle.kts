plugins {
    alias(libs.plugins.android.application) apply false
    alias(libs.plugins.android.library) apply false
    alias(libs.plugins.kotlin.jvm) apply false
    alias(libs.plugins.kotlin.compose) apply false
    alias(libs.plugins.kotlin.serialization) apply false
    alias(libs.plugins.ksp) apply false
}

// Keep Gradle's own build outputs under `android/build/modules/<name>` so they never overlap
// with `make gen` outputs under `android/core/{model,designsystem,l10n}/build/generated/`
// (avoids AGP 9.x implicit task-output conflicts and prevents `./gradlew clean` from deleting
// git-ignored `make gen` outputs; `android/build/` is also skipped by `design/gen/lint`).
subprojects {
    val moduleSlug = path.trimStart(':').replace(':', '_')
    layout.buildDirectory.set(rootProject.layout.projectDirectory.dir("build/modules/$moduleSlug"))
}
