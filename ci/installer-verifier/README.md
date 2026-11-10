# The installer's release verifier (vendored)

`src/` is a byte-for-byte copy of these files from `VBCDX/vbcdx` at
`5ec05756c76c2ab949d25c1df72853040277e072`:

- `src/service/artifact.js` (`verifyRelease`)
- `src/service/minisign.js`
- `src/errors.js`
- `src/fs/safe-writer.js` (only `sha256` is used)

`SHA256SUMS` pins every file in this directory (the copies, `verify.mjs`, `package.json` and
this README), and CI refuses the directory if a file is missing, changed or unlisted before the
contract test runs (`verify.mjs`, called from the release job in `.forgejo/workflows/ci.yml`). CI cannot clone `VBCDX/vbcdx` (it is private and the job
holds no token for it), so the code is vendored rather than fetched.

To update the copy after the installer's verifier changes, check out that commit, copy the
four files here, change the commit above, and regenerate `SHA256SUMS`
(`find . -type f ! -name SHA256SUMS | sed 's|^\./||' | sort | xargs sha256sum > SHA256SUMS`).
