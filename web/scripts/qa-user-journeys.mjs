#!/usr/bin/env node
/**
 * Telecine Pillar #2 — Full-Journey Real-Browser Playwright User Suite
 *
 * Drives all 8 real-user journeys strictly through Chromium UI interactions
 * against the QA sandbox (QA_CONTROL_URL, default http://127.0.0.1:19090).
 *
 * Strict invariants enforced on every step & route:
 *  - Zero unexpected console.error, pageerror, or HTTP >= 400 responses
 *    (except explicitly scoped negative tests like bad login password or
 *     transient SSE disconnects during controlled server restart).
 *  - Zero horizontal overflow (scrollWidth <= clientWidth).
 *  - Zero broken images on every visited route.
 *  - Automatic failure screenshots saved to SCREENSHOT_DIR.
 */

import fs from 'node:fs';
import path from 'node:path';
import { chromium } from 'playwright-core';
import { checkWithDoctor, findOrganizedMediaFiles } from './qa-journey-lib.mjs';

const QA_CONTROL_URL = (process.env.QA_CONTROL_URL || 'http://127.0.0.1:19090').replace(/\/+$/, '');
const SCREENSHOT_DIR = process.env.SCREENSHOT_DIR || '/tmp/telecine-qa-screenshots';
const CHROME_PATH =
	process.env.CHROME_PATH || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const HEADLESS = process.env.HEADLESS !== '0' && process.env.HEADLESS !== 'false';
const QA_TELECINE_BIN = process.env.QA_TELECINE_BIN || '';
const QA_DATA_DIR = process.env.QA_DATA_DIR || '';

fs.mkdirSync(SCREENSHOT_DIR, { recursive: true });

// ---------------------------------------------------------------------------
// Generic Utilities
// ---------------------------------------------------------------------------

function sleep(ms) {
	return new Promise((resolve) => setTimeout(resolve, ms));
}

async function pollUntil(description, fn, { timeoutMs = 30000, intervalMs = 500 } = {}) {
	const deadline = Date.now() + timeoutMs;
	let lastErr = null;
	while (Date.now() < deadline) {
		try {
			const val = await fn();
			if (val) return val;
		} catch (err) {
			lastErr = err;
		}
		await sleep(intervalMs);
	}
	const suffix = lastErr ? ` (last error: ${lastErr.message || lastErr})` : '';
	throw new Error(`Timed out after ${timeoutMs}ms waiting for: ${description}${suffix}`);
}

function escapeRegExp(str) {
	return str.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function assert(condition, message) {
	if (!condition) {
		throw new Error(`Assertion failed: ${message}`);
	}
}

function slugify(str) {
	return str
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, '-')
		.replace(/^-+|-+$/g, '')
		.slice(0, 48);
}

// ---------------------------------------------------------------------------
// QA Sandbox Control API Client
// ---------------------------------------------------------------------------

function createQaClient(baseUrl) {
	async function request(method, pathname, body) {
		const url = `${baseUrl}${pathname}`;
		const opts = {
			method,
			headers: {}
		};
		if (body !== undefined) {
			opts.headers['Content-Type'] = 'application/json';
			opts.body = JSON.stringify(body);
		}
		const res = await fetch(url, opts);
		const text = await res.text();
		if (!res.ok) {
			throw new Error(`QA control ${method} ${pathname} failed (${res.status}): ${text}`);
		}
		if (!text.trim()) return null;
		try {
			return JSON.parse(text);
		} catch {
			return text;
		}
	}

	return {
		async getState() {
			const st = await request('GET', '/_qa/state');
			if (!st || !st.telecineUrl) {
				throw new Error(`Invalid /_qa/state payload: ${JSON.stringify(st)}`);
			}
			return {
				...st,
				telecineUrl: String(st.telecineUrl).replace(/\/+$/, ''),
				chaskiUrl: st.chaskiUrl ? String(st.chaskiUrl).replace(/\/+$/, '') : '',
				sabUrl: st.sabUrl ? String(st.sabUrl).replace(/\/+$/, '') : '',
				qbitUrl: st.qbitUrl ? String(st.qbitUrl).replace(/\/+$/, '') : ''
			};
		},

		async sabAdvance(payload) {
			return request('POST', '/_qa/sab/advance', payload);
		},

		async qbitAdvance(payload) {
			return request('POST', '/_qa/qbit/advance', payload);
		},

		async manualDrop(payload) {
			return request('POST', '/_qa/manual/drop', payload);
		},

		async getWebhooks() {
			const raw = await request('GET', '/_qa/webhooks');
			if (Array.isArray(raw)) return raw;
			if (raw && typeof raw === 'object') {
				for (const key of ['webhooks', 'events', 'requests', 'records', 'items']) {
					if (Array.isArray(raw[key])) return raw[key];
				}
			}
			return [];
		},

		async clearWebhooks() {
			return request('DELETE', '/_qa/webhooks');
		},

		async restartTelecine() {
			return request('POST', '/_qa/telecine/restart', {});
		},

		async getFiles() {
			const raw = await request('GET', '/_qa/files');
			let list = [];
			if (Array.isArray(raw)) {
				list = raw;
			} else if (raw && typeof raw === 'object') {
				for (const key of ['files', 'paths', 'entries', 'items']) {
					if (Array.isArray(raw[key])) {
						list = raw[key];
						break;
					}
				}
			}
			return list
				.map((item) => {
					if (typeof item === 'string') return item;
					if (item && typeof item === 'object') {
						return item.path || item.relPath || item.relativePath || item.name || '';
					}
					return '';
				})
				.filter(Boolean);
		},

		async inspectLatestSabSlot(sabUrl) {
			if (!sabUrl) return null;
			try {
				const res = await fetch(`${sabUrl}/api?mode=queue&output=json`);
				if (!res.ok) return null;
				const data = await res.json();
				const slots = data?.queue?.slots;
				if (Array.isArray(slots) && slots.length > 0) {
					const slot = slots[slots.length - 1];
					return {
						nzoId: slot.nzo_id || slot.nzoId || '',
						mb: Number.parseFloat(slot.mb || '0') || 0,
						filename: slot.filename || '',
						cat: slot.cat || ''
					};
				}
			} catch {
				// Best-effort helper only
			}
			return null;
		}
	};
}

function extractWebhookPayload(entry) {
	if (!entry || typeof entry !== 'object') return null;
	for (const key of ['payload', 'body', 'json', 'data']) {
		if (entry[key] !== undefined && entry[key] !== null) {
			const val = entry[key];
			if (typeof val === 'string') {
				try {
					return JSON.parse(val);
				} catch {
					continue;
				}
			}
			if (typeof val === 'object') return val;
		}
	}
	return entry;
}

// ---------------------------------------------------------------------------
// Strict Browser Error Tracker
// ---------------------------------------------------------------------------

function createErrorTracker(page) {
	const consoleErrors = [];
	const pageErrors = [];
	const httpErrors = [];
	const allowedScopes = [];
	let currentJourney = 'init';

	function isAllowed(kind, detail) {
		return allowedScopes.some((pred) => {
			try {
				return Boolean(pred(kind, detail));
			} catch {
				return false;
			}
		});
	}

	const onConsole = (msg) => {
		if (msg.type() !== 'error') return;
		const text = msg.text();
		const detail = { journey: currentJourney, text };
		if (!isAllowed('console', detail)) {
			consoleErrors.push(detail);
		}
	};

	const onPageError = (err) => {
		const message = err?.message || String(err);
		const detail = { journey: currentJourney, message };
		if (!isAllowed('pageerror', detail)) {
			pageErrors.push(detail);
		}
	};

	const onResponse = (res) => {
		const status = res.status();
		if (status < 400) return;
		const detail = {
			journey: currentJourney,
			status,
			method: res.request().method(),
			url: res.url()
		};
		if (!isAllowed('http', detail)) {
			httpErrors.push(detail);
		}
	};

	page.on('console', onConsole);
	page.on('pageerror', onPageError);
	page.on('response', onResponse);

	return {
		setJourney(label) {
			currentJourney = label;
		},

		async withAllowed(predicate, fn) {
			allowedScopes.push(predicate);
			try {
				return await fn();
			} finally {
				const idx = allowedScopes.lastIndexOf(predicate);
				if (idx >= 0) allowedScopes.splice(idx, 1);
			}
		},

		snapshot() {
			return {
				console: consoleErrors.length,
				page: pageErrors.length,
				http: httpErrors.length
			};
		},

		diffSince(snap) {
			return {
				consoleErrors: consoleErrors.slice(snap.console),
				pageErrors: pageErrors.slice(snap.page),
				httpErrors: httpErrors.slice(snap.http)
			};
		},

		all() {
			return {
				consoleErrors: [...consoleErrors],
				pageErrors: [...pageErrors],
				httpErrors: [...httpErrors]
			};
		},

		totalCount() {
			return consoleErrors.length + pageErrors.length + httpErrors.length;
		},

		detach() {
			page.off('console', onConsole);
			page.off('pageerror', onPageError);
			page.off('response', onResponse);
		}
	};
}

function formatErrorDiff(diff) {
	const parts = [];
	if (diff.consoleErrors.length > 0) {
		parts.push(`console.error (${diff.consoleErrors.length}): ${JSON.stringify(diff.consoleErrors)}`);
	}
	if (diff.pageErrors.length > 0) {
		parts.push(`pageerror (${diff.pageErrors.length}): ${JSON.stringify(diff.pageErrors)}`);
	}
	if (diff.httpErrors.length > 0) {
		parts.push(`HTTP >= 400 (${diff.httpErrors.length}): ${JSON.stringify(diff.httpErrors)}`);
	}
	return parts.join('\n');
}

// ---------------------------------------------------------------------------
// UI Inspection & Navigation Helpers
// ---------------------------------------------------------------------------

async function checkRouteHealth(page, label) {
	await page.waitForTimeout(200);

	// Wait briefly for in-viewport images to finish loading
	const deadline = Date.now() + 3000;
	while (Date.now() < deadline) {
		const pendingVisible = await page.evaluate(() => {
			const vh = window.innerHeight || 900;
			const vw = window.innerWidth || 1440;
			return Array.from(document.querySelectorAll('img')).filter((img) => {
				if (img.complete) return false;
				const r = img.getBoundingClientRect();
				return r.width > 0 && r.height > 0 && r.bottom >= 0 && r.top <= vh && r.right >= 0 && r.left <= vw;
			}).length;
		});
		if (pendingVisible === 0) break;
		await sleep(150);
	}

	const health = await page.evaluate(() => {
		const doc = document.documentElement;
		const imgs = Array.from(document.querySelectorAll('img'));
		const brokenImgs = imgs
			.filter((img) => img.complete && img.naturalWidth === 0)
			.map((img) => img.getAttribute('src') || '<empty src>');
		return {
			scrollWidth: doc.scrollWidth,
			clientWidth: doc.clientWidth,
			brokenImgs
		};
	});

	if (health.scrollWidth > health.clientWidth) {
		throw new Error(
			`Horizontal overflow on ${label}: scrollWidth=${health.scrollWidth} > clientWidth=${health.clientWidth}`
		);
	}
	if (health.brokenImgs.length > 0) {
		throw new Error(
			`Broken images on ${label} (${health.brokenImgs.length}): ${JSON.stringify(health.brokenImgs.slice(0, 10))}`
		);
	}
}

