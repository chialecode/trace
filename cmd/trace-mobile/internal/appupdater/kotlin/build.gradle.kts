// The Kotlin of the native module appupdater: an Android library, which mygo
// build adds to the app's Gradle build.
plugins {
    id("com.android.library")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "invalid.trace.trace.cmd.trace_mobile.internal.appupdater"
}

dependencies {
    implementation("androidx.core:core:1.18.0")
}
