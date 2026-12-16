import assert from 'node:assert/strict';
import test from 'node:test';
import { findOrganizedMediaFiles } from './qa-journey-lib.mjs';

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