async function waitForSkeletonsGone(page, timeoutMs = 15000) {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		const count = await page.locator('main .animate-pulse').count();
		if (count === 0) return;
		await sleep(150);
	}
}

async function navSidebar(page, href, headingName) {
	const link = page.locator(`aside[aria-label="Primary navigation"] nav a[href="${href}"]`).first();
	await link.waitFor({ state: 'visible', timeout: 10000 });
	await link.click();
	if (headingName) {
		await page
			.locator('main')
			.getByRole('heading', { name: headingName })
			.first()
			.waitFor({ timeout: 20000 });
	}
	await waitForSkeletonsGone(page, 20000);
	await checkRouteHealth(page, href);
}

async function selectPreferredOption(selectLocator, prefix) {
	if (!prefix) return;
	const options = await selectLocator.locator('option').evaluateAll((els) =>
		els.map((el) => el.value)
	);
	const preferred = options.find((v) => v.startsWith(prefix));
	if (preferred) {
		await selectLocator.selectOption(preferred);
	}
}

async function captureFailureScreenshot(page, journeyNum, name) {
	const filename = `fail-j${journeyNum}-${slugify(name)}.png`;
	const outPath = path.join(SCREENSHOT_DIR, filename);
	try {
		await page.screenshot({ path: outPath, fullPage: true });
		return outPath;
	} catch {
		return null;
	}
}

async function dismissOpenDialogs(page) {
	try {
		for (let i = 0; i < 3; i += 1) {
			const openCount = await page.locator('dialog[open]').count();
			if (openCount === 0) break;
			await page.keyboard.press('Escape');
			await sleep(150);
		}
	} catch {
		// ignore cleanup failure
	}
}

// waitForLibraryWritesToSettle waits until no Radarr or Sonarr command is
// queued or running, so doctor does not read an import's temp file or hold
// as a leftover. A journey that failed may have left its commands running.
// Returns null once settled, otherwise why not.
async function waitForLibraryWritesToSettle(page, timeoutMs = 120000) {
	const deadline = Date.now() + timeoutMs;
	let busy = [];
	while (Date.now() < deadline) {
		const remaining = deadline - Date.now();
		// Both requests and their bodies share the deadline; the evaluation
		// is bounded too, so a stalled page cannot hold the runner.
		const listing = page.evaluate(async (ms) => {
			const signal = AbortSignal.timeout(ms);
			const out = [];
			for (const url of ['/api/v3/command', '/sonarr/api/v3/command']) {
				const res = await fetch(url, { credentials: 'same-origin', signal });
				if (!res.ok) return [`${url}: HTTP ${res.status}`];
				for (const c of await res.json()) {
					if (c.status === 'queued' || c.status === 'started') out.push(`${c.name} (${c.status})`);
				}
			}
			return out;
		}, remaining);
		let timer;
		const timeout = new Promise((_, reject) => {
			timer = setTimeout(() => reject(new Error(`no answer within ${Math.ceil(remaining / 1000)}s`)), remaining + 1000);
		});
		busy = await Promise.race([listing, timeout])
			.catch((err) => [`listing commands: ${err?.message || err}`])
			.finally(() => clearTimeout(timer));
		if (busy.length === 0) return null;
		await sleep(500);
	}
	return `library writes did not settle within ${timeoutMs / 1000}s: ${busy.join(', ')}`;
}

// Runs `telecine doctor` against the sandbox's data dir and download root.
// Returns null when clean (or when not configured), otherwise the report.
function runDoctor(state) {
	if (!QA_TELECINE_BIN || !QA_DATA_DIR) return null;
	const { ok, exit, report } = checkWithDoctor({
		bin: QA_TELECINE_BIN,
		dataDir: QA_DATA_DIR,
		roots: [path.join(state.mediaDir, 'downloads')]
	});
	console.log(`  doctor (${exit}):\n${report.replace(/^/gm, '    ')}`);
	return ok ? null : report || `telecine doctor ${exit}`;
}

async function waitForTelecineReady(telecineUrl, timeoutMs = 30000) {
	await pollUntil(
		`Telecine to come back online at ${telecineUrl}`,
		async () => {
			try {
				const res = await fetch(`${telecineUrl}/api/v3/auth/status`);
				return res.status === 200;
			} catch {
				return false;
			}
		},
		{ timeoutMs, intervalMs: 300 }
	);
}

// ---------------------------------------------------------------------------
// Journey 1 — First-Run Auth Setup & Session Lifecycle
// ---------------------------------------------------------------------------

async function journey1AuthLifecycle(ctx) {
	const { page, state, errors } = ctx;
	const username = 'homelab';
	const password = 'StrongPassword123!';

	await page.goto(`${state.telecineUrl}/`, { waitUntil: 'networkidle' });
	await page
		.getByRole('heading', { name: 'Create your Telecine account' })
		.waitFor({ timeout: 15000 });
	await checkRouteHealth(page, 'AuthGate (setup)');

	// Fill first-run setup form
	await page.getByLabel('Username').fill(username);
	await page.getByLabel('Password', { exact: true }).fill(password);
	await page.getByLabel('Confirm password').fill(password);
	await page.getByRole('button', { name: 'Create account' }).click();

	// Verify library loads & SSE connects via session cookie
	await page
		.locator('main')
		.getByRole('heading', { name: 'Movies library' })
		.waitFor({ timeout: 15000 });
	await page.locator('[data-sse-state="connected"]').waitFor({ timeout: 15000 });
	await waitForSkeletonsGone(page);
	await checkRouteHealth(page, '/ (after setup)');

	const sidebarUser = await page
		.locator('aside[aria-label="Primary navigation"]')
		.getByText(username, { exact: true })
		.count();
	assert(sidebarUser > 0, `Expected sidebar to show signed-in username "${username}"`);

	const storedKey = await page.evaluate(() => window.localStorage.getItem('telecine_api_key'));
	assert(storedKey === null, `Expected pure cookie session without stored API key, got ${storedKey}`);

	// Sign out
	await page
		.locator('aside[aria-label="Primary navigation"]')
		.getByRole('button', { name: 'Sign out' })
		.click();
	await page.getByRole('heading', { name: 'Sign in to Telecine' }).waitFor({ timeout: 15000 });
	await checkRouteHealth(page, 'AuthGate (login)');

	// Negative test: attempt bad password (scoped 401 on /api/v3/auth/login)
	await errors.withAllowed(
		(kind, detail) => {
			if (kind === 'http') {
				return detail.status === 401 && /\/api\/v3\/auth\/login\b/.test(detail.url);
			}
			if (kind === 'console') {
				return /401|Unauthorized|Failed to load resource/i.test(detail.text);
			}
			return false;
		},
		async () => {
			await page.getByLabel('Username').fill(username);
			await page.getByLabel('Password', { exact: true }).fill('WrongPassword999!');
			await page.getByRole('button', { name: 'Sign in', exact: true }).click();

			// Error banner must appear and user must stay locked out
			const errBanner = page.locator('form .text-rose-300').first();
			await errBanner.waitFor({ state: 'visible', timeout: 10000 });
			const errText = (await errBanner.textContent())?.trim() || '';
			assert(errText.length > 0, 'Expected visible error message after bad password');
			assert(
				(await page.getByRole('heading', { name: 'Sign in to Telecine' }).count()) > 0,
				'Expected AuthGate to remain locked after bad password'
			);
			assert(
				(await page.locator('main').getByRole('heading', { name: 'Movies library' }).count()) === 0,
				'Expected Movies library NOT to be accessible after bad password'
			);
			await sleep(250);
		}
	);

	// Sign back in with right password
	await page.getByLabel('Username').fill(username);
	await page.getByLabel('Password', { exact: true }).fill(password);
	await page.getByRole('button', { name: 'Sign in', exact: true }).click();
	await page
		.locator('main')
		.getByRole('heading', { name: 'Movies library' })
		.waitFor({ timeout: 15000 });
	await page.locator('[data-sse-state="connected"]').waitFor({ timeout: 15000 });

	// Reload page and verify session persists
	await page.reload({ waitUntil: 'networkidle' });
	await page
		.locator('main')
		.getByRole('heading', { name: 'Movies library' })
		.waitFor({ timeout: 15000 });
	await page.locator('[data-sse-state="connected"]').waitFor({ timeout: 15000 });
	assert(
		(await page.getByRole('heading', { name: 'Sign in to Telecine' }).count()) === 0,
		'Expected session cookie to persist across full page reload'
	);

	return 'Created homelab account, rejected bad password, persisted session across reload';
}

// ---------------------------------------------------------------------------
// Journey 2 — Real-Scale Backup Migration via /migration
// ---------------------------------------------------------------------------


// missingFilesShown checks the missing-files section of the migration
// report on screen: its heading count, and one listed entry for each path
// the backup catalogs without a file, exactly those. It returns the count.
// A report without the section shows none.
async function missingFilesShown(page, mig, what) {
	const want = [...mig.missingPaths].sort();
	const heading = page.getByRole('heading', { name: /^Files missing on disk \(\d+\)$/ });
	if ((await heading.count()) === 0) {
		assert(want.length === 0, `${mig.tabLabel} ${what} lists no missing files, want ${want.length}`);
		return 0;
	}
	const counted = Number.parseInt((await heading.textContent()).match(/\((\d+)\)/)[1], 10);
	const section = heading.locator('xpath=..');
	const paths = (await section.locator('ul > li span.font-mono').allTextContents()).map((p) => p.trim()).sort();
	assert(
		counted === want.length && paths.length === counted,
		`${mig.tabLabel} ${what} heading says ${counted} missing files and lists ${paths.length}, want ${want.length}`
	);
	const wrong = paths.findIndex((p, i) => p !== want[i]);
	assert(
		wrong === -1,
		`${mig.tabLabel} ${what} lists ${JSON.stringify(paths[wrong])} where the backup's missing files have ${JSON.stringify(want[wrong])}`
	);
	return counted;
}

