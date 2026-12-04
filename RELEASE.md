# Releasing the Dispatch server

A release is the npm tree that `vbcdx install service dispatch-server` verifies (the
installer's `src/service/artifact.js`), the same contract as vbcdx-core's `@vbcdx/sidecar`:

```text
@vbcdx/dispatch                         meta package: checksums.json(.minisig), no scripts, no bin
@vbcdx/dispatch-linux-x64-gnu           bin/dispatch    (one static Go binary per CPU;
@vbcdx/dispatch-linux-x64-musl          bin/dispatch     the gnu and musl packages of a CPU
@vbcdx/dispatch-linux-arm64-gnu         bin/dispatch     carry the same bytes)
@vbcdx/dispatch-linux-arm64-musl        bin/dispatch
```

`checksums.json` is `{"schema":1,"package":"@vbcdx/dispatch","version","files"}` and its
minisign signature carries the trusted comment `vbcdx-release @vbcdx/dispatch <version>`.
The binary is never run from `node_modules`: it reaches a host only through the verified
install.

## What CI does (`.forgejo/workflows/ci.yml`, jobs `release` and `release-tag`)

On a pull request, a push to `main` and a manual dispatch, job `release` runs these steps; a `v*`
tag runs the same anchored step list in job `release-tag`, on a `high-mem` runner:

1. The release scripts' own tests: `ci/test-release-tag.sh` (real signed tags) and
   `ci/test-release-ci.sh` (fakes; which steps get which secret).
2. Builds `dist/linux-{amd64,arm64}/dispatch` with `CGO_ENABLED=0` and the version stamped
   (`dispatch --version`), and `bin/releasepack`.
3. `releasepack pack VERSION dist npm`: it refuses a binary that isn't a static ELF for its CPU,
   or that differs from `dist/SHA256SUMS`.
4. The contract test: the installer's own verifier (vendored in `ci/installer-verifier/`, every
   file pinned) accepts the tree, signed with a throwaway key, on all four platforms. It also
   refuses the tree under another key or with one binary byte changed.

A run that isn't a tag packs `0.0.0-ci.<run>`, and nothing signs or publishes it.

No job a tag run reaches restores a cache a pull request's run could have written. The release
job builds cold on every run. The go, benchmark and web jobs keep their Go and npm caches on pull
requests and main, and turn them off on `refs/tags/` runs. `ci/test-release-ci.sh` fails the
build if any job breaks this. The Docker layer cache on the shared DinD daemon (the docker and
compose jobs) is not covered by it.

A `v*` tag push only, after `ci/release-tag.sh` passes (an annotated `v<semver>` tag on a main
commit; signed by a key in main's `release/allowed_signers` once that file lists one):

5. `ci/release-ci-sign.sh`: the DEV release key (Actions secret `MINISIGN_SECRET_KEY`) reaches
   `releasepack sign` on stdin only. It must match `release/minisign.pub`, and the installer's
   verifier then checks the result.
6. `ci/release-ci-publish.sh`: the four platform packages, then the meta package, to the org's
   Forgejo npm registry (`NPM_PUBLISH_TOKEN`), and to the test registry when the
   `NPM_TEST_REGISTRY` variable names one (`NPM_TEST_REGISTRY_TOKEN`). A pre-release goes out
   as `next`, never `latest`. The public registries are refused.

## Upgrading an existing deployment

The server applies pending migrations at start: each file once, in version order, inside one transaction, and there is no down migration. This release's migration drops six tables — `mfa_factors`, `support_locks`, `outbox`, `outbox_consumers`, `applied_events` and `enrollment_tokens` — and only a backup taken before the upgrade restores their rows; reverting the binary restores the code, never the schema. **Before starting the new binary**, stop the app and copy `/data/dispatch.db` with its `-wal` and `-shm` files out of the volume (say, into `/var/backups/dispatch/`), then check the copy with `sqlite3 /var/backups/dispatch/dispatch.db 'PRAGMA integrity_check;'`; it must print `ok`. Restore by stopping the app and copying the three files back together.

## Cutting a release

Only the accounts allowed to push `v*` tags can, and only once the secrets above are set.

```sh
git tag -a v0.1.0-dev.1 -m "v0.1.0-dev.1" <main commit>
git push origin v0.1.0-dev.1
```

`release/minisign.pub` is the DEV release key the installer pins. It is replaced, through a
reviewed PR, whenever that key is rotated.
