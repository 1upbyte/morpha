# Morpha

Morphe Manager fork and its remote build backend.

- [morpha-client: Android client (Morphe Manager fork for remote builds)](morpha-client/UPSTREAM.md)
- [morpha-server: backend, deployment and API](morpha-server/README.md)

## Self-hosted auto-updates (GitHub Actions)

Forking this repository enables automated upstream Morphe engine tracking and publishing with no workflow edits required:

- **[Server: Auto-Update Morphe & Publish Image](.github/workflows/server-update-and-publish.yml):** Checks `MorpheApp/morphe-desktop` daily, updates `MORPHE_VERSION`/`MORPHE_SHA256` in `morpha-server/Dockerfile`, runs `go test -race` and NSjail container integration tests, commits passing updates, and pushes `ghcr.io/<owner>/morpha-server:latest`. Optionally set repository variable `SERVER_PLATFORMS` (e.g. `linux/amd64,linux/arm64`; defaults to `linux/amd64`).
- **[Client: Auto-Update Patcher & Release APK](.github/workflows/client-update-and-release.yml):** Checks upstream `morphe-patcher`/`arsclib` daily, tests & builds a release APK pointing its built-in updater at your repository (`MORPHA_REPO=${{ github.repository }}`), updates `morpha-client/app-release.json`, and publishes a signed GitHub Release. If a major patcher bump breaks compilation, it opens a PR instead of publishing.

Required repository secrets for client APK releases:
- `KEYSTORE_B64` — base64-encoded JKS/PKCS12 Android release keystore
- `KEYSTORE_PASSWORD` — keystore password
- `KEYSTORE_ENTRY_ALIAS` — key alias
- `KEYSTORE_ENTRY_PASSWORD` — key entry password