async function journey2BackupMigration(ctx) {
	const { page, state } = ctx;
	assert(state.backups, 'Expected state.backups from /_qa/state');

	await navSidebar(page, '/migration', 'Radarr migration');

	const migrations = [
		// missingPaths: the file rows the sandbox backups list without creating the files.
		{ key: 'radarr', tabLabel: 'Radarr', heading: 'Radarr migration', file: state.backups.radarr, missingPaths: state.backups.missingFiles?.radarr ?? [] },
		{ key: 'sonarr', tabLabel: 'Sonarr', heading: 'Sonarr migration', file: state.backups.sonarr, missingPaths: state.backups.missingFiles?.sonarr ?? [] },
		{
			key: 'prowlarr',
			tabLabel: 'Prowlarr',
			heading: 'Prowlarr migration',
			file: state.backups.prowlarr,
			missingPaths: []
		}
	];

	// The sandbox's backups catalog 150 movie and 500 episode files they do not create.
	assert(
		migrations[0].missingPaths.length === 150 && migrations[1].missingPaths.length === 500,
		`sandbox state lists ${migrations[0].missingPaths.length} Radarr and ${migrations[1].missingPaths.length} Sonarr missing files, want 150 and 500`
	);

	const importedSummaries = [];

	for (const mig of migrations) {
		assert(
			mig.file && fs.existsSync(mig.file),
			`Missing backup zip for ${mig.key}: ${mig.file}`
		);

		const sourceTablist = page.getByRole('tablist', { name: 'Migration source' });
		await sourceTablist.getByRole('tab', { name: mig.tabLabel, exact: true }).click();
		await page.locator('main').getByRole('heading', { name: mig.heading }).waitFor({ timeout: 10000 });
		// Switching source resets previous completion report
		await page
			.getByRole('heading', { name: 'Migration complete' })
			.waitFor({ state: 'detached', timeout: 5000 })
			.catch(() => {});

		// Upload via real hidden file input
		await page.locator('#migration-backup-file').setInputFiles(mig.file);
		await page.getByText(path.basename(mig.file)).first().waitFor({ timeout: 10000 });

		// Preview first: the preflight lists the backup's files that are missing on disk,
		// and the import waits until skipping them is confirmed.
		await page.getByRole('button', { name: 'Preview (dry run)', exact: true }).click();
		await page
			.getByRole('heading', { name: 'Dry-run preview' })
			.waitFor({ state: 'visible', timeout: 120000 });
		const runImport = page.getByRole('button', { name: 'Run import now' });
		const listedMissing = await missingFilesShown(page, mig, 'preview');
		if (listedMissing > 0) {
			assert(await runImport.isDisabled(), `${mig.tabLabel}: import must wait for the missing-files confirmation`);
			await page.getByLabel(/Skip these \d+ files and import the rest/).check();
		}
		await runImport.click();

		// Wait for Migration complete heading (allow generous timeout for real-scale SQLite backups)
		await page
			.getByRole('heading', { name: 'Migration complete' })
			.waitFor({ state: 'visible', timeout: 120000 });

		const errorBoxCount = await page.locator('main .text-rose-300').count();
		if (errorBoxCount > 0) {
			const errText = await page.locator('main .text-rose-300').first().textContent();
			throw new Error(`${mig.tabLabel} migration displayed an error: ${errText}`);
		}

		// Verify report table has rows
		const rowCount = await page.locator('main table tbody tr').count();
		assert(rowCount > 0, `Expected migration report rows for ${mig.tabLabel}`);
		// The completion report, not the preview, says what the import skipped.
		const skippedMissing = await missingFilesShown(page, mig, 'completion report');
		assert(
			skippedMissing === listedMissing,
			`${mig.tabLabel} skipped ${skippedMissing} missing files, but the preview listed ${listedMissing}`
		);
		importedSummaries.push(`${mig.tabLabel}(${rowCount} entity rows, ${skippedMissing} missing files skipped)`);
		await checkRouteHealth(page, `/migration (${mig.key} complete)`);
	}

	// Verify / loads 250+ movies
	await navSidebar(page, '/', 'Movies library');
	const movieCount = await pollUntil(
		'250+ movies loaded on /',
		async () => {
			const cards = await page.locator('main a[href^="/movies/"]').count();
			return cards >= 250 ? cards : false;
		},
		{ timeoutMs: 20000, intervalMs: 300 }
	);
	await checkRouteHealth(page, '/ (250+ movies)');

	// Verify /series loads 50+ series
	await navSidebar(page, '/series', 'Series library');
	const seriesCount = await pollUntil(
		'50+ series loaded on /series',
		async () => {
			const cards = await page.locator('main a[href^="/series/"]').count();
			return cards >= 50 ? cards : false;
		},
		{ timeoutMs: 20000, intervalMs: 300 }
	);
	await checkRouteHealth(page, '/series (50+ series)');

	// Verify /activity loads fast & paginates cleanly with 4,000+ history rows
	const t0 = Date.now();
	await navSidebar(page, '/activity', 'Activity');
	await page.locator('main table tbody tr').first().waitFor({ timeout: 15000 });
	const activityLoadMs = Date.now() - t0;
	assert(
		activityLoadMs < 15000,
		`Expected /activity to load fast, took ${activityLoadMs}ms`
	);

	const paginationText = (
		await page.locator('main').getByText(/Page\s+\d+\s+of\s+\d+\s+\(\d+\s+total\)/).first().textContent()
	)?.trim() || '';
	const totalMatch = paginationText.match(/\((\d+)\s+total\)/);
	const totalHistory = totalMatch ? Number.parseInt(totalMatch[1], 10) : 0;
	assert(
		totalHistory >= 4000,
		`Expected 4,000+ history rows after migration, got ${totalHistory} ("${paginationText}")`
	);

	// Paginate to Page 2 and confirm records change
	const page1FirstRow = (await page.locator('main table tbody tr').first().textContent()) || '';
	await page.getByRole('button', { name: /Next/i }).click();
	await page.locator('main').getByText(/Page\s+2\s+of\s+\d+/).waitFor({ timeout: 10000 });
	const page2FirstRow = (await page.locator('main table tbody tr').first().textContent()) || '';
	assert(
		page2FirstRow && page2FirstRow !== page1FirstRow,
		'Expected Page 2 history records to differ from Page 1'
	);
	await checkRouteHealth(page, '/activity (page 2)');

	return `${importedSummaries.join(', ')}; ${movieCount} movies, ${seriesCount} series, ${totalHistory} history rows (${activityLoadMs}ms)`;
}

// ---------------------------------------------------------------------------
// Journey 3 — End-to-End Movie Workflow
// ---------------------------------------------------------------------------

