// Lifecycle tests: the shim must die when the host shuts it down or when
// the host process disappears, instead of waiting for a SIGKILL that a
// fast-exiting host never delivers.

import { test } from "node:test";
import assert from "node:assert/strict";
import { exitWhenOrphaned } from "../src/lifecycle.ts";

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

test("exitWhenOrphaned exits when ppid changes", async () => {
	let ppid = 4242;
	const exits: number[] = [];
	exitWhenOrphaned(
		4242,
		10,
		() => ppid,
		(code) => exits.push(code),
	);

	await sleep(35);
	assert.equal(exits.length, 0, "must not exit while the host ppid is unchanged");

	ppid = 1; // host died; orphan reparented to init/subreaper
	await sleep(35);
	assert.ok(exits.length > 0, "must exit once the host ppid changes");
	assert.ok(exits.every((code) => code === 0), `exit codes = ${exits.join(",")}, want all 0`);
});

test("exitWhenOrphaned tolerates ppid staying stable", async () => {
	const ppid = 4242;
	const exits: number[] = [];
	exitWhenOrphaned(
		4242,
		10,
		() => ppid,
		(code) => exits.push(code),
	);

	await sleep(35);
	assert.equal(exits.length, 0);
});

test("exitWhenOrphaned detects a host that died before startup finished", async () => {
	// The host died during startup: the ppid has already changed by the time
	// the check runs. The baseline must come from the caller, not from a
	// fresh read, or the shim would never notice it was orphaned.
	const exits: number[] = [];
	exitWhenOrphaned(
		4242,
		10,
		() => 1,
		(code) => exits.push(code),
	);

	await sleep(35);
	assert.ok(exits.length > 0, "must exit when the host died during startup");
	assert.ok(exits.every((code) => code === 0), `exit codes = ${exits.join(",")}, want all 0`);
});
