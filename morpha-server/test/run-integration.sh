#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

# Use the pinned dev shell: nix develop path:./nix -c bash test/run-integration.sh
scratch=$(mktemp -d "${TMPDIR:-/tmp}/morpha-test.XXXXXX")
builder="morpha-test-$$"
image="morpha-server:test-$$"
production="morpha-server:production-test-$$"
container="morpha-test-run-$$"
cleanup() {
  docker rm -f "$container" >/dev/null 2>&1 || true
  docker image rm "$image" >/dev/null 2>&1 || true
  docker image rm "$production" >/dev/null 2>&1 || true
  docker buildx rm --force "$builder" >/dev/null 2>&1 || true
  for name in integration.test build.log production.log missing-key.log; do
    if [[ -f "$scratch/$name" ]]; then rm -- "$scratch/$name"; fi
  done
  rmdir "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

case "$(docker info --format '{{.OSType}}/{{.Architecture}}')" in
  linux/aarch64|linux/arm64) architecture=arm64 ;;
  linux/x86_64|linux/amd64) architecture=amd64 ;;
  *) echo 'Integration tests require a Linux Docker daemon (arm64 or amd64).' >&2; exit 1 ;;
esac

echo 'Compiling Linux integration tests...'
CGO_ENABLED=0 GOOS=linux GOARCH="$architecture" go test -c -tags integration -o "$scratch/integration.test"
docker buildx create --name "$builder" --driver docker-container >/dev/null
echo 'Building runtime and test-only APK/patch/key fixtures...'
if ! docker buildx build --builder "$builder" --target integration \
  --build-context "testbin=$scratch" --load --tag "$image" --progress plain . > "$scratch/build.log" 2>&1; then
  tail -80 "$scratch/build.log" >&2
  exit 1
fi
echo 'Building the default production target without test build contexts...'
if ! docker buildx build --builder "$builder" --target production --load --tag "$production" \
  --progress plain . > "$scratch/production.log" 2>&1; then
  tail -80 "$scratch/production.log" >&2
  exit 1
fi

settings=(--rm --name "$container" --read-only
  --tmpfs /tmp:size=64m,mode=1777 --tmpfs /data:uid=10001,gid=10001,mode=700
  --cap-drop ALL --security-opt no-new-privileges:true
  --security-opt "seccomp=$PWD/deploy/docker-seccomp.json"
  --security-opt apparmor=unconfined)
echo 'Checking production has no fixtures and refuses to start without a signing key...'
docker run "${settings[@]}" --entrypoint /bin/sh "$production" -c \
  'test ! -e /fixtures && test ! -e /secrets/signing.p12 && test ! -e /usr/local/bin/integration.test'
if docker run "${settings[@]}" "$production" check > "$scratch/missing-key.log" 2>&1; then
  echo 'Production unexpectedly accepted a missing signing key.' >&2
  exit 1
fi
if [[ "$(< "$scratch/missing-key.log")" != *'keystore is required'* ]]; then
  cat "$scratch/missing-key.log" >&2
  exit 1
fi
echo 'Checking the actual server startup path...'
docker run "${settings[@]}" --entrypoint /usr/local/bin/morpha-server \
  -e MORPHA_KEYSTORE=/secrets/signing.p12 \
  -e MORPHA_KEYSTORE_PASSWORD=fixture-password -e MORPHA_KEY_PASSWORD=fixture-password \
  "$image" check
echo 'Running real sandbox/patch/sign/download and resource tests...'
docker run "${settings[@]}" "$image" -test.v -test.run TestReal -test.timeout 5m
echo 'Integration tests passed; removing test image, builder, scratch files and fixture keys.'