async function journey3MovieWorkflow(ctx) {
	const { page, state, qa } = ctx;
	const movieTitle = 'How to Rob a Bank';

	await qa.clearWebhooks();

	// Navigate to /add and search for "How to Rob a Bank"
	await navSidebar(page, '/add', 'Add media');
	await page
		.getByRole('tablist', { name: 'Media type' })
		.getByRole('tab', { name: 'Movies', exact: true })
		.click();

	await page.getByPlaceholder('Search for a film...').fill(movieTitle);
	await page.getByRole('button', { name: 'Search', exact: true }).click();

	// Find result card matching "How to Rob a Bank"
	const card = page
		.locator('main div.rounded-xl')
		.filter({ has: page.getByRole('heading', { name: new RegExp(escapeRegExp(movieTitle), 'i') }) })
		.first();
	await card.waitFor({ timeout: 15000 });

	// Add via modal (or open if somehow already present)
	const addBtn = card.getByRole('button', { name: /Add to library/i });
	if ((await addBtn.count()) > 0) {
		await addBtn.click();
		const dialog = page.locator('dialog[open]').first();
		await dialog.waitFor({ state: 'visible', timeout: 10000 });

		// Ensure preferred root folder & do NOT auto-search on add so we drive Interactive Search explicitly
		const rootSelect = dialog.locator('#add-root-folder');
		if ((await rootSelect.evaluate((el) => el.tagName)) === 'SELECT') {
			await selectPreferredOption(rootSelect, state.mediaDir);
		}
		const autoSearchBox = dialog.getByLabel('Start search for movie immediately on add');
		if (await autoSearchBox.isChecked()) {
			await autoSearchBox.uncheck();
		}

		await dialog.getByRole('button', { name: 'Add movie', exact: true }).click();
		await page.waitForURL(/\/movies\/\d+$/, { timeout: 15000 });
	} else {
		await card.getByRole('link', { name: /Open in library/i }).click();
		await page.waitForURL(/\/movies\/\d+$/, { timeout: 15000 });
	}

	await page
		.locator('main')
		.getByRole('heading', { name: new RegExp(escapeRegExp(movieTitle), 'i') })
		.waitFor({ timeout: 15000 });
	await waitForSkeletonsGone(page);
	const movieDetailUrl = page.url();
	await checkRouteHealth(page, movieDetailUrl);

	// Open Interactive Search modal
	await page.getByRole('button', { name: /Interactive search/i }).click();
	const searchDialog = page.locator('dialog[open]').first();
	await searchDialog.waitFor({ state: 'visible', timeout: 10000 });
	await searchDialog
		.getByText(new RegExp(`Interactive search:\\s*${escapeRegExp(movieTitle)}`, 'i'))
		.waitFor({ timeout: 10000 });

	// Wait for release rows and validate quality + CF score columns
	const releaseRows = searchDialog.locator('table tbody tr');
	await releaseRows.first().waitFor({ timeout: 20000 });
	const relCount = await releaseRows.count();
	assert(relCount > 0, `Expected at least 1 interactive search release for "${movieTitle}"`);

	const rowSummaries = await releaseRows.evaluateAll((trs) =>
		trs.map((tr) => {
			const tds = Array.from(tr.querySelectorAll('td'));
			return {
				title: tds[0]?.innerText?.trim() || '',
				indexerCol: tds[1]?.innerText?.trim() || '',
				quality: tds[2]?.innerText?.trim() || '',
				cfScore: tds[3]?.innerText?.trim() || '',
				status: tds[7]?.innerText?.trim() || ''
			};
		})
	);

	for (const r of rowSummaries) {
		assert(r.quality.length > 0, `Expected quality text on release row: ${JSON.stringify(r)}`);
		assert(
			/^[+-]?\d+$/.test(r.cfScore),
			`Expected numeric CF score on release row, got "${r.cfScore}"`
		);
	}

	// Pick best approved Usenet release (sent to SABnzbd) matching AMZN/DV/HDR10+
	let pickIdx = rowSummaries.findIndex(
		(r) =>
			/Approved/i.test(r.status) &&
			/usenet/i.test(r.indexerCol) &&
			/(AMZN|DV|HDR10\+|HDR10Plus)/i.test(r.title)
	);
	if (pickIdx < 0) {
		pickIdx = rowSummaries.findIndex(
			(r) => /Approved/i.test(r.status) && /usenet/i.test(r.indexerCol)
		);
	}
	if (pickIdx < 0) {
		pickIdx = rowSummaries.findIndex(
			(r) => /Approved/i.test(r.status) && /(AMZN|DV|HDR10\+|HDR10Plus)/i.test(r.title)
		);
	}
	if (pickIdx < 0) {
		pickIdx = rowSummaries.findIndex((r) => /Approved/i.test(r.status));
	}
	if (pickIdx < 0) pickIdx = 0;

	await releaseRows.nth(pickIdx).getByRole('button', { name: 'Grab', exact: true }).click();
	await searchDialog.waitFor({ state: 'hidden', timeout: 15000 });

	// Navigate to /queue and step SABnzbd through Downloading -> Extracting -> Moving -> Completed
	await navSidebar(page, '/queue', 'Download queue');

	const clickRefreshQueue = async () => {
		await page.getByRole('button', { name: /Refresh tracked downloads/i }).click();
		await sleep(600);
	};

	const movieFileRegex = /how[\s._-]*to[\s._-]*rob[\s._-]*a[\s._-]*bank/i;
	const movieQueueCard = page
		.locator('main div.rounded-xl')
		.filter({ hasText: movieFileRegex })
		.first();

	// Ensure download appears in queue
	await pollUntil(
		`queue item for "${movieTitle}" to appear`,
		async () => {
			if ((await movieQueueCard.count()) > 0) return true;
			await clickRefreshQueue();
			return (await movieQueueCard.count()) > 0;
		},
		{ timeoutMs: 20000, intervalMs: 1000 }
	);

	// Inspect SABnzbd slot to verify movie category survived Sonarr migration and compute 40% mbleft
	const sabSlot = await qa.inspectLatestSabSlot(state.sabUrl);
	assert(
		sabSlot && sabSlot.cat === 'movies',
		`Expected movie grab to land in SABnzbd category "movies" after Sonarr migration, got "${sabSlot?.cat}"`
	);
	const nzoId = sabSlot?.nzoId || undefined;
	const mbleft40 = sabSlot && sabSlot.mb > 0 ? Math.max(1, Math.round(sabSlot.mb * 0.4)) : 400;

	// Step 1: Downloading (40% left) -> assert progress bar & ETA visible
	await qa.sabAdvance({
		status: 'Downloading',
		mbleft: mbleft40,
		timeleft: '0:04:12',
		...(nzoId ? { nzoId } : {})
	});
	await pollUntil(
		'Downloading progress bar & ETA visible on /queue',
		async () => {
			await clickRefreshQueue();
			if ((await movieQueueCard.count()) === 0) return false;
			const text = (await movieQueueCard.textContent()) || '';
			const hasPct = /\d+%/.test(text);
			const hasEta = /ETA\s+\S+/i.test(text);
			const barVisible = (await movieQueueCard.locator('div[style*="width:"]').count()) > 0;
			return hasPct && hasEta && barVisible;
		},
		{ timeoutMs: 15000, intervalMs: 1000 }
	);

	// Step 2: Extracting with actionLine -> assert Unpacking status pill & detail text visible
	const actionLine = 'Unpacking: 42/100 files';
	await qa.sabAdvance({
		status: 'Extracting',
		actionLine,
		mbleft: 0,
		timeleft: '0:00:00',
		...(nzoId ? { nzoId } : {})
	});
	await pollUntil(
		'Unpacking status pill & actionLine visible on /queue',
		async () => {
			await clickRefreshQueue();
			if ((await movieQueueCard.count()) === 0) return false;
			const text = (await movieQueueCard.textContent()) || '';
			return text.includes('Unpacking') && text.includes(actionLine);
		},
		{ timeoutMs: 15000, intervalMs: 1000 }
	);

	// Step 3: Moving -> assert Moving pill visible
	await qa.sabAdvance({
		status: 'Moving',
		actionLine: 'Moving files...',
		mbleft: 0,
		timeleft: '0:00:00',
		...(nzoId ? { nzoId } : {})
	});
	await pollUntil(
		'Moving status pill visible on /queue',
		async () => {
			await clickRefreshQueue();
			if ((await movieQueueCard.count()) === 0) return false;
			const text = (await movieQueueCard.textContent()) || '';
			return text.includes('Moving');
		},
		{ timeoutMs: 15000, intervalMs: 1000 }
	);

	// Step 4: Completed -> refresh tracked downloads -> wait for import
	await qa.sabAdvance({
		status: 'Completed',
		mbleft: 0,
		...(nzoId ? { nzoId } : {})
	});
	await clickRefreshQueue();

	const organizedMovieFile = await pollUntil(
		`organized "${movieTitle}" movie file on disk`,
		async () => {
			const files = await qa.getFiles();
			const matches = findOrganizedMediaFiles(files, movieFileRegex, state.mediaDir);
			if (matches.length > 0) return matches[0];
			await clickRefreshQueue();
			return false;
		},
		{ timeoutMs: 30000, intervalMs: 1200 }
	);

	// Assert ONLY matched CFs (AMZN/DV/HDR10Plus, never NF/ATVP/HBO)
	const movieBasename = path.basename(organizedMovieFile);
	assert(
		/(AMZN|DV|HDR10Plus)/i.test(movieBasename),
		`Expected matched CFs (AMZN/DV/HDR10Plus) in organized movie filename, got "${movieBasename}"`
	);
	assert(
		!/(^|[\s._\-\[\(])(NF|ATVP|HBO)([\s._\-\]\)]|$)/i.test(movieBasename),
		`Forbidden unmatched streaming CF (NF/ATVP/HBO) leaked into filename: "${movieBasename}"`
	);

	// Reload /movies/[id] and assert real ffprobe MediaInfo displays
	await page.goto(movieDetailUrl, { waitUntil: 'networkidle' });
	await page
		.locator('main')
		.getByRole('heading', { name: new RegExp(escapeRegExp(movieTitle), 'i') })
		.waitFor({ timeout: 15000 });
	await waitForSkeletonsGone(page);
	await checkRouteHealth(page, `${movieDetailUrl} (imported)`);

	assert(
		(await page.locator('main').getByText('No movie file on disk').count()) === 0,
		'Expected movie file to be displayed after import'
	);

	const mediaInfo = await page.evaluate(() => {
		const dts = Array.from(document.querySelectorAll('main section dl dt'));
		const map = {};
		for (const dt of dts) {
			const key = dt.textContent?.trim() || '';
			const dd = dt.parentElement?.querySelector('dd');
			map[key] = dd?.textContent?.trim() || '';
		}
		return map;
	});
	assert(
		mediaInfo.Video && mediaInfo.Video !== '-',
		`Expected real ffprobe Video MediaInfo on movie detail page, got ${JSON.stringify(mediaInfo)}`
	);
	assert(
		mediaInfo.Audio && mediaInfo.Audio !== '-',
		`Expected real ffprobe Audio MediaInfo on movie detail page, got ${JSON.stringify(mediaInfo)}`
	);
	assert(
		mediaInfo.Size && mediaInfo.Size !== '0 B',
		`Expected non-zero movie file Size on detail page, got ${JSON.stringify(mediaInfo)}`
	);

	// Check GET /_qa/webhooks for movie Download event
	const movieWebhook = await pollUntil(
		`movie Download webhook for "${movieTitle}"`,
		async () => {
			const hooks = await qa.getWebhooks();
			for (const h of hooks) {
				const payload = extractWebhookPayload(h);
				if (!payload) continue;
				const evType = String(payload.eventType || '');
				const title = String(payload.movie?.title || '');
				if (/^Download$/i.test(evType) && movieFileRegex.test(title)) {
					return payload;
				}
			}
			return false;
		},
		{ timeoutMs: 10000, intervalMs: 400 }
	);
	assert(movieWebhook.movie, 'Expected movie object in Download webhook payload');

	// Edit movie modal & save
	await page.getByRole('button', { name: 'Edit', exact: true }).click();
	const editDialog = page.locator('dialog[open]').first();
	await editDialog.waitFor({ state: 'visible', timeout: 10000 });
	const availSelect = editDialog.locator('#edit-avail');
	const prevAvail = await availSelect.inputValue();
	const nextAvail = prevAvail === 'released' ? 'inCinemas' : 'released';
	await availSelect.selectOption(nextAvail);
	await editDialog.getByRole('button', { name: 'Save changes', exact: true }).click();
	await editDialog.waitFor({ state: 'hidden', timeout: 10000 });

	// Re-open Edit modal briefly to confirm saved value persisted
	await page.getByRole('button', { name: 'Edit', exact: true }).click();
	await editDialog.waitFor({ state: 'visible', timeout: 10000 });
	assert(
		(await editDialog.locator('#edit-avail').inputValue()) === nextAvail,
		`Expected edited minimumAvailability "${nextAvail}" to persist`
	);
	await editDialog.getByRole('button', { name: 'Cancel', exact: true }).click();
	await editDialog.waitFor({ state: 'hidden', timeout: 10000 });

	// Delete movie (deleteFiles=true + import exclusion) via UI & verify removed from disk
	await page.getByRole('button', { name: 'Delete', exact: true }).click();
	const deleteDialog = page.locator('dialog[open]').first();
	await deleteDialog.waitFor({ state: 'visible', timeout: 10000 });
	await deleteDialog.getByLabel('Delete movie folder and files from disk').check();
	await deleteDialog.getByLabel('Prevent re-adding via import lists (exclusion)').check();
	await deleteDialog.getByRole('button', { name: 'Delete movie', exact: true }).click();

	await page.waitForURL((url) => url.pathname === '/', { timeout: 15000 });
	await page.locator('main').getByRole('heading', { name: 'Movies library' }).waitFor({ timeout: 15000 });

	await pollUntil(
		`deleted movie file "${movieBasename}" removed from disk`,
		async () => {
			const files = await qa.getFiles();
			return findOrganizedMediaFiles(files, movieFileRegex, state.mediaDir).length === 0;
		},
		{ timeoutMs: 10000, intervalMs: 400 }
	);

	return `Grabbed, stepped SAB (Downloading/Unpacking/Moving/Completed), imported "${movieBasename}", verified ffprobe (${mediaInfo.Video} / ${mediaInfo.Audio}), webhook, edit & delete`;
}

// ---------------------------------------------------------------------------
// Journey 4 — End-to-End TV Series Workflow
// ---------------------------------------------------------------------------

