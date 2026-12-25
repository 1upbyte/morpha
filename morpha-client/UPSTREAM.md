# Upstream Attribution

`morpha-client` is forked from [MorpheApp/morphe-manager](https://github.com/MorpheApp/morphe-manager).

- Upstream commit: `ad23db98208b8bd650a051ed70295890b5d660eb` (`v2.12.0`)
- License: GNU General Public License v3.0 (see [LICENSE](LICENSE) and [NOTICE](NOTICE))

## Key changes in Morpha

- Android `applicationId` changed to `app.morpha.manager` (display name `Morpha`) for clean side-by-side installation.
- Local on-device patching and embedded JVM packaging removed; all builds are submitted to `morpha-server`.
- Public URL-only APK & remote patch bundle submission (remembered per-app/version URLs plus optional JSON APK catalog URLs); stock APKs are never downloaded on the phone.
- Persisted remote build job tracking, disconnect/reconnect recovery, live stage/log tailing, SHA-256 download verification, and signing-certificate compatibility checks.
- Opt-out automatic background update builds via `WorkManager` with silent `PackageInstaller` session / Shizuku updates and notification fallback.
