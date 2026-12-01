// Cleanup tests: the shim must remove the socket dir (and socket file) it
// created, so plugin launches don't leak /tmp/tau-pi-shim-* directories.

import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { cleanupOwnedResources, ownFile, ownTempDir, registerExitCleanup } from "../src/cleanup.ts";

test("cleanupOwnedResources removes an owned temp dir and its contents", () => {
	const dir = fs.mkdtempSync(path.join(os.tmpdir(), "tau-pi-shim-test-"));
	const file = path.join(dir, "plugin-1.sock");
	fs.writeFileSync(file, "");

	ownTempDir(dir);
	cleanupOwnedResources();

	assert.equal(fs.existsSync(dir), false, "owned temp dir must be removed");
	assert.equal(fs.existsSync(file), false, "owned temp dir contents must be removed");
});

test("cleanupOwnedResources removes an owned file in a host-owned dir", () => {
	const dir = fs.mkdtempSync(path.join(os.tmpdir(), "tau-pi-shim-host-"));
	const file = path.join(dir, "plugin-2.sock");
	fs.writeFileSync(file, "");

	ownFile(file);
	cleanupOwnedResources();

	assert.equal(fs.existsSync(file), false, "owned socket file must be removed");
	assert.equal(fs.existsSync(dir), true, "host-owned dir must survive");
	fs.rmSync(dir, { recursive: true, force: true });
});

test("cleanupOwnedResources tolerates nothing owned", () => {
	assert.doesNotThrow(() => cleanupOwnedResources());
});

test("cleanupOwnedResources tolerates an already-removed dir", () => {
	const dir = fs.mkdtempSync(path.join(os.tmpdir(), "tau-pi-shim-gone-"));
	ownTempDir(dir);
	fs.rmSync(dir, { recursive: true, force: true });

	assert.doesNotThrow(() => cleanupOwnedResources());
});

test("registerExitCleanup installs the handler once", () => {
	registerExitCleanup();
	const after = process.listenerCount("exit");
	registerExitCleanup();
	assert.equal(process.listenerCount("exit"), after, "exit handler must not be registered twice");
	assert.ok(after > 0, "exit handler must be registered");
});
