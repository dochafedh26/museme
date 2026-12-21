# Build MuseME Android v0.1 debug APK using the EXISTING Android SDK
# in the current user's profile. Run in your own user session.
# Usage: .\build-android.ps1 [-SdkDir '%LOCALAPPDATA%\Android\Sdk']
param([string]$SdkDir = "$env:LOCALAPPDATA\Android\Sdk")
$ErrorActionPreference = 'Stop'
if (-not (Test-Path $SdkDir)) { throw "Android SDK not found at $SdkDir - pass -SdkDir" }
$env:ANDROID_HOME = $SdkDir
$env:ANDROID_SDK_ROOT = $SdkDir
# Prefer Android Studio bundled JDK 17/21 if present, else portable
# JDK 21 in D:\DEV-FOLDER\jdk21 (AGP 8.7 does not support JDK 25)
$jbr = 'C:\Program Files\Android\Android Studio\jbr'
if (Test-Path "$jbr\bin\java.exe") { $env:JAVA_HOME = $jbr }
else {
    $jdk = Get-ChildItem 'D:\DEV-FOLDER\jdk21' -Directory -ErrorAction SilentlyContinue |
        Where-Object { Test-Path "$($_.FullName)\bin\java.exe" } | Select-Object -First 1
    if ($jdk) { $env:JAVA_HOME = $jdk.FullName }
}
$env:PATH = "$env:JAVA_HOME\bin;$env:PATH"
"SDK: $SdkDir"
"JAVA_HOME: $env:JAVA_HOME"
cmd /c "java -version 2>nul"
Set-Content -Path "$PSScriptRoot\local.properties" -Value ("sdk.dir=" + ($SdkDir -replace '\\','\\')) -Encoding ascii
Set-Location $PSScriptRoot
# Fail loud: remove stale APKs so a failed build can never report an old APK.
$buildStart = Get-Date
Remove-Item 'app\build\outputs\apk\debug\*.apk' -Force -ErrorAction SilentlyContinue
function Invoke-GradleChecked([string[]]$GradleArgs) {
    & .\gradlew.bat @GradleArgs
    if ($LASTEXITCODE -ne 0) { throw "Gradle failed with exit code $LASTEXITCODE : $($GradleArgs -join ' ')" }
}
if (Test-Path '.\gradlew.bat') {
    Invoke-GradleChecked @('assembleDebug','testDebugUnitTest','--stacktrace')
} elseif (Test-Path 'D:\DEV-FOLDER\gradle\gradle-8.9\bin\gradle.bat') {
    & 'D:\DEV-FOLDER\gradle\gradle-8.9\bin\gradle.bat' wrapper --gradle-version 8.9
    if ($LASTEXITCODE -ne 0) { throw "Gradle wrapper generation failed: $LASTEXITCODE" }
    Invoke-GradleChecked @('assembleDebug','testDebugUnitTest','--stacktrace')
} elseif (Get-Command gradle -ErrorAction SilentlyContinue) {
    & gradle wrapper --gradle-version 8.9
    if ($LASTEXITCODE -ne 0) { throw "Gradle wrapper generation failed: $LASTEXITCODE" }
    Invoke-GradleChecked @('assembleDebug','testDebugUnitTest','--stacktrace')
} else {
    throw 'No gradlew.bat and no gradle found. Download Gradle 8.9 to D:\DEV-FOLDER\gradle or open in Android Studio once.'
}
$apk = Get-ChildItem 'app\build\outputs\apk\debug\*.apk' | Select-Object -First 1
if (-not $apk) { throw 'APK not produced' }
if ($apk.LastWriteTime -lt $buildStart) { throw "APK is stale (predates build start): $($apk.FullName)" }
"APK: $($apk.FullName) $([math]::Round($apk.Length/1MB,2)) MB"
(Get-FileHash $apk.FullName -Algorithm SHA256).Hash
