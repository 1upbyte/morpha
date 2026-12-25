# Remote client regression tests

Run on Linux with KVM, from the client root:

```sh
nix-shell scripts/test-remote-client.nix --run 'bash scripts/test-remote-client.sh'
```

The script copies the project into `mktemp -d` and keeps Gradle output, emulator data,
logs, and test reports there. It starts its own Android 15 x86_64 emulator and stops it
on exit. GitHub Packages credentials must already be configured for the patcher dependency;
an existing local Maven repository can instead be supplied through `MORPHA_TEST_MAVEN_REPO`.

The device tests use the production dependency graph, Room database, WorkManager,
Android Keystore, notification service, and PackageInstaller. There are no DAO or worker
doubles. Controlled HTTP servers return a signed fixture APK built by Gradle, rather than
pretending that arbitrary bytes are an APK. They cover:

- Delivery and notification of a cached successful build.
- A failed download remaining pending through history sync and succeeding after actual
  WorkManager backoff.
- Loading a real dex patch bundle, resolving a batch from a saved public URL, submitting
  its selected patch, and producing a verified output APK without downloading stock inputs.
- Updating an installed fixture from version 1 to version 2 through the production worker
  and PackageInstaller. Only the initial fixture installation adopts shell permissions;
  the update uses the manager's normal permissions.
- Migration from database schema 21 to 22 using Room's schema validation.
- Persisting a queued job, force-stopping the app, restarting the production application,
  and verifying that delivery and notification finish in a new process. The HTTP server
  runs on the host and survives the app process.

The JVM suite also drives the real Compose URL dialog under Robolectric to check version
changes, stale asynchronous lookup results, and manual edits during a lookup. These tests
exercise the client against controlled API responses; they do not validate server-side
patch execution or Shizuku.
