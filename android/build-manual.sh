#!/bin/bash
# Manual VM APK build (Gradle daemon cannot run on Muse VM: Java TCP
# intercepted). curl deps + aapt2 + kotlinc + d8 + zipalign/apksigner.
set -euo pipefail
cd "$(dirname "$0")"
SDK="${ANDROID_SDK:-$HOME/workspace/gotunnel-build/android-sdk}"
JAVA_HOME="${JAVA_HOME:-$HOME/workspace/gotunnel-build/jdk-17}"
BT="$SDK/build-tools/35.0.0"
ANDROID_JAR="$SDK/platforms/android-35/android.jar"
DEPS="${DEPS:-$HOME/workspace/proactivity/museme-android-build/manual/deps}"
KEYSTORE="${KEYSTORE:-$HOME/workspace/proactivity/museme-laptop-debug.keystore}"
OUT="${OUT:-$HOME/workspace/your_files/MuseME-Android-v0.4.3-debug.apk}"
WORK="$(mktemp -d "$HOME/workspace/museme-manual-build.XXXXXX")"
echo "work=$WORK"
mkdir -p "$WORK/compiled" "$WORK/gen" "$WORK/classes" "$WORK/dex" "$WORK/test-classes"

# version from gradle file
VC=$(grep -oE 'versionCode = [0-9]+' app/build.gradle.kts | grep -oE '[0-9]+')
VN=$(grep -oE 'versionName = "[^"]+"' app/build.gradle.kts | cut -d'"' -f2)
echo "versionCode=$VC versionName=$VN"

# manifest with version injected (aapt2 link needs it for manual build)
sed -E "s/<manifest /<manifest android:versionCode=\"$VC\" android:versionName=\"$VN\" /" \
  app/src/main/AndroidManifest.xml > "$WORK/AndroidManifest.xml"
grep -q 'package=' "$WORK/AndroidManifest.xml" || \
  sed -i -E 's/<manifest /<manifest package="com.medev.museme" /' "$WORK/AndroidManifest.xml"
grep -q 'uses-sdk' "$WORK/AndroidManifest.xml" || \
  sed -i -E 's|(<manifest[^>]*>)|\1\n    <uses-sdk android:minSdkVersion="30" android:targetSdkVersion="35" />|' "$WORK/AndroidManifest.xml"

"$BT/aapt2" compile --dir app/src/main/res -o "$WORK/compiled/res.zip"
"$BT/aapt2" link -o "$WORK/base.apk" -I "$ANDROID_JAR" \
  --manifest "$WORK/AndroidManifest.xml" \
  --java "$WORK/gen" \
  --min-sdk-version 30 --target-sdk-version 35 \
  "$WORK/compiled/res.zip"

# Kotlin compile (app)
"$JAVA_HOME/bin/java" -cp "$DEPS/kotlin-compiler-embeddable-2.0.21.jar:$DEPS/kotlin-stdlib-2.0.21.jar:$DEPS/trove4j-1.0.20200330.jar:$DEPS/kotlinx-coroutines-core-jvm-1.6.4.jar:$DEPS/annotations-13.0.jar" \
  org.jetbrains.kotlin.cli.jvm.K2JVMCompiler \
  -classpath "$ANDROID_JAR:$DEPS/bcprov-jdk18on-1.78.1.jar:$DEPS/kotlin-stdlib-2.0.21.jar" \
  -d "$WORK/classes" -jvm-target 17 -no-stdlib -no-reflect \
  $(find app/src/main/java "$WORK/gen" -name '*.kt' -o -name '*.java' | sort)

# unit tests compile + run
"$JAVA_HOME/bin/java" -cp "$DEPS/kotlin-compiler-embeddable-2.0.21.jar:$DEPS/kotlin-stdlib-2.0.21.jar:$DEPS/trove4j-1.0.20200330.jar:$DEPS/kotlinx-coroutines-core-jvm-1.6.4.jar:$DEPS/annotations-13.0.jar" \
  org.jetbrains.kotlin.cli.jvm.K2JVMCompiler \
  -classpath "$ANDROID_JAR:$WORK/classes:$DEPS/bcprov-jdk18on-1.78.1.jar:$DEPS/kotlin-stdlib-2.0.21.jar:$DEPS/junit-4.13.2.jar:$DEPS/hamcrest-core-1.3.jar:$DEPS/json-20240303.jar" \
  -d "$WORK/test-classes" -jvm-target 17 -no-stdlib -no-reflect \
  $(find app/src/test -name '*.kt' | sort)
