#!/usr/bin/env bash
set -euo pipefail

# Run inside the Nix shell from the client root. All build and emulator writes stay in mktemp.
: "${ANDROID_HOME:?Run this inside scripts/test-remote-client.nix}"
test_root=$(mktemp -d /tmp/morpha-device-tests.XXXXXX)
echo "Test artifacts: $test_root"
mkdir -p "$test_root/client"
tar --exclude=build --exclude=.gradle --exclude=.kotlin --exclude=.git -cf - . | tar -xf - -C "$test_root/client"
cd "$test_root/client"
export GRADLE_USER_HOME="${GRADLE_USER_HOME:-$test_root/gradle-home}"
export ANDROID_USER_HOME="$test_root/android-home"
export ANDROID_EMULATOR_HOME="$ANDROID_USER_HOME"
export ANDROID_AVD_HOME="$test_root/avd"
export TMPDIR="$test_root/tmp"
export ADB_SERVER_PORT
ADB_SERVER_PORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')
export ANDROID_ADB_SERVER_PORT="$ADB_SERVER_PORT"
emulator_port=$(python3 - <<'PY'
import socket
for port in range(5554, 5682, 2):
    sockets = [socket.socket(), socket.socket()]
    try:
        for offset, sock in enumerate(sockets): sock.bind(("127.0.0.1", port + offset))
        print(port)
        break
    except OSError:
        continue
    finally:
        for sock in sockets: sock.close()
else:
    raise SystemExit("No free emulator port pair")
PY
)
export ANDROID_SERIAL="emulator-$emulator_port"
adb() { command adb -P "$ADB_SERVER_PORT" "$@"; }
mkdir -p "$ANDROID_USER_HOME" "$ANDROID_AVD_HOME" "$TMPDIR"
maven_args=()
if [[ -n ${MORPHA_TEST_MAVEN_REPO:-} ]]; then
    maven_args+=("-Dmaven.repo.local=$MORPHA_TEST_MAVEN_REPO")
fi
cleanup() {
    adb -s "$ANDROID_SERIAL" emu kill >/dev/null 2>&1 || true
    if [[ -n ${emulator_pid:-} ]]; then kill "$emulator_pid" 2>/dev/null || true; fi
    adb kill-server >/dev/null 2>&1 || true
    if [[ -n ${server_pid:-} ]]; then kill "$server_pid" 2>/dev/null || true; fi
}
trap cleanup EXIT
./gradlew "${maven_args[@]}" --no-daemon :app:testDebugUnitTest :app:assembleDebug :app:assembleDebugAndroidTest > "$test_root/build.log" 2>&1
printf 'no\n' | avdmanager create avd -n morpha-integration -k 'system-images;android-35;google_apis;x86_64' --force > "$test_root/avd.log" 2>&1
emulator -avd morpha-integration -port "$emulator_port" -no-window -no-audio -no-boot-anim -no-snapshot -gpu swiftshader_indirect -accel on -memory 3072 -cores 2 > "$test_root/emulator.log" 2>&1 &
emulator_pid=$!
adb start-server >/dev/null
for attempt in $(seq 1 120); do
    if [[ $(adb shell getprop sys.boot_completed 2>/dev/null | tr -d '\r') == 1 ]]; then break; fi
    sleep 2
done
[[ $(adb shell getprop sys.boot_completed | tr -d '\r') == 1 ]]
apk_path() {
    python3 -c 'import json,sys; from pathlib import Path; p=Path(sys.argv[1]); print(p/json.loads((p/"output-metadata.json").read_text())["elements"][0]["outputFile"])' "$1"
}
adb install -r "$(apk_path app/build/outputs/apk/debug)" > "$test_root/install.log"
adb install -r "$(apk_path app/build/outputs/apk/androidTest/debug)" >> "$test_root/install.log"
adb shell pm grant app.morpha.manager.debug android.permission.POST_NOTIFICATIONS
adb shell appops set app.morpha.manager.debug REQUEST_INSTALL_PACKAGES allow
runner=app.morpha.manager.debug.test/app.morphe.manager.remote.RemoteIntegrationRunner
instrument() {
    local test_class=$1 log=$2
    shift 2
    adb shell am instrument -w -r -e class "$test_class" "$@" "$runner" > "$log" 2>&1
    if ! rg -q '^OK \([0-9]+ tests?\)' "$log"; then cat "$log"; return 1; fi
}
instrument app.morphe.manager.remote.RemoteDeliveryMigrationTest,app.morphe.manager.remote.RemoteDeliveryDeviceTest "$test_root/device-tests.log"

updated=integration-test-app/build/outputs/apk/updated/debug/integration-test-app-updated-debug.apk
certificate=$("$ANDROID_HOME/build-tools/36.0.0/apksigner" verify --print-certs "$updated" | sed -n 's/^Signer #1 certificate SHA-256 digest: //p')
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')
python3 scripts/remote-recovery-server.py --apk "$updated" --certificate "$certificate" --port "$port" --state-dir "$test_root" > "$test_root/recovery-server.log" 2>&1 &
server_pid=$!
sleep 1
instrument 'app.morphe.manager.remote.RemoteRecoveryDeviceTest#seedQueuedJobBeforeProcessDeath' "$test_root/recovery-seed.log" -e serverUrl "http://10.0.2.2:$port"
old_pid=$(adb shell pidof app.morpha.manager.debug | tr -d '\r' || true)
adb shell am force-stop app.morpha.manager.debug
if [[ -n $(adb shell pidof app.morpha.manager.debug | tr -d '\r') ]]; then
    echo "App process survived force-stop ($old_pid)"; exit 1
fi
touch "$test_root/ready"
adb shell am start -W -n app.morpha.manager.debug/app.morphe.manager.MainActivity > "$test_root/restart.log"
for attempt in $(seq 1 90); do
    [[ -f $test_root/downloaded ]] && break
    sleep 1
done
[[ -f $test_root/downloaded ]]
sleep 3
instrument 'app.morphe.manager.remote.RemoteRecoveryDeviceTest#verifyDeliveryAfterProcessDeath' "$test_root/recovery-verify.log"
adb logcat -d > "$test_root/logcat.txt"
echo "Device delivery, migration, batch, real package update, and process recovery tests passed."
