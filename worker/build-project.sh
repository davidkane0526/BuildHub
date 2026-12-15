#!/usr/bin/env bash
set -euo pipefail
umask 077
work=$1 project=$2 target=$3 source=$4 sha=$5 repo=$6 dep=$7 pin_file=$8
cd -- "$work"
export CI=1 GIT_TERMINAL_PROMPT=0 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GRADLE_USER_HOME="$work/gradle-cache" npm_config_cache="$work/npm-cache"
export TMPDIR="$work/tmp" ANDROID_USER_HOME="$work/android-user"
mkdir -p "$GRADLE_USER_HOME" "$TMPDIR" "$work/out"

clone_at() {
    local url=$1 dest=$2 commit=$3
    [[ $commit =~ ^[0-9a-f]{40}$ ]]
    git init -q "$dest"
    git -C "$dest" -c credential.helper= fetch -q --depth 1 "$url" "$commit"
    git -C "$dest" checkout -q --detach FETCH_HEAD
    test "$(git -C "$dest" rev-parse HEAD)" = "$commit"
    printf 'source %s %s\n' "$dest" "$commit"
}

if [[ $source == dirty ]]; then
    mkdir "$work/$project"
    tar -xzf "$work/source.tar.gz" --no-same-owner -C "$work/$project"
    printf 'dirty snapshot based on %s\n' "$sha"
else
    clone_at "$repo" "$work/$project" "$sha"
fi

if ! node -e 'process.exit(Number(process.versions.node.split(".")[0])===22 ? 0 : 1)'; then
    node_package=node-v22.22.0-linux-x64.tar.xz
    node_base=https://nodejs.org/dist/v22.22.0
    curl -fsSL --retry 2 "$node_base/SHASUMS256.txt" -o node-shasums
    curl -fsSL --retry 2 "$node_base/$node_package" -o "$node_package"
    awk -v file="$node_package" '$2==file { print }' node-shasums | sha256sum -c -
    mkdir node
    tar -xJf "$node_package" --strip-components=1 -C node
    rm -- "$node_package"
    export PATH="$work/node/bin:$PATH"
fi
node --version

host=$work/$project
if [[ $project == dkts ]]; then
    pin=$(node -p 'JSON.parse(require("node:fs").readFileSync(process.argv[1],"utf8")).commit' "$host/$pin_file")
    clone_at "$dep" "$work/dkds" "$pin"
    printf '%s\n' "$pin" > "$work/out/dependency.sha"
    if [[ $target == dkplugin ]]; then
        cd -- "$host"
        npm install --ignore-scripts --no-audit --no-fund
        node tools/build-dkds-native-plugin.cjs
        mapfile -t packages < <(find dist -maxdepth 1 -type f -name '*.dkplugin')
        test "${#packages[@]}" -eq 1
        node tools/verify-native-dkds-install.cjs "$work/dkds" "${packages[0]}"
        cp -- "${packages[0]}" "$work/out/dkts.dkplugin"
        exit 0
    fi
    node "$host/tools/stage-dkds-host.cjs" "$work/dkds" "$work/stage"
    host=$work/stage
fi
if [[ $target == linux ]]; then
    cd -- "$host"
    npm run runtime:build
    npm run plugin:index
    exit 0
fi
test "$target" = android

if java_version=$(javac -version 2>&1) && [[ $java_version == 'javac 17.'* ]]; then
    export JAVA_HOME="$(dirname "$(dirname "$(readlink -f "$(command -v javac)")")")"
else
    curl -fsSL --retry 2 'https://github.com/adoptium/temurin17-binaries/releases/download/jdk-17.0.21.1%2B2/OpenJDK17U-jdk_x64_linux_hotspot_17.0.21.1_2.tar.gz' -o jdk.tar.gz
    printf '%s  %s\n' 0b0ac5eab6db6abaec68c9913bcddb31321e5da411c45073d520d9c125e6f7b4 jdk.tar.gz | sha256sum -c -
    mkdir "$work/jdk17"
    tar -xzf jdk.tar.gz --strip-components=1 -C "$work/jdk17"
    rm -- jdk.tar.gz
    export JAVA_HOME="$work/jdk17"
fi
export PATH="$JAVA_HOME/bin:$PATH"
export ANDROID_HOME="$work/sdk" ANDROID_SDK_ROOT="$work/sdk"
mkdir -p "$ANDROID_HOME/cmdline-tools"
curl -fsSL --retry 2 'https://dl.google.com/android/repository/commandlinetools-linux-17093898_latest.zip' -o cmdline-tools.zip
printf '%s  %s\n' 004febf4fc1c08a429c3a8bb9811ce5b48c69652 cmdline-tools.zip | sha1sum -c -
unzip -q cmdline-tools.zip -d "$work/cmdline-extract"
mv "$work/cmdline-extract/cmdline-tools" "$ANDROID_HOME/cmdline-tools/latest"
rm -- cmdline-tools.zip
sdkmanager="$ANDROID_HOME/cmdline-tools/latest/bin/sdkmanager"
set +o pipefail
yes | "$sdkmanager" --licenses > sdk-licenses.log 2>&1
set -o pipefail
"$sdkmanager" 'platforms;android-36' 'build-tools;36.0.0' > sdk-install.log 2>&1

cd -- "$host/mobile"
npm install --no-audit --no-fund
node - <<'NODE'
const fs = require('node:fs');
const file = 'node_modules/@react-native/gradle-plugin/settings.gradle.kts';
let source = fs.readFileSync(file, 'utf8');
const block = /plugins\s*\{\s*id\(["']org\.gradle\.toolchains\.foojay-resolver-convention["']\)\.version\(["'][^"']+["']\)\s*\}\s*/m;
const line = /^\s*id\(["']org\.gradle\.toolchains\.foojay-resolver-convention["']\)\.version\(["'][^"']+["']\)\s*$/m;
if (block.test(source)) source = source.replace(block, '');
else if (line.test(source)) source = source.replace(line, '');
if (source.includes('foojay-resolver-convention')) throw new Error('Unknown Foojay resolver declaration');
fs.writeFileSync(file, source);
NODE
npm run sync:web
npx --no-install expo prebuild --platform android --clean
rm -rf -- "$npm_config_cache/_cacache"
cd android
chmod +x gradlew
expected=studio.dk.test
abis=arm64-v8a,x86_64
if [[ $project == dkds ]]; then
    expected=com.dk.datastudio
    abis=arm64-v8a
fi
./gradlew assembleRelease "-PreactNativeArchitectures=$abis" --no-daemon --max-workers=2 \
    '-Dorg.gradle.jvmargs=-Xmx3g -XX:MaxMetaspaceSize=768m -Dfile.encoding=UTF-8' --stacktrace --console=plain
apk=app/build/outputs/apk/release/app-release.apk
test -s "$apk"
"$ANDROID_HOME/build-tools/36.0.0/aapt" dump badging "$apk" > "$work/apk-badging.txt"
grep -m1 "^package: name='$expected'" "$work/apk-badging.txt"
unzip -Z1 "$apk" > "$work/apk-entries.txt"
grep -q '^lib/arm64-v8a/' "$work/apk-entries.txt"
if [[ $abis == *,* ]]; then grep -q '^lib/x86_64/' "$work/apk-entries.txt"; fi
grep -Fxq 'assets/index.android.bundle' "$work/apk-entries.txt"
"$ANDROID_HOME/build-tools/36.0.0/apksigner" verify --print-certs "$apk" > "$work/apk-signer.txt"
grep 'CN=Android Debug' "$work/apk-signer.txt"
cp -- "$apk" "$work/out/$project-android.apk"