TESTS=$(cd "$WORK/test-classes" && find . -name '*Test.class' ! -name '*$*' | sed 's|^\./||; s|/|.|g; s|\.class$||')
echo "tests: $TESTS"
"$JAVA_HOME/bin/java" -cp "$WORK/test-classes:$WORK/classes:$DEPS/kotlin-stdlib-2.0.21.jar:$DEPS/bcprov-jdk18on-1.78.1.jar:$DEPS/junit-4.13.2.jar:$DEPS/hamcrest-core-1.3.jar:$DEPS/json-20240303.jar:$ANDROID_JAR" \
  org.junit.runner.JUnitCore $TESTS

# dex: app classes + stdlib + bcprov
(cd "$WORK/classes" && "$JAVA_HOME/bin/jar" cf "$WORK/classes.jar" .)
"$BT/d8" --lib "$ANDROID_JAR" --min-api 30 --output "$WORK/dex" \
  "$WORK/classes.jar" "$DEPS/kotlin-stdlib-2.0.21.jar" "$DEPS/bcprov-jdk18on-1.78.1.jar"

# package: base + dex + bc resources + native libs (stored, page-aligned)
cp "$WORK/base.apk" "$WORK/unsigned.apk"
cd "$WORK/dex" && zip -q "$WORK/unsigned.apk" classes*.dex
# bcprov resources (properties/services), excluding signatures/classes
mkdir -p "$WORK/bcres" && cd "$WORK/bcres" && unzip -qo "$DEPS/bcprov-jdk18on-1.78.1.jar" \
  'META-INF/services/*' 'org/bouncycastle/*.properties' 'org/bouncycastle/**/*.properties' 2>/dev/null || true
find . -name '*.SF' -o -name '*.DSA' -o -name '*.RSA' | xargs -r rm -f
zip -qr "$WORK/unsigned.apk" . 2>/dev/null || true
# kotlin module metadata
mkdir -p "$WORK/kres/META-INF" && cd "$WORK/kres" && unzip -qo "$DEPS/kotlin-stdlib-2.0.21.jar" 'META-INF/*.kotlin_module' && zip -qr "$WORK/unsigned.apk" .
# native libs
if [ -d "$HOME/workspace/museme/android/app/src/main/jniLibs" ]; then
  cd "$HOME/workspace/museme/android/app/src/main" && zip -q -0 -r "$WORK/unsigned.apk" jniLibs && \
    echo "native libs:" && unzip -l "$WORK/unsigned.apk" | grep '\.so' || true
  # rename jniLibs/<abi> -> lib/<abi>
  python3 - "$WORK/unsigned.apk" <<'PY'
import zipfile,sys,shutil,os
src=sys.argv[1]; tmp=src+".tmp"
zin=zipfile.ZipFile(src); zout=zipfile.ZipFile(tmp,'w')
for i in zin.infolist():
    name=i.filename
    if name.startswith('jniLibs/'): name='lib/'+name[len('jniLibs/'):]
    zout.writestr(zipfile.ZipInfo(name,i.date_time), zin.read(i.filename),
                  compress_type=zipfile.ZIP_STORED if name.endswith('.so') else i.compress_type)
zout.close(); zin.close(); shutil.move(tmp,src)
PY
fi

"$BT/zipalign" -f -p 4 "$WORK/unsigned.apk" "$WORK/aligned.apk"
"$BT/apksigner" sign --ks "$KEYSTORE" --ks-pass pass:android --key-pass pass:android \
  --ks-key-alias androiddebugkey --out "$OUT" "$WORK/aligned.apk"
"$BT/apksigner" verify --print-certs "$OUT"
"$BT/aapt2" dump badging "$OUT" | sed -n "1,3p"
ls -l "$OUT"; sha256sum "$OUT"
echo "WORKDIR=$WORK"
