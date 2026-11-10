// The contract test: the service installer's own verifyRelease (vendored byte-for-byte under
// src/, see README.md) must accept what `releasepack pack` + `sign` produce for every platform,
// and must refuse the same tree under another key or with one byte of a binary changed.
// (Ported from vbcdx-core's ci/installer-verifier/verify.mjs, for the dispatch service.)
//   node verify.mjs <packed root> <public key line> <version>
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { verifyRelease } from "./src/service/artifact.js";

const [root, publicKey, version] = process.argv.slice(2);
if (!root || !publicKey || !version) {
  console.error("usage: node verify.mjs <packed root> <public key line> <version>");
  process.exit(2);
}
const PLATFORMS = ["linux-x64-gnu", "linux-x64-musl", "linux-arm64-gnu", "linux-arm64-musl"];
const check = (dir, keys, platformId) => verifyRelease({ root: dir, service: "dispatch-server", platformId, version, trustedKeys: keys, binRoots: null });

let failed = false;
for (const platformId of PLATFORMS) {
  const r = check(root, [publicKey], platformId);
  console.log(`accepted ${platformId}: ${r.signature.trustedComment}; ${r.binaries.map((b) => `${b.name} ${b.sha256}`).join(", ")}`);
}

// Each refusal must come from the verifier itself (exit 5), never from a missing file.
function refused(what, dir, keys) {
  try {
    check(dir, keys, PLATFORMS[0]);
    console.error(`NOT refused: ${what}`);
    failed = true;
  } catch (e) {
    if (e.code !== 5) {
      console.error(`refused for the wrong reason (${what}): ${e.message}`);
      failed = true;
    } else {
      console.log(`refused ${what}: ${e.message}`);
    }
  }
}
// A valid key that didn't sign it: the same shape as a real one, with another key id.
const other = Buffer.from(publicKey, "base64");
other[2] ^= 0xff;
refused("under another key", root, [other.toString("base64")]);
const copy = mkdtempSync(join(tmpdir(), "installer-verifier-"));
try {
  cpSync(root, copy, { recursive: true });
  const bin = join(copy, "@vbcdx/dispatch-linux-x64-gnu/bin/dispatch");
  const bytes = readFileSync(bin);
  bytes[0] ^= 0x01;
  writeFileSync(bin, bytes);
  refused("with one byte of a binary changed", copy, [publicKey]);
} finally {
  rmSync(copy, { recursive: true, force: true });
}
process.exit(failed ? 1 : 0);
