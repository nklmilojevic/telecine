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

async function main() {
	const browser = await chromium.launch({
		executablePath: CHROME_PATH,
		headless: true,
		args: ['--no-sandbox', '--disable-gpu']
	});

	try {
		// 1. Desktop 1440x900 walkthrough with ?apikey= persistence
		const desktopContext = await browser.newContext({ viewport: { width: 1440, height: 900 } });
		const page = await desktopContext.newPage();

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

			// E) Calendar (/calendar) — verify seeded current-week episodes render
			await page.goto(`${BASE_URL}/calendar`, { waitUntil: 'networkidle' });
			await page.locator('main').getByText('Severance').first().waitFor({ timeout: 10000 });
			await page.locator('main').getByText('Andor').first().waitFor({ timeout: 10000 });
			await assertNoHorizontalOverflow(page, 'desktop /calendar');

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

			// G) Add Movie lookup (/add) & Add Series lookup (/add?type=series)
			await page.goto(`${BASE_URL}/add`, { waitUntil: 'networkidle' });
			await page.getByPlaceholder('Search for a film...').fill('Dune');
			await page.getByRole('button', { name: 'Search', exact: true }).click();
			await page.locator('main').getByText('Dune').first().waitFor({ timeout: 10000 });
			await assertNoHorizontalOverflow(page, 'desktop /add');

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