async function journey4SeriesWorkflow(ctx) {
	const { page, state, qa } = ctx;
	const seriesTitle = 'Severance';

	await qa.clearWebhooks();

	// Navigate to /add -> switch to TV tab -> search "Severance" -> Add
	await navSidebar(page, '/add', 'Add media');
	await page
		.getByRole('tablist', { name: 'Media type' })
		.getByRole('tab', { name: 'TV series', exact: true })
		.click();
	await page.getByPlaceholder('Search for a TV series...').waitFor({ timeout: 10000 });
	await page.getByPlaceholder('Search for a TV series...').fill(seriesTitle);
	await page.getByRole('button', { name: 'Search', exact: true }).click();

	const card = page
		.locator('main div.rounded-xl')
		.filter({ has: page.getByRole('heading', { name: new RegExp(`^${escapeRegExp(seriesTitle)}\\b`, 'i') }) })
		.first();
	await card.waitFor({ timeout: 15000 });

	const addBtn = card.getByRole('button', { name: /Add to library/i });
	if ((await addBtn.count()) > 0) {
		await addBtn.click();
		const dialog = page.locator('dialog[open]').first();
		await dialog.waitFor({ state: 'visible', timeout: 10000 });

		const rootSelect = dialog.locator('#add-tv-root');
		if ((await rootSelect.evaluate((el) => el.tagName)) === 'SELECT') {
			await selectPreferredOption(rootSelect, state.mediaDir);
		}
		const autoSearchBox = dialog.getByLabel('Search for missing episodes on add');
		if (await autoSearchBox.isChecked()) {
			await autoSearchBox.uncheck();
		}

		await dialog.getByRole('button', { name: 'Add series', exact: true }).click();
		await page.waitForURL(/\/series\/\d+$/, { timeout: 15000 });
	} else {
		await card.getByRole('link', { name: /Open in library/i }).click();
		await page.waitForURL(/\/series\/\d+$/, { timeout: 15000 });
	}

	await page
		.locator('main')
		.getByRole('heading', { name: new RegExp(escapeRegExp(seriesTitle), 'i') })
		.waitFor({ timeout: 15000 });
	await waitForSkeletonsGone(page);
	const seriesDetailUrl = page.url();
	await checkRouteHealth(page, seriesDetailUrl);

	await page.locator('main').getByText('Seasons & episodes').waitFor({ timeout: 10000 });

	// Ensure Season 1 (or first regular season) is expanded
	const season1Toggle = page.getByRole('button', { name: 'Season 1', exact: true });
	if ((await season1Toggle.count()) > 0) {
		if ((await season1Toggle.getAttribute('aria-expanded')) !== 'true') {
			await season1Toggle.click();
			await sleep(200);
		}
	}

	// Toggle episode monitoring off & back on
	const epMonBtn = page
		.locator('main table tbody tr')
		.first()
		.locator('button[aria-label^="Unmonitor "], button[aria-label^="Monitor "]')
		.first();
	await epMonBtn.waitFor({ timeout: 10000 });
	const beforeEpLabel = await epMonBtn.getAttribute('aria-label');
	await epMonBtn.click();
	await pollUntil(
		'episode monitor aria-label to toggle',
		async () => (await epMonBtn.getAttribute('aria-label')) !== beforeEpLabel,
		{ timeoutMs: 10000, intervalMs: 200 }
	);
	await epMonBtn.click();
	await pollUntil(
		'episode monitor aria-label to restore',
		async () => (await epMonBtn.getAttribute('aria-label')) === beforeEpLabel,
		{ timeoutMs: 10000, intervalMs: 200 }
	);

	// Toggle season monitoring off & back on (leave monitored!)
	const seasonMonBtn = page
		.locator('main button[aria-label^="Unmonitor Season"], main button[aria-label^="Monitor Season"]')
		.first();
	await seasonMonBtn.waitFor({ timeout: 10000 });
	const beforeSeasonLabel = await seasonMonBtn.getAttribute('aria-label');
	await seasonMonBtn.click();
	await pollUntil(
		'season monitor aria-label to toggle',
		async () => (await seasonMonBtn.getAttribute('aria-label')) !== beforeSeasonLabel,
		{ timeoutMs: 10000, intervalMs: 200 }
	);
	// Make sure season ends up monitored
	if ((await seasonMonBtn.getAttribute('aria-label'))?.startsWith('Monitor ')) {
		await seasonMonBtn.click();
		await pollUntil(
			'season monitor to be enabled',
			async () => (await seasonMonBtn.getAttribute('aria-label'))?.startsWith('Unmonitor '),
			{ timeoutMs: 10000, intervalMs: 200 }
		);
	}

	// Trigger season Interactive Search and grab season pack
	const interactiveButtons = page.getByRole('button', { name: 'Interactive search', exact: true });
	const seasonBtnCount = await interactiveButtons.count();
	assert(seasonBtnCount > 0, 'Expected at least one season Interactive search button');

	// Prefer Season 1 container's Interactive search button first, then fall back to other seasons
	const season1Card = page
		.locator('main section div.rounded-xl')
		.filter({ has: page.getByRole('button', { name: 'Season 1', exact: true }) })
		.first();

	const candidateButtons = [];
	if ((await season1Card.count()) > 0) {
		candidateButtons.push(season1Card.getByRole('button', { name: 'Interactive search', exact: true }));
	}
	for (let i = 0; i < seasonBtnCount; i += 1) {
		candidateButtons.push(interactiveButtons.nth(i));
	}

	let grabbedSeasonPack = '';
	for (const btn of candidateButtons) {
		await btn.click();
		const dialog = page.locator('dialog[open]').first();
		await dialog.waitFor({ state: 'visible', timeout: 10000 });

		// Wait until loading spinner finishes
		await pollUntil(
			'season interactive search results or empty state',
			async () => {
				const rows = await dialog.locator('table tbody tr').count();
				const empty = await dialog.getByText('No matching releases returned').count();
				return rows > 0 || empty > 0;
			},
			{ timeoutMs: 20000, intervalMs: 250 }
		);

		const rows = dialog.locator('table tbody tr');
		const count = await rows.count();
		if (count === 0) {
			await page.keyboard.press('Escape');
			await dialog.waitFor({ state: 'hidden', timeout: 5000 });
			continue;
		}

		const items = await rows.evaluateAll((trs) =>
			trs.map((tr) => {
				const tds = Array.from(tr.querySelectorAll('td'));
				return {
					title: tds[0]?.innerText?.trim() || '',
					indexerCol: tds[1]?.innerText?.trim() || '',
					status: tds[7]?.innerText?.trim() || ''
				};
			})
		);

		const isSeasonPack = (title) =>
			/\bS\d{2}(?!E\d{2})\b|Season\s*\d+|Complete/i.test(title) && !/S\d{2}E\d{2}/i.test(title);

		let idx = items.findIndex(
			(it) => /Approved/i.test(it.status) && /usenet/i.test(it.indexerCol) && isSeasonPack(it.title)
		);
		if (idx < 0) {
			idx = items.findIndex((it) => /Approved/i.test(it.status) && isSeasonPack(it.title));
		}
		if (idx < 0) {
			idx = items.findIndex((it) => /Approved/i.test(it.status) && /usenet/i.test(it.indexerCol));
		}
		if (idx < 0) idx = items.findIndex((it) => /Approved/i.test(it.status));
		if (idx < 0) idx = 0;

		grabbedSeasonPack = items[idx].title.split('\n')[0];
		await rows.nth(idx).getByRole('button', { name: 'Grab', exact: true }).click();
		await dialog.waitFor({ state: 'hidden', timeout: 15000 });
		break;
	}
	assert(grabbedSeasonPack.length > 0, `Could not find any season pack release to grab for "${seriesTitle}"`);

	// Navigate to /queue, advance SABnzbd (seasonPack: true, Completed), refresh queue
	await navSidebar(page, '/queue', 'Download queue');

	const clickRefreshQueue = async () => {
		await page.getByRole('button', { name: /Refresh tracked downloads/i }).click();
		await sleep(600);
	};

	await clickRefreshQueue();
	const sabSlot = await qa.inspectLatestSabSlot(state.sabUrl);
	assert(
		sabSlot && sabSlot.cat === 'tv-sonarr',
		`Expected TV grab to land in SABnzbd category "tv-sonarr", got "${sabSlot?.cat}"`
	);
	const nzoId = sabSlot?.nzoId || undefined;

	await qa.sabAdvance({
		status: 'Completed',
		seasonPack: true,
		mbleft: 0,
		...(nzoId ? { nzoId } : {})
	});
	await clickRefreshQueue();

	// Wait for organized Severance episode files on disk via GET /_qa/files
	const severanceRegex = /severance/i;
	const episodeFiles = await pollUntil(
		`organized "${seriesTitle}" episode files on disk`,
		async () => {
			const files = await qa.getFiles();
			const matches = findOrganizedMediaFiles(files, severanceRegex, state.mediaDir);
			if (matches.length > 0) return matches;
			await clickRefreshQueue();
			return false;
		},
		{ timeoutMs: 30000, intervalMs: 1200 }
	);

	// Assert no Sample imported & ONLY matched CF [ATVP] in filename
	for (const filePath of episodeFiles) {
		const base = path.basename(filePath);
		assert(!/sample/i.test(base), `Sample file should never be imported: "${filePath}"`);
		assert(
			/\[ATVP\]|\bATVP\b/i.test(base),
			`Expected matched CF [ATVP] in organized episode filename, got "${base}"`
		);
		assert(
			!/(^|[\s._\-\[\(])(AMZN|NF|HBO|DSNP)([\s._\-\]\)]|$)/i.test(base),
			`Forbidden unmatched streaming CF leaked into episode filename: "${base}"`
		);
	}

	// Verify episodes show imported on /series/[id]
	await page.goto(seriesDetailUrl, { waitUntil: 'networkidle' });
	await page
		.locator('main')
		.getByRole('heading', { name: new RegExp(escapeRegExp(seriesTitle), 'i') })
		.waitFor({ timeout: 15000 });
	await waitForSkeletonsGone(page);
	await checkRouteHealth(page, `${seriesDetailUrl} (imported)`);

	const progressText =
		(await page.locator('main').getByText(/\d+\s*\/\s*\d+\s+episodes/).first().textContent())?.trim() ||
		'';
	const progMatch = progressText.match(/(\d+)\s*\/\s*(\d+)\s+episodes/);
	const haveEps = progMatch ? Number.parseInt(progMatch[1], 10) : 0;
	assert(
		haveEps >= 1,
		`Expected imported episodes count >= 1 on /series/[id], got "${progressText}"`
	);

	// Check GET /_qa/webhooks for series + episodes payload
	const tvWebhook = await pollUntil(
		`TV webhook with series + episodes for "${seriesTitle}"`,
		async () => {
			const hooks = await qa.getWebhooks();
			for (const h of hooks) {
				const payload = extractWebhookPayload(h);
				if (!payload) continue;
				const title = String(payload.series?.title || '');
				const eps = payload.episodes;
				if (severanceRegex.test(title) && Array.isArray(eps) && eps.length > 0) {
					return payload;
				}
			}
			return false;
		},
		{ timeoutMs: 10000, intervalMs: 400 }
	);
	assert(
		tvWebhook.series && Array.isArray(tvWebhook.episodes) && tvWebhook.episodes.length > 0,
		'Expected webhook payload with series and non-empty episodes array'
	);

	// Test Rescan via UI
	await page.getByRole('button', { name: 'Rescan', exact: true }).click();
	await page.getByText(/Rescan disk queued/i).first().waitFor({ timeout: 10000 });

	// Delete series (with deleteFiles=true) via UI and verify cleanup
	await page.getByRole('button', { name: 'Delete', exact: true }).click();
	const deleteDialog = page.locator('dialog[open]').first();
	await deleteDialog.waitFor({ state: 'visible', timeout: 10000 });
	await deleteDialog.getByLabel('Delete series folder and episode files from disk').check();
	await deleteDialog.getByRole('button', { name: 'Delete series', exact: true }).click();

	await page.waitForURL((url) => url.pathname === '/series', { timeout: 15000 });
	await page.locator('main').getByRole('heading', { name: 'Series library' }).waitFor({ timeout: 15000 });

	await pollUntil(
		`deleted "${seriesTitle}" episode files removed from disk`,
		async () => {
			const files = await qa.getFiles();
			return findOrganizedMediaFiles(files, severanceRegex, state.mediaDir).length === 0;
		},
		{ timeoutMs: 10000, intervalMs: 400 }
	);

	return `Imported ${episodeFiles.length} episode(s) with [ATVP] & no Sample, verified webhook (${tvWebhook.episodes.length} eps), Rescan & Delete`;
}

// ---------------------------------------------------------------------------
// Journey 5 — Manual Import UI (/manual-import)
// ---------------------------------------------------------------------------

