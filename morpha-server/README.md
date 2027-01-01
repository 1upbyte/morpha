# morpha-server

Go HTTP service for remote Morphe patching. Downloads inputs, patches inside
NSjail, signs APKs outside the sandbox, and serves results. State lives in
SQLite and a local volume.

## Run

Requires Docker Compose on Linux with unprivileged user namespaces (single
unprivileged container, no Docker socket; Docker Desktop on Apple Silicon also
works).

1. Copy `config.example.json` to `config.json`.
2. Put your signing keystore (`PKCS12`, `JKS`, or `BKS`) in `secrets/` and set
   `keystore`, `keystore_type`, and `keystore_alias`. UID/GID `10001` needs read
   access to config/secrets and write access to the data volume.
3. Export `MORPHA_KEYSTORE_PASSWORD` and `MORPHA_KEY_PASSWORD` (in your shell or
   `.env`; either may be empty if the keystore uses an empty password).
4. Pull the prebuilt image (or `docker compose build` to build locally), create
   a bearer token (printed once; only its SHA-256 is stored), and start:

   ```sh
   docker compose pull
   docker compose run --rm --no-deps server -config /config/config.json token add phone
   docker compose up -d
   ```

   To update to the latest Morphe Desktop / server build later, run
   `docker compose pull && docker compose up -d` (or point Watchtower at the
   container). Optional `MORPHA_GPLAY_EMAIL`, `MORPHA_GPLAY_AAS_TOKEN`, and
   `MORPHA_GPLAY_AUTH_TOKEN` environment variables are passed through when set.

5. Terminate TLS with a reverse proxy in front of `127.0.0.1:8080`, forwarding
   `Authorization` (e.g. Caddy):

   ```caddy
   builds.example.com {
       reverse_proxy 127.0.0.1:8080
   }
   ```

Run `docker compose run --rm --no-deps server -config /config/config.json check`
to verify the keystore and NSjail/JVM startup without starting HTTP.

## Configuration

Pass `-config FILE` or `MORPHA_CONFIG`. Any JSON key can be overridden via
`MORPHA_<UPPERCASE_KEY>` (`MORPHA_TOKENS` is a JSON object that replaces
`tokens`). Restart the server to apply changes.

| Key | Default | Notes |
| --- | --- | --- |
| `listen` | `:8080` | Plain HTTP bind address |
| `data_dir` | `/data` | SQLite DB, cache, logs, and outputs |
| `proxy_url` | empty | Outbound HTTP(S) or SOCKS5 proxy |
| `apkpure_url` | `https://api.pureapk.com/m/v3/cms/app_version` | APKPure version lookup endpoint used as fallback (or default when Google Play is unconfigured) |
| `gplay_email` | empty | Optional Google Play account email (paired with `gplay_aas_token`) |
| `gplay_aas_token` | empty | Optional reusable Google Play AAS token (`aas_et/...`; set via `MORPHA_GPLAY_AAS_TOKEN`) |
| `gplay_auth_token` | empty | Optional direct Google Play auth token (`ya29....`; skips AAS exchange) |
| `gplay_locale` | `en_US` | Locale sent to Google Play FDFE |
| `gplay_sdk_version` | `37` | Android SDK version advertised to Google Play |
| `trusted_signatures` | `{}` | Optional map of `package_name -> [sha256...]` trusted upstream APK signer certs |
| `max_parallel_builds` | `2` | Concurrent jobs (including downloads) |
| `build_memory_mb` | `4096` | Per-process address-space limit in worker (JVM heap is half) |
| `build_cpus` | `2` | Worker CPU affinity count |
| `build_timeout_seconds` | `1800` | Total timeout for patching and signing |
| `keep_versions` | `2` | Retained builds per config and cached versions per input source |
| `expiry_days` | `30` | Idle expiry for outputs, logs, and cached inputs |
| `cleanup_interval_seconds` | `3600` | Retention sweep interval |
| `max_log_bytes` | `2097152` | Log cap per attempt |
| `tokens` | `{}` | Static bearer tokens (`name -> secret`, min 32 chars) |
| `keystore` | required | Signing keystore path (outside worker FS) |
| `keystore_type` | `PKCS12` | `PKCS12`, `JKS`, or `BKS` |
| `keystore_alias` | `Morphe` | Private-key entry alias |
| `keystore_password` | empty | Store password |
| `key_password` | empty | Key entry password |

- Path overrides (`nsjail`, `sandbox_root`, `sandbox_policy`, `sandbox_config`,
  `java`, `patcher_jar`, `signer_classpath`) default to the Docker image layout.
- `build_memory_mb` is per-process RLIMIT_AS, not a cgroup limit; `build_cpus`
  is affinity, not CPU quota. Tune Compose container limits with
  `max_parallel_builds`.
- Remote downloads have no size or time cap; shutdown cancels them and deletes
  partial files.

### Tokens

```sh
docker compose exec server -config /config/config.json token add another-phone
docker compose exec -T server -config /config/config.json token add phone --stdin < token.txt
docker compose exec server -config /config/config.json token list
docker compose exec server -config /config/config.json token revoke another-phone
```

- CLI token changes apply immediately without restart (active transfers finish
  under their initial auth).
- Config-defined `tokens` override CLI tokens with the same name and cannot be
  modified via CLI; removing one from config deletes it on restart.
- All valid tokens share jobs, caches, logs, and APKs.

## API

