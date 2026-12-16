import assert from 'node:assert/strict';
import test from 'node:test';
import { checkWithDoctor, findOrganizedMediaFiles } from './qa-journey-lib.mjs';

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
