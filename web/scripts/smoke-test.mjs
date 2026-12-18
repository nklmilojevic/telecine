import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';

const BASE_URL = (process.env.TELECINE_URL || 'http://127.0.0.1:7878').replace(/\/+$/, '');
const API_KEY = process.env.TELECINE_API_KEY || '';
const OUT_DIR = process.env.SCREENSHOT_DIR || '/tmp/telecine-ui-screenshots';
const CHROME_PATH =
	process.env.CHROME_PATH || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';

if (!API_KEY) {
	console.error('TELECINE_API_KEY env var is required');
	process.exit(2);
}

fs.mkdirSync(OUT_DIR, { recursive: true });

const baseRoutes = [
	{ name: 'movies', path: '/', waitFor: 'Movies library' },
	{ name: 'movie-detail', path: '/movies/1', waitFor: 'File & technical MediaInfo' },
	{ name: 'series', path: '/series', waitFor: 'Series library' },
	{ name: 'series-detail', path: '/series/1', waitFor: 'Seasons & episodes' },
	{ name: 'calendar', path: '/calendar', waitFor: 'Calendar' },
	{ name: 'add-movie', path: '/add', waitFor: 'Add media' },
	{ name: 'queue', path: '/queue', waitFor: 'Download queue' },
	{ name: 'activity', path: '/activity', waitFor: 'Activity' },
	{ name: 'manual-import', path: '/manual-import', waitFor: 'Manual import' },
	{ name: 'settings', path: '/settings', waitFor: 'Settings' },
	{ name: 'migration', path: '/migration', waitFor: 'Radarr migration' }
];

async function assertNoHorizontalOverflow(page, label) {
	const overflow = await page.evaluate(() => {
		const doc = document.documentElement;
		return {
			scrollWidth: doc.scrollWidth,
			clientWidth: doc.clientWidth
		};
	});
	if (overflow.scrollWidth > overflow.clientWidth) {
		throw new Error(
			`Horizontal overflow on ${label}: scrollWidth=${overflow.scrollWidth} > clientWidth=${overflow.clientWidth}`
		);
	}
}

async function assertPosterWallClean(page, label) {
	const check = await page.evaluate(() => {
		const posterBoxes = Array.from(document.querySelectorAll('main a .aspect-\\[2\\/3\\]'));
		const imgs = Array.from(document.querySelectorAll('main a .aspect-\\[2\\/3\\] img'));
		const overlayCount = posterBoxes.reduce((acc, box) => {
			// FilmPoster renders a single root wrapper div inside .aspect-[2/3];
			// inside FilmPoster there should only be the <img> (no decorative pill overlays).
			const wrapper = box.firstElementChild;
			if (!wrapper) return acc + 1;
			const nonImgChildren = Array.from(wrapper.children).filter(
				(el) => el.tagName.toLowerCase() !== 'img'
			);
			return acc + nonImgChildren.length;
		}, 0);
		const brokenImgs = imgs
			.filter((img) => !img.complete || img.naturalWidth === 0)
			.map((img) => img.getAttribute('src') || 'unknown');
		return {
			posterCount: posterBoxes.length,
			imgCount: imgs.length,
			overlayCount,
			brokenImgs
		};
	});
	if (check.posterCount === 0 || check.imgCount === 0) {
		throw new Error(`Expected loaded poster images on ${label}, got ${JSON.stringify(check)}`);
	}
	if (check.overlayCount > 0) {
		throw new Error(`Unexpected decorative overlay elements on ${label} posters: ${JSON.stringify(check)}`);
	}
	if (check.brokenImgs.length > 0) {
		throw new Error(`Broken poster images on ${label}: ${JSON.stringify(check.brokenImgs)}`);
	}
}

async function assertNoErrors(page, fn) {
	const consoleErrors = [];
	const pageErrors = [];
	const badResponses = [];

	const onConsole = (msg) => {
		if (msg.type() === 'error') {
			consoleErrors.push(msg.text());
		}
	};
	const onPageError = (err) => {
		pageErrors.push(err.message);
	};
	const onResponse = (res) => {
		if (res.status() >= 500) {
			badResponses.push(`${res.status()} ${res.url()}`);
		}
	};

	page.on('console', onConsole);
	page.on('pageerror', onPageError);
	page.on('response', onResponse);

	try {
		await fn();
	} finally {
		page.off('console', onConsole);
		page.off('pageerror', onPageError);
		page.off('response', onResponse);
	}

	if (consoleErrors.length > 0 || pageErrors.length > 0 || badResponses.length > 0) {
		throw new Error(
			`Browser errors detected:\nconsole: ${JSON.stringify(consoleErrors)}\npageErrors: ${JSON.stringify(pageErrors)}\n5xx: ${JSON.stringify(badResponses)}`
		);
	}
}

async function trackRenderedResponses(page) {
	await page.addInitScript(() => {
		const readText = Response.prototype.text;
		Response.prototype.text = async function () {
			const text = await readText.call(this);
			const marker = this.headers.get('x-smoke-response');
			if (marker) {
				// Let the app process the body and flush DOM updates before acknowledging it.
				requestAnimationFrame(() =>
					document.documentElement.setAttribute(`data-smoke-${marker}`, '')
				);
			}
			return text;
		};
	});
}

function waitForRenderedResponse(page, marker) {
	return page.locator(`html[data-smoke-${marker}]`).waitFor({ state: 'attached', timeout: 5000 });
}

async function assertDetailRefreshAfterDeletion(
	browser,
	{ kind, path, primaryPath, auxiliaryPath, title, content, notFound }
) {
	const page = await browser.newPage();
	try {
		await trackRenderedResponses(page);
		await page.addInitScript((eventType) => {
			const NativeEventSource = window.EventSource;
			window.EventSource = class extends NativeEventSource {
				constructor(url, options) {
					super(url, options);
					window.addEventListener('smoke:detail-revision', () => {
						this.dispatchEvent(new MessageEvent(eventType, { data: '{}' }));
					});
				}
			};
		}, kind);
		const url = `${BASE_URL}${path}?apikey=${encodeURIComponent(API_KEY)}`;
		const primaryPattern = `**${primaryPath}`;
		const auxiliaryPattern = `**${auxiliaryPath}?*`;
		const auxiliaryMessage = 'Auxiliary data not found';
		const stalledPrimary = Promise.withResolvers();
		await page.route(primaryPattern, async (route) => {
			await stalledPrimary.promise;
			await route.continue();
		});
		await page.route(auxiliaryPattern, (route) =>
			route.fulfill({ status: 404, json: { message: auxiliaryMessage } })
		);
		try {
			await page.goto(url, { waitUntil: 'domcontentloaded' });
			await page.getByText(auxiliaryMessage, { exact: true }).waitFor({ timeout: 5000 });
		} finally {
			stalledPrimary.resolve();
			await page.unrouteAll({ behavior: 'wait' });
		}

		await page.goto(url);
		const heading = page.getByRole('heading', { name: title });
		const detailContent = page.getByText(content, { exact: true });
		const edit = page.getByRole('button', { name: 'Edit', exact: true });
		await heading.waitFor();
		await detailContent.waitFor();
		await edit.waitFor();
		await page.locator('[data-sse-state="connected"]').waitFor();

		const refresh = async (marker) => {
			await page.evaluate(() => window.dispatchEvent(new Event('smoke:detail-revision')));
			await waitForRenderedResponse(page, marker);
		};
		const assertRetained = async () => {
			assert.ok(await heading.isVisible(), 'Expected the detail heading after a failed refresh');
			assert.ok(await detailContent.isVisible(), 'Expected detail content after a failed refresh');
			assert.ok(await edit.isVisible(), 'Expected Edit after a failed refresh');
		};
		await page.route(
			primaryPattern,
			(route) =>
				route.fulfill({
					status: 503,
					headers: { 'x-smoke-response': 'detail-retry' },
					json: { message: 'Try again' }
				}),
			{ times: 1 }
		);
		await refresh('detail-retry');
		await assertRetained();

		await page.route(
			auxiliaryPattern,
			(route) =>
				route.fulfill({
					status: 404,
					headers: { 'x-smoke-response': 'detail-auxiliary' },
					json: { message: auxiliaryMessage }
				}),
			{ times: 1 }
		);
		await page.route(
			primaryPattern,
			async (route) => {
				const response = await route.fetch();
				await route.fulfill({
					status: response.status(),
					headers: { 'x-smoke-response': 'detail-auxiliary-primary' },
					json: await response.json()
				});
			},
			{ times: 1 }
		);
		await refresh('detail-auxiliary');
		await waitForRenderedResponse(page, 'detail-auxiliary-primary');
		await assertRetained();

		const missingPrimary = Promise.withResolvers();
		await page.route(auxiliaryPattern, (route) =>
			route.fulfill({
				status: 404,
				headers: { 'x-smoke-response': 'detail-delete-auxiliary' },
				json: { message: auxiliaryMessage }
			})
		);
		await page.route(primaryPattern, async (route) => {
			await missingPrimary.promise;
			await route.fulfill({ status: 404, json: { message: notFound } });
		});
		try {
			await refresh('detail-delete-auxiliary');
			await assertRetained();
		} finally {
			missingPrimary.resolve();
		}
		await page.getByText(notFound, { exact: true }).waitFor({ timeout: 5000 });
		await heading.waitFor({ state: 'hidden' });
		await detailContent.waitFor({ state: 'hidden' });
		await edit.waitFor({ state: 'hidden' });
		console.log(`Detail refresh passed for ${path}`);
	} finally {
		await page.close();
	}
}

