// Pure helpers of the QA journey runner, kept apart so they can be tested.

import path from 'node:path';

export const VIDEO_EXT_RE = /\.(mkv|mp4|m4v|avi|ts|mov|wmv)$/i;
export const STAGING_DIR_RE =
	/(^|\/)(downloads|download|sab|sabnzbd|qbit|qbittorrent|incomplete|complete|manual|tmp|temp)\//i;

// Title and staging directories are matched only below the media root, so
// the work dir's own name, such as /tmp/arrival-qa, matches neither. The
// original paths are returned.
export function findOrganizedMediaFiles(allFiles, titleRegex, mediaDir) {
	return allFiles.filter((p) => {
		const rel = path.relative(mediaDir, p).replace(/\\/g, '/');
		return VIDEO_EXT_RE.test(rel) && titleRegex.test(rel) && !STAGING_DIR_RE.test(rel);
	});
}
