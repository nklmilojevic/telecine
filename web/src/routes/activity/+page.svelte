<script lang="ts">
	import { onMount } from 'svelte';
	import { resolve } from '$app/paths';
	import { History, ShieldBan, AlertOctagon, Trash2, ChevronLeft, ChevronRight } from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		BlocklistResource,
		HistoryResource,
		PagingResource,
		SonarrHistoryResource
	} from '$lib/types';
	import { episodeCode, formatDateTime } from '$lib/utils';
	import StatusPill from '$lib/components/StatusPill.svelte';

	type MediaFilter = 'all' | 'movies' | 'tv';
	type UnifiedHistoryRow =
		| { kind: 'movie'; key: string; row: HistoryResource }
		| { kind: 'series'; key: string; row: SonarrHistoryResource };

	let tab = $state<'history' | 'blocklist'>('history');
	let mediaFilter = $state<MediaFilter>('all');

	// History state
	let historyPage = $state(1);
	let eventTypeFilter = $state('');
	let movieHistoryData = $state<PagingResource<HistoryResource> | null>(null);
	let seriesHistoryData = $state<PagingResource<SonarrHistoryResource> | null>(null);
	let loadingHistory = $state(true);

	// Blocklist state
	let blocklistPage = $state(1);
	let blocklistData = $state<PagingResource<BlocklistResource> | null>(null);
	let loadingBlocklist = $state(false);

	let error = $state('');

	async function loadHistory(pageNum = historyPage) {
		loadingHistory = true;
		error = '';
		try {
			const [mRes, sRes] = await Promise.allSettled([
				api.getHistory({
					page: pageNum,
					pageSize: 25,
					eventType: eventTypeFilter || undefined,
					includeMovie: true
				}),
				sonarrApi.getHistory({
					page: pageNum,
					pageSize: 25,
					eventType: eventTypeFilter || undefined
				})
			]);
			if (mRes.status === 'fulfilled') movieHistoryData = mRes.value;
			if (sRes.status === 'fulfilled') seriesHistoryData = sRes.value;
			if (mRes.status === 'rejected' && sRes.status === 'rejected') {
				const reason = mRes.reason;
				error = reason instanceof ApiError ? reason.message : 'Failed to load history';
			}
			historyPage = pageNum;
		} finally {
			loadingHistory = false;
		}
	}

	async function loadBlocklist(pageNum = blocklistPage) {
		loadingBlocklist = true;
		error = '';
		try {
			blocklistData = await api.getBlocklist({ page: pageNum, pageSize: 20 });
			blocklistPage = pageNum;
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to load blocklist';
		} finally {
			loadingBlocklist = false;
		}
	}

	onMount(() => {
		void Promise.all([loadHistory(1), loadBlocklist(1)]);
	});

	async function markFailed(item: HistoryResource) {
		try {
			await api.markHistoryFailed(item.id);
			toastStore.warning('Marked release as failed', item.sourceTitle);
			await Promise.all([loadHistory(historyPage), loadBlocklist(1)]);
		} catch (err) {
			toastStore.error('Failed to mark release failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function deleteBlocklist(item: BlocklistResource) {
		try {
			await api.deleteBlocklistItem(item.id);
			toastStore.success('Removed from blocklist', item.sourceTitle);
			await loadBlocklist(blocklistPage);
		} catch (err) {
			toastStore.error('Remove failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	function historyTone(evType: string): 'emerald' | 'sky' | 'rose' | 'amber' | 'zinc' {
		const lower = evType.toLowerCase();
		if (lower.includes('failed')) return 'rose';
		if (lower.includes('imported')) return 'emerald';
		if (lower.includes('grabbed')) return 'sky';
		if (lower.includes('deleted')) return 'amber';
		return 'zinc';
	}

	const eventFilters = [
		{ value: '', label: 'All events' },
		{ value: 'grabbed', label: 'Grabbed' },
		{ value: 'downloadFolderImported', label: 'Imported' },
		{ value: 'downloadFailed', label: 'Failed' },
		{ value: 'deleted', label: 'Deleted' },
		{ value: 'renamed', label: 'Renamed' }
	];

	function matchesEventFilter(evType: string, filter: string): boolean {
		if (!filter) return true;
		const lower = evType.toLowerCase();
		if (filter === 'deleted') return lower.includes('deleted');
		if (filter === 'renamed') return lower.includes('renamed');
		if (filter === 'downloadFolderImported') return lower.includes('imported');
		if (filter === 'downloadFailed') return lower.includes('failed');
		return lower === filter.toLowerCase() || lower.includes(filter.toLowerCase());
	}

	const mergedHistoryRows = $derived.by(() => {
		const rows: UnifiedHistoryRow[] = [];
		if (mediaFilter !== 'tv' && movieHistoryData) {
			for (const row of movieHistoryData.records) {
				if (matchesEventFilter(row.eventType, eventTypeFilter)) {
					rows.push({ kind: 'movie', key: `m:${row.id}`, row });
				}
			}
		}
		if (mediaFilter !== 'movies' && seriesHistoryData) {
			for (const row of seriesHistoryData.records) {
				if (matchesEventFilter(row.eventType, eventTypeFilter)) {
					rows.push({ kind: 'series', key: `s:${row.id}`, row });
				}
			}
		}
		rows.sort((a, b) => Date.parse(b.row.date) - Date.parse(a.row.date));
		return rows;
	});

	const totalHistoryRecords = $derived.by(() => {
		const mTotal = mediaFilter !== 'tv' ? (movieHistoryData?.totalRecords ?? 0) : 0;
		const sTotal = mediaFilter !== 'movies' ? (seriesHistoryData?.totalRecords ?? 0) : 0;
		return mTotal + sTotal;
	});

	const totalHistoryPages = $derived.by(() => {
		const mPages =
			mediaFilter !== 'tv' && movieHistoryData
				? Math.ceil(movieHistoryData.totalRecords / Math.max(1, movieHistoryData.pageSize))
				: 0;
		const sPages =
			mediaFilter !== 'movies' && seriesHistoryData
				? Math.ceil(seriesHistoryData.totalRecords / Math.max(1, seriesHistoryData.pageSize))
				: 0;
		return Math.max(1, mPages, sPages);
	});
</script>

<div class="space-y-6">
	<div class="flex flex-wrap items-center justify-between gap-4">
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Activity</h1>

		<div class="inline-flex rounded-xl border border-[#252936] bg-[#13151b] p-1" role="tablist">
			<button
				type="button"
				role="tab"
				aria-selected={tab === 'history'}
				onclick={() => (tab = 'history')}
				class={`inline-flex items-center gap-2 rounded-lg px-4 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					tab === 'history' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
				}`}
			>
				<History size={14} />
				<span>History</span>
			</button>
			<button
				type="button"
				role="tab"
				aria-selected={tab === 'blocklist'}
				onclick={() => {
					tab = 'blocklist';
					void loadBlocklist(blocklistPage);
				}}
				class={`inline-flex items-center gap-2 rounded-lg px-4 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					tab === 'blocklist' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
				}`}
			>
				<ShieldBan size={14} />
				<span>Blocklist</span>
				{#if blocklistData && blocklistData.totalRecords > 0}
					<span class="rounded-full bg-black/20 px-2 py-0.5 text-[13px] tabular-nums">
						{blocklistData.totalRecords}
					</span>
				{/if}
			</button>
		</div>
	</div>

	{#if error}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{error}
		</div>
	{/if}

	{#if tab === 'history'}
		<div class="flex flex-col gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-3 lg:flex-row lg:items-center lg:justify-between">
			<div class="flex flex-wrap items-center gap-1.5">
				{#each eventFilters as f (f.value)}
					<button
						type="button"
						onclick={() => {
							eventTypeFilter = f.value;
							void loadHistory(1);
						}}
						class={`rounded-lg px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							eventTypeFilter === f.value
								? 'bg-[#e5a00d]/16 text-[#f5b82e] ring-1 ring-[#e5a00d]/35'
								: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
						}`}
					>
						{f.label}
					</button>
				{/each}
			</div>

			<div class="inline-flex self-start rounded-lg border border-[#252936] bg-[#0b0c0f] p-0.5" role="tablist" aria-label="Media filter">
				<button
					type="button"
					role="tab"
					aria-selected={mediaFilter === 'all'}
					onclick={() => (mediaFilter = 'all')}
					class={`rounded-md px-3 py-1 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						mediaFilter === 'all' ? 'bg-[#1a1d26] text-[#f5b82e]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					All
				</button>
				<button
					type="button"
					role="tab"
					aria-selected={mediaFilter === 'movies'}
					onclick={() => (mediaFilter = 'movies')}
					class={`rounded-md px-3 py-1 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						mediaFilter === 'movies' ? 'bg-[#1a1d26] text-[#f5b82e]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					Movies
				</button>
				<button
					type="button"
					role="tab"
					aria-selected={mediaFilter === 'tv'}
					onclick={() => (mediaFilter = 'tv')}
					class={`rounded-md px-3 py-1 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						mediaFilter === 'tv' ? 'bg-[#1a1d26] text-[#f5b82e]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					TV
				</button>
			</div>
		</div>

		{#if loadingHistory}
			<div class="h-64 animate-pulse rounded-xl border border-[#252936] bg-[#13151b]"></div>
		{:else if mergedHistoryRows.length === 0}
			<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-16 text-center text-sm text-[#8e96a6]">
				No history entries match the current filter.
			</div>
		{:else}
			<div class="overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b]">
				<table class="w-full min-w-[780px] border-collapse text-left text-[13px]">
					<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
						<tr>
							<th scope="col" class="px-4 py-3 font-semibold">Event</th>
							<th scope="col" class="px-4 py-3 font-semibold">Title</th>
							<th scope="col" class="px-4 py-3 font-semibold">Source title</th>
							<th scope="col" class="px-4 py-3 font-semibold">Quality</th>
							<th scope="col" class="px-4 py-3 font-semibold">Date</th>
							<th scope="col" class="px-4 py-3 text-right font-semibold">Action</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each mergedHistoryRows as entry (entry.key)}
							<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/60">
								<td class="px-4 py-3">
									<StatusPill tone={historyTone(entry.row.eventType)}>{entry.row.eventType}</StatusPill>
								</td>
								<td class="px-4 py-3 font-medium">
									{#if entry.kind === 'movie'}
										{#if entry.row.movie}
											<a href={resolve('/movies/[id]', { id: String(entry.row.movie.id) })} class="text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]">
												{entry.row.movie.title}
											</a>
										{:else}
											<span class="text-[#61697a]">Movie #{entry.row.movieId}</span>
										{/if}
									{:else}
										<a
											href={resolve('/series/[id]', {
												id: String(entry.row.series?.id ?? entry.row.seriesId)
											})}
											class="text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
										>
											{entry.row.series?.title ?? `Series #${entry.row.seriesId}`}
										</a>
										{#if entry.row.episode}
											<span class="ml-1.5 font-mono text-[#8e96a6] tabular-nums">
												{episodeCode(entry.row.episode.seasonNumber, entry.row.episode.episodeNumber)}
											</span>
										{/if}
									{/if}
								</td>
								<td class="max-w-sm px-4 py-3 font-mono text-[#c6ccd7] break-all">{entry.row.sourceTitle}</td>
								<td class="px-4 py-3 text-[#8e96a6]">{entry.row.quality?.quality.name ?? '-'}</td>
								<td class="px-4 py-3 text-[#8e96a6] tabular-nums">{formatDateTime(entry.row.date)}</td>
								<td class="px-4 py-3 text-right">
									{#if entry.kind === 'movie' && entry.row.eventType === 'grabbed'}
										<button
											type="button"
											onclick={() => void markFailed(entry.row)}
											class="inline-flex items-center gap-1 rounded border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[13px] text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
										>
											<AlertOctagon size={12} />
											<span>Mark failed</span>
										</button>
									{/if}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>

			<div class="flex items-center justify-between text-[13px] text-[#8e96a6]">
				<span class="tabular-nums">
					Page {historyPage} of {totalHistoryPages} ({totalHistoryRecords} total)
				</span>
				<div class="flex items-center gap-2">
					<button
						type="button"
						disabled={historyPage <= 1}
						onclick={() => void loadHistory(historyPage - 1)}
						class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4] disabled:opacity-40"
					>
						<ChevronLeft size={14} /> Prev
					</button>
					<button
						type="button"
						disabled={historyPage >= totalHistoryPages}
						onclick={() => void loadHistory(historyPage + 1)}
						class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4] disabled:opacity-40"
					>
						Next <ChevronRight size={14} />
					</button>
				</div>
			</div>
		{/if}
	{:else}
		{#if loadingBlocklist}
			<div class="h-64 animate-pulse rounded-xl border border-[#252936] bg-[#13151b]"></div>
		{:else if !blocklistData || blocklistData.records.length === 0}
			<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-16 text-center text-sm text-[#8e96a6]">
				Blocklist is empty.
			</div>
		{:else}
			<div class="overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b]">
				<table class="w-full min-w-[720px] border-collapse text-left text-[13px]">
					<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
						<tr>
							<th scope="col" class="px-4 py-3 font-semibold">Source title</th>
							<th scope="col" class="px-4 py-3 font-semibold">Indexer</th>
							<th scope="col" class="px-4 py-3 font-semibold">Protocol</th>
							<th scope="col" class="px-4 py-3 font-semibold">Quality</th>
							<th scope="col" class="px-4 py-3 font-semibold">Date</th>
							<th scope="col" class="px-4 py-3 text-right font-semibold">Action</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each blocklistData.records as row (row.id)}
							<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/60">
								<td class="max-w-sm px-4 py-3 font-mono text-[#eef0f4] break-all">
									<div>{row.sourceTitle}</div>
									{#if row.message}
										<div class="mt-0.5 font-sans text-[13px] text-rose-300">{row.message}</div>
									{/if}
								</td>
								<td class="px-4 py-3 text-[#8e96a6]">{row.indexer || '-'}</td>
								<td class="px-4 py-3 capitalize text-[#8e96a6]">{row.protocol}</td>
								<td class="px-4 py-3 text-[#8e96a6]">{row.quality?.quality.name ?? '-'}</td>
								<td class="px-4 py-3 text-[#8e96a6] tabular-nums">{formatDateTime(row.date)}</td>
								<td class="px-4 py-3 text-right">
									<button
										type="button"
										onclick={() => void deleteBlocklist(row)}
										aria-label={`Remove ${row.sourceTitle} from blocklist`}
										class="inline-flex items-center gap-1 rounded border border-[#252936] bg-[#1a1d26] px-2.5 py-1 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-rose-500/40 hover:text-rose-300"
									>
										<Trash2 size={12} />
										<span>Remove</span>
									</button>
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>

			{@const totalPages = Math.max(1, Math.ceil(blocklistData.totalRecords / blocklistData.pageSize))}
			<div class="flex items-center justify-between text-[13px] text-[#8e96a6]">
				<span class="tabular-nums">
					Page {blocklistData.page} of {totalPages} ({blocklistData.totalRecords} total)
				</span>
				<div class="flex items-center gap-2">
					<button
						type="button"
						disabled={blocklistData.page <= 1}
						onclick={() => void loadBlocklist(blocklistPage - 1)}
						class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4] disabled:opacity-40"
					>
						<ChevronLeft size={14} /> Prev
					</button>
					<button
						type="button"
						disabled={blocklistData.page >= totalPages}
						onclick={() => void loadBlocklist(blocklistPage + 1)}
						class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4] disabled:opacity-40"
					>
						Next <ChevronRight size={14} />
					</button>
				</div>
			</div>
		{/if}
	{/if}
</div>
