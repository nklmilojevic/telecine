<script lang="ts">
	import { onMount } from 'svelte';
	import { page } from '$app/state';
	import {
		Upload,
		Globe,
		Terminal,
		Copy,
		Check,
		X,
		FileArchive,
		Loader2,
		AlertTriangle,
		Play
	} from '@lucide/svelte';
	import { api, ApiError, getStoredApiKey, setStoredApiKey } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { eventStore } from '$lib/events.svelte';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		BazarrMigrationReport,
		MaskedSecretProvider,
		MigrationEntityCounts,
		MigrationMissingFile,
		ProwlarrMigrationReport,
		RadarrMigrationReport,
		SkippedProvider,
		SonarrMigrationReport
	} from '$lib/types';
	import { formatBytes } from '$lib/utils';

	type MigrationSourceApp = 'radarr' | 'sonarr' | 'prowlarr' | 'bazarr';
	type MigrationTab = 'upload' | 'live' | 'cli';
	type CliMode = 'offline' | 'live';

	interface SourceConfig {
		label: string;
		defaultUrl: string;
		zipPattern: string;
		dbName: string;
		configName: string;
		cliCommand: string;
		cliSampleZip: string;
		keyPlaceholder: string;
		apiPathHint: string;
	}

	const SOURCE_CONFIG: Record<MigrationSourceApp, SourceConfig> = {
		radarr: {
			label: 'Radarr',
			defaultUrl: 'http://radarr:7878',
			zipPattern: 'radarr_backup_*.zip',
			dbName: 'radarr.db',
			configName: 'config.xml',
			cliCommand: 'telecine import-radarr',
			cliSampleZip: '/backups/radarr_backup_v5.zip',
			keyPlaceholder: '<RADARR_API_KEY>',
			apiPathHint: '/api/v3'
		},
		sonarr: {
			label: 'Sonarr',
			defaultUrl: 'http://sonarr:8989',
			zipPattern: 'sonarr_backup_*.zip',
			dbName: 'sonarr.db',
			configName: 'config.xml',
			cliCommand: 'telecine import-sonarr',
			cliSampleZip: '/backups/sonarr_backup_v4.zip',
			keyPlaceholder: '<SONARR_API_KEY>',
			apiPathHint: '/api/v3'
		},
		prowlarr: {
			label: 'Prowlarr',
			defaultUrl: 'http://prowlarr:9696',
			zipPattern: 'prowlarr_backup_*.zip',
			dbName: 'prowlarr.db',
			configName: 'config.xml',
			cliCommand: 'telecine import-prowlarr',
			cliSampleZip: '/backups/prowlarr_backup_v1.zip',
			keyPlaceholder: '<PROWLARR_API_KEY>',
			apiPathHint: '/api/v1'
		},
		bazarr: {
			label: 'Bazarr',
			defaultUrl: 'http://bazarr:6767',
			zipPattern: 'bazarr_backup_*.zip',
			dbName: 'bazarr.db',
			configName: 'config.yaml',
			cliCommand: 'telecine import-bazarr',
			cliSampleZip: '/backups/bazarr_backup_v1.zip',
			keyPlaceholder: '<BAZARR_API_KEY>',
			apiPathHint: '/api'
		}
	};

	interface NormalizedReport {
		app: MigrationSourceApp;
		source: string;
		dryRun: boolean;
		apiKeyPreserved: boolean;
		newApiKey?: string;
		extraNote?: string;
		rows: Array<{ label: string; counts: MigrationEntityCounts }>;
		skippedProviders: SkippedProvider[];
		providersNeedingCredentials: MaskedSecretProvider[];
		missingFiles: MigrationMissingFile[];
		missingFilesFingerprint: string;
		warnings: string[];
	}

	let sourceApp = $state<MigrationSourceApp>('radarr');
	let activeTab = $state<MigrationTab>('upload');

	let loading = $state(true);
	let loadError = $state('');

	let counts = $state({
		movies: 0,
		series: 0,
		profiles: 0,
		customFormats: 0,
		indexers: 0,
		downloadClients: 0,
		notifications: 0,
		tags: 0
	});

	// Upload backup zip state
	let selectedFile = $state<File | null>(null);
	let dragOver = $state(false);
	let fileResetKey = $state(0);
	let includeHistory = $state(true);
	let preserveApiKey = $state(true);
	let dryRunDefault = $state(false);
	let sourceTimezone = $state('');

	// Live API state
	let liveApiUrl = $state(SOURCE_CONFIG.radarr.defaultUrl);
	let liveApiSecret = $state('');

	interface PreviewSnapshot {
		app: MigrationSourceApp;
		origin: 'upload' | 'live';
		file: File | null;
		url: string;
		apiKey: string;
		includeHistory: boolean;
		preserveApiKey: boolean;
		sourceTimezone: string;
	}

	// Execution & report state
	let running = $state(false);
	let runningAction = $state<'preview' | 'import' | null>(null);
	let runError = $state('');
	let report = $state<NormalizedReport | null>(null);
	let lastRunOrigin = $state<'upload' | 'live' | null>(null);
	let lastRunApp = $state<MigrationSourceApp>('radarr');
	let previewSnapshot = $state<PreviewSnapshot | null>(null);
	// The user's confirmation to skip the files the preview lists as missing.
	let confirmSkipMissing = $state(false);

	// CLI command generator state
	let cliMode = $state<CliMode>('offline');
	let cliBackupPath = $state(SOURCE_CONFIG.radarr.cliSampleZip);
	let cliPreserveApiKey = $state(true);
	let cliIncludeHistory = $state(true);
	let cliSourceTimezone = $state('');
	let cliDryRun = $state(true);
	let cliLiveUrl = $state(SOURCE_CONFIG.radarr.defaultUrl);
	let cliLiveApiKey = $state(SOURCE_CONFIG.radarr.keyPlaceholder);
	let copied = $state(false);

	const cfg = $derived(SOURCE_CONFIG[sourceApp]);

	function applySourceDefaults(next: MigrationSourceApp) {
		if (next === sourceApp) return;
		liveApiSecret = '';
		sourceApp = next;
		const c = SOURCE_CONFIG[next];
		liveApiUrl = c.defaultUrl;
		cliLiveUrl = c.defaultUrl;
		cliBackupPath = c.cliSampleZip;
		cliLiveApiKey = c.keyPlaceholder;
		selectedFile = null;
		fileResetKey += 1;
		runError = '';
		report = null;
		previewSnapshot = null;
	}

	async function loadCounts() {
		loading = true;
		loadError = '';
		try {
			const [moviesRes, seriesRes, profsRes, cfsRes, idxsRes, dlsRes, notifsRes, tagsRes] =
				await Promise.allSettled([
					api.listMovies(),
					sonarrApi.listSeries(),
					api.listQualityProfiles(),
					api.listCustomFormats(),
					api.listIndexers(),
					api.listDownloadClients(),
					api.listNotifications(),
					api.listTags()
				]);

			counts = {
				movies: moviesRes.status === 'fulfilled' ? moviesRes.value.length : 0,
				series: seriesRes.status === 'fulfilled' ? seriesRes.value.length : 0,
				profiles: profsRes.status === 'fulfilled' ? profsRes.value.length : 0,
				customFormats: cfsRes.status === 'fulfilled' ? cfsRes.value.length : 0,
				indexers: idxsRes.status === 'fulfilled' ? idxsRes.value.length : 0,
				downloadClients: dlsRes.status === 'fulfilled' ? dlsRes.value.length : 0,
				notifications: notifsRes.status === 'fulfilled' ? notifsRes.value.length : 0,
				tags: tagsRes.status === 'fulfilled' ? tagsRes.value.length : 0
			};
		} catch (err) {
			loadError = err instanceof ApiError ? err.message : 'Failed to load catalog summary';
		} finally {
			loading = false;
		}
	}

	onMount(() => {
		const initialSource = page.url.searchParams.get('source');
		if (
			initialSource === 'sonarr' ||
			initialSource === 'prowlarr' ||
			initialSource === 'radarr' ||
			initialSource === 'bazarr'
		) {
			applySourceDefaults(initialSource);
		}
		void loadCounts();
	});

	function selectZipFile(file: File | null) {
		runError = '';
		if (!file) {
			selectedFile = null;
			if (previewSnapshot?.origin === 'upload') previewSnapshot = null;
			return;
		}
		if (!file.name.toLowerCase().endsWith('.zip')) {
			clearSelectedFile();
			runError = `Select a ${cfg.label} backup .zip file.`;
			return;
		}
		if (file.size === 0) {
			clearSelectedFile();
			runError = 'Selected backup zip file is empty.';
			return;
		}
		if (previewSnapshot?.origin === 'upload' && previewSnapshot.file !== file) {
			previewSnapshot = null;
		}
		selectedFile = file;
	}

	function handleFileInputChange(e: Event) {
		const target = e.currentTarget as HTMLInputElement;
		const file = target.files?.[0] ?? null;
		selectZipFile(file);
	}

	function clearSelectedFile() {
		selectedFile = null;
		if (previewSnapshot?.origin === 'upload') previewSnapshot = null;
		runError = '';
		fileResetKey += 1;
	}

	function handleDrop(e: DragEvent) {
		e.preventDefault();
		dragOver = false;
		const file = e.dataTransfer?.files?.[0] ?? null;
		selectZipFile(file);
	}

	function handleDragOver(e: DragEvent) {
		e.preventDefault();
		dragOver = true;
	}

	function handleDragLeave(e: DragEvent) {
		e.preventDefault();
		dragOver = false;
	}

	function normalizeRadarrReport(r: RadarrMigrationReport): NormalizedReport {
		return {
			app: 'radarr',
			source: r.source,
			dryRun: r.dryRun,
			apiKeyPreserved: r.preservedApiKey,
			newApiKey: r.newApiKey,
			extraNote: `Naming: ${r.namingUpdated ? 'updated' : 'unchanged'}. Media management: ${r.mediaManagementUpdated ? 'updated' : 'unchanged'}.`,
			rows: [
				{ label: 'Root folders', counts: r.rootFolders },
				{ label: 'Tags', counts: r.tags },
				{ label: 'Quality definitions', counts: r.qualityDefinitions },
				{ label: 'Custom formats', counts: r.customFormats },
				{ label: 'Quality profiles', counts: r.qualityProfiles },
				{ label: 'Remote path mappings', counts: r.remotePathMappings },
				{ label: 'Import exclusions', counts: r.importExclusions },
				{ label: 'Movies', counts: r.movies },
				{ label: 'Alternate titles', counts: r.movieAltTitles },
				{ label: 'Movie files', counts: r.movieFiles },
				{ label: 'Indexers', counts: r.indexers },
				{ label: 'Download clients', counts: r.downloadClients },
				{ label: 'Notifications', counts: r.notifications },
				{ label: 'Blocklist', counts: r.blocklist },
				{ label: 'History', counts: r.history }
			],
			skippedProviders: r.skippedProviders ?? [],
			providersNeedingCredentials: r.unresolvedSecretProviders ?? [],
			missingFiles: r.missingFiles ?? [],
			missingFilesFingerprint: r.missingFilesFingerprint ?? '',
			warnings: r.warnings ?? []
		};
	}

	function normalizeSonarrReport(r: SonarrMigrationReport): NormalizedReport {
		return {
			app: 'sonarr',
			source: r.source,
			dryRun: r.dryRun,
			apiKeyPreserved: r.apiKeyPreserved,
			newApiKey: r.newApiKey,
			rows: [
				{ label: 'Root folders', counts: r.counts.rootFolders },
				{ label: 'Tags', counts: r.counts.tags },
				{ label: 'Custom formats', counts: r.counts.customFormats },
				{ label: 'Quality profiles', counts: r.counts.qualityProfiles },
				{ label: 'Import exclusions', counts: r.counts.importExclusions },
				{ label: 'Series', counts: r.counts.series },
				{ label: 'Seasons', counts: r.counts.seasons },
				{ label: 'Episodes', counts: r.counts.episodes },
				{ label: 'Episode files', counts: r.counts.episodeFiles },
				{ label: 'Indexers', counts: r.counts.indexers },
				{ label: 'Download clients', counts: r.counts.downloadClients },
				{ label: 'Notifications', counts: r.counts.notifications },
				{ label: 'Blocklist', counts: r.counts.blocklist },
				{ label: 'History', counts: r.counts.history },
				{ label: 'Naming config', counts: r.counts.namingConfig }
			],
			skippedProviders: r.skippedProviders ?? [],
			providersNeedingCredentials: r.maskedSecretFields ?? [],
			missingFiles: r.missingFiles ?? [],
			missingFilesFingerprint: r.missingFilesFingerprint ?? '',
			warnings: r.warnings ?? []
		};
	}

	function normalizeProwlarrReport(r: ProwlarrMigrationReport): NormalizedReport {
		return {
			app: 'prowlarr',
			source: r.source,
			dryRun: r.dryRun,
			apiKeyPreserved: r.apiKeyPreserved,
			newApiKey: r.newApiKey,
			rows: [
				{ label: 'Tags', counts: r.counts.tags },
				{ label: 'Indexers', counts: r.counts.indexers },
				{ label: 'Indexer proxies', counts: r.counts.indexerProxies },
				{ label: 'Download clients', counts: r.counts.downloadClients },
				{ label: 'Notifications', counts: r.counts.notifications }
			],
			skippedProviders: r.skippedProviders ?? [],
			providersNeedingCredentials: r.maskedSecretFields ?? [],
			missingFiles: [],
			missingFilesFingerprint: '',
			warnings: r.warnings ?? []
		};
	}

	function normalizeBazarrReport(r: BazarrMigrationReport): NormalizedReport {
		return {
			app: 'bazarr',
			source: r.source,
			dryRun: r.dryRun,
			apiKeyPreserved: false,
			rows: [
				{ label: 'Language profiles', counts: r.counts.languageProfiles },
				{ label: 'Subtitle providers', counts: r.counts.providers },
				{ label: 'Subtitle settings', counts: r.counts.settings },
				{ label: 'Movie profile assignments', counts: r.counts.movieAssignments },
				{ label: 'Series profile assignments', counts: r.counts.seriesAssignments },
				{ label: 'Subtitle blocklist', counts: r.counts.blocklist },
				{ label: 'Subtitle history', counts: r.counts.history }
			],
			skippedProviders: r.skippedProviders ?? [],
			providersNeedingCredentials: r.maskedSecretFields ?? [],
			missingFiles: [],
			missingFilesFingerprint: '',
			warnings: r.warnings ?? []
		};
	}

	function previewSourceInputsMatch(snap: PreviewSnapshot | null): boolean {
		if (!snap || snap.app !== sourceApp) return false;
		if (snap.origin === 'upload') {
			if (!selectedFile || snap.file !== selectedFile) return false;
			if ((snap.app === 'radarr' || snap.app === 'bazarr') && snap.includeHistory !== includeHistory) {
				return false;
			}
			if (snap.app === 'bazarr' && snap.sourceTimezone !== sourceTimezone.trim()) {
				return false;
			}
			if (snap.app !== 'bazarr' && snap.preserveApiKey !== preserveApiKey) {
				return false;
			}
			return true;
		}
		if (snap.url !== liveApiUrl.trim() || snap.apiKey !== liveApiSecret.trim()) return false;
		if (snap.app === 'radarr' && snap.includeHistory !== includeHistory) return false;
		if ((snap.app === 'sonarr' || snap.app === 'prowlarr') && snap.preserveApiKey !== preserveApiKey) {
			return false;
		}
		return true;
	}

	function currentInputMatchesPreview(snap: PreviewSnapshot | null): boolean {
		if (!snap || snap.origin !== activeTab) return false;
		return previewSourceInputsMatch(snap);
	}

	async function finishMigrationResult(
		normalized: NormalizedReport,
		origin: 'upload' | 'live',
		snap: PreviewSnapshot
	) {
		report = normalized;
		confirmSkipMissing = false;
		lastRunOrigin = origin;
		lastRunApp = normalized.app;
		previewSnapshot = normalized.dryRun && previewSourceInputsMatch(snap) ? snap : null;
		if (!normalized.dryRun) {
			const previousKey = getStoredApiKey();
			if (normalized.newApiKey && normalized.newApiKey !== previousKey) {
				setStoredApiKey(normalized.newApiKey);
				eventStore.connect(normalized.newApiKey);
				toastStore.success(
					'Migration complete',
					`Preserved ${SOURCE_CONFIG[normalized.app].label} API key is now active for this session.`
				);
			} else if (normalized.newApiKey) {
				setStoredApiKey(normalized.newApiKey);
				eventStore.connect(normalized.newApiKey);
				toastStore.success('Migration complete', 'Backup imported into Telecine.');
			} else {
				toastStore.success('Migration complete', 'Data imported into Telecine.');
			}
			await loadCounts();
		}
	}

	async function runUploadMigration(dryRun: boolean, override?: PreviewSnapshot, reviewedMissingFiles: string | null = null) {
		const app = override?.app ?? sourceApp;
		const file = override?.file ?? selectedFile;
		const incHistory = override?.includeHistory ?? includeHistory;
		const keepKey = override?.preserveApiKey ?? preserveApiKey;
		const tz = (override?.sourceTimezone ?? sourceTimezone).trim();
		if (!file || running) return;
		const snap: PreviewSnapshot = {
			app,
			origin: 'upload',
			file,
			url: '',
			apiKey: '',
			includeHistory: incHistory,
			preserveApiKey: keepKey,
			sourceTimezone: tz
		};
		running = true;
		runningAction = dryRun ? 'preview' : 'import';
		runError = '';
		try {
			if (app === 'radarr') {
				const raw = await api.importRadarrBackup(file, {
					dryRun,
					includeHistory: incHistory,
					preserveApiKey: keepKey,
					skipMissingFiles: reviewedMissingFiles !== null,
					reviewedMissingFiles: reviewedMissingFiles ?? ''
				});
				await finishMigrationResult(normalizeRadarrReport(raw), 'upload', snap);
			} else if (app === 'sonarr') {
				const raw = await api.importSonarrBackup(file, {
					dryRun,
					preserveApiKey: keepKey,
					skipMissingFiles: reviewedMissingFiles !== null,
					reviewedMissingFiles: reviewedMissingFiles ?? ''
				});
				await finishMigrationResult(normalizeSonarrReport(raw), 'upload', snap);
			} else if (app === 'prowlarr') {
				const raw = await api.importProwlarrBackup(file, {
					dryRun,
					preserveApiKey: keepKey
				});
				await finishMigrationResult(normalizeProwlarrReport(raw), 'upload', snap);
			} else {
				const raw = await api.importBazarrBackup(file, {
					dryRun,
					includeHistory: incHistory,
					sourceTimezone: tz
				});
				await finishMigrationResult(normalizeBazarrReport(raw), 'upload', snap);
			}
		} catch (err) {
			runError = err instanceof ApiError ? err.message : 'Backup migration failed';
		} finally {
			running = false;
			runningAction = null;
		}
	}

	async function runLiveMigration(dryRun: boolean, override?: PreviewSnapshot, reviewedMissingFiles: string | null = null) {
		const app = override?.app ?? sourceApp;
		const url = (override?.url ?? liveApiUrl).trim();
		const apiKey = (override?.apiKey ?? liveApiSecret).trim();
		const incHistory = override?.includeHistory ?? includeHistory;
		const keepKey = override?.preserveApiKey ?? preserveApiKey;
		if (!url || !apiKey || running) return;
		const snap: PreviewSnapshot = {
			app,
			origin: 'live',
			file: null,
			url,
			apiKey,
			includeHistory: incHistory,
			preserveApiKey: keepKey,
			sourceTimezone: ''
		};
		running = true;
		runningAction = dryRun ? 'preview' : 'import';
		runError = '';
		try {
			if (app === 'radarr') {
				const raw = await api.importRadarrLive({
					url,
					apiKey,
					dryRun,
					includeHistory: incHistory,
					skipMissingFiles: reviewedMissingFiles !== null,
					reviewedMissingFiles: reviewedMissingFiles ?? ''
				});
				await finishMigrationResult(normalizeRadarrReport(raw), 'live', snap);
			} else if (app === 'sonarr') {
				const raw = await api.importSonarrLive({
					fromUrl: url,
					fromApiKey: apiKey,
					dryRun,
					preserveApiKey: keepKey,
					skipMissingFiles: reviewedMissingFiles !== null,
					reviewedMissingFiles: reviewedMissingFiles ?? ''
				});
				await finishMigrationResult(normalizeSonarrReport(raw), 'live', snap);
			} else if (app === 'prowlarr') {
				const raw = await api.importProwlarrLive({
					fromUrl: url,
					fromApiKey: apiKey,
					dryRun,
					preserveApiKey: keepKey
				});
				await finishMigrationResult(normalizeProwlarrReport(raw), 'live', snap);
			} else {
				const raw = await api.importBazarrLive({
					fromUrl: url,
					fromApiKey: apiKey,
					dryRun,
					includeHistory: false
				});
				await finishMigrationResult(normalizeBazarrReport(raw), 'live', snap);
			}
		} catch (err) {
			runError = err instanceof ApiError ? err.message : `Live ${SOURCE_CONFIG[app].label} migration failed`;
		} finally {
			running = false;
			runningAction = null;
		}
	}

	async function runFromPreview() {
		if (!report?.dryRun || running || !previewSnapshot || !currentInputMatchesPreview(previewSnapshot)) {
			return;
		}
		// The confirmation names the missing files this preview listed; the server
		// refuses the import if a different set is missing by then.
		const reviewed = confirmSkipMissing ? report.missingFilesFingerprint : null;
		if (previewSnapshot.origin === 'upload') {
			await runUploadMigration(false, previewSnapshot, reviewed);
		} else {
			await runLiveMigration(false, previewSnapshot, reviewed);
		}
	}

	const canRunFromPreview = $derived(
		Boolean(
			report?.dryRun &&
				lastRunApp === sourceApp &&
				currentInputMatchesPreview(previewSnapshot)
		)
	);
	const missingFilesConfirmed = $derived(!report || report.missingFiles.length === 0 || confirmSkipMissing);

	function shellQuote(arg: string): string {
		if (/^[A-Za-z0-9_./:@%+=,-]+$/.test(arg)) {
			return arg;
		}
		return `'${arg.replaceAll("'", "'\\''")}'`;
	}

	const generatedCommand = $derived.by(() => {
		const parts = [cfg.cliCommand];
		if (cliMode === 'offline') {
			const backupArg = cliBackupPath.trim() || `/path/to/${sourceApp}_backup.zip`;
			parts.push(`--backup ${shellQuote(backupArg)}`);
			if (sourceApp !== 'bazarr' && cliPreserveApiKey) parts.push('--preserve-api-key');
			if (sourceApp === 'bazarr') {
				if (!cliIncludeHistory) {
					parts.push('--include-history=false');
				}
				if (cliSourceTimezone.trim()) {
					parts.push(`--source-timezone ${shellQuote(cliSourceTimezone.trim())}`);
				}
			} else if (sourceApp === 'radarr' && cliIncludeHistory) {
				parts.push('--include-history');
			}
			if (cliDryRun) parts.push('--dry-run');
			return parts.join(' ');
		}
		const urlArg = cliLiveUrl.trim() || cfg.defaultUrl;
		parts.push(`--url ${shellQuote(urlArg)}`);
		if (sourceApp === 'bazarr') {
			parts.push('--api-key-stdin');
			if (cliDryRun) parts.push('--dry-run');
			return `printf '%s\\n' "$BAZARR_API_KEY" | ${parts.join(' ')}`;
		}
		const keyArg = cliLiveApiKey.trim() || cfg.keyPlaceholder;
		parts.push(`--api-key ${shellQuote(keyArg)}`);
		if (sourceApp === 'radarr' && cliIncludeHistory) {
			parts.push('--include-history');
		}
		if (cliDryRun) parts.push('--dry-run');
		return parts.join(' ');
	});

	async function copyCommand() {
		await navigator.clipboard.writeText(generatedCommand);
		copied = true;
		toastStore.success('Copied migration command');
		setTimeout(() => {
			copied = false;
		}, 2000);
	}

	const summaryStats = $derived([
		{ label: 'Movies', value: counts.movies },
		{ label: 'TV series', value: counts.series },
		{ label: 'Quality profiles', value: counts.profiles },
		{ label: 'Custom formats', value: counts.customFormats },
		{ label: 'Indexers', value: counts.indexers },
		{ label: 'Download clients', value: counts.downloadClients },
		{ label: 'Notifications', value: counts.notifications },
		{ label: 'Tags', value: counts.tags }
	]);

	const sourceTabs: { id: MigrationSourceApp; label: string }[] = [
		{ id: 'radarr', label: 'Radarr' },
		{ id: 'sonarr', label: 'Sonarr' },
		{ id: 'prowlarr', label: 'Prowlarr' },
		{ id: 'bazarr', label: 'Bazarr' }
	];