async function journey5ManualImport(ctx) {
	const { page, state, qa } = ctx;
	const dropFilename = 'Arrival.2016.1080p.WEB-DL-QA.mkv';

	// Drop video file via QA sandbox control API
	const dropRes = await qa.manualDrop({ filename: dropFilename, subdir: 'manual' });
	const droppedFolder =
		dropRes?.folder ||
		dropRes?.dir ||
		dropRes?.directory ||
		(dropRes?.path ? path.dirname(dropRes.path) : path.join(state.mediaDir || '/tmp', 'manual'));
	assert(droppedFolder, `Expected dropped folder path from /_qa/manual/drop, got ${JSON.stringify(dropRes)}`);

	// Ensure "Arrival" (2016) exists in library via /add
	await navSidebar(page, '/add', 'Add media');
	await page
		.getByRole('tablist', { name: 'Media type' })
		.getByRole('tab', { name: 'Movies', exact: true })
		.click();
	await page.getByPlaceholder('Search for a film...').fill('Arrival');
	await page.getByRole('button', { name: 'Search', exact: true }).click();

	// Prefer Arrival 2016 card
	let card = page
		.locator('main div.rounded-xl')
		.filter({ hasText: /Arrival/i })
		.filter({ hasText: /2016/ })
		.first();
	if ((await card.count()) === 0) {
		card = page
			.locator('main div.rounded-xl')
			.filter({ has: page.getByRole('heading', { name: /\bArrival\b/i }) })
			.first();
	}
	await card.waitFor({ timeout: 15000 });

	const addBtn = card.getByRole('button', { name: /Add to library/i });
	if ((await addBtn.count()) > 0) {
		await addBtn.click();
		const dialog = page.locator('dialog[open]').first();
		await dialog.waitFor({ state: 'visible', timeout: 10000 });

		const rootSelect = dialog.locator('#add-root-folder');
		if ((await rootSelect.evaluate((el) => el.tagName)) === 'SELECT') {
			await selectPreferredOption(rootSelect, state.mediaDir);
		}
		const autoSearchBox = dialog.getByLabel('Start search for movie immediately on add');
		if (await autoSearchBox.isChecked()) {
			await autoSearchBox.uncheck();
		}

		await dialog.getByRole('button', { name: 'Add movie', exact: true }).click();
		await page.waitForURL(/\/movies\/\d+$/, { timeout: 15000 });
	}

	// Navigate to /manual-import, scan dropped folder, select & import via UI
	await navSidebar(page, '/manual-import', 'Manual import');

	await page
		.getByPlaceholder('/downloads/completed/Movie.Title.2024.2160p')
		.fill(droppedFolder);
	await page.getByRole('button', { name: 'Scan folder', exact: true }).click();

	const fileRow = page
		.locator('main table tbody tr')
		.filter({ hasText: dropFilename })
		.first();
	await fileRow.waitFor({ timeout: 15000 });

	// If not auto-matched, select Arrival in dropdown
	const movieSelect = fileRow.locator('select');
	if ((await movieSelect.inputValue()) === '0') {
		const arrivalOptionVal = await movieSelect.locator('option').evaluateAll((opts) => {
			const match2016 = opts.find((o) => /Arrival\s*\(2016\)/i.test(o.textContent || ''));
			if (match2016) return match2016.value;
			const anyArrival = opts.find((o) => /Arrival/i.test(o.textContent || ''));
			return anyArrival ? anyArrival.value : '0';
		});
		assert(arrivalOptionVal !== '0', 'Could not find Arrival option in Manual Import dropdown');
		await movieSelect.selectOption(arrivalOptionVal);
	}

	const rowCheckbox = fileRow.locator('input[type="checkbox"]');
	if (!(await rowCheckbox.isChecked())) {
		await rowCheckbox.check();
	}

	await checkRouteHealth(page, '/manual-import (scanned)');

	// Trigger import via UI
	await page.getByRole('button', { name: /Import selected/i }).click();
	await page.getByText(/Imported \d+ file/i).first().waitFor({ timeout: 15000 });

	// Verify organized Arrival file exists on disk
	const importedFile = await pollUntil(
		'organized Arrival movie file on disk after manual import',
		async () => {
			const files = await qa.getFiles();
			const matches = findOrganizedMediaFiles(files, /arrival/i, state.mediaDir);
			return matches.length > 0 ? matches[0] : false;
		},
		{ timeoutMs: 15000, intervalMs: 400 }
	);

	return `Scanned "${droppedFolder}" and manually imported -> "${path.basename(importedFile)}"`;
}

// ---------------------------------------------------------------------------
// Journey 6 — Prowlarr Unified Search & Torznab Proxy (/search + /prowlarr/all/api)
// ---------------------------------------------------------------------------

async function journey6SearchAndTorznab(ctx) {
	const { page, state, qa } = ctx;

	await navSidebar(page, '/search', 'Indexer search');
	await page.locator('main').getByText('/prowlarr/all/api').first().waitFor({ timeout: 10000 });

	await page.getByPlaceholder('Search releases across indexers...').fill('Dune');
	await page.getByRole('button', { name: 'Search', exact: true }).click();

	// Wait for the search query spinner to finish before inspecting the search results table
	// (distinct from the Indexer stats table rendered at the bottom of the page).
	const spinner = page.locator('main').getByText('Querying configured indexers...');
	await spinner.waitFor({ state: 'hidden', timeout: 20000 }).catch(() => {});

	const resultsTable = page
		.locator('main table')
		.filter({ has: page.locator('th', { hasText: /Title|Release/i }) })
		.first();
	await resultsTable.locator('tbody tr').first().waitFor({ timeout: 20000 });
	const resultCount = await resultsTable.locator('tbody tr').count();
	assert(resultCount > 0, 'Expected at least 1 search result for "Dune" on /search');

	const firstTitle = (await resultsTable.locator('tbody tr td').first().textContent())?.trim() || '';
	assert(/dune/i.test(firstTitle), `Expected search result matching "Dune", got "${firstTitle}"`);
	await checkRouteHealth(page, '/search (Dune results)');

	// Resolve active Telecine API key (handles key preservation during Journey 2 migration)
	const activeApiKey = await (async () => {
		const hostKey = await page.evaluate(async () => {
			try {
				const res = await fetch('/api/v3/config/host', { credentials: 'same-origin' });
				if (!res.ok) return '';
				const data = await res.json();
				return data?.apiKey || '';
			} catch {
				return '';
			}
		});
		if (hostKey) return hostKey;
		const localKey = await page.evaluate(() => window.localStorage.getItem('telecine_api_key') || '');
		if (localKey) return localKey;
		const freshState = await qa.getState();
		return freshState.apiKey || state.apiKey;
	})();
	assert(activeApiKey, 'Could not determine active Telecine API key for Torznab proxy check');

	// Verify /prowlarr/all/api?t=caps&apikey=...
	const capsRes = await fetch(
		`${state.telecineUrl}/prowlarr/all/api?t=caps&apikey=${encodeURIComponent(activeApiKey)}`
	);
	const capsXml = await capsRes.text();
	assert(capsRes.status === 200, `Expected 200 from Torznab caps, got ${capsRes.status}`);
	assert(
		/<caps[\s>]/i.test(capsXml) && /<\/caps>/i.test(capsXml),
		`Expected valid <caps> XML from /prowlarr/all/api?t=caps, got: ${capsXml.slice(0, 200)}`
	);

	// Verify /prowlarr/all/api?t=movie&q=Dune&apikey=...
	const movieRes = await fetch(
		`${state.telecineUrl}/prowlarr/all/api?t=movie&q=Dune&apikey=${encodeURIComponent(activeApiKey)}`
	);
	const movieXml = await movieRes.text();
	assert(movieRes.status === 200, `Expected 200 from Torznab movie search, got ${movieRes.status}`);
	assert(
		/<rss[\s>]/i.test(movieXml) && /<channel[\s>]/i.test(movieXml) && /<\/rss>/i.test(movieXml),
		`Expected valid <rss><channel> XML from Torznab movie search, got: ${movieXml.slice(0, 200)}`
	);
	assert(
		/<item[\s>]/i.test(movieXml) && /dune/i.test(movieXml),
		`Expected Dune <item> entries in Torznab movie XML, got: ${movieXml.slice(0, 300)}`
	);

	return `${resultCount} UI results for "Dune"; verified Torznab caps & movie XML proxy`;
}

// ---------------------------------------------------------------------------
// Journey 7 — Calendar, Activity Pagination & Blocklist
// ---------------------------------------------------------------------------

