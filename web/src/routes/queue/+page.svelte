<script lang="ts">
	import { onMount } from 'svelte';
	import { resolve } from '$app/paths';
	import { RefreshCw, Trash2, ShieldBan, Download, AlertTriangle } from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { eventStore } from '$lib/events.svelte';
	import { toastStore } from '$lib/toast.svelte';
	import type { QueueResource, SonarrQueueResource } from '$lib/types';
	import { episodeCode, formatBytes } from '$lib/utils';
	import StatusPill from '$lib/components/StatusPill.svelte';

	type MediaFilter = 'all' | 'movies' | 'tv';
	type UnifiedQueueItem =
		| { kind: 'movie'; key: string; item: QueueResource }
		| { kind: 'series'; key: string; item: SonarrQueueResource };

	let movieItems = $state<QueueResource[]>([]);
	let seriesItems = $state<SonarrQueueResource[]>([]);
	let mediaFilter = $state<MediaFilter>('all');
	let loading = $state(true);
	let error = $state('');
	let busyKey = $state('');
	let silentInFlight = false;

	async function loadQueue(silent = false) {
		if (silent && silentInFlight) return;
		if (silent) silentInFlight = true;
		if (!silent) loading = true;
		error = '';
		try {
			const [radarrRes, sonarrRes] = await Promise.allSettled([
				api.getQueue({
					page: 1,
					pageSize: 100,
					includeMovie: true,
					includeUnknownMovieItems: true
				}),
				sonarrApi.getQueue({ page: 1, pageSize: 100 })
			]);

			if (radarrRes.status === 'fulfilled') {
				movieItems = radarrRes.value.records;
			}
			if (sonarrRes.status === 'fulfilled') {
				seriesItems = sonarrRes.value.records;
			}
			if (radarrRes.status === 'rejected' && sonarrRes.status === 'rejected') {
				const reason = radarrRes.reason;
				error = reason instanceof ApiError ? reason.message : 'Failed to load queue';
			}
			await eventStore.refreshQueueStatus();
		} finally {
			if (silent) silentInFlight = false;
			loading = false;
		}
	}

	onMount(() => {
		void loadQueue();
	});

	let lastSeenRevision = 0;
	$effect(() => {
		const rev = eventStore.queueRevision;
		if (rev > lastSeenRevision) {
			lastSeenRevision = rev;
			void loadQueue(true);
		}
	});

	const visibleItems = $derived.by(() => {
		const list: UnifiedQueueItem[] = [];
		if (mediaFilter !== 'tv') {
			for (const item of movieItems) {
				list.push({ kind: 'movie', key: `m:${item.id}`, item });
			}
		}
		if (mediaFilter !== 'movies') {
			for (const item of seriesItems) {
				list.push({ kind: 'series', key: `s:${item.id}`, item });
			}
		}
		return list;
	});

	const hasActiveDownloads = $derived(
		visibleItems.some(({ item }) => {
			const status = item.status?.toLowerCase();
			const trackedState = item.trackedDownloadState?.toLowerCase();
			return (
				status === 'downloading' ||
				status === 'queued' ||
				trackedState === 'downloading' ||
				trackedState === 'queued'
			);
		})
	);

	$effect(() => {
		if (!hasActiveDownloads) return;
		const timer = setInterval(() => {
			void loadQueue(true);
		}, 5000);
		return () => clearInterval(timer);
	});

	async function refreshDownloads() {
		try {
			await api.postCommand({ name: 'RefreshMonitoredDownloads' });
			toastStore.info('Refresh downloads queued');
		} catch (err) {
			toastStore.error('Command failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function removeItem(entry: UnifiedQueueItem, blocklist: boolean) {
		busyKey = entry.key;
		try {
			if (entry.kind === 'movie') {
				await api.deleteQueueItem(entry.item.id, {
					removeFromClient: true,
					blocklist,
					skipRedownload: false
				});
			} else {
				await sonarrApi.deleteQueueItem(entry.item.id, {
					removeFromClient: true,
					blocklist,
					skipRedownload: false
				});
			}
			toastStore.success(
				blocklist ? 'Removed & blocklisted' : 'Removed from queue',
				entry.item.title
			);
			await loadQueue(true);
		} catch (err) {
			toastStore.error('Remove failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			busyKey = '';
		}
	}

	function progressPercent(size: number, sizeleft: number): number {
		if (!size || size <= 0) return 0;
		const pct = ((size - sizeleft) / size) * 100;
		return Math.max(0, Math.min(100, Math.round(pct)));
	}

	const clientStatusLabels: Record<string, string> = {
		unpacking: 'Unpacking',
		verifying: 'Verifying',
		repairing: 'Repairing',
		moving: 'Moving',
		checking: 'Checking',
		postprocessing: 'Post-processing',
		allocating: 'Allocating',
		stalled: 'Stalled',
		metadata: 'Fetching metadata',
		fetching: 'Fetching',
		paused: 'Paused',
		queued: 'Queued',
		downloading: 'Downloading',
		seeding: 'Seeding',
		completed: 'Completed',
		warning: 'Warning',
		failed: 'Failed'
	};

	const trackedStateLabels: Record<string, string> = {
		downloading: 'Downloading',
		importPending: 'Import pending',
		importBlocked: 'Import blocked',
		importing: 'Importing',
		imported: 'Imported',
		failed: 'Failed',
		ignored: 'Ignored'
	};

	function displayStatusLabel(item: {
		status: string;
		clientStatus?: string;
		trackedDownloadState: string;
	}): string {
		const state = item.trackedDownloadState;
		if (
			state === 'importBlocked' ||
			state === 'importing' ||
			state === 'imported' ||
			state === 'failed' ||
			state === 'ignored'
		) {
			return trackedStateLabels[state] ?? state;
		}
		const cs = (item.clientStatus ?? '').toLowerCase();
		if (cs && clientStatusLabels[cs]) {
			return clientStatusLabels[cs];
		}
		if (state && trackedStateLabels[state]) {
			return trackedStateLabels[state];
		}
		return item.status;
	}

	function isActivePulse(item: {
		status: string;
		clientStatus?: string;
		trackedDownloadState: string;
	}): boolean {
		if (
			item.trackedDownloadState === 'importBlocked' ||
			item.trackedDownloadState === 'failed' ||
			item.trackedDownloadState === 'imported'
		) {
			return false;
		}
		const cs = (item.clientStatus ?? '').toLowerCase();
		if (cs === 'paused' || cs === 'stalled' || cs === 'queued' || cs === 'seeding' || cs === 'completed') {
			return false;
		}
		return (
			item.status === 'downloading' ||
			item.trackedDownloadState === 'importing' ||
			cs === 'unpacking' ||
			cs === 'verifying' ||
			cs === 'repairing' ||
			cs === 'moving' ||
			cs === 'checking' ||
			cs === 'postprocessing' ||
			cs === 'downloading'
		);
	}

	function stateTone(
		trackedDownloadStatus: string,
		trackedDownloadState: string,
		clientStatus?: string
	): 'emerald' | 'sky' | 'rose' | 'amber' | 'zinc' {
		if (trackedDownloadStatus === 'error' || trackedDownloadState === 'failed') return 'rose';
		if (trackedDownloadStatus === 'warning' || trackedDownloadState === 'importBlocked') return 'amber';
		if (trackedDownloadState === 'imported') return 'emerald';
		const cs = (clientStatus ?? '').toLowerCase();
		if (cs === 'paused' || cs === 'stalled') return 'amber';
		if (cs === 'queued') return 'zinc';
		if (cs === 'seeding' || cs === 'completed') return 'emerald';
		return 'sky';
	}
</script>

<div class="space-y-6">
	<div class="flex flex-wrap items-center justify-between gap-4">
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Download queue</h1>
		<div class="flex flex-wrap items-center gap-3">
			<div class="inline-flex rounded-xl border border-[#252936] bg-[#13151b] p-1" role="tablist" aria-label="Queue media filter">
				<button
					type="button"
					role="tab"
					aria-selected={mediaFilter === 'all'}
					onclick={() => (mediaFilter = 'all')}
					class={`rounded-lg px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						mediaFilter === 'all' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					All ({movieItems.length + seriesItems.length})
				</button>
				<button
					type="button"
					role="tab"
					aria-selected={mediaFilter === 'movies'}
					onclick={() => (mediaFilter = 'movies')}
					class={`rounded-lg px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						mediaFilter === 'movies' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					Movies ({movieItems.length})
				</button>
				<button
					type="button"
					role="tab"
					aria-selected={mediaFilter === 'tv'}
					onclick={() => (mediaFilter = 'tv')}
					class={`rounded-lg px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						mediaFilter === 'tv' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					TV ({seriesItems.length})
				</button>
			</div>

			<button
				type="button"
				onclick={() => void refreshDownloads()}
				class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3.5 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a] hover:bg-[#212531]"
			>
				<RefreshCw size={14} />
				<span>Refresh tracked downloads</span>
			</button>
		</div>
	</div>

	{#if error}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{error}
		</div>
	{:else if loading}
		<div class="space-y-3">
			{#each Array(4) as _, i (i)}
				<div class="h-24 animate-pulse rounded-xl border border-[#252936] bg-[#13151b]"></div>
			{/each}
		</div>
	{:else if visibleItems.length === 0}
		<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-20 text-center">
			<Download size={28} class="text-[#61697a]" />
			<h2 class="mt-4 text-lg font-semibold text-[#eef0f4]">Queue is idle</h2>
			<p class="mt-1 text-sm text-[#8e96a6]">
				Active movie and TV downloads from your configured clients appear here automatically.
			</p>
		</div>
	{:else}
		<div class="space-y-3">
			{#each visibleItems as entry (entry.key)}
				{@const item = entry.item}
				{@const pct = progressPercent(item.size, item.sizeleft)}
				{@const statusMsgs = item.statusMessages ?? []}
				<div class="rounded-xl border border-[#252936] bg-[#13151b] p-4 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]">
					<div class="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
						<div class="min-w-0 flex-1 space-y-1.5">
							<div class="flex flex-wrap items-center gap-2">
								<StatusPill
									tone={stateTone(item.trackedDownloadStatus, item.trackedDownloadState, item.clientStatus)}
									dot
									pulse={isActivePulse(item)}
								>
									{displayStatusLabel(item)}
								</StatusPill>
								<span class="text-[13px] font-medium text-[#eef0f4]">
									{entry.kind === 'movie' ? 'Movie' : 'TV'}
								</span>
								<span class="text-[13px] capitalize text-[#8e96a6]">
									· {item.protocol}
								</span>
								{#if item.quality?.quality.name}
									<span class="text-[13px] text-[#8e96a6]">· {item.quality.quality.name}</span>
								{/if}
								{#if item.downloadClient}
									<span class="text-[13px] text-[#8e96a6]">· {item.downloadClient}</span>
								{/if}
							</div>

							<div class="font-mono text-sm font-medium text-[#eef0f4] break-all">
								{item.title}
							</div>

							{#if entry.kind === 'movie' && entry.item.movie}
								<p class="text-[13px] text-[#8e96a6]">
									Movie:
									<a href={resolve('/movies/[id]', { id: String(entry.item.movie.id) })} class="font-medium text-[#f5b82e] hover:underline">
										{entry.item.movie.title} ({entry.item.movie.year})
									</a>
								</p>
							{:else if entry.kind === 'series' && (entry.item.series || entry.item.seriesId)}
								<p class="text-[13px] text-[#8e96a6]">
									Series:
									<a
										href={resolve('/series/[id]', {
											id: String(entry.item.series?.id ?? entry.item.seriesId)
										})}
										class="font-medium text-[#f5b82e] hover:underline"
									>
										{entry.item.series?.title ?? `Series #${entry.item.seriesId}`}
									</a>
									{#if entry.item.episode}
										<span class="ml-1.5 font-mono tabular-nums">
											{episodeCode(
												entry.item.episode.seasonNumber,
												entry.item.episode.episodeNumber
											)}
										</span>
										{#if entry.item.episode.title}
											<span class="ml-1">{entry.item.episode.title}</span>
										{/if}
									{/if}
								</p>
							{/if}
						</div>

						<div class="flex flex-wrap items-center gap-4">
							<div class="w-48">
								<div class="mb-1 flex items-center justify-between text-[13px] text-[#8e96a6] tabular-nums">
									<span>{pct}%</span>
									<span>{formatBytes(Math.max(0, item.size - item.sizeleft))} / {formatBytes(item.size)}</span>
								</div>
								<div class="h-1.5 w-full overflow-hidden rounded-full bg-[#0b0c0f]">
									<div
										class={`h-full rounded-full transition-[width] duration-[200ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
											item.trackedDownloadStatus === 'error'
												? 'bg-rose-500'
												: item.trackedDownloadStatus === 'warning'
													? 'bg-[#e5a00d]'
													: 'bg-sky-400'
										}`}
										style={`width: ${pct}%`}
									></div>
								</div>
								{#if item.clientStatusDetail}
									<p class="mt-1 text-right text-[12px] text-[#8e96a6]">
										{item.clientStatusDetail}
									</p>
								{:else if item.timeleft}
									<p class="mt-1 text-right text-[13px] text-[#61697a] tabular-nums">
										ETA {item.timeleft}
									</p>
								{/if}
							</div>

							<div class="flex items-center gap-1.5">
								<button
									type="button"
									disabled={busyKey === entry.key}
									onclick={() => void removeItem(entry, false)}
									title="Remove from queue and client"
									class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#1a1d26] px-2.5 py-1.5 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a] disabled:opacity-50"
								>
									<Trash2 size={13} />
									<span>Remove</span>
								</button>
								<button
									type="button"
									disabled={busyKey === entry.key}
									onclick={() => void removeItem(entry, true)}
									title="Remove and add to blocklist"
									class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1.5 text-[13px] text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20 disabled:opacity-50"
								>
									<ShieldBan size={13} />
									<span>Blocklist</span>
								</button>
							</div>
						</div>
					</div>

					{#if item.errorMessage || statusMsgs.length > 0}
						<div class="mt-3 rounded-lg border border-[#252936] bg-[#0b0c0f]/80 p-3 text-[13px]">
							{#if item.errorMessage}
								<p class="flex items-center gap-1.5 font-medium text-rose-300">
									<AlertTriangle size={13} />
									<span>{item.errorMessage}</span>
								</p>
							{/if}
							{#each statusMsgs as sm (sm.title)}
								<div class="mt-1">
									<p class="font-medium text-[#f5b82e]">{sm.title}</p>
									{#each sm.messages as msg, mIdx (mIdx)}
										<p class="text-[#8e96a6]">{msg}</p>
									{/each}
								</div>
							{/each}
						</div>
					{/if}
				</div>
			{/each}
		</div>
	{/if}
</div>
