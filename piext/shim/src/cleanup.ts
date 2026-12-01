// Cleanup of shim-owned temporary resources.
//
// When the host does not provide PLUGIN_UNIX_SOCKET_DIR, the shim creates a
// private temp dir under os.tmpdir() to hold its plugin socket. Tau launches
// plugins directly (not through go-plugin's RunnerFunc path), so that env
// var is never set and every plugin launch would otherwise leak a directory
// plus a stale socket file.
//
// The shim owns what it creates, so it removes it on exit. This runs from a
// process "exit" handler, which fires for normal termination, process.exit(),
// and uncaught exceptions — but not for SIGKILL.

import fs from "node:fs";

/** Dirs we created ourselves; removed recursively. */
const ownedDirs = new Set<string>();
/** Files we created (possibly inside a dir owned by the host). */
const ownedFiles = new Set<string>();

let cleanupRegistered = false;

/** Take ownership of a temp dir (and everything in it) for cleanup. */
export function ownTempDir(dir: string): void {
	ownedDirs.add(dir);
}

/**
 * Take ownership of a single file we created. If the file lives in a dir we
 * also own, the dir removal takes it first and this is a no-op.
 */
export function ownFile(path: string): void {
	ownedFiles.add(path);
}

/**
 * Remove everything the shim owns. Safe to call repeatedly and safe to call
 * when nothing is owned. Failures are reported on stderr rather than thrown:
 * this runs during process teardown, where an exception would mask the real
 * exit path.
 */
export function cleanupOwnedResources(): void {
	for (const dir of ownedDirs) {
		try {
			fs.rmSync(dir, { recursive: true, force: true });
		} catch (e) {
			process.stderr.write(
				`pi-ext-shim: failed to remove temp dir ${dir}: ${e instanceof Error ? e.message : String(e)}\n`,
			);
		}
	}
	ownedDirs.clear();

	for (const file of ownedFiles) {
		try {
			fs.rmSync(file, { force: true });
		} catch (e) {
			process.stderr.write(
				`pi-ext-shim: failed to remove ${file}: ${e instanceof Error ? e.message : String(e)}\n`,
			);
		}
	}
	ownedFiles.clear();
}

/**
 * Install the process "exit" handler that removes owned resources. Idempotent
 * so callers can register defensively. Call this as early as possible — the
 * temp dir is created during the handshake, and any failure after that point
 * still needs to clean up.
 */
export function registerExitCleanup(): void {
	if (cleanupRegistered) return;
	cleanupRegistered = true;
	process.on("exit", cleanupOwnedResources);
}