async function journey7CalendarActivityBlocklist(ctx) {
	const { page } = ctx;

	// 1. Visit /calendar and assert renders cleanly in both Week and Month views
	await navSidebar(page, '/calendar', 'Calendar');
	await page
		.getByRole('tablist', { name: 'Calendar view' })
		.getByRole('tab', { name: 'Month', exact: true })
		.click();
	await waitForSkeletonsGone(page);
	await checkRouteHealth(page, '/calendar (Month)');
	await page
		.getByRole('tablist', { name: 'Calendar view' })
		.getByRole('tab', { name: 'Week', exact: true })
		.click();
	await waitForSkeletonsGone(page);
	await checkRouteHealth(page, '/calendar (Week)');

	// 2. Visit /activity -> paginate to Page 2 on Movies & TV history tabs -> verify records change
	await navSidebar(page, '/activity', 'Activity');
	const mediaTabs = page.getByRole('tablist', { name: 'Media filter' });

	const verifyPaginationForTab = async (tabLabel) => {
		await mediaTabs.getByRole('tab', { name: tabLabel, exact: true }).click();
		await waitForSkeletonsGone(page);

		// Reset to Page 1 if currently on another page
		const prevBtn = page.getByRole('button', { name: /Prev/i });
		while ((await prevBtn.count()) > 0 && (await prevBtn.isEnabled())) {
			await prevBtn.click();
			await waitForSkeletonsGone(page);
			await sleep(200);
		}

		await page.locator('main table tbody tr').first().waitFor({ timeout: 10000 });
		const page1Rows = await page
			.locator('main table tbody tr')
			.evaluateAll((trs) => trs.map((tr) => tr.textContent?.trim() || ''));
		assert(page1Rows.length > 0, `Expected ${tabLabel} history rows on Page 1`);

		const nextBtn = page.getByRole('button', { name: /Next/i });
		assert(
			await nextBtn.isEnabled(),
			`Expected Next button enabled for ${tabLabel} history pagination`
		);
		await nextBtn.click();
		await page.locator('main').getByText(/Page\s+2\s+of\s+\d+/).waitFor({ timeout: 10000 });
		await waitForSkeletonsGone(page);

		const page2Rows = await page
			.locator('main table tbody tr')
			.evaluateAll((trs) => trs.map((tr) => tr.textContent?.trim() || ''));
		assert(page2Rows.length > 0, `Expected ${tabLabel} history rows on Page 2`);
		assert(
			page2Rows[0] !== page1Rows[0] || JSON.stringify(page2Rows) !== JSON.stringify(page1Rows),
			`Expected ${tabLabel} history Page 2 rows to differ from Page 1`
		);
		await checkRouteHealth(page, `/activity (${tabLabel} page 2)`);
	};

	await verifyPaginationForTab('Movies');
	await verifyPaginationForTab('TV');

	// 3. Check Blocklist tab renders cleanly
	await page.getByRole('tab', { name: /Blocklist/i }).click();
	await waitForSkeletonsGone(page);
	await pollUntil(
		'Blocklist tab content to render',
		async () => {
			const hasTable = (await page.locator('main table').count()) > 0;
			const hasEmpty = (await page.locator('main').getByText('Blocklist is empty.').count()) > 0;
			return hasTable || hasEmpty;
		},
		{ timeoutMs: 10000, intervalMs: 200 }
	);
	await checkRouteHealth(page, '/activity (Blocklist)');

	// 4. Grab a release from a library movie and remove+blocklist it from /queue UI
	await navSidebar(page, '/', 'Movies library');
	const searchInput = page.getByPlaceholder(/Search library/i);

	// Prefer Dune or Arrival if present, otherwise first available movie
	let grabbedTitle = '';
	const candidateQueries = ['Dune', 'Arrival', ''];

	for (const q of candidateQueries) {
		await searchInput.fill(q);
		await sleep(200);
		const movieLinks = page.locator('main a[href^="/movies/"]');
		const count = await movieLinks.count();
		if (count === 0) continue;

		await movieLinks.first().click();
		await page.waitForURL(/\/movies\/\d+$/, { timeout: 15000 });
		await waitForSkeletonsGone(page);

		await page.getByRole('button', { name: /Interactive search/i }).click();
		const dialog = page.locator('dialog[open]').first();
		await dialog.waitFor({ state: 'visible', timeout: 10000 });

		await pollUntil(
			'Interactive search releases or empty state',
			async () => {
				const rows = await dialog.locator('table tbody tr').count();
				const empty = await dialog.getByText('No matching releases returned').count();
				return rows > 0 || empty > 0;
			},
			{ timeoutMs: 20000, intervalMs: 250 }
		);

		const rows = dialog.locator('table tbody tr');
		if ((await rows.count()) > 0) {
			grabbedTitle = (await rows.first().locator('td').first().locator('div').first().textContent())?.trim() || '';
			await rows.first().getByRole('button', { name: 'Grab', exact: true }).click();
			await dialog.waitFor({ state: 'hidden', timeout: 15000 });
			break;
		}

		// Close modal & try next candidate movie
		await page.keyboard.press('Escape');
		await dialog.waitFor({ state: 'hidden', timeout: 5000 });
		await navSidebar(page, '/', 'Movies library');
	}
	assert(grabbedTitle.length > 0, 'Could not grab any movie release for Journey 7 blocklist test');

	// Navigate to /queue and remove+blocklist the grabbed item
	await navSidebar(page, '/queue', 'Download queue');

	const queueCard = page
		.locator('main div.rounded-xl')
		.filter({ hasText: grabbedTitle })
		.first();

	const fallbackCard = page
		.locator('main div.rounded-xl')
		.filter({ has: page.getByRole('button', { name: 'Blocklist', exact: true }) })
		.first();

	const targetCard = await pollUntil(
		`queue item "${grabbedTitle}" to appear on /queue`,
		async () => {
			if ((await queueCard.count()) > 0) return queueCard;
			if ((await fallbackCard.count()) > 0) return fallbackCard;
			await page.getByRole('button', { name: /Refresh tracked downloads/i }).click();
			await sleep(600);
			if ((await queueCard.count()) > 0) return queueCard;
			if ((await fallbackCard.count()) > 0) return fallbackCard;
			return false;
		},
		{ timeoutMs: 20000, intervalMs: 1000 }
	);

	// Capture actual displayed release title on queue card in case of minor normalization
	const queueReleaseTitle =
		(await targetCard.locator('.font-mono').first().textContent())?.trim() || grabbedTitle;

	await targetCard.getByRole('button', { name: 'Blocklist', exact: true }).click();
	await page.getByText(/Removed & blocklisted/i).first().waitFor({ timeout: 10000 });

	// 5. Verify it appears in /activity Blocklist and delete it via UI
	await navSidebar(page, '/activity', 'Activity');
	await page.getByRole('tab', { name: /Blocklist/i }).click();
	await waitForSkeletonsGone(page);

	const blocklistRow = page
		.locator('main table tbody tr')
		.filter({ hasText: queueReleaseTitle })
		.first();
	await blocklistRow.waitFor({ timeout: 15000 });

	await blocklistRow.getByRole('button', { name: /Remove/i }).click();
	await page.getByText(/Removed from blocklist/i).first().waitFor({ timeout: 10000 });

	await pollUntil(
		`blocklist row "${queueReleaseTitle}" removed from UI`,
		async () => (await blocklistRow.count()) === 0,
		{ timeoutMs: 10000, intervalMs: 250 }
	);
	await checkRouteHealth(page, '/activity (Blocklist after delete)');

	return `Calendar clean; Movies & TV history paginated; blocklisted & removed "${queueReleaseTitle}"`;
}

// ---------------------------------------------------------------------------
// Journey 8 — Settings CRUD & Persistence Across Restart (/settings)
// ---------------------------------------------------------------------------

async function journey8SettingsAndRestart(ctx) {
	const { page, state, qa, errors } = ctx;

	await navSidebar(page, '/settings', 'Settings');

	// 1. Edit Naming config and verify live example preview updates
	await page.getByRole('tab', { name: 'Media & naming', exact: true }).click();
	const fileFormatInput = page.locator('#naming-file');
	const colonSelect = page.locator('#naming-colon');
	await fileFormatInput.waitFor({ timeout: 10000 });
	await checkRouteHealth(page, '/settings (Media & naming)');

	const filePreviewSpan = page
		.locator('main p', { hasText: 'File preview:' })
		.locator('span')
		.first();
	await filePreviewSpan.waitFor({ timeout: 10000 });
	const beforePreview = (await filePreviewSpan.textContent())?.trim() || '';

	const currentFormat = await fileFormatInput.inputValue();
	const targetFormat = currentFormat.includes('[{Quality Full}]')
		? '{Movie Title} ({Release Year}) - {Quality Title} [{Custom Formats}]'
		: '{Movie Title} ({Release Year}) [{Quality Full}] [{Custom Formats}]';

	const currentColon = await colonSelect.inputValue();
	const targetColon = currentColon === 'spaceDashSpace' ? 'dash' : 'spaceDashSpace';

	await colonSelect.selectOption(targetColon);
	await fileFormatInput.fill(targetFormat);

	// Wait for live example preview to update from backend /api/v3/config/naming/examples
	const updatedPreview = await pollUntil(
		'live naming example preview to update',
		async () => {
			const txt = (await filePreviewSpan.textContent())?.trim() || '';
			return txt && txt !== beforePreview ? txt : false;
		},
		{ timeoutMs: 10000, intervalMs: 200 }
	);

	await page.getByRole('button', { name: 'Save media & naming', exact: true }).click();
	await page.getByText('Saved Media Management & Naming').first().waitFor({ timeout: 10000 });

	// 2. Edit Notification (Chaski -> <chaskiUrl>/hooks/telecine, Media Scope = All, Test connection, Save)
	await page.getByRole('tab', { name: 'Notifications', exact: true }).click();
	await checkRouteHealth(page, '/settings (Notifications)');

	const targetWebhookUrl = `${state.chaskiUrl}/hooks/telecine`;
	assert(state.chaskiUrl, 'Expected chaskiUrl in /_qa/state');

	const chaskiEditBtn = page.locator('main button[aria-label^="Edit Chaski"]').first();
	let editedChaskiLabel = 'Chaski';
	if ((await chaskiEditBtn.count()) > 0) {
		const ariaLabel = (await chaskiEditBtn.getAttribute('aria-label')) || '';
		editedChaskiLabel = ariaLabel.replace(/^Edit\s+/i, '').trim() || 'Chaski';
		await chaskiEditBtn.click();
	} else {
		// Fallback if no Chaski notification existed in backups
		await page.getByRole('button', { name: 'Add notification', exact: true }).click();
		const addDlg = page.locator('dialog[open]').first();
		await addDlg.waitFor({ state: 'visible', timeout: 10000 });
		await addDlg.locator('#provider-impl').selectOption('Webhook');
		await addDlg.locator('#provider-name').fill('Chaski');
	}

	const notifDialog = page.locator('dialog[open]').first();
	await notifDialog.waitFor({ state: 'visible', timeout: 10000 });

	const urlInput = notifDialog.getByLabel('Webhook URL');
	await urlInput.waitFor({ timeout: 5000 });
	await urlInput.fill(targetWebhookUrl);

	const mediaScopeSelect = notifDialog.getByLabel('Media Scope');
	await mediaScopeSelect.waitFor({ timeout: 5000 });
	await mediaScopeSelect.selectOption('');
	assert(
		(await mediaScopeSelect.inputValue()) === '',
		'Expected Media Scope select to be "" (All media)'
	);

	// Click Test connection and verify success
	await notifDialog.getByRole('button', { name: 'Test connection', exact: true }).click();
	await notifDialog.getByText('Connection test succeeded.').waitFor({ timeout: 15000 });

	// Save notification
	await notifDialog.getByRole('button', { name: 'Save', exact: true }).click();
	await notifDialog.waitFor({ state: 'hidden', timeout: 10000 });

	// 2b. Create a new Quality Profile via UI modal (regression for Svelte effect loop + CF scores backfill)
	await page.getByRole('tab', { name: 'Quality profiles', exact: true }).click();
	await checkRouteHealth(page, '/settings (Quality profiles)');
	await page.getByRole('button', { name: 'Add quality profile', exact: true }).click();
	const qpDialog = page.locator('dialog[open]').first();
	await qpDialog.waitFor({ state: 'visible', timeout: 10000 });
	await qpDialog.locator('#qp-name').fill('QA Custom Profile');
	const firstQualityCb = qpDialog.locator('input[type="checkbox"]').nth(1);
	await firstQualityCb.check();
	assert(await firstQualityCb.isChecked(), 'Expected quality checkbox to remain checked (no effect reset)');
	await qpDialog.getByText('Custom format scores').waitFor({ timeout: 5000 });
	await qpDialog.getByRole('button', { name: 'Save profile', exact: true }).click();
	await qpDialog.waitFor({ state: 'hidden', timeout: 10000 });
	await page.locator('main').getByText('QA Custom Profile').first().waitFor({ timeout: 10000 });

	// 2c. Mobile viewport (390x844) overflow check on General & system API key row
	await page.getByRole('tab', { name: 'General & system', exact: true }).click();
	await page.getByRole('heading', { name: 'Host & security' }).waitFor({ timeout: 10000 });
	await page.setViewportSize({ width: 390, height: 844 });
	await sleep(150);
	const mobileOverflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
	await page.setViewportSize({ width: 1440, height: 900 });
	assert(
		mobileOverflow <= 1,
		`Expected 0px mobile horizontal overflow on /settings General & system, got +${mobileOverflow}px`
	);

	// 3. Restart Telecine via POST /_qa/telecine/restart (scope transient SSE/connection errors during shutdown)
	await errors.withAllowed(
		(kind, detail) => {
			if (kind === 'http') {
				return /\/api\/v3\/(events|queue\/status)/.test(detail.url);
			}
			if (kind === 'console') {
				return /EventSource|events|ERR_CONNECTION_REFUSED|Failed to fetch|network/i.test(detail.text);
			}
			return false;
		},
		async () => {
			await qa.restartTelecine();
			await waitForTelecineReady(state.telecineUrl, 30000);
			await sleep(300);
		}
	);

	// 4. Reload /settings in Chromium and verify every saved setting survived restart cleanly
	await page.reload({ waitUntil: 'networkidle' });
	await page.locator('main').getByRole('heading', { name: 'Settings' }).waitFor({ timeout: 15000 });
	await page.locator('[data-sse-state="connected"]').waitFor({ timeout: 15000 });
	await waitForSkeletonsGone(page);
	await checkRouteHealth(page, '/settings (after restart)');

	// Verify Naming config persisted
	await page.getByRole('tab', { name: 'Media & naming', exact: true }).click();
	await page.locator('#naming-file').waitFor({ timeout: 10000 });
	const persistedFormat = await page.locator('#naming-file').inputValue();
	const persistedColon = await page.locator('#naming-colon').inputValue();
	assert(
		persistedFormat === targetFormat,
		`Naming format did not survive restart: expected "${targetFormat}", got "${persistedFormat}"`
	);
	assert(
		persistedColon === targetColon,
		`Colon replacement did not survive restart: expected "${targetColon}", got "${persistedColon}"`
	);

	// Verify Chaski notification persisted
	await page.getByRole('tab', { name: 'Notifications', exact: true }).click();
	const persistedEditBtn = page
		.locator('main')
		.getByRole('button', { name: `Edit ${editedChaskiLabel}`, exact: true })
		.first();
	await persistedEditBtn.waitFor({ timeout: 10000 });
	await persistedEditBtn.click();

	const verifyDialog = page.locator('dialog[open]').first();
	await verifyDialog.waitFor({ state: 'visible', timeout: 10000 });
	const persistedUrl = await verifyDialog.getByLabel('Webhook URL').inputValue();
	const persistedScope = await verifyDialog.getByLabel('Media Scope').inputValue();
	assert(
		persistedUrl === targetWebhookUrl,
		`Chaski Webhook URL did not survive restart: expected "${targetWebhookUrl}", got "${persistedUrl}"`
	);
	assert(
		persistedScope === '',
		`Chaski Media Scope did not survive restart: expected "" (All), got "${persistedScope}"`
	);
	await verifyDialog.getByRole('button', { name: 'Cancel', exact: true }).click();
	await verifyDialog.waitFor({ state: 'hidden', timeout: 10000 });

	// Verify QA Custom Profile survived restart
	await page.getByRole('tab', { name: 'Quality profiles', exact: true }).click();
	await page.locator('main').getByText('QA Custom Profile').first().waitFor({ timeout: 10000 });

	// Verify /series/notanumber renders an explicit invalid ID error instead of a blank skeleton
	await page.goto(`${state.telecineUrl}/series/notanumber`, { waitUntil: 'networkidle' });
	await page.locator('main').getByText('Invalid series ID').waitFor({ timeout: 10000 });

	return `Updated naming ("${updatedPreview}"), created QA profile, verified 0px mobile overflow & invalid series ID error, tested & saved Chaski -> ${targetWebhookUrl}, survived restart`;
}

