# Upstream components

The server's Go dependency versions and integrity checks are recorded in
`go.mod` and `go.sum`; their source packages include their license files.

The Docker image also includes these separate upstream components:

- [Morphe Desktop](https://github.com/MorpheApp/morphe-desktop), version 2.8.0,
  GPL-3.0 with upstream notices/additional terms. Its release JAR retains its
  bundled notices. Corresponding source is available at the linked version tag.
- [NSjail](https://github.com/google/nsjail), revision
  `f78475530b46d0186111a9096b30725f816b55fe` (3.6), Apache-2.0, including Kafel.
- [Eclipse Temurin](https://adoptium.net/), Java 21 runtime, with the licenses
  included in its base image/runtime directory.
- Android `apksigner`/`apksig` and Bouncy Castle from Ubuntu packages, with their
  upstream licenses. They are used for standard APK signing and verification.

`deploy/docker-seccomp.json` is derived from
[moby/profiles seccomp/default.json](https://github.com/moby/profiles/blob/9ee3204f0d0cfa19ca2c6a7b0fcf5a2b353954ae/seccomp/default.json),
Apache-2.0, copyright the Moby/Docker contributors. The appended rule enables
`clone`, `unshare`, `mount`, `umount2`, `pivot_root`, `setns` and `sethostname` for
NSjail setup. Existing restrictions otherwise remain intact.

The source profile revision is `9ee3204f0d0cfa19ca2c6a7b0fcf5a2b353954ae`.
Its license is reproduced in `deploy/LICENSE.moby-profiles`.

Image redistributors must preserve applicable notices and satisfy upstream
source-distribution obligations. These upstream licenses do not assign a license
to this repository's newly written code.