All routes require `Authorization: Bearer <TOKEN>` (no query tokens). JSON
bodies are capped at 1 MiB. Errors return `{"error": "..."}` (`401` auth, `404`
missing, `409` still building or failed, `410` expired).

| Method | Path | Behavior |
| --- | --- | --- |
| `GET` | `/healthz` | Readiness check |
| `POST` | `/v1/builds` | Queue or reuse a build |
| `GET` | `/v1/builds` | Build history (`limit=1..100`, `before=ID`) |
| `GET` | `/v1/builds/{id}` | Job status, stage, attempts, error, and result |
| `GET`/`HEAD` | `/v1/builds/{id}/logs` | Build log (supports `Range`) |
| `GET`/`HEAD` | `/v1/builds/{id}/apk` | Signed APK (supports `Range` and `ETag`) |

Example `POST /v1/builds`:

```json
{
  "package_name": "com.example.app",
  "version": "1.0",
  "version_code": 100,
  "expected_signatures": ["<optional-upstream-cert-sha256>"],
  "patch_bundles": [
    {
      "source": "example/patches",
      "version": "2.0",
      "url": "https://downloads.example.org/patches-2.0.mpp",
      "patches": [
        {"name": "Example patch", "options": {"exampleOption": true}}
      ]
    }
  ],
  "architectures": ["arm64-v8a"]
}
```

- **Inputs:** When `apk` is omitted, the server tries **Google Play** first
  (if `gplay_email` + `gplay_aas_token` or `gplay_auth_token` is configured)
  and automatically falls back to **APKPure** if Google Play is unconfigured or
  does not serve the requested version. Downloaded APKs/XAPKs are verified for
  requested `architectures` and checked cryptographically via `apksigner`
  against `trusted_signatures`, `expected_signatures` from the patch bundle, or
  SQLite TOFU pinning. An explicit `apk.url` (direct file URL) is still
  supported as an override. To obtain a one-time reusable `gplay_aas_token`
  from a browser `oauth_token` cookie (`oauth2_4/...`), run:

  ```sh
  docker compose run --rm --no-deps -T server -config /config/config.json gplay-auth you@example.com --stdin <<< "$OAUTH_TOKEN"
  ```

  Optional `sha256` on `apk` or bundle entries pins content; without it,
  versioned URLs are cached as immutable. Computed digests are always returned
  in the result.
- **Patches:** Case-sensitive, unique names across bundles; unselected defaults
  are disabled. Missing/incompatible patches, invalid options, or APK
  package/version mismatches fail the build. Results list all applied patches,
  including dependencies. `architectures` is optional.
- **Deduplication:** New builds return `202` (`reused: false`, `Location`).
  Matching queued/running/succeeded builds return `200` (`reused: true`), keyed
  by canonical request, patcher digest, and signing certificate. Failed or
  expired builds can be resubmitted.
- **Lifecycle:** Client disconnects do not cancel builds. Statuses: `queued`,
  `running`, `succeeded`, `failed`, `expired`. Stages: `downloading_apk`,
  `downloading_patches`, `patching`, `signing`. Timestamps are Unix seconds.
  History pagination returns `{"jobs": [...], "next_cursor": "..."}`.

## Persistence and retention

- SQLite runs in WAL mode (one server process per volume; concurrent token CLI
  commands are safe). Restarting requeues interrupted jobs under the same ID and
  removes abandoned scratch files.
- Successful output history is keyed per `(package, patch sources, selections,
  options, architectures)` and keeps the latest `keep_versions` builds. Cached
  APKs and bundles are shared across configs (`keep_versions` per source).
- Outputs, failed-build logs, and cached inputs expire after `expiry_days`
  without a `GET` download (status polls, `HEAD`, `304`, and failed ranges do
  not reset the timer). Expired jobs return `410` and retain a tombstone for one
  additional window. Sweeps defer while builds or transfers are active.
- Back up the signing keystore separately (keep it stable for Android update
  compatibility). Stop the server or use SQLite online backup when backing up
  `data_dir`.

## Isolation and networking

- **Sandbox:** NSjail workers run with a read-only root, isolated workspace,
  private namespaces, no `/proc`, no network, clean env, dropped capabilities,
  `no_new_privs`, and seccomp. Signing and signature verification run outside
  the worker on a copied regular file (symlinks/hardlinks/devices rejected). No
  unsandboxed fallback.
- **Container policy:** `deploy/docker-seccomp.json` is Docker's default seccomp
  profile with namespace/mount syscalls allowed for NSjail (no added host
  capabilities; Compose disables AppArmor for nested mounts).
- **Egress:** Public HTTP(S) destinations only; private/special-purpose IPs are
  rejected (including on redirects). DNS is pinned to public IPs before dialing,
  including over proxies (HTTP proxies must allow `CONNECT` even for plain HTTP;
  TLS verifies the original hostname).

## Development and tests

```sh
cd morpha-server
nix develop path:./nix
go test -race ./...
go vet ./...
go build .
bash test/run-integration.sh
```

- `nix/` pins Go dev tools; `Dockerfile` pins Morphe Desktop
  (`MORPHE_VERSION`/`MORPHE_SHA256`) and NSjail 3.6.
- `test/run-integration.sh` generates a tiny fixture APK and patch bundle to
  test NSjail/Morphe patching, signing, isolation, and cancellation, cleaning up
  temporary images and builders on exit.
- See [THIRD_PARTY.md](THIRD_PARTY.md) for upstream licenses.