// ---------------------------------------------------------------------------
// Runner & Report
// ---------------------------------------------------------------------------

const JOURNEYS = [
	{ num: 1, name: 'First-Run Auth Setup & Session Lifecycle', fn: journey1AuthLifecycle, fatal: true },
	{ num: 2, name: 'Real-Scale Backup Migration (/migration)', fn: journey2BackupMigration, fatal: false },
	{ num: 3, name: 'End-to-End Movie Workflow', fn: journey3MovieWorkflow, fatal: false },
	{ num: 4, name: 'End-to-End TV Series Workflow', fn: journey4SeriesWorkflow, fatal: false },
	{ num: 5, name: 'Manual Import UI (/manual-import)', fn: journey5ManualImport, fatal: false },
	{ num: 6, name: 'Prowlarr Unified Search & Torznab Proxy', fn: journey6SearchAndTorznab, fatal: false },
	{ num: 7, name: 'Calendar, Activity Pagination & Blocklist', fn: journey7CalendarActivityBlocklist, fatal: false },
	{ num: 8, name: 'Settings CRUD & Persistence Across Restart', fn: journey8SettingsAndRestart, fatal: false }
];

async function main() {
	console.log(`Telecine Pillar #2 — Playwright Full-Journey QA Suite`);
	console.log(`Control API: ${QA_CONTROL_URL}`);
	console.log(`Screenshots: ${SCREENSHOT_DIR}`);
	if (Boolean(QA_TELECINE_BIN) !== Boolean(QA_DATA_DIR)) {
		throw new Error('QA_TELECINE_BIN and QA_DATA_DIR enable telecine doctor together; set both or neither');
	}
	console.log(
		QA_TELECINE_BIN
			? `Doctor: ${QA_TELECINE_BIN} doctor --data-dir ${QA_DATA_DIR} after every journey`
			: 'Doctor: disabled (QA_TELECINE_BIN and QA_DATA_DIR are not set); invariants are not checked'
	);

	const qa = createQaClient(QA_CONTROL_URL);
	const state = await qa.getState();
	console.log(`Target Telecine: ${state.telecineUrl} (PID ${state.telecinePid ?? 'unknown'})`);

	const browser = await chromium.launch({
		executablePath: CHROME_PATH,
		headless: HEADLESS,
		args: ['--no-sandbox', '--disable-gpu']
	});

	const results = [];
	let errors = null;

	try {
		const context = await browser.newContext({
			viewport: { width: 1440, height: 900 }
		});
		const page = await context.newPage();
		errors = createErrorTracker(page);

		const ctx = { page, state, qa, errors };
		let abortRemaining = false;

		for (const j of JOURNEYS) {
			if (abortRemaining) {
				results.push({
					num: j.num,
					name: j.name,
					status: 'FAIL',
					durationMs: 0,
					detail: 'Skipped due to fatal failure in an earlier prerequisite journey'
				});
				continue;
			}

			const label = `Journey ${j.num}: ${j.name}`;
			errors.setJourney(label);
			const snap = errors.snapshot();
			const start = Date.now();
			console.log(`\n▶ [${j.num}/${JOURNEYS.length}] ${j.name}...`);

			try {
				const summary = await j.fn(ctx);
				const diff = errors.diffSince(snap);
				const unexpectedTotal =
					diff.consoleErrors.length + diff.pageErrors.length + diff.httpErrors.length;

				if (unexpectedTotal > 0) {
					const shot = await captureFailureScreenshot(page, j.num, j.name);
					const errSummary = formatErrorDiff(diff);
					results.push({
						num: j.num,
						name: j.name,
						status: 'FAIL',
						durationMs: Date.now() - start,
						detail: `Unexpected browser/HTTP errors:\n${errSummary}`,
						screenshot: shot
					});
					console.error(`✗ [${j.num}/${JOURNEYS.length}] FAIL (${Date.now() - start}ms) — unexpected browser errors`);
					console.error(errSummary);
					if (shot) console.error(`  Screenshot: ${shot}`);
				} else {
					results.push({
						num: j.num,
						name: j.name,
						status: 'PASS',
						durationMs: Date.now() - start,
						detail: summary || 'OK'
					});
				}
			} catch (err) {
				const shot = await captureFailureScreenshot(page, j.num, j.name);
				const diff = errors.diffSince(snap);
				const errNotes = formatErrorDiff(diff);
				const detail = [err?.stack || err?.message || String(err), errNotes]
					.filter(Boolean)
					.join('\n');
				results.push({
					num: j.num,
					name: j.name,
					status: 'FAIL',
					durationMs: Date.now() - start,
					detail,
					screenshot: shot
				});
				console.error(`✗ [${j.num}/${JOURNEYS.length}] FAIL (${Date.now() - start}ms) — ${err?.message || err}`);
				if (errNotes) console.error(errNotes);
				if (shot) console.error(`  Screenshot: ${shot}`);

				await dismissOpenDialogs(page);
				if (j.fatal) {
					abortRemaining = true;
				}
			}

			// Doctor reads the disk as it is; it runs once queued commands
			// have finished, failed journeys included.
			const unsettled = QA_TELECINE_BIN && QA_DATA_DIR ? await waitForLibraryWritesToSettle(page) : null;
			if (unsettled) {
				const r = results[results.length - 1];
				r.detail = `doctor not run: ${unsettled}` + (r.status === 'PASS' ? '' : `\n${r.detail}`);
				r.status = 'FAIL';
				if (j.fatal) abortRemaining = true;
				console.error(`✗ [${j.num}/${JOURNEYS.length}] ${unsettled}`);
			}
			const doctorReport = unsettled ? null : runDoctor(state);
			if (doctorReport) {
				const r = results[results.length - 1];
				// Doctor exits non-zero for violations and for errors alike; its report says which.
				r.detail = `telecine doctor failed:\n${doctorReport}` +
					(r.status === 'PASS' ? '' : `\n${r.detail}`);
				r.status = 'FAIL';
				if (j.fatal) abortRemaining = true;
				console.error(`✗ [${j.num}/${JOURNEYS.length}] doctor FAIL`);
			}
			// PASS only once doctor has passed too.
			const result = results[results.length - 1];
			if (result.status === 'PASS') {
				console.log(`✓ [${j.num}/${JOURNEYS.length}] PASS (${result.durationMs}ms) — ${result.detail}`);
			}
		}

		await context.close();
	} finally {
		if (errors) errors.detach();
		await browser.close();
	}

	// Print final per-journey report
	console.log('\n=====================================================================');
	console.log('Telecine Full-Journey Playwright QA Report');
	console.log('=====================================================================');
	for (const r of results) {
		const dur = `${(r.durationMs / 1000).toFixed(1)}s`;
		console.log(`  [${r.status}] Journey ${r.num} (${dur}) — ${r.name}`);
		if (r.status === 'PASS') {
			console.log(`         ${r.detail}`);
		} else {
			const firstLine = String(r.detail || '').split('\n')[0];
			console.log(`         Error: ${firstLine}`);
			if (r.screenshot) {
				console.log(`         Screenshot: ${r.screenshot}`);
			}
		}
	}

	const allErrors = errors ? errors.all() : { consoleErrors: [], pageErrors: [], httpErrors: [] };
	const totalUnexpected =
		allErrors.consoleErrors.length + allErrors.pageErrors.length + allErrors.httpErrors.length;
	const failedCount = results.filter((r) => r.status !== 'PASS').length;

	console.log('---------------------------------------------------------------------');
	console.log(
		`Journeys: ${results.length - failedCount}/${results.length} passed | ` +
			`Unexpected errors: console=${allErrors.consoleErrors.length}, page=${allErrors.pageErrors.length}, http>=400=${allErrors.httpErrors.length}`
	);
	console.log('=====================================================================');

	if (failedCount > 0 || totalUnexpected > 0) {
		process.exit(1);
	}
}

main().catch((err) => {
	console.error('Fatal runner error:', err);
	process.exit(1);
});