</script>

<div class="space-y-6">
	<div class="flex flex-wrap items-center justify-between gap-4">
		<div>
			<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">
				{cfg.label} migration
			</h1>
			<p class="mt-1 max-w-[65ch] text-sm text-[#8e96a6]">
				Preview and run an idempotent import from a {cfg.label} backup zip, connect to a live {cfg.label} instance, or generate a CLI command.
			</p>
		</div>

		<div class="inline-flex max-w-full flex-wrap rounded-xl border border-[#252936] bg-[#13151b] p-1" role="tablist" aria-label="Migration source">
			{#each sourceTabs as st (st.id)}
				<button
					type="button"
					role="tab"
					aria-selected={sourceApp === st.id}
					onclick={() => applySourceDefaults(st.id)}
					class={`rounded-lg px-4 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						sourceApp === st.id ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					{st.label}
				</button>
			{/each}
		</div>
	</div>

	{#if loadError}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{loadError}
		</div>
	{/if}

	<section class="rounded-2xl border border-[#252936] bg-[#13151b] p-6">
		<h2 class="text-lg font-semibold text-[#eef0f4]">Current catalog state</h2>

		<div class="mt-4 grid grid-cols-2 gap-x-6 gap-y-4 border-t border-[#252936] pt-4 sm:grid-cols-4">
			{#each summaryStats as stat (stat.label)}
				<div>
					<p class="text-[13px] text-[#8e96a6]">{stat.label}</p>
					<p class="mt-0.5 text-lg font-semibold text-[#eef0f4] tabular-nums">
						{loading ? '-' : stat.value}
					</p>
				</div>
			{/each}
		</div>
	</section>

	<section class="space-y-6 rounded-2xl border border-[#252936] bg-[#13151b] p-6">
		<div class="flex flex-wrap items-center justify-between gap-4">
			<div>
				<h2 class="text-lg font-semibold text-[#eef0f4]">Import from {cfg.label}</h2>
				<p class="mt-0.5 text-[13px] text-[#8e96a6]">
					{#if sourceApp === 'bazarr'}
						Backup zip upload imports subtitle language profiles, supported provider credentials, media profile assignments, blocklist, and history. Telecine's API key is not changed.
					{:else}
						Backup zip upload preserves full credentials and your {cfg.label} API key.
					{/if}
				</p>
			</div>

			<div
				class="inline-flex flex-wrap rounded-xl border border-[#252936] bg-[#0b0c0f] p-1"
				role="tablist"
				aria-label="Migration mode"
			>
				<button
					type="button"
					role="tab"
					aria-selected={activeTab === 'upload'}
					onclick={() => {
						activeTab = 'upload';
						runError = '';
					}}
					class={`inline-flex items-center gap-2 rounded-lg px-3.5 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						activeTab === 'upload' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					<Upload size={14} />
					<span>Upload backup zip</span>
				</button>
				<button
					type="button"
					role="tab"
					aria-selected={activeTab === 'live'}
					onclick={() => {
						activeTab = 'live';
						runError = '';
					}}
					class={`inline-flex items-center gap-2 rounded-lg px-3.5 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						activeTab === 'live' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					<Globe size={14} />
					<span>Live {cfg.label} API</span>
				</button>
				<button
					type="button"
					role="tab"
					aria-selected={activeTab === 'cli'}
					onclick={() => {
						activeTab = 'cli';
						runError = '';
					}}
					class={`inline-flex items-center gap-2 rounded-lg px-3.5 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						activeTab === 'cli' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					<Terminal size={14} />
					<span>CLI command</span>
				</button>
			</div>
		</div>

		{#if activeTab === 'upload'}
			<div class="space-y-5 border-t border-[#252936] pt-5">
				{#key fileResetKey}
					<input
						id="migration-backup-file"
						type="file"
						accept=".zip,application/zip"
						onchange={handleFileInputChange}
						class="sr-only"
					/>
				{/key}

				{#if selectedFile}
					<div class="flex flex-wrap items-center justify-between gap-4 rounded-xl border border-[#32384a] bg-[#0b0c0f] px-4 py-3.5">
						<div class="flex min-w-0 items-center gap-3">
							<FileArchive size={18} class="shrink-0 text-[#e5a00d]" />
							<div class="min-w-0">
								<p class="truncate text-sm font-medium text-[#eef0f4]">{selectedFile.name}</p>
								<p class="text-[13px] text-[#8e96a6] tabular-nums">{formatBytes(selectedFile.size)}</p>
							</div>
						</div>
						<div class="flex items-center gap-2">
							<label
								for="migration-backup-file"
								class="cursor-pointer rounded-lg px-3 py-1.5 text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
							>
								Replace
							</label>
							<button
								type="button"
								onclick={clearSelectedFile}
								aria-label="Clear selected backup file"
								class="inline-flex items-center gap-1 rounded-lg px-2.5 py-1.5 text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
							>
								<X size={14} />
								<span>Clear</span>
							</button>
						</div>
					</div>
				{:else}
					<label
						for="migration-backup-file"
						ondrop={handleDrop}
						ondragover={handleDragOver}
						ondragleave={handleDragLeave}
						class={`flex cursor-pointer flex-col items-center justify-center rounded-xl border border-dashed px-6 py-9 text-center transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							dragOver
								? 'border-[#e5a00d] bg-[#e5a00d]/10'
								: 'border-[#32384a] bg-[#0b0c0f] hover:border-[#e5a00d]/60'
						}`}
					>
						<Upload size={22} class="text-[#e5a00d]" />
						<p class="mt-3 text-sm font-medium text-[#eef0f4]">
							Drop your {cfg.label} backup zip here, or click to browse
						</p>
						<p class="mt-1 text-[13px] text-[#8e96a6]">
							{#if sourceApp === 'bazarr'}
								Accepts <code class="font-mono text-[#eef0f4]">{cfg.zipPattern}</code> containing <code class="font-mono text-[#eef0f4]">{cfg.dbName}</code>, <code class="font-mono text-[#eef0f4]">{cfg.configName}</code>, or both (up to 256 MiB).
							{:else}
								Accepts <code class="font-mono text-[#eef0f4]">{cfg.zipPattern}</code> containing <code class="font-mono text-[#eef0f4]">{cfg.dbName}</code> and optional <code class="font-mono text-[#eef0f4]">{cfg.configName}</code> (up to 256 MiB).
							{/if}
						</p>
					</label>
				{/if}

				<div class="flex flex-wrap gap-6">
					{#if sourceApp === 'radarr' || sourceApp === 'bazarr'}
						<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
							<input type="checkbox" bind:checked={includeHistory} class="accent-[#e5a00d]" />
							<span>Include history</span>
						</label>
					{/if}
					{#if sourceApp !== 'bazarr'}
						<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
							<input type="checkbox" bind:checked={preserveApiKey} class="accent-[#e5a00d]" />
							<span>Preserve {cfg.label} API key</span>
						</label>
					{/if}
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={dryRunDefault} class="accent-[#e5a00d]" />
						<span>Dry-run preview mode</span>
					</label>
				</div>

				{#if sourceApp === 'bazarr'}
					<div class="max-w-sm">
						<label for="bazarr-source-tz" class="block text-[13px] font-medium text-[#8e96a6]">
							Bazarr source timezone <span class="font-normal text-[#636b7e]">(optional, defaults to UTC)</span>
						</label>
						<input
							id="bazarr-source-tz"
							type="text"
							bind:value={sourceTimezone}
							placeholder="UTC (or e.g. Europe/Belgrade)"
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
						/>
						<p class="mt-1 text-[12px] text-[#636b7e]">
							Used to interpret naive wall-clock timestamps in Bazarr’s history and blocklist tables.
						</p>
					</div>
				{/if}

				<div class="flex flex-wrap items-center gap-3">
					<button
						type="button"
						disabled={running || !selectedFile}
						onclick={() => void runUploadMigration(true)}
						class="inline-flex items-center gap-2 rounded-lg border border-[#32384a] bg-[#1a1d26] px-4 py-2 text-sm font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#e5a00d]/60 disabled:cursor-not-allowed disabled:opacity-50"
					>
						{#if runningAction === 'preview'}
							<Loader2 size={15} class="animate-spin" />
							<span>Previewing...</span>
						{:else}
							<span>Preview (dry run)</span>
						{/if}
					</button>
					<button
						type="button"
						disabled={running || !selectedFile}
						onclick={() => void runUploadMigration(dryRunDefault)}
						class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:cursor-not-allowed disabled:opacity-50"
					>
						{#if runningAction === 'import'}
							<Loader2 size={15} class="animate-spin" />
							<span>Importing...</span>
						{:else}
							<span>{dryRunDefault ? 'Run dry-run preview' : 'Import backup'}</span>
						{/if}
					</button>
				</div>
			</div>
		{:else if activeTab === 'live'}
			<div class="space-y-5 border-t border-[#252936] pt-5">
				<div class="grid gap-4 sm:grid-cols-2">
					<div>
						<label for="live-mig-url" class="block text-[13px] font-medium text-[#8e96a6]">
							{cfg.label} base URL
						</label>
						<input
							id="live-mig-url"
							type="url"
							bind:value={liveApiUrl}
							oninput={() => {
								if (previewSnapshot?.origin === 'live') previewSnapshot = null;
							}}
							placeholder={cfg.defaultUrl}
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
					<div>
						<label for="live-mig-key" class="block text-[13px] font-medium text-[#8e96a6]">
							{cfg.label} API key
						</label>
						<input
							id="live-mig-key"
							type="password"
							autocomplete="off"
							bind:value={liveApiSecret}
							oninput={() => {
								if (previewSnapshot?.origin === 'live') previewSnapshot = null;
							}}
							placeholder={`Enter ${cfg.label} API key`}
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				<div class="flex flex-wrap gap-6">
					{#if sourceApp === 'radarr'}
						<label class="inline-flex items-center gap-2 text-[13px] text-[#eef0f4]">
							<input type="checkbox" bind:checked={includeHistory} class="accent-[#e5a00d]" />
							<span>Include history</span>
						</label>
					{/if}
					<label class="inline-flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={dryRunDefault} class="accent-[#e5a00d]" />
						<span>Dry-run preview mode</span>
					</label>
				</div>

				<p class="rounded-lg bg-[#e5a00d]/10 px-3.5 py-2.5 text-[13px] text-[#f5b82e]">
					{#if sourceApp === 'bazarr'}
						Live Bazarr API migration imports settings, providers, language profiles, and movie/series profile assignments. Full subtitle history and blocklist require uploading a Bazarr backup zip containing <code class="font-mono">bazarr.db</code> (config-only backups such as PostgreSQL Bazarr backups lack those records).
					{:else}
						{cfg.label} masks secrets over <code class="font-mono">{cfg.apiPathHint}</code>, so imported indexers, download clients, and notifications will need credentials re-entered in Settings.
					{/if}
				</p>

				<div class="flex flex-wrap items-center gap-3">
					<button
						type="button"
						disabled={running || !liveApiUrl.trim() || !liveApiSecret.trim()}
						onclick={() => void runLiveMigration(true)}
						class="inline-flex items-center gap-2 rounded-lg border border-[#32384a] bg-[#1a1d26] px-4 py-2 text-sm font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#e5a00d]/60 disabled:cursor-not-allowed disabled:opacity-50"
					>
						{#if runningAction === 'preview'}
							<Loader2 size={15} class="animate-spin" />
							<span>Previewing...</span>
						{:else}
							<span>Preview (dry run)</span>
						{/if}
					</button>
					<button
						type="button"
						disabled={running || !liveApiUrl.trim() || !liveApiSecret.trim()}
						onclick={() => void runLiveMigration(dryRunDefault)}
						class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:cursor-not-allowed disabled:opacity-50"
					>
						{#if runningAction === 'import'}
							<Loader2 size={15} class="animate-spin" />
							<span>Importing...</span>
						{:else}
							<span>{dryRunDefault ? 'Run dry-run preview' : `Import from ${cfg.label}`}</span>
						{/if}
					</button>
				</div>
			</div>
		{:else}
			<div class="space-y-5 border-t border-[#252936] pt-5">
				<div class="flex flex-wrap items-center justify-between gap-3">
					<p class="text-[13px] text-[#8e96a6]">
						Run migrations directly on the host with <code class="font-mono text-[#f5b82e]">{cfg.cliCommand}</code>.
					</p>

					<div class="inline-flex rounded-lg border border-[#252936] bg-[#0b0c0f] p-1" role="tablist" aria-label="CLI source mode">
						<button
							type="button"
							role="tab"
							aria-selected={cliMode === 'offline'}
							onclick={() => (cliMode = 'offline')}
							class={`rounded-md px-3 py-1 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
								cliMode === 'offline' ? 'bg-[#1a1d26] text-[#eef0f4]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
							}`}
						>
							Offline backup
						</button>
						<button
							type="button"
							role="tab"
							aria-selected={cliMode === 'live'}
							onclick={() => (cliMode = 'live')}
							class={`rounded-md px-3 py-1 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
								cliMode === 'live' ? 'bg-[#1a1d26] text-[#eef0f4]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
							}`}
						>
							Live {cfg.label} API
						</button>
					</div>
				</div>

				{#if cliMode === 'offline'}
					<div class="space-y-4">
						<div>
							<label for="mig-backup" class="block text-[13px] font-medium text-[#8e96a6]">
								{cfg.label} backup zip path
							</label>
							<input
								id="mig-backup"
								type="text"
								bind:value={cliBackupPath}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
							/>
						</div>
						{#if sourceApp === 'bazarr'}
							<div class="max-w-sm">
								<label for="mig-source-tz" class="block text-[13px] font-medium text-[#8e96a6]">
									Bazarr source timezone <span class="font-normal text-[#636b7e]">(optional)</span>
								</label>
								<input
									id="mig-source-tz"
									type="text"
									bind:value={cliSourceTimezone}
									placeholder="UTC (or e.g. Europe/Belgrade)"
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								/>
							</div>
						{/if}
						<div class="flex flex-wrap gap-5">
							{#if sourceApp !== 'bazarr'}
								<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
									<input type="checkbox" bind:checked={cliPreserveApiKey} class="accent-[#e5a00d]" />
									<span>Preserve {cfg.label} API key (<code class="font-mono text-[#f5b82e]">--preserve-api-key</code>)</span>
								</label>
							{/if}
							{#if sourceApp === 'radarr' || sourceApp === 'bazarr'}
								<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
									<input type="checkbox" bind:checked={cliIncludeHistory} class="accent-[#e5a00d]" />
									<span>Include history (<code class="font-mono text-[#f5b82e]">--include-history</code>)</span>
								</label>
							{/if}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={cliDryRun} class="accent-[#e5a00d]" />
								<span>Dry run (<code class="font-mono text-[#f5b82e]">--dry-run</code>)</span>
							</label>
						</div>
					</div>
				{:else}
					<div class="space-y-4">
						<div class="grid gap-4 sm:grid-cols-2">
							<div>
								<label for="mig-url" class="block text-[13px] font-medium text-[#8e96a6]">{cfg.label} base URL</label>
								<input
									id="mig-url"
									type="text"
									bind:value={cliLiveUrl}
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								/>
							</div>
							{#if sourceApp === 'bazarr'}
								<div class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2.5 text-[12px] text-[#8e96a6]">
									<p class="font-medium text-[#eef0f4]">Keep your Bazarr API key out of shell history and process arguments</p>
									<p class="mt-1">
										Prompt silently first, then pipe via stdin:
										<code class="font-mono text-[#f5b82e]">read -rs -p 'Bazarr API key: ' BAZARR_API_KEY && echo</code>
									</p>
								</div>
							{:else}
								<div>
									<label for="mig-key" class="block text-[13px] font-medium text-[#8e96a6]">{cfg.label} API key</label>
									<input
										id="mig-key"
										type="text"
										bind:value={cliLiveApiKey}
										class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
									/>
								</div>
							{/if}
						</div>
						<div class="flex flex-wrap gap-5">
							{#if sourceApp === 'radarr'}
								<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
									<input type="checkbox" bind:checked={cliIncludeHistory} class="accent-[#e5a00d]" />
									<span>Include history (<code class="font-mono text-[#f5b82e]">--include-history</code>)</span>
								</label>
							{/if}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={cliDryRun} class="accent-[#e5a00d]" />
								<span>Dry run (<code class="font-mono text-[#f5b82e]">--dry-run</code>)</span>
							</label>
						</div>
					</div>
				{/if}

				<div class="flex items-center justify-between gap-3 rounded-xl bg-[#0b0c0f] px-4 py-3">
					<code class="overflow-x-auto font-mono text-[13px] text-[#f5b82e] whitespace-nowrap">
						{generatedCommand}
					</code>
					<button
						type="button"
						onclick={() => void copyCommand()}
						class="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#e5a00d]/50"
					>
						{#if copied}
							<Check size={13} class="text-emerald-400" />
							<span>Copied</span>
						{:else}
							<Copy size={13} />
							<span>Copy</span>
						{/if}
					</button>
				</div>
			</div>
		{/if}

		{#if runError}
			<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
				{runError}
			</div>
		{/if}
	</section>

	{#if report}
		<section class="space-y-5 rounded-2xl border border-[#252936] bg-[#13151b] p-6">
			<div class="flex flex-wrap items-center justify-between gap-4">
				<div>
					<h2 class="text-lg font-semibold text-[#eef0f4]">
						{report.dryRun ? 'Dry-run preview' : 'Migration complete'}
					</h2>
					<p class="mt-0.5 text-[13px] text-[#8e96a6]">
						Source: {lastRunOrigin === 'upload' ? 'Backup zip' : `Live ${SOURCE_CONFIG[report.app].label} API`}.
						{#if report.extraNote}
							{report.extraNote}
						{/if}
						{#if report.newApiKey}
							{SOURCE_CONFIG[report.app].label} API key preserved and activated.
						{:else if report.dryRun && report.apiKeyPreserved}
							{SOURCE_CONFIG[report.app].label} API key will be preserved on import.
						{/if}
					</p>
				</div>

				{#if canRunFromPreview}
					<button
						type="button"
						disabled={running || !missingFilesConfirmed}
						onclick={() => void runFromPreview()}
						class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:cursor-not-allowed disabled:opacity-50"
					>
						{#if runningAction === 'import'}
							<Loader2 size={15} class="animate-spin" />
							<span>Importing...</span>
						{:else}
							<Play size={14} />
							<span>Run import now</span>
						{/if}
					</button>
				{/if}
			</div>

			<div class="overflow-x-auto border-t border-[#252936] pt-2">
				<table class="w-full border-collapse text-left text-sm">
					<thead>
						<tr class="border-b border-[#252936] text-[13px] font-medium text-[#8e96a6]">
							<th class="py-2.5 pr-4 font-medium">Entity</th>
							<th class="px-3 py-2.5 text-right font-medium">Created</th>
							<th class="px-3 py-2.5 text-right font-medium">Updated</th>
							<th class="px-3 py-2.5 text-right font-medium">Unchanged</th>
							<th class="px-3 py-2.5 text-right font-medium">Skipped</th>
							<th class="py-2.5 pl-3 text-right font-medium">Total</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each report.rows as row (row.label)}
							<tr class={row.counts.total > 0 ? 'text-[#eef0f4]' : 'text-[#61697a]'}>
								<td class="py-2.5 pr-4">{row.label}</td>
								<td class="px-3 py-2.5 text-right tabular-nums">{row.counts.created}</td>
								<td class="px-3 py-2.5 text-right tabular-nums">{row.counts.updated}</td>
								<td class="px-3 py-2.5 text-right tabular-nums">{row.counts.unchanged}</td>
								<td class="px-3 py-2.5 text-right tabular-nums">{row.counts.skipped}</td>
								<td class="py-2.5 pl-3 text-right font-medium tabular-nums">{row.counts.total}</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>

			{#if report.missingFiles.length > 0}
				<div class="border-t border-[#252936] pt-4">
					<h3 class="flex items-center gap-2 text-sm font-semibold text-[#eef0f4]">
						<AlertTriangle size={15} class="text-[#e5a00d]" />
						<span>Files missing on disk ({report.missingFiles.length})</span>
					</h3>
					<p class="mt-1 text-[13px] text-[#8e96a6]">
						{report.dryRun ? 'The import will skip these paths' : 'The import skipped these paths'}: their file rows are
						neither added nor updated, and file rows Telecine already has are kept. Check the path mapping, or
						that the library is mounted.
					</p>
					<ul class="mt-2.5 max-h-64 divide-y divide-[#252936]/70 overflow-y-auto text-[13px]">
						{#each report.missingFiles as mf, idx (idx)}
							<li class="py-2">
								<span class="font-medium text-[#eef0f4]">{mf.title}</span>
								<span class="block font-mono text-[12px] break-all text-[#8e96a6]">{mf.path}</span>
								<span class="block text-[#f5b82e]">{mf.cause}</span>
							</li>
						{/each}
					</ul>
					{#if canRunFromPreview}
						<label class="mt-3 flex items-center gap-2 text-[13px] text-[#eef0f4]">
							<input type="checkbox" bind:checked={confirmSkipMissing} class="accent-[#e5a00d]" />
							<span>Skip these {report.missingFiles.length} files and import the rest</span>
						</label>
					{/if}
				</div>
			{/if}

			{#if report.skippedProviders.length > 0}
				<div class="border-t border-[#252936] pt-4">
					<h3 class="flex items-center gap-2 text-sm font-semibold text-[#eef0f4]">
						<AlertTriangle size={15} class="text-[#e5a00d]" />
						<span>Skipped providers ({report.skippedProviders.length})</span>
					</h3>
					<ul class="mt-2.5 divide-y divide-[#252936]/70 text-[13px]">
						{#each report.skippedProviders as sp (`${sp.kind}:${sp.name}:${sp.implementation}`)}
							<li class="flex flex-wrap items-baseline justify-between gap-2 py-2">
								<span class="font-medium text-[#eef0f4]">
									{sp.name} <span class="font-normal text-[#8e96a6]">({sp.kind}, {sp.implementation})</span>
								</span>
								<span class="text-[#8e96a6]">{sp.reason}</span>
							</li>
						{/each}
					</ul>
				</div>
			{/if}

			{#if report.providersNeedingCredentials.length > 0}
				<div class="border-t border-[#252936] pt-4">
					<h3 class="flex items-center gap-2 text-sm font-semibold text-[#eef0f4]">
						<AlertTriangle size={15} class="text-[#e5a00d]" />
						<span>Providers needing credentials ({report.providersNeedingCredentials.length})</span>
					</h3>
					<p class="mt-1 text-[13px] text-[#8e96a6]">
						Re-enter secret fields for these providers in Settings after migration.
					</p>
					<ul class="mt-2.5 divide-y divide-[#252936]/70 text-[13px]">
						{#each report.providersNeedingCredentials as mp (`${mp.kind}:${mp.name}:${mp.implementation}`)}
							<li class="flex flex-wrap items-baseline justify-between gap-2 py-2">
								<span class="font-medium text-[#eef0f4]">
									{mp.name} <span class="font-normal text-[#8e96a6]">({mp.kind}, {mp.implementation})</span>
								</span>
								<span class="font-mono text-[#f5b82e]">{mp.maskedFields.join(', ')}</span>
							</li>
						{/each}
					</ul>
				</div>
			{/if}

			{#if report.warnings.length > 0}
				<div class="border-t border-[#252936] pt-4">
					<h3 class="text-sm font-semibold text-[#eef0f4]">Warnings</h3>
					<ul class="mt-2 space-y-1 text-[13px] text-[#f5b82e]">
						{#each report.warnings as warning, idx (idx)}
							<li>{warning}</li>
						{/each}
					</ul>
				</div>
			{/if}
		</section>
	{/if}
</div>
