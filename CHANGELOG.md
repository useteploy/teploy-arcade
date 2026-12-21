# Changelog

All notable changes to teploy-arcade are recorded here. Earlier releases are
described in their GitHub release notes.

## [Unreleased]

## [0.34.1] - 2026-12-21

### Fixed

- **No more "docker wait failed" log spam, and exits are watched without
  gaps.** The exit watcher bounds each `docker wait` so a hung daemon call
  cannot hold a wait slot forever, but it treated that window lapsing on a
  running server as a failure: it logged "docker wait failed but the container
  is running" about once a minute per server (around 5,000 lines a day on a
  five-server panel) and re-armed only after a backoff that grew to 32 seconds,
  during which an exit went unwatched. A lapse on a running container is now a
  quiet, immediate re-arm, and the window is five minutes. Real wait errors are
  still logged and retried with backoff, and a container that is gone is still
  reported.

## [0.34.0] - 2026-12-20

### Security

- **Releases are dual-signed.** Each release now carries `manifest.json` (the
  size and SHA-256 of every archive and of `checksums.txt`), an Ed25519
  signature made by the release workflow and an ML-DSA-65 (post-quantum)
  co-signature made offline by the maintainer: the same scheme as the teploy
  CLI, sharing its offline key. `teploy-arcade-verify` checks a download
  before you unpack it; see "Verifying a release" in the README. Releases up
  to v0.33.0 are unsigned.
- **Nothing is published before the co-signature.** A tag now produces a
  draft release; the GitHub release and the GHCR image are published only
  after the offline co-signature verifies. The image is built from the
  verified linux/amd64 binary instead of a separate build from source, then
  scanned and pushed.
- **Promotion cannot roll `latest` back by accident.** `promote` refuses a
  tag older than the newest published release unless dispatched with
  `allow_downgrade=true`. The image is built, scanned and pushed by a
  separate `distribute` job without write access to the repository, which
  verifies the published release again first. The README pins the
  verifier's version instead of `@latest`.
