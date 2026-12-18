import assert from 'node:assert/strict';
import test from 'node:test';
import { checkWithDoctor, findOrganizedMediaFiles, waitForLibraryWritesToSettle } from './qa-journey-lib.mjs';

test('findOrganizedMediaFiles matches title and staging only below the media root', () => {
	// The work dir's own name contains a journey title and a staging word.
	const mediaDir = '/tmp/arrival-qa/media';
	const files = [
		`${mediaDir}/movies/Dune (2021)/Dune (2021) [WEBDL-1080p].mkv`,
		`${mediaDir}/downloads/manual/Arrival.2016.1080p.WEB-DL.mkv`,
		`${mediaDir}/movies/Arrival (2016)/Arrival (2016) [WEBDL-1080p].mkv`
	];
	assert.deepEqual(findOrganizedMediaFiles(files.slice(0, 2), /arrival/i, mediaDir), []);
	assert.deepEqual(findOrganizedMediaFiles(files, /arrival/i, mediaDir), [files[2]]);
});

test('checkWithDoctor stops a doctor that never exits and reports it', { timeout: 10000 }, async (t) => {
	const { mkdtempSync, writeFileSync } = await import('node:fs');
	const { tmpdir } = await import('node:os');
	const { join } = await import('node:path');
	const dir = mkdtempSync(join(tmpdir(), 'qa-doctor-'));
	const stub = join(dir, 'telecine');
	writeFileSync(stub, '#!/bin/sh\necho checking\nexec sleep 20\n', { mode: 0o755 });

	const started = Date.now();
	const res = checkWithDoctor({ bin: stub, dataDir: dir, roots: [], timeoutMs: 500 });
	assert.equal(res.ok, false);
	assert.match(res.exit, /did not finish within 0\.5s/);
	assert.match(res.report, /checking/);
	assert.ok(Date.now() - started < 5000, `took ${Date.now() - started}ms`);
});

async function commandServer(t, handler) {
	const http = await import('node:http');
	const server = http.createServer(handler);
	await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
	t.after(() => {
		server.closeAllConnections();
		server.close();
	});
	return `http://127.0.0.1:${server.address().port}`;
}

test('waitForLibraryWritesToSettle polls with the current API key, not a browser session', { timeout: 10000 }, async (t) => {
	const key = 'k'.repeat(32);
	let polls = 0;
	const url = await commandServer(t, (req, res) => {
		if (req.headers['x-api-key'] !== key || req.headers.cookie) {
			res.writeHead(401).end();
			return;
		}
		polls += 1;
		const busy = req.url === '/sonarr/api/v3/command' && polls < 4;
		res.writeHead(200, { 'Content-Type': 'application/json' });
		res.end(JSON.stringify(busy ? [{ name: 'RescanSeries', status: 'started' }] : [{ name: 'Old', status: 'completed' }]));
	});
	let states = 0;
	const getState = async ({ signal }) => {
		assert.ok(signal instanceof AbortSignal, 'getState gets the deadline signal');
		states += 1;
		return { telecineUrl: url, apiKey: key };
	};
	assert.equal(await waitForLibraryWritesToSettle(getState, 5000), null);
	assert.ok(states >= 2, `state read once per poll, got ${states}`);
});

test('waitForLibraryWritesToSettle bounds a stalled server and keeps the key out of its report', { timeout: 10000 }, async (t) => {
	const key = 'k'.repeat(32);
	const url = await commandServer(t, () => {});
	const started = Date.now();
	const why = await waitForLibraryWritesToSettle(async () => ({ telecineUrl: url, apiKey: key }), 700);
	assert.match(why, /did not settle within 0\.7s/);
	assert.ok(!why.includes(key), why);
	assert.ok(Date.now() - started < 3000, `took ${Date.now() - started}ms`);
});

test('waitForLibraryWritesToSettle reports a rejected command listing', { timeout: 10000 }, async (t) => {
	const url = await commandServer(t, (req, res) => res.writeHead(401).end());
	const why = await waitForLibraryWritesToSettle(async () => ({ telecineUrl: url, apiKey: 'x' }), 600);
	assert.match(why, /\/api\/v3\/command: HTTP 401/);
});

test('waitForLibraryWritesToSettle sends the key rotated between polls', { timeout: 10000 }, async (t) => {
	const keys = ['a', 'b'].map((c) => c.repeat(32));
	let states = 0;
	const seen = new Set();
	const url = await commandServer(t, (req, res) => {
		const current = keys[Math.min(states, 2) - 1];
		if (req.headers['x-api-key'] !== current) {
			res.writeHead(401).end();
			return;
		}
		seen.add(current);
		const busy = current === keys[0];
		res.writeHead(200, { 'Content-Type': 'application/json' });
		res.end(JSON.stringify(busy ? [{ name: 'RescanMovie', status: 'started' }] : []));
	});
	const getState = async () => {
		states += 1;
		return { telecineUrl: url, apiKey: keys[Math.min(states, 2) - 1] };
	};
	assert.equal(await waitForLibraryWritesToSettle(getState, 5000), null);
	assert.deepEqual([...seen], keys);
});
