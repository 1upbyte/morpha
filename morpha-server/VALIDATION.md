# Validation

Completed on 2026-12-22. No production keys or third-party application APKs used.

- Go tests with the race detector, `go vet`, module checksum verification and
  formatting checks passed using the pinned Nix shell on macOS arm64.
- The production Docker target built successfully without test build contexts.
  It contains no fixture keys, fixture apps or integration-test binary, and
  refuses startup without a supplied signing key.
- The actual server startup check passed in Docker on Linux arm64.
- Real Morphe 2.8.0 / Java 21 / NSjail 3.6 builds passed with a tiny generated
  APK and benign test patch. Boolean and escaped-string options survived the
  API-to-patcher path. PKCS12 and BKS signing, APK signature verification and
  the embedded signing-certificate identity were checked.
- Shared-token result downloads/reuse, incorrect entry passwords, unknown patch
  options, namespace/file/environment/network isolation, CPU/address-space
  limits, execution cancellation and child termination passed integration tests.
- Unit tests additionally cover authentication on all routes, token replacement
  and removal, concurrent deduplication, parallelism, persistent restart recovery,
  cache reuse/expiry, independent histories, range downloads, partial-build
  rejection, untrusted file links, DNS pinning, proxy CONNECT, TLS rejection and
  private-destination/redirect rejection.
- A real public HTTPS download succeeded through the production downloader code.
- The server also cross-compiled for Linux amd64; amd64 runtime behavior and
  installation on a physical Android device were not tested.

Temporary Docker builders, images, generated keys, binaries and local Go caches
were removed. Existing Docker projects and volumes were preserved. Nix's shared
dependency store was left intact.

Reproduce with `nix develop path:./nix`, `go test -race ./...`, `go vet ./...`,
and `bash test/run-integration.sh`. Resource-limit semantics and deployment host
requirements are documented in `README.md`.
