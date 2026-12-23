plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "com.medev.museme"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.medev.museme"
        minSdk = 30
        targetSdk = 35
        versionCode = 22
        versionName = "0.5.2"
    }

    buildFeatures {
        // Single source of truth for the app version: versionName above.
        // Proto.VERSION reads BuildConfig.VERSION_NAME; never hardcode it.
        buildConfig = true
    }

    buildTypes {
        release {
            // No shrinking/obfuscation in v0.1: keeps the Bouncy Castle
            // lightweight crypto classes intact and the APK auditable.
            isMinifyEnabled = false
            isShrinkResources = false
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }

    packaging {
        resources {
            // Bouncy Castle ships a signed jar; its signature files must
            // not be packaged into the APK.
            excludes += setOf(
                "META-INF/*.SF",
                "META-INF/*.DSA",
                "META-INF/*.RSA",
                "META-INF/BCKEY.SF",
                "META-INF/BC1024KE.SF",
                "META-INF/BC2048KE.SF",
            )
        }
    }
}

dependencies {
    // Ed25519 verification on API 30+ (platform Ed25519 only exists from
    // API 33 / Conscrypt). This is the ONLY runtime dependency: UI, SAF,
    // JSON (org.json) and TLS all use the Android framework.
    implementation("org.bouncycastle:bcprov-jdk18on:1.78.1")

    testImplementation("junit:junit:4.13.2")
    // Real org.json for JVM unit tests (android.jar only has stubs).
    testImplementation("org.json:json:20240303")
}
