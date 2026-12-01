// Plain-JS bootstrap so `node index.js` works without a build step:
// node has no native TypeScript support, so we hand off to jiti (already a
// runtime dependency for loading pi extensions) to import the real TS entry.
//
// Everything below this file is TypeScript.

import { createJiti } from "jiti";

// Capture the host's pid before jiti loads anything. Loading the TS module
// graph takes long enough that the host can die meanwhile; reading
// process.ppid after that would capture the reaper's pid instead of the
// host's, and the shim would never notice it was orphaned.
globalThis.__tauShimHostPid = process.ppid;

const jiti = createJiti(import.meta.url, { interopDefault: true });
await jiti.import("./src/index.ts", { default: true });