async function assertEpisodeFileActionsAfterDeletion(browser) {
	const page = await browser.newPage();
	const refreshGate = Promise.withResolvers();
	try {
		const episodePath = '/sonarr/api/v3/episode';
		const deletePath = '/sonarr/api/v3/episodefile/90003';
		let deleted = false;
		await page.route(`**${deletePath}`, async (route) => {
			assert.equal(route.request().method(), 'DELETE');
			deleted = true;
			await route.fulfill({ status: 204 });
		});
		await page.route(`**${episodePath}?*`, async (route) => {
			const isAfterDelete = deleted;
			if (isAfterDelete) await refreshGate.promise;
			const response = await route.fetch();
			const episodes = await response.json();
			const episode = episodes.find((item) => item.title === 'Seven Thirty-Seven');
			assert.ok(episode, 'Expected the seeded S02E01 episode');
			episode.episodeFileId = isAfterDelete ? 0 : 90003;
			episode.hasFile = !isAfterDelete;
			await route.fulfill({ response, json: episodes });
		});
		await page.goto(`${BASE_URL}/series/1?apikey=${encodeURIComponent(API_KEY)}`);
		const row = page.getByRole('row').filter({ hasText: 'Seven Thirty-Seven' });
		const deleteAction = row.getByRole('button', { name: /^Delete file for / });
		const subtitles = row.getByRole('button', { name: /^Subtitles for / });
		await subtitles.waitFor();
		await deleteAction.click();
		const dialog = page.getByRole('dialog', { name: 'Delete episode file?' });
		const refresh = page.waitForRequest(
			(request) => new URL(request.url()).pathname === episodePath
		);
		await dialog.getByRole('button', { name: 'Delete file', exact: true }).click();
		await refresh;
		await dialog.waitFor({ state: 'hidden' });
		await deleteAction.waitFor({ state: 'hidden' });
		await subtitles.waitFor({ state: 'hidden' });
		assert.ok(await row.isVisible(), 'Expected the episode to remain visible during refresh');
	} finally {
		refreshGate.resolve();
		await page.unrouteAll({ behavior: 'wait' });
		await page.close();
	}
}

// A 202 delete committed its catalog change but left disk work unfinished:
// the page warns with the server's message and still leaves or refreshes.
// The server answers 202 for a movie or series delete only when it was
// asked to remove the folder from disk: the dialog's disk checkbox sends
// deleteFiles=true, and the page then warns with the server's message.
async function assertDiskDeleteRequestsDeleteFiles(browser) {
	for (const media of [
		{ path: '/movies/1', deletePath: '/api/v3/movie/1', title: 'Inception', leave: '/', button: 'Delete movie' },
		{ path: '/series/1', deletePath: '/sonarr/api/v3/series/1', title: 'Breaking Bad', leave: '/series', button: 'Delete series' }
	]) {
		const page = await browser.newPage();
		try {
			const message = `smoke: removing the ${media.title} folder from disk waits for recovery`;
			const requested = [];
			await page.route(
				(url) => url.pathname === media.deletePath,
				async (route) => {
					if (route.request().method() !== 'DELETE') return route.fallback();
					requested.push(new URL(route.request().url()).searchParams.get('deleteFiles'));
					await route.fulfill({ status: 202, json: { message } });
				}
			);
			await page.goto(`${BASE_URL}${media.path}?apikey=${encodeURIComponent(API_KEY)}`);
			await page.getByRole('heading', { name: media.title }).first().waitFor();
			await page.locator('main').getByRole('button', { name: 'Delete', exact: true }).click();
			const dialog = page.getByRole('dialog', { name: `Delete ${media.title}?` });
			await dialog.getByRole('checkbox', { name: /folder.*from disk/i }).check();
			await dialog.getByRole('button', { name: media.button, exact: true }).click();
			await page.waitForURL((url) => url.pathname === media.leave);
			await page.getByText(message, { exact: true }).waitFor({ timeout: 5000 });
			assert.deepEqual(requested, ['true'], `${media.path} DELETE deleteFiles`);
		} finally {
			await page.unrouteAll({ behavior: 'wait' });
			await page.close();
		}
	}
}

async function assertUnfinishedDeleteWarnings(browser) {
	const fulfillDelete = (page, pathname, message) =>
		page.route(
			(url) => url.pathname === pathname,
			async (route) => {
				if (route.request().method() !== 'DELETE') return route.fallback();
				await route.fulfill({ status: 202, json: { message } });
			}
		);
	const cleanupHeadline = /from the library; disk cleanup is incomplete$/;

	for (const media of [
		{ path: '/movies/1', deletePath: '/api/v3/movie/1', title: 'Inception', leave: '/', button: 'Delete movie' },
		{ path: '/series/1', deletePath: '/sonarr/api/v3/series/1', title: 'Breaking Bad', leave: '/series', button: 'Delete series' }
	]) {
		const page = await browser.newPage();
		try {
			const message = `smoke: removing the ${media.title} folder waits for recovery`;
			await fulfillDelete(page, media.deletePath, message);
			await page.goto(`${BASE_URL}${media.path}?apikey=${encodeURIComponent(API_KEY)}`);
			await page.getByRole('heading', { name: media.title }).first().waitFor();
			await page.locator('main').getByRole('button', { name: 'Delete', exact: true }).click();
			const dialog = page.getByRole('dialog', { name: `Delete ${media.title}?` });
			await dialog.getByRole('button', { name: media.button, exact: true }).click();
			await page.waitForURL((url) => url.pathname === media.leave);
			const toast = page.getByText(message, { exact: true });
			await toast.waitFor({ timeout: 5000 });
			const headline = await toast.locator('xpath=preceding-sibling::p[1]').textContent();
			assert.match(headline, cleanupHeadline, `${media.path} 202 headline`);
			assert.doesNotMatch(headline, /not all of its files/, `${media.path} 202 headline`);
		} finally {
			await page.unrouteAll({ behavior: 'wait' });
			await page.close();
		}
	}

	const page = await browser.newPage();
	try {
		const episodePath = '/sonarr/api/v3/episode';
		const message = 'smoke: removing the episode file waits for recovery';
		let deleted = false;
		await page.route(
			(url) => url.pathname === '/sonarr/api/v3/episodefile/90003',
			async (route) => {
				assert.equal(route.request().method(), 'DELETE');
				deleted = true;
				await route.fulfill({ status: 202, json: { message } });
			}
		);
		await page.route(`**${episodePath}?*`, async (route) => {
			const isAfterDelete = deleted;
			const response = await route.fetch();
			const episodes = await response.json();
			const episode = episodes.find((item) => item.title === 'Seven Thirty-Seven');
			assert.ok(episode, 'Expected the seeded S02E01 episode');
			episode.episodeFileId = isAfterDelete ? 0 : 90003;
			episode.hasFile = !isAfterDelete;
			await route.fulfill({ response, json: episodes });
		});
		await page.goto(`${BASE_URL}/series/1?apikey=${encodeURIComponent(API_KEY)}`);
		const row = page.getByRole('row').filter({ hasText: 'Seven Thirty-Seven' });
		const deleteAction = row.getByRole('button', { name: /^Delete file for / });
		await deleteAction.click();
		const dialog = page.getByRole('dialog', { name: 'Delete episode file?' });
		const warning = (await dialog.locator('p').allTextContents()).join(' ').replace(/\s+/g, ' ');
		assert.match(warning, /missing recycle bin setting/i, 'episode delete dialog names the fallback');
		assert.match(warning, /permanently deleted if/i, 'episode delete dialog names permanent deletion');
		assert.doesNotMatch(warning, /if no TV setting exists/, 'episode delete dialog fallback condition');
		const refresh = page.waitForRequest(
			(request) => deleted && new URL(request.url()).pathname === episodePath
		);
		await dialog.getByRole('button', { name: 'Delete file', exact: true }).click();
		await refresh;
		await page.getByText(message, { exact: true }).waitFor({ timeout: 5000 });
		await dialog.waitFor({ state: 'hidden' });
		await deleteAction.waitFor({ state: 'hidden' });
	} finally {
		await page.unrouteAll({ behavior: 'wait' });
		await page.close();
	}
	console.log('Unfinished delete warnings passed');
}

