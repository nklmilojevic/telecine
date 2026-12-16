// Pure helpers of the QA journey runner, kept apart so they can be tested.

import { spawnSync } from 'node:child_process';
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

// DOCTOR_TIMEOUT_MS bounds one doctor run; a check of the sandbox takes well
// under a second.
export const DOCTOR_TIMEOUT_MS = 120_000;

// checkWithDoctor runs `telecine doctor` with the TELECINE_* environment
// stripped, as the sandbox does for telecine. ok is true for a clean exit;
// report is everything doctor printed. A doctor still running after
// timeoutMs is killed (SIGKILL, so ignoring SIGTERM does not keep it alive)
// and counts as a failure.
export function checkWithDoctor({ bin, dataDir, roots, timeoutMs = DOCTOR_TIMEOUT_MS }) {
	const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith('TELECINE_')));
	const args = ['doctor', '--data-dir', dataDir, ...roots.flatMap((r) => ['--root', r])];
	const res = spawnSync(bin, args, { env, encoding: 'utf8', timeout: timeoutMs, killSignal: 'SIGKILL' });
	const report = [res.stdout, res.stderr, res.error?.message].filter(Boolean).join('').trim();
	if (res.error?.code === 'ETIMEDOUT') {
		return { ok: false, exit: `did not finish within ${timeoutMs / 1000}s, killed`, report };
	}
	return { ok: res.status === 0, exit: `exit ${res.status}`, report };
}