async function assertSettingsEditors(browser) {
	const page = await browser.newPage();
	try {
		await page.route('**/sonarr/api/v3/customformat/schema', (route) =>
			route.fulfill({ status: 503, json: { message: 'TV schemas unavailable' } })
		);
		await page.goto(`${BASE_URL}/settings?apikey=${encodeURIComponent(API_KEY)}`);
		await page.getByRole('tab', { name: 'Custom formats', exact: true }).click();
		const scope = page.getByRole('tablist', { name: 'Custom format media scope' });
		const addFormat = page.getByRole('button', { name: 'Add custom format' });
		const formatDialog = page.getByRole('dialog', { name: 'New custom format' });
		const addCondition = formatDialog.getByRole('button', { name: 'Add condition' });

		await scope.getByRole('tab', { name: /^TV Series/ }).click();
		await addFormat.click();
		await formatDialog
			.getByText('TV custom format schemas failed to load: TV schemas unavailable')
			.waitFor();
		assert.ok(await addCondition.isDisabled(), 'Expected Add condition disabled for TV');
		assert.deepEqual(await formatDialog.locator('select option').allTextContents(), [
			'Schema unavailable'
		]);
		await formatDialog.getByRole('button', { name: 'Close dialog' }).click();

		await scope.getByRole('tab', { name: /^Movies/ }).click();
		await addFormat.click();
		await addCondition.click({ timeout: 5000 });
		await formatDialog.getByText('1 specification(s)', { exact: true }).waitFor();
		await formatDialog.getByRole('button', { name: 'Close dialog' }).click();

		const profilePath = '/api/v3/subtitles/profile';
		let payload;
		await page.route(`**${profilePath}`, async (route) => {
			if (route.request().method() !== 'POST') return route.continue();
			payload = route.request().postDataJSON();
			await route.fulfill({ status: 201, json: { ...payload, id: 90004 } });
		});
		await page.getByRole('tab', { name: 'Subtitles', exact: true }).click();
		await page.getByRole('button', { name: 'Add profile', exact: true }).click();
		const profileDialog = page.getByRole('dialog', { name: 'New Subtitle Profile' });
		const profileName = 'English variants';
		await profileDialog.getByLabel('Profile Name').fill(profileName);
		const addLanguage = profileDialog.getByRole('button', { name: 'Add', exact: true });
		await addLanguage.click();
		await addLanguage.click();
		const forced = profileDialog.getByRole('checkbox', { name: 'Forced', exact: true });
		assert.equal(await forced.count(), 3);
		await forced.nth(2).check();

		const cutoff = profileDialog.getByLabel('Cutoff Language (optional)');
		assert.deepEqual(await cutoff.locator('option').allTextContents(), [
			'None (download all languages)',
			'English'
		]);
		await cutoff.selectOption('en');
		await profileDialog.getByRole('button', { name: 'Save profile' }).click();
		await profileDialog.waitFor({ state: 'hidden' });
		await page.getByText(profileName, { exact: true }).waitFor();
		assert.ok(payload, 'Expected a subtitle profile POST');
		assert.equal(payload.cutoffCode2, 'en');
		assert.deepEqual(
			payload.items.map(({ code2, forced, hi }) => ({ code2, forced, hi })),
			[
				{ code2: 'en', forced: false, hi: false },
				{ code2: 'en', forced: true, hi: false }
			]
		);
	} finally {
		await page.close();
	}
}

async function main() {
	const browser = await chromium.launch({
		executablePath: CHROME_PATH,
		headless: true,
		args: ['--no-sandbox', '--disable-gpu']
	});

	try {
		for (const detail of [
			{
				kind: 'movie',
				path: '/movies/1',
				primaryPath: '/api/v3/movie/1',
				auxiliaryPath: '/api/v3/history/movie',
				title: 'Inception',
				content: 'Inception.2010.2160p.UHD.BluRay.REMUX.DV.HDR10.TrueHD.Atmos.7.1-FraMeSToR',
				notFound: 'Movie not found'
			},
			{
				kind: 'series',
				path: '/series/1',
				primaryPath: '/sonarr/api/v3/series/1',
				auxiliaryPath: '/sonarr/api/v3/episode',
				title: 'Breaking Bad',
				content: 'Seven Thirty-Seven',
				notFound: 'Series not found'
			}
		]) {
			await assertDetailRefreshAfterDeletion(browser, detail);
		}

		await assertEpisodeFileActionsAfterDeletion(browser);
		await assertUnfinishedDeleteWarnings(browser);
		await assertDiskDeleteRequestsDeleteFiles(browser);
		await assertSettingsEditors(browser);

		// 1. Desktop 1440x900 walkthrough with ?apikey= persistence
		const desktopContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
		const page = await desktopContext.newPage();
		await trackRenderedResponses(page);

		await assertNoErrors(page, async () => {
			await page.goto(`${BASE_URL}/?apikey=${encodeURIComponent(API_KEY)}`, {
				waitUntil: 'networkidle'
			});
			await page.locator('main').getByText('Movies library').first().waitFor({ timeout: 10000 });
			// Verify SSE connects silently via data-sse-state attribute
			await page.locator('[data-sse-state="connected"]').waitFor({ timeout: 10000 });

			// Verify URL query was cleaned
			if (page.url().includes('apikey=')) {
				throw new Error(`Expected ?apikey to be cleaned from URL, got ${page.url()}`);
			}

			// Verify desktop sidebar stays pinned at top of viewport while scrolling
			const sidebarRect = await page.evaluate(() => {
				const main = document.querySelector('main');
				const aside = document.querySelector('aside[aria-label="Primary navigation"]');
				if (!main || !aside) {
					throw new Error('Missing main or desktop sidebar element');
				}
				const prevMinHeight = main.style.minHeight;
				main.style.minHeight = '2400px';
				window.scrollTo(0, 600);
				const rect = aside.getBoundingClientRect();
				const scrollY = window.scrollY;
				const position = getComputedStyle(aside).position;
				window.scrollTo(0, 0);
				main.style.minHeight = prevMinHeight;
				return { top: rect.top, height: rect.height, scrollY, position };
			});
			if (
				sidebarRect.position !== 'sticky' ||
				sidebarRect.scrollY < 500 ||
				Math.abs(sidebarRect.top) > 1 ||
				sidebarRect.height !== 900
			) {
				throw new Error(`Expected sticky desktop sidebar pinned on scroll, got ${JSON.stringify(sidebarRect)}`);
			}

			// Visit every standard route and capture desktop screenshots
			for (const route of baseRoutes) {
				await page.goto(`${BASE_URL}${route.path}`, { waitUntil: 'networkidle' });
				await page.locator('main').getByText(route.waitFor).first().waitFor({ timeout: 10000 });
				await page.waitForTimeout(250);
				await assertNoHorizontalOverflow(page, `desktop ${route.path}`);

				await page.screenshot({
					path: path.join(OUT_DIR, `desktop-${route.name}.png`),
					fullPage: false
				});
			}

			// A) Movies search, filter pills & table toggle
			await page.goto(`${BASE_URL}/`, { waitUntil: 'networkidle' });
			await page.locator('main').getByText('Inception').first().waitFor({ timeout: 10000 });
			await assertPosterWallClean(page, 'desktop /');
			await page.getByRole('button', { name: /Table view/i }).click();
			await page.locator('table').waitFor({ timeout: 5000 });
			await page.getByRole('button', { name: /Poster grid view/i }).click();
			await page.getByRole('button', { name: /Monitored/i }).click();
			await page.getByRole('button', { name: /All/i }).click();

			// B) Movie detail Interactive Search modal open + Escape close
			await page.goto(`${BASE_URL}/movies/1`, { waitUntil: 'networkidle' });
			await page.getByRole('button', { name: /Interactive Search/i }).click();
			await page.getByText(/Interactive search:/i).waitFor({ timeout: 5000 });
			await page.getByText('Inception.2010.2160p.UHD.BluRay.REMUX.HEVC.DV.TrueHD.7.1-FraMeSToR').first().waitFor({ timeout: 10000 });
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-interactive-search-modal.png'),
				fullPage: false
			});
			await page.keyboard.press('Escape');
			await page.waitForTimeout(150);

			// C) Series wall (/series) — verify 3 seeded series & clean posters
			await page.goto(`${BASE_URL}/series`, { waitUntil: 'networkidle' });
			for (const title of ['Breaking Bad', 'Severance', 'Andor']) {
				await page.locator('main').getByText(title).first().waitFor({ timeout: 10000 });
			}
			await assertPosterWallClean(page, 'desktop /series');
			await assertNoHorizontalOverflow(page, 'desktop /series');

			// D) Series detail (/series/1) — verify hero, season accordion expand/collapse, Interactive Search modal
			await page.goto(`${BASE_URL}/series/1`, { waitUntil: 'networkidle' });
			await page.locator('main').getByRole('heading', { name: /Breaking Bad/i }).waitFor({ timeout: 10000 });
			await page.locator('main').getByText('Seven Thirty-Seven').first().waitFor({ timeout: 10000 });
			// Expand Season 1 as well to verify accordion toggle
			await page.getByRole('button', { name: 'Season 1', exact: true }).click();
			await page.locator('main').getByText('Pilot').first().waitFor({ timeout: 5000 });
			await page.getByRole('button', { name: 'Season 1', exact: true }).click();
			await page.getByRole('button', { name: 'Interactive search', exact: true }).first().click();
			await page.getByText(/Interactive search: Breaking Bad/i).waitFor({ timeout: 5000 });
			await page.getByText('Breaking.Bad.S02.2160p.UHD.BluRay.REMUX.HEVC.DV-FraMeSToR').first().waitFor({ timeout: 10000 });
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-series-interactive-search-modal.png'),
				fullPage: false
			});
			await page.keyboard.press('Escape');
			await page.waitForTimeout(150);

			// D2) Unmatched series path is preserved on unrelated edits (monitoring only)
			const unmatchedSeriesPattern = '**/sonarr/api/v3/series/1';
			let capturedSeriesUpdate = null;
			await page.route(unmatchedSeriesPattern, async (route) => {
				const method = route.request().method();
				if (method === 'GET') {
					const resp = await route.fetch();
					const body = await resp.json();
					body.rootFolderPath = '';
					body.path = '/unmatched/Breaking Bad';
					await route.fulfill({ response: resp, json: body });
					return;
				}
				if (method === 'PUT') {
					capturedSeriesUpdate = route.request().postDataJSON();
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						body: JSON.stringify(capturedSeriesUpdate)
					});
					return;
				}
				await route.continue();
			});
			try {
				await page.goto(`${BASE_URL}/series/1`, { waitUntil: 'networkidle' });
				await page.getByRole('button', { name: 'Edit', exact: true }).click();
				const rootSelect = page.getByLabel('Root folder (catalog path)');
				await rootSelect.waitFor({ timeout: 5000 });
				if ((await rootSelect.inputValue()) !== '') {
					throw new Error(
						`Expected unmatched series root select to default to keep-current (''), got ${JSON.stringify(await rootSelect.inputValue())}`
					);
				}
				const editForm = page.locator('#edit-series-form');
				await editForm.getByLabel('Monitored').click();
				await page.getByRole('button', { name: 'Save changes', exact: true }).click();
				await editForm.waitFor({ state: 'detached', timeout: 5000 });
				if (!capturedSeriesUpdate) {
					throw new Error('Expected PUT /sonarr/api/v3/series/1 when saving series edits');
				}
				if (capturedSeriesUpdate.path !== '/unmatched/Breaking Bad') {
					throw new Error(
						`Expected unmatched series path to remain '/unmatched/Breaking Bad', got ${JSON.stringify(capturedSeriesUpdate.path)}`
					);
				}
				if (capturedSeriesUpdate.rootFolderPath) {
					throw new Error(
						`Expected unmatched series rootFolderPath to remain empty, got ${JSON.stringify(capturedSeriesUpdate.rootFolderPath)}`
					);
				}
			} finally {
				await page.unroute(unmatchedSeriesPattern);
			}

			// D3) Series with an unconfigured recorded ancestor (/tv) and configured nested root (/tv/anime)
			// preserves both stored path fields on unrelated edits (monitoring only), and rebases from
			// the preselected /tv/anime root when switching to /archive (-> /archive/Show).
			const nestedSeriesPattern = '**/sonarr/api/v3/series/1';
			const nestedRootsPattern = '**/sonarr/api/v3/rootfolder';
			let capturedNestedSeriesUpdate = null;
			await page.route(nestedRootsPattern, async (route) => {
				if (route.request().method() === 'GET') {
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						body: JSON.stringify([
							{ id: 1, path: '/tv/anime', accessible: true, freeSpace: 1073741824 },
							{ id: 2, path: '/archive', accessible: true, freeSpace: 1073741824 }
						])
					});
					return;
				}
				await route.continue();
			});
			await page.route(nestedSeriesPattern, async (route) => {
				const method = route.request().method();
				if (method === 'GET') {
					const resp = await route.fetch();
					const body = await resp.json();
					body.rootFolderPath = '/tv';
					body.path = '/tv/anime/Show';
					await route.fulfill({ response: resp, json: body });
					return;
				}
				if (method === 'PUT') {
					capturedNestedSeriesUpdate = route.request().postDataJSON();
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						body: JSON.stringify(capturedNestedSeriesUpdate)
					});
					return;
				}
				await route.continue();
			});
			try {
				await page.goto(`${BASE_URL}/series/1`, { waitUntil: 'networkidle' });
				await page.getByRole('button', { name: 'Edit', exact: true }).click();
				const rootSelect = page.getByLabel('Root folder (catalog path)');
				await rootSelect.waitFor({ timeout: 5000 });
				if ((await rootSelect.inputValue()) !== '/tv/anime') {
					throw new Error(
						`Expected nested-root series select to preselect '/tv/anime', got ${JSON.stringify(await rootSelect.inputValue())}`
					);
				}
				const editForm = page.locator('#edit-series-form');
				await editForm.getByLabel('Monitored').click();
				await page.getByRole('button', { name: 'Save changes', exact: true }).click();
				await editForm.waitFor({ state: 'detached', timeout: 5000 });
				if (!capturedNestedSeriesUpdate) {
					throw new Error('Expected PUT /sonarr/api/v3/series/1 when saving nested-root series edits');
				}
				if (capturedNestedSeriesUpdate.rootFolderPath !== '/tv') {
					throw new Error(
						`Expected nested-root series rootFolderPath to remain '/tv', got ${JSON.stringify(capturedNestedSeriesUpdate.rootFolderPath)}`
					);
				}
				if (capturedNestedSeriesUpdate.path !== '/tv/anime/Show') {
					throw new Error(
						`Expected nested-root series path to remain '/tv/anime/Show', got ${JSON.stringify(capturedNestedSeriesUpdate.path)}`
					);
				}

				// Now switch from the preselected /tv/anime root to /archive and verify rebasing strips /tv/anime
				capturedNestedSeriesUpdate = null;
				await page.getByRole('button', { name: 'Edit', exact: true }).click();
				await rootSelect.waitFor({ timeout: 5000 });
				if ((await rootSelect.inputValue()) !== '/tv/anime') {
					throw new Error(
						`Expected nested-root series select to remain preselected to '/tv/anime', got ${JSON.stringify(await rootSelect.inputValue())}`
					);
				}
				await rootSelect.selectOption('/archive');
				await page.getByRole('button', { name: 'Save changes', exact: true }).click();
				await editForm.waitFor({ state: 'detached', timeout: 5000 });
				if (!capturedNestedSeriesUpdate) {
					throw new Error('Expected PUT /sonarr/api/v3/series/1 when switching nested-root series to /archive');
				}
				if (capturedNestedSeriesUpdate.rootFolderPath !== '/archive') {
					throw new Error(
						`Expected switched series rootFolderPath '/archive', got ${JSON.stringify(capturedNestedSeriesUpdate.rootFolderPath)}`
					);
				}
				if (capturedNestedSeriesUpdate.path !== '/archive/Show') {
					throw new Error(
						`Expected switched series path '/archive/Show', got ${JSON.stringify(capturedNestedSeriesUpdate.path)}`
					);
				}
			} finally {
				await page.unroute(nestedSeriesPattern);
				await page.unroute(nestedRootsPattern);
			}

			// E) Calendar (/calendar) — verify seeded current-week episodes render
			await page.goto(`${BASE_URL}/calendar`, { waitUntil: 'networkidle' });
			await page.locator('main').getByText('Severance').first().waitFor({ timeout: 10000 });
			await page.locator('main').getByText('Andor').first().waitFor({ timeout: 10000 });
			await assertNoHorizontalOverflow(page, 'desktop /calendar');

			// E2) Calendar out-of-order period responses: delayed earlier period must not overwrite newer period
			const calendarPattern = '**/sonarr/api/v3/calendar*';
			let calendarInterceptCount = 0;
			let releaseFirstCalendarResponse = () => {};
			const firstCalendarGate = new Promise((resolve) => {
				releaseFirstCalendarResponse = resolve;
			});
			await page.route(calendarPattern, async (route) => {
				const url = new URL(route.request().url());
				const startParam = url.searchParams.get('start') || '';
				const startMs = Date.parse(startParam);
				const airDateUtc = Number.isNaN(startMs)
					? new Date().toISOString()
					: new Date(startMs + 36 * 60 * 60 * 1000).toISOString();
				const airDate = airDateUtc.slice(0, 10);
				calendarInterceptCount += 1;
				if (calendarInterceptCount === 1) {
					await firstCalendarGate;
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						headers: { 'x-smoke-response': 'stale-calendar' },
						body: JSON.stringify([
							{
								id: 90001,
								seriesId: 1,
								seasonNumber: 1,
								episodeNumber: 1,
								title: 'Stale Period Episode',
								airDate,
								airDateUtc,
								hasFile: false,
								monitored: true,
								series: { id: 1, title: 'Stale Period Show' }
							}
						])
					});
					return;
				}
				await route.fulfill({
					status: 200,
					contentType: 'application/json',
					body: JSON.stringify([
						{
							id: 90002,
							seriesId: 2,
							seasonNumber: 1,
							episodeNumber: 2,
							title: 'Current Period Episode',
							airDate,
							airDateUtc,
							hasFile: false,
							monitored: true,
							series: { id: 2, title: 'Current Period Show' }
						}
					])
				});
			});
			try {
				const nextPeriodBtn = page.getByRole('button', { name: 'Next period', exact: true });
				const firstCalendarReqPromise = page.waitForRequest(
					(req) => new URL(req.url()).pathname.endsWith('/sonarr/api/v3/calendar'),
					{ timeout: 5000 }
				);
				await nextPeriodBtn.click();
				await firstCalendarReqPromise;

				await nextPeriodBtn.click();
				await page.locator('main').getByText('Current Period Episode').waitFor({ timeout: 5000 });
				releaseFirstCalendarResponse();
				await waitForRenderedResponse(page, 'stale-calendar');

				if ((await page.locator('main').getByText('Current Period Episode').count()) !== 1) {
					throw new Error('Expected Current Period Episode to remain visible after stale calendar response resolved');
				}
				if ((await page.locator('main').getByText('Stale Period Episode').count()) !== 0) {
					throw new Error('Unexpected Stale Period Episode overwrote current calendar period');
				}
			} finally {
				releaseFirstCalendarResponse();
				await page.unroute(calendarPattern);
			}

			// F) Prowlarr Unified Search (/search) — query, multi-indexer results, stats & Torznab URL
			await page.goto(`${BASE_URL}/search`, { waitUntil: 'networkidle' });
			await page.locator('main').getByText('/prowlarr/all/api').first().waitFor({ timeout: 10000 });
			const statsTable = page.locator('main section table');
			await statsTable.getByText('Prowlarr Torznab').first().waitFor({ timeout: 10000 });
			await statsTable.getByText('NZBgeek').first().waitFor({ timeout: 10000 });
			await page.getByPlaceholder('Search releases across indexers...').fill('Breaking');
			await page.getByRole('button', { name: 'Search', exact: true }).click();
			await page.getByText('Breaking.Bad.S02.2160p.UHD.BluRay.REMUX.HEVC.DV-FraMeSToR').first().waitFor({ timeout: 10000 });
			const searchResultsTable = page.locator('main table').first();
			await searchResultsTable.getByText('Prowlarr Torznab').first().waitFor({ timeout: 5000 });
			await searchResultsTable.getByText('NZBgeek').first().waitFor({ timeout: 5000 });
			await assertNoHorizontalOverflow(page, 'desktop /search');
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-search.png'),
				fullPage: false
			});

			// F2) External link allowlist & fallback regression on /search
			const searchRoutePattern = '**/prowlarr/api/v1/search*';
			await page.route(searchRoutePattern, async (route) => {
				await route.fulfill({
					status: 200,
					contentType: 'application/json',
					body: JSON.stringify([
						{
							guid: 'link-fallback-1',
							indexerId: 1,
							indexer: 'MockIndexer',
							title: 'Mock.Fallback.HTTPS.2160p',
							protocol: 'torrent',
							size: 1024,
							age: 1,
							seeders: 10,
							leechers: 2,
							magnetUrl: 'javascript:alert(1)',
							downloadUrl: 'https://downloads.example/fallback.torrent',
							categories: []
						},
						{
							guid: 'link-rejected-2',
							indexerId: 1,
							indexer: 'MockIndexer',
							title: 'Mock.Rejected.Links.1080p',
							protocol: 'torrent',
							size: 1024,
							age: 1,
							seeders: 5,
							leechers: 1,
							magnetUrl: 'javascript:alert(1)',
							downloadUrl: 'data:text/html,<script>alert(1)</script>',
							categories: []
						}
					])
				});
			});
			try {
				await page.getByPlaceholder('Search releases across indexers...').fill('LinkAllowlist');
				await page.getByRole('button', { name: 'Search', exact: true }).click();
				await page.getByText('Mock.Fallback.HTTPS.2160p').waitFor({ timeout: 5000 });
				await page.getByText('Mock.Rejected.Links.1080p').waitFor({ timeout: 5000 });

				const fallbackLink = page.getByRole('link', {
					name: 'Open link for Mock.Fallback.HTTPS.2160p'
				});
				await fallbackLink.waitFor({ timeout: 5000 });
				const fallbackHref = await fallbackLink.getAttribute('href');
				if (fallbackHref !== 'https://downloads.example/fallback.torrent') {
					throw new Error(`Expected HTTPS fallback href, got ${JSON.stringify(fallbackHref)}`);
				}

				const rejectedLinkCount = await page
					.getByRole('link', { name: 'Open link for Mock.Rejected.Links.1080p' })
					.count();
				if (rejectedLinkCount !== 0) {
					throw new Error(`Expected no direct link when both URLs are rejected, got ${rejectedLinkCount}`);
				}
			} finally {
				await page.unroute(searchRoutePattern);
			}

			// G) Add Movie lookup (/add) & Add Series lookup (/add?type=series)
			await page.goto(`${BASE_URL}/add`, { waitUntil: 'networkidle' });
			await page.getByPlaceholder('Search for a film...').fill('Dune');
			await page.getByRole('button', { name: 'Search', exact: true }).click();
			await page.locator('main').getByText('Dune').first().waitFor({ timeout: 10000 });
			await assertNoHorizontalOverflow(page, 'desktop /add');

			// G2) Overlapping out-of-order lookups on /add: newer search must stay enabled during
			// debounce and win over a delayed earlier response.
			const movieLookupPattern = '**/api/v3/movie/lookup*';
			let releaseStaleResponse = () => {};
			const staleGate = new Promise((resolve) => {
				releaseStaleResponse = resolve;
			});
			await page.route(movieLookupPattern, async (route) => {
				const url = new URL(route.request().url());
				const term = url.searchParams.get('term') || '';
				if (term === 'StaleFilm') {
					await staleGate;
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						headers: { 'x-smoke-response': 'stale-movie-lookup' },
						body: JSON.stringify([
							{
								id: 0,
								tmdbId: 990001,
								title: 'Stale Overlap Film',
								year: 2020,
								runtime: 100,
								studio: 'Old Studio',
								overview: 'Delayed response from an earlier lookup that must be ignored.',
								images: []
							}
						])
					});
					return;
				}
				if (term === 'FreshFilm') {
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						body: JSON.stringify([
							{
								id: 0,
								tmdbId: 990002,
								title: 'Fresh Overlap Film',
								year: 2025,
								runtime: 120,
								studio: 'New Studio',
								overview: 'Newer lookup response that must remain displayed.',
								images: []
							}
						])
					});
					return;
				}
				await route.continue();
			});
			try {
				const movieInput = page.getByPlaceholder('Search for a film...');
				const searchButton = page.getByRole('button', { name: 'Search', exact: true });

				const staleRequestPromise = page.waitForRequest(
					(req) => {
						const url = new URL(req.url());
						return (
							url.pathname.endsWith('/api/v3/movie/lookup') &&
							url.searchParams.get('term') === 'StaleFilm'
						);
					},
					{ timeout: 5000 }
				);
				await movieInput.fill('StaleFilm');
				await staleRequestPromise;

				// Typing a new query supersedes the in-flight request and keeps Search enabled during debounce
				await movieInput.fill('FreshFilm');
				if (await searchButton.isDisabled()) {
					throw new Error('Expected Search button to remain enabled while debounce is pending');
				}
				await searchButton.click();
				await page.locator('main').getByText('Fresh Overlap Film').waitFor({ timeout: 5000 });

				// Release the delayed earlier lookup and verify it does not clobber the newer results
				releaseStaleResponse();
				await waitForRenderedResponse(page, 'stale-movie-lookup');

				if ((await page.locator('main').getByText('Fresh Overlap Film').count()) !== 1) {
					throw new Error('Expected Fresh Overlap Film to remain rendered after stale lookup resolved');
				}
				if ((await page.locator('main').getByText('Stale Overlap Film').count()) !== 0) {
					throw new Error('Unexpected Stale Overlap Film overwrote newer lookup results');
				}
			} finally {
				releaseStaleResponse();
				await page.unroute(movieLookupPattern);
			}

			await page.goto(`${BASE_URL}/add?type=series`, { waitUntil: 'networkidle' });
			await page.getByPlaceholder('Search for a TV series...').fill('The Bear');
			await page.getByRole('button', { name: 'Search', exact: true }).click();
			await page.locator('main').getByRole('heading', { name: /The Bear/i }).waitFor({ timeout: 10000 });
			await page.getByRole('button', { name: /Add to library/i }).first().waitFor({ timeout: 5000 });
			await assertNoHorizontalOverflow(page, 'desktop /add?type=series');
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-add-series.png'),
				fullPage: false
			});

			// H) Activity tabs (movie + TV history & blocklist)
			await page.goto(`${BASE_URL}/activity`, { waitUntil: 'networkidle' });
			await page.locator('main').getByText('Breaking.Bad.S02E01.1080p.BluRay.x264-DEMAND').first().waitFor({ timeout: 10000 });
			await page.getByRole('tab', { name: /Blocklist/i }).click();
			await page.waitForTimeout(200);
			await page.getByRole('tab', { name: /History/i }).click();

			// I) Settings all 12 tabs + TV/Prowlarr verification screenshot
			await page.goto(`${BASE_URL}/settings`, { waitUntil: 'networkidle' });
			const settingsTabs = [
				'Root folders',
				'TV root folders',
				'Quality profiles',
				'Custom formats',
				'Indexers',
				'Indexer proxies',
				'Indexer stats',
				'Download clients',
				'Notifications',
				'Media & naming',
				'TV naming',
				'General & system'
			];
			for (const tabLabel of settingsTabs) {
				await page.getByRole('tab', { name: tabLabel, exact: true }).click();
				await page.waitForTimeout(150);
				await assertNoHorizontalOverflow(page, `desktop /settings (${tabLabel})`);
			}
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-settings-general.png'),
				fullPage: false
			});

			// Verify ordinary host settings save omits read-only apiKey
			const hostConfigPattern = '**/api/v3/config/host';
			let capturedHostUpdate = null;
			await page.route(hostConfigPattern, async (route) => {
				if (route.request().method() === 'PUT') {
					capturedHostUpdate = route.request().postDataJSON();
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						body: JSON.stringify({ ...capturedHostUpdate, apiKey: API_KEY })
					});
					return;
				}
				await route.continue();
			});
			try {
				const putHostResponse = page.waitForResponse(
					(res) => res.url().includes('/api/v3/config/host') && res.request().method() === 'PUT'
				);
				await page.getByRole('button', { name: 'Save host settings', exact: true }).click();
				await putHostResponse;
				if (!capturedHostUpdate) {
					throw new Error('Expected PUT /api/v3/config/host when saving host settings');
				}
				if ('apiKey' in capturedHostUpdate) {
					throw new Error(
						`Expected ordinary host settings save to omit read-only apiKey, got keys ${JSON.stringify(Object.keys(capturedHostUpdate))}`
					);
				}
			} finally {
				await page.unroute(hostConfigPattern);
			}

			await page.getByRole('tab', { name: 'TV root folders', exact: true }).click();
			await page.locator('main').getByText('/tv').first().waitFor({ timeout: 5000 });
			await page.getByRole('tab', { name: 'TV naming', exact: true }).click();
			await page.locator('main').getByText('Standard episode format').waitFor({ timeout: 5000 });
			await page.getByRole('tab', { name: 'Indexer proxies', exact: true }).click();
			await page.locator('main').getByText('FlareSolverr Local').waitFor({ timeout: 5000 });
			await page.getByRole('tab', { name: 'Indexer stats', exact: true }).click();
			await page.locator('main').getByText('Prowlarr Torznab').first().waitFor({ timeout: 5000 });
			await page.locator('main').getByText('NZBgeek').first().waitFor({ timeout: 5000 });
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-settings-tv-prowlarr.png'),
				fullPage: false
			});

			// Verify Notifications tab + ProviderEditorModal Media Scope select field works cleanly in Chromium
			await page.getByRole('tab', { name: 'Notifications', exact: true }).click();
			await page.getByRole('button', { name: 'Add notification' }).click();
			const mediaScopeSelect = page.getByLabel('Media Scope');
			await mediaScopeSelect.waitFor({ timeout: 5000 });
			await mediaScopeSelect.selectOption('series');
			if ((await mediaScopeSelect.inputValue()) !== 'series') {
				throw new Error(`Expected Media Scope select value 'series', got '${await mediaScopeSelect.inputValue()}'`);
			}
			await mediaScopeSelect.selectOption('');
			if ((await mediaScopeSelect.inputValue()) !== '') {
				throw new Error(`Expected Media Scope select value '', got '${await mediaScopeSelect.inputValue()}'`);
			}
			await page.getByRole('button', { name: 'Cancel' }).click();
			await page.waitForTimeout(150);

			// J) Migration Radarr | Sonarr | Prowlarr tabs & zip dropzone
			await page.goto(`${BASE_URL}/migration`, { waitUntil: 'networkidle' });
			const sourceTablist = page.getByRole('tablist', { name: 'Migration source' });
			await sourceTablist.getByRole('tab', { name: 'Radarr' }).waitFor({ timeout: 5000 });
			await sourceTablist.getByRole('tab', { name: 'Sonarr' }).waitFor({ timeout: 5000 });
			await sourceTablist.getByRole('tab', { name: 'Prowlarr' }).waitFor({ timeout: 5000 });
			await page.getByText('Drop your Radarr backup zip here').waitFor({ timeout: 5000 });
			await page.getByRole('tab', { name: 'Live Radarr API' }).click();
			await page.getByLabel('Radarr base URL').waitFor({ timeout: 5000 });
			await page.getByRole('tab', { name: 'CLI command' }).click();
			await page
				.getByRole('tablist', { name: 'CLI source mode' })
				.getByRole('tab', { name: 'Live Radarr API' })
				.click();
			await page.getByText('--url http://radarr:7878').waitFor({ timeout: 5000 });
			await page.getByRole('tab', { name: 'Upload backup zip' }).click();

			await page.goto(`${BASE_URL}/migration?source=sonarr`, { waitUntil: 'networkidle' });
			await page.locator('main').getByRole('heading', { name: 'Sonarr migration' }).waitFor({ timeout: 10000 });
			await page.getByText('Drop your Sonarr backup zip here').waitFor({ timeout: 5000 });
			await assertNoHorizontalOverflow(page, 'desktop /migration?source=sonarr');
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-migration-sonarr.png'),
				fullPage: false
			});

			await page.goto(`${BASE_URL}/migration?source=prowlarr`, { waitUntil: 'networkidle' });
			await page.locator('main').getByRole('heading', { name: 'Prowlarr migration' }).waitFor({ timeout: 10000 });
			await page.getByText('Drop your Prowlarr backup zip here').waitFor({ timeout: 5000 });
			await assertNoHorizontalOverflow(page, 'desktop /migration?source=prowlarr');
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-migration-prowlarr.png'),
				fullPage: false
			});

			// K) Bazarr migration tab: preview zip, verify confirmation, replace zip, verify confirmation clears
			await page.goto(`${BASE_URL}/migration?source=bazarr`, { waitUntil: 'networkidle' });
			await page.locator('main').getByRole('heading', { name: 'Bazarr migration' }).waitFor({ timeout: 10000 });
			await page.getByText('Drop your Bazarr backup zip here').waitFor({ timeout: 5000 });
			await assertNoHorizontalOverflow(page, 'desktop /migration?source=bazarr');
			const bazarrZipFixture = fs.readFileSync(
				path.join(path.dirname(fileURLToPath(import.meta.url)), 'fixtures', 'bazarr-config-only.zip')
			);
			await page.locator('#migration-backup-file').setInputFiles({
				name: 'bazarr_backup_v1.6.2_a.zip',
				mimeType: 'application/zip',
				buffer: bazarrZipFixture
			});
			await page.getByRole('button', { name: 'Preview (dry run)' }).click();
			await page.getByRole('heading', { name: 'Dry-run preview' }).waitFor({ timeout: 10000 });
			await page.getByRole('button', { name: 'Run import now' }).waitFor({ timeout: 5000 });
			// Active-tab guard: switching to Live Bazarr API hides confirmation; returning restores it.
			await page.getByRole('tab', { name: 'Live Bazarr API', exact: true }).click();
			await page.getByRole('button', { name: 'Run import now' }).waitFor({ state: 'detached', timeout: 5000 });
			await page.getByRole('tab', { name: 'Upload backup zip', exact: true }).click();
			await page.getByRole('button', { name: 'Run import now' }).waitFor({ timeout: 5000 });
			// Selecting an empty replacement zip must clear the previous file, disable preview/import, and hide confirmation.
			await page.locator('#migration-backup-file').setInputFiles({
				name: 'empty.zip',
				mimeType: 'application/zip',
				buffer: Buffer.alloc(0)
			});
			await page.getByRole('button', { name: 'Run import now' }).waitFor({ state: 'detached', timeout: 5000 });
			if (!(await page.getByRole('button', { name: 'Preview (dry run)' }).isDisabled())) {
				throw new Error('Expected Preview button to be disabled after selecting an empty replacement zip');
			}
			// Selecting a second valid zip must keep the stale preview confirmation hidden.
			await page.locator('#migration-backup-file').setInputFiles({
				name: 'bazarr_backup_v1.6.2_b.zip',
				mimeType: 'application/zip',
				buffer: bazarrZipFixture
			});
			if ((await page.getByRole('button', { name: 'Run import now' }).count()) !== 0) {
				throw new Error('Expected Run import now button to disappear after replacing previewed Bazarr zip');
			}
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-migration-bazarr.png'),
				fullPage: false
			});

			// L) Subtitles pagination across History and Blocklist tabs
			await page.goto(`${BASE_URL}/subtitles`, { waitUntil: 'networkidle' });
			await page.locator('main').getByRole('heading', { name: 'Subtitles', exact: true }).waitFor({ timeout: 10000 });
			await assertNoHorizontalOverflow(page, 'desktop /subtitles');
			await page.getByRole('tab', { name: /History/ }).click();
			await page.getByText('Showing 1–25 of 30 · Page 1 of 2').waitFor({ timeout: 10000 });
			await page.getByText('Smoke subtitle history #30').waitFor({ timeout: 5000 });
			await page.getByRole('button', { name: 'Next' }).click();
			await page.getByText('Showing 26–30 of 30 · Page 2 of 2').waitFor({ timeout: 10000 });
			await page.getByText('Smoke subtitle history #01').waitFor({ timeout: 5000 });
			await page.getByRole('button', { name: 'Prev' }).click();
			await page.getByText('Showing 1–25 of 30 · Page 1 of 2').waitFor({ timeout: 10000 });
			await page.getByLabel('Rows per page').selectOption('50');
			await page.getByText('Showing 1–30 of 30 · Page 1 of 1').waitFor({ timeout: 10000 });
			await page.getByLabel('Rows per page').selectOption('25');
			await page.getByText('Showing 1–25 of 30 · Page 1 of 2').waitFor({ timeout: 10000 });
			await page.getByRole('tab', { name: /Blocklist/ }).click();
			await page.getByText('Showing 1–25 of 30 · Page 1 of 2').waitFor({ timeout: 10000 });
			await page.getByText('smoke-bl-30', { exact: true }).waitFor({ timeout: 5000 });
			await page.getByRole('button', { name: 'Next' }).click();
			await page.getByText('Showing 26–30 of 30 · Page 2 of 2').waitFor({ timeout: 10000 });
			await page.getByText('smoke-bl-01', { exact: true }).waitFor({ timeout: 5000 });
			await page.screenshot({
				path: path.join(OUT_DIR, 'desktop-subtitles-pagination.png'),
				fullPage: false
			});
		});

		await desktopContext.close();

		// 2. Mobile 390x844 walkthrough
		const mobileContext = await browser.newContext({ viewport: { width: 390, height: 844 } });
		const mobilePage = await mobileContext.newPage();

		const mobileRoutes = [
			...baseRoutes,
			{ name: 'search', path: '/search', waitFor: 'Indexer search' },
			{ name: 'add-series', path: '/add?type=series', waitFor: 'Add media' },
			{ name: 'migration-sonarr', path: '/migration?source=sonarr', waitFor: 'Sonarr migration' },
			{ name: 'migration-prowlarr', path: '/migration?source=prowlarr', waitFor: 'Prowlarr migration' },
			{ name: 'subtitles', path: '/subtitles', waitFor: 'Subtitles' }
		];

		await assertNoErrors(mobilePage, async () => {
			await mobilePage.goto(`${BASE_URL}/?apikey=${encodeURIComponent(API_KEY)}`, {
				waitUntil: 'networkidle'
			});
			for (const route of mobileRoutes) {
				await mobilePage.goto(`${BASE_URL}${route.path}`, { waitUntil: 'networkidle' });
				await mobilePage.locator('main').getByText(route.waitFor).first().waitFor({ timeout: 10000 });
				await mobilePage.waitForTimeout(200);
				await assertNoHorizontalOverflow(mobilePage, `mobile ${route.path}`);

				if (route.path === '/series') {
					await mobilePage.locator('main').getByText('Breaking Bad').first().waitFor({ timeout: 10000 });
					await assertPosterWallClean(mobilePage, 'mobile /series');
				}
				if (route.path === '/calendar') {
					await mobilePage.locator('main').getByText('Severance').first().waitFor({ timeout: 10000 });
				}
				if (route.path === '/subtitles') {
					await mobilePage.getByRole('tab', { name: /History/ }).click();
					await mobilePage.getByText('Showing 1–25 of 30 · Page 1 of 2').waitFor({ timeout: 10000 });
					await mobilePage.getByRole('button', { name: 'Next' }).click();
					await mobilePage.getByText('Showing 26–30 of 30 · Page 2 of 2').waitFor({ timeout: 10000 });
					await assertNoHorizontalOverflow(mobilePage, 'mobile /subtitles history page 2');
				}
				if (route.path === '/search') {
					await mobilePage.getByPlaceholder('Search releases across indexers...').fill('Severance');
					await mobilePage.getByRole('button', { name: 'Search', exact: true }).click();
					await mobilePage.getByText('Severance.S02E02.1080p.BluRay.x264-FLUX').first().waitFor({ timeout: 10000 });
					await assertNoHorizontalOverflow(mobilePage, 'mobile /search (results)');
				}

				await mobilePage.screenshot({
					path: path.join(OUT_DIR, `mobile-${route.name}.png`),
					fullPage: false
				});
			}

			// Test mobile navigation drawer open/close
			await mobilePage.getByRole('button', { name: 'Open navigation menu' }).click();
			await mobilePage.getByRole('button', { name: 'Close navigation menu' }).waitFor({ timeout: 5000 });
			await mobilePage.screenshot({
				path: path.join(OUT_DIR, 'mobile-nav-drawer.png'),
				fullPage: false
			});
			await mobilePage.getByRole('button', { name: 'Close navigation menu' }).click();
		});

		await mobileContext.close();

		// 3. AuthGate API key unlock verification (fresh context without key)
		const apiKeyAuthContext = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const apiKeyAuthPage = await apiKeyAuthContext.newPage();
		await assertNoErrors(apiKeyAuthPage, async () => {
			await apiKeyAuthPage.goto(`${BASE_URL}/`, { waitUntil: 'networkidle' });
			await apiKeyAuthPage.getByText('Create your Telecine account').waitFor({ timeout: 10000 });
			await apiKeyAuthPage.getByRole('button', { name: 'Or connect with API key' }).click();
			await apiKeyAuthPage.getByText('Connect to Telecine').waitFor({ timeout: 5000 });
			await apiKeyAuthPage.getByText('config.yaml').waitFor({ timeout: 5000 });
			if ((await apiKeyAuthPage.getByText('telecine.yaml').count()) > 0) {
				throw new Error('Unexpected stale telecine.yaml reference in AuthGate');
			}
			await apiKeyAuthPage.getByLabel('API key').fill(API_KEY);
			await apiKeyAuthPage.getByRole('button', { name: 'Connect' }).click();
			await apiKeyAuthPage.getByText('Movies library').waitFor({ timeout: 10000 });
		});
		await apiKeyAuthContext.close();

		// 4. First-run Forms account creation, cookie browsing across Radarr/Sonarr/Prowlarr, sign out, and sign back in
		const formsContext = await browser.newContext({ viewport: { width: 1280, height: 800 } });
		const formsPage = await formsContext.newPage();
		await assertNoErrors(formsPage, async () => {
			await formsPage.goto(`${BASE_URL}/`, { waitUntil: 'networkidle' });
			await formsPage.getByText('Create your Telecine account').waitFor({ timeout: 10000 });

			// Verify switching from setup to API-key entry and back without reloading
			await formsPage.getByRole('button', { name: 'Or connect with API key' }).click();
			await formsPage.getByText('Connect to Telecine').waitFor({ timeout: 5000 });
			await formsPage.getByRole('button', { name: 'Create an account instead' }).click();
			await formsPage.getByText('Create your Telecine account').waitFor({ timeout: 5000 });

			await formsPage.screenshot({
				path: path.join(OUT_DIR, 'desktop-auth-setup.png'),
				fullPage: false
			});

			await formsPage.getByLabel('Username').fill('admin');
			await formsPage.getByLabel('Password', { exact: true }).fill('telecine-smoke-2026');
			await formsPage.getByLabel('Confirm password').fill('telecine-smoke-2026');
			await formsPage.getByRole('button', { name: 'Create account' }).click();

			await formsPage.locator('main').getByText('Movies library').first().waitFor({ timeout: 10000 });
			await formsPage.locator('[data-sse-state="connected"]').waitFor({ timeout: 10000 });

			const storedAfterSetup = await formsPage.evaluate(() => window.localStorage.getItem('telecine_api_key'));
			if (storedAfterSetup !== null) {
				throw new Error(`Expected no API key in localStorage after forms setup, got ${storedAfterSetup}`);
			}

			// Browse Radarr (/), Sonarr (/series), and Prowlarr (/search) using only session cookie
			await formsPage.goto(`${BASE_URL}/series`, { waitUntil: 'networkidle' });
			await formsPage.locator('main').getByText('Breaking Bad').first().waitFor({ timeout: 10000 });
			await formsPage.goto(`${BASE_URL}/search`, { waitUntil: 'networkidle' });
			await formsPage.locator('main').getByText('/prowlarr/all/api').first().waitFor({ timeout: 10000 });

			// Sign out and verify AuthGate switches to login mode
			await formsPage.getByRole('button', { name: 'Sign out' }).click();
			await formsPage.getByText('Sign in to Telecine').waitFor({ timeout: 10000 });

			// Verify switching from login to API-key entry and back without reloading
			await formsPage.getByRole('button', { name: 'Sign in with API key' }).click();
			await formsPage.getByText('Connect to Telecine').waitFor({ timeout: 5000 });
			await formsPage.getByRole('button', { name: 'Sign in with username and password' }).click();
			await formsPage.getByText('Sign in to Telecine').waitFor({ timeout: 5000 });

			await formsPage.screenshot({
				path: path.join(OUT_DIR, 'desktop-auth-gate.png'),
				fullPage: false
			});

			// Sign back in with username & password (unlocks current /search route)
			await formsPage.getByLabel('Username').fill('admin');
			await formsPage.getByLabel('Password', { exact: true }).fill('telecine-smoke-2026');
			await formsPage.getByRole('button', { name: 'Sign in', exact: true }).click();
			await formsPage.locator('main').getByText('Indexer search').first().waitFor({ timeout: 10000 });
			await formsPage.locator('[data-sse-state="connected"]').waitFor({ timeout: 10000 });
			await formsPage.goto(`${BASE_URL}/`, { waitUntil: 'networkidle' });
			await formsPage.locator('main').getByText('Movies library').first().waitFor({ timeout: 10000 });

			const storedAfterLogin = await formsPage.evaluate(() => window.localStorage.getItem('telecine_api_key'));
			if (storedAfterLogin !== null) {
				throw new Error(`Expected no API key in localStorage after forms login, got ${storedAfterLogin}`);
			}
		});
		await formsContext.close();

		// 5. AuthGate non-forms (external) locked state: opens API-key entry directly with no password-mode controls
		for (const hasCredentials of [false, true]) {
			const externalAuthContext = await browser.newContext({ viewport: { width: 1280, height: 800 } });
			const externalAuthPage = await externalAuthContext.newPage();
			await assertNoErrors(externalAuthPage, async () => {
				await externalAuthPage.route('**/api/v3/auth/status', async (route) => {
					if (route.request().method() !== 'GET') {
						await route.continue();
						return;
					}
					await route.fulfill({
						status: 200,
						contentType: 'application/json',
						body: JSON.stringify({
							authenticated: false,
							hasCredentials,
							authMethod: 'external',
							username: ''
						})
					});
				});

				await externalAuthPage.goto(`${BASE_URL}/`, { waitUntil: 'networkidle' });
				await externalAuthPage.getByLabel('API key').waitFor({ state: 'visible', timeout: 10000 });
				await externalAuthPage.getByText('Connect to Telecine').waitFor({ state: 'visible', timeout: 5000 });

				for (const forbiddenLabel of [
					'Create an account instead',
					'Sign in with username and password',
					'Or connect with API key'
				]) {
					if ((await externalAuthPage.getByRole('button', { name: forbiddenLabel }).count()) !== 0) {
						throw new Error(
							`Unexpected password-mode switch "${forbiddenLabel}" when authMethod=external, hasCredentials=${hasCredentials}`
						);
					}
				}
				for (const forbiddenHeading of ['Create your Telecine account', 'Sign in to Telecine']) {
					if ((await externalAuthPage.getByText(forbiddenHeading).count()) !== 0) {
						throw new Error(
							`Unexpected password form "${forbiddenHeading}" when authMethod=external, hasCredentials=${hasCredentials}`
						);
					}
				}
			});
			await externalAuthContext.close();
		}

		const files = fs.readdirSync(OUT_DIR).sort();
		console.log(`Smoke test passed! Captured ${files.length} screenshots in ${OUT_DIR}`);
	} finally {
		await browser.close();
	}
}

main().catch((err) => {
	console.error(err);
	process.exit(1);
});
