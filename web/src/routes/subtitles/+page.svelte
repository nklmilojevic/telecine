<script lang="ts">
	import { onMount } from 'svelte';
	import { resolve } from '$app/paths';
	import {
		Captions,
		Search,
		Sparkles,
		History,
		Ban,
		Trash2,
		RefreshCw,
		Film,
		Tv,
		ChevronLeft,
		ChevronRight
	} from '@lucide/svelte';
	import { subtitlesApi } from '$lib/api/subtitles';
	import { ApiError } from '$lib/api';
	import { toastStore } from '$lib/toast.svelte';
	import { formatDateTime } from '$lib/utils';
	import SubtitleModal from '$lib/components/SubtitleModal.svelte';
	import type {
		SubtitleBlocklistResource,
		SubtitleHistoryResource,
		SubtitleWantedResource
	} from '$lib/types';

	type ActiveTab = 'wanted' | 'history' | 'blocklist';
	type MediaFilter = 'all' | 'movie' | 'series';

	const TABS: readonly ActiveTab[] = ['wanted', 'history', 'blocklist'] as const;
	const PAGE_SIZE_OPTIONS = [25, 50, 100] as const;

	let activeTab = $state<ActiveTab>('wanted');
	let mediaFilter = $state<MediaFilter>('all');
	let loading = $state(true);
	let searchingAll = $state(false);
	let autoSearchingKey = $state('');
	let deletingBlocklistId = $state<number | null>(null);

	// Independent displayed pagination state per tab (updated atomically on successful fetch).
	let wanted = $state<SubtitleWantedResource[]>([]);
	let wantedPage = $state(1);
	let wantedPageSize = $state(25);
	let wantedTotal = $state(0);
	let wantedLoaded = $state(false);

	let history = $state<SubtitleHistoryResource[]>([]);
	let historyPage = $state(1);
	let historyPageSize = $state(25);
	let historyTotal = $state(0);
	let historyLoaded = $state(false);

	let blocklist = $state<SubtitleBlocklistResource[]>([]);
	let blocklistPage = $state(1);
	let blocklistPageSize = $state(25);
	let blocklistTotal = $state(0);
	let blocklistLoaded = $state(false);

	let modalTarget = $state<{
		mediaType: 'movie' | 'series';
		movieId?: number;
		seriesId?: number;
		episodeId?: number;
		title: string;
	} | null>(null);

	let tabButtons: Record<ActiveTab, HTMLButtonElement | null> = {
		wanted: null,
		history: null,
		blocklist: null
	};

	let loadSeq = 0;

	onMount(() => {
		void loadCurrentTab();
	});

	function currentTabPage(tab: ActiveTab): number {
		return tab === 'wanted' ? wantedPage : tab === 'history' ? historyPage : blocklistPage;
	}

	function currentTabPageSize(tab: ActiveTab): number {
		return tab === 'wanted'
			? wantedPageSize
			: tab === 'history'
				? historyPageSize
				: blocklistPageSize;
	}

	async function loadCurrentTab(
		opts: { page?: number; pageSize?: number; refresh?: boolean; allowClamp?: boolean } = {}
	) {
		const tab = activeTab;
		const filter = mediaFilter;
		const targetPage = Math.max(1, opts.page ?? currentTabPage(tab));
		const targetSize = Math.max(1, opts.pageSize ?? currentTabPageSize(tab));
		const allowClamp = opts.allowClamp ?? true;
		const forceRefresh = opts.refresh ?? false;
		const seq = ++loadSeq;
		loading = true;
		try {
			if (tab === 'wanted') {
				const res = await subtitlesApi.listWanted(filter, targetPage, targetSize, forceRefresh);
				if (seq !== loadSeq) return;
				if (allowClamp && res.records.length === 0 && targetPage > 1 && res.totalRecords > 0) {
					const clamped = Math.max(1, Math.ceil(res.totalRecords / targetSize));
					await loadCurrentTab({
						page: clamped,
						pageSize: targetSize,
						refresh: false,
						allowClamp: false
					});
					return;
				}
				wanted = res.records;
				wantedPage = res.totalRecords === 0 ? 1 : res.page;
				wantedPageSize = res.pageSize;
				wantedTotal = res.totalRecords;
				wantedLoaded = true;
			} else if (tab === 'history') {
				const res = await subtitlesApi.listHistory(targetPage, targetSize);
				if (seq !== loadSeq) return;
				if (allowClamp && res.records.length === 0 && targetPage > 1 && res.totalRecords > 0) {
					const clamped = Math.max(1, Math.ceil(res.totalRecords / targetSize));
					await loadCurrentTab({
						page: clamped,
						pageSize: targetSize,
						allowClamp: false
					});
					return;
				}
				history = res.records;
				historyPage = res.totalRecords === 0 ? 1 : res.page;
				historyPageSize = res.pageSize;
				historyTotal = res.totalRecords;
				historyLoaded = true;
			} else {
				const res = await subtitlesApi.listBlocklist(targetPage, targetSize);
				if (seq !== loadSeq) return;
				if (allowClamp && res.records.length === 0 && targetPage > 1 && res.totalRecords > 0) {
					const clamped = Math.max(1, Math.ceil(res.totalRecords / targetSize));
					await loadCurrentTab({
						page: clamped,
						pageSize: targetSize,
						allowClamp: false
					});
					return;
				}
				blocklist = res.records;
				blocklistPage = res.totalRecords === 0 ? 1 : res.page;
				blocklistPageSize = res.pageSize;
				blocklistTotal = res.totalRecords;
				blocklistLoaded = true;
			}
		} catch (err) {
			if (seq !== loadSeq) return;
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to load subtitle data');
		} finally {
			if (seq === loadSeq) {
				loading = false;
			}
		}
	}

	function switchTab(tab: ActiveTab) {
		if (tab === activeTab) return;
		activeTab = tab;
		void loadCurrentTab();
	}

	function handleTabKeydown(e: KeyboardEvent, current: ActiveTab) {
		const idx = TABS.indexOf(current);
		let nextIdx = -1;
		if (e.key === 'ArrowRight') {
			nextIdx = (idx + 1) % TABS.length;
		} else if (e.key === 'ArrowLeft') {
			nextIdx = (idx - 1 + TABS.length) % TABS.length;
		} else if (e.key === 'Home') {
			nextIdx = 0;
		} else if (e.key === 'End') {
			nextIdx = TABS.length - 1;
		}
		if (nextIdx === -1) return;
		e.preventDefault();
		const nextTab = TABS[nextIdx];
		switchTab(nextTab);
		tabButtons[nextTab]?.focus();
	}

	function switchFilter(filter: MediaFilter) {
		if (filter === mediaFilter) return;
		mediaFilter = filter;
		if (activeTab === 'wanted') {
			void loadCurrentTab({ page: 1 });
		} else {
			wantedPage = 1;
			wantedLoaded = false;
		}
	}

	function handlePageSizeChange(e: Event) {
		const selectEl = e.currentTarget as HTMLSelectElement;
		const next = Number(selectEl.value);
		const prevSize = currentTabPageSize(activeTab);
		if (!Number.isFinite(next) || next < 1 || next === prevSize) return;
		// Keep the displayed select synced to the last successful pageSize until fetch succeeds.
		selectEl.value = String(prevSize);
		void loadCurrentTab({ page: 1, pageSize: next });
	}

	function goToPage(nextPage: number) {
		void loadCurrentTab({ page: Math.max(1, nextPage) });
	}

	async function runSearchAllWanted() {
		searchingAll = true;
		try {
			const sum = await subtitlesApi.searchAllWanted();
			toastStore.success(
				`Scanned ${sum.scanned} item(s), downloaded ${sum.downloaded} subtitle(s)`
			);
			await loadCurrentTab({ refresh: true });
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Wanted subtitle search failed');
		} finally {
			searchingAll = false;
		}
	}

	async function runAutoForItem(item: SubtitleWantedResource) {
		const key = item.mediaType === 'movie' ? `m:${item.movieId}` : `e:${item.episodeId}`;
		autoSearchingKey = key;
		try {
			const res =
				item.mediaType === 'movie' && item.movieId
					? await subtitlesApi.autoSearchMovie(item.movieId)
					: await subtitlesApi.autoSearchEpisode(item.episodeId || 0);
			if (res.downloaded.length > 0) {
				toastStore.success(`Downloaded ${res.downloaded.length} subtitle(s)`);
			} else if (res.errors && res.errors.length > 0) {
				toastStore.error(res.errors[0]);
			} else {
				toastStore.info('No matching subtitles met the minimum score threshold');
			}
			await loadCurrentTab({ refresh: true });
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Auto-search failed');
		} finally {
			autoSearchingKey = '';
		}
	}

	async function removeBlocklistItem(id: number) {
		if (deletingBlocklistId !== null) return;
		deletingBlocklistId = id;
		try {
			await subtitlesApi.deleteBlocklist(id);
			blocklistLoaded = false;
			toastStore.success('Removed from subtitle blocklist');
			if (activeTab === 'blocklist') {
				await loadCurrentTab({ page: blocklistPage });
			}
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to remove entry');
		} finally {
			deletingBlocklistId = null;
		}
	}

	function epLabel(item: SubtitleWantedResource): string {
		const s = String(item.seasonNumber ?? 0).padStart(2, '0');
		const e = String(item.episodeNumber ?? 0).padStart(2, '0');
		return `S${s}E${e}`;
	}
</script>

{#snippet paginationBar(currentPage: number, currentPageSize: number, totalRecords: number, recordCount: number)}
	{@const totalPages = Math.max(1, Math.ceil(totalRecords / Math.max(1, currentPageSize)))}
	{@const rangeStart = totalRecords === 0 || recordCount === 0 ? 0 : (currentPage - 1) * currentPageSize + 1}
	{@const rangeEnd = rangeStart === 0 ? 0 : rangeStart + recordCount - 1}
	<div class="flex flex-wrap items-center justify-between gap-3 text-[13px] text-[#8e96a6]">
		<span class="tabular-nums">
			Showing {rangeStart}–{rangeEnd} of {totalRecords} · Page {currentPage} of {totalPages}
		</span>
		<div class="flex flex-wrap items-center gap-2">
			<label class="inline-flex items-center gap-2">
				<span>Per page</span>
				<select
					aria-label="Rows per page"
					value={String(currentPageSize)}
					onchange={handlePageSizeChange}
					aria-disabled={loading}
					class="rounded-lg border border-[#252936] bg-[#13151b] px-2.5 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none disabled:opacity-40"
				>
					{#each PAGE_SIZE_OPTIONS as opt (opt)}
						<option value={String(opt)}>{opt}</option>
					{/each}
				</select>
			</label>
			<div class="flex items-center gap-1.5">
				<button
					type="button"
					disabled={currentPage <= 1}
					aria-busy={loading}
					onclick={() => {
						if (!loading) goToPage(currentPage - 1);
					}}
					class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 transition-colors hover:text-[#eef0f4] disabled:cursor-not-allowed disabled:opacity-40"
				>
					<ChevronLeft size={14} /> Prev
				</button>
				<button
					type="button"
					disabled={currentPage >= totalPages}
					aria-busy={loading}
					onclick={() => {
						if (!loading) goToPage(currentPage + 1);
					}}
					class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 transition-colors hover:text-[#eef0f4] disabled:cursor-not-allowed disabled:opacity-40"
				>
					Next <ChevronRight size={14} />
				</button>
			</div>
		</div>
	</div>
{/snippet}

<div class="space-y-6">
	<!-- Header -->
	<div class="flex flex-wrap items-center justify-between gap-4">
		<div>
			<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4]">Subtitles</h1>
			<p class="mt-0.5 text-[13px] text-[#8e96a6]">
				Missing subtitles, download history, and blocklist across OpenSubtitles.com, Gestdown, and TVSubtitles.
			</p>
		</div>

		<div class="flex flex-wrap items-center gap-2">
			<button
				type="button"
				onclick={() => void loadCurrentTab({ refresh: true })}
				class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] hover:border-[#32384a]"
			>
				<RefreshCw size={14} />
				<span>Refresh</span>
			</button>
			<button
				type="button"
				disabled={searchingAll}
				onclick={() => void runSearchAllWanted()}
				class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e] disabled:opacity-50"
			>
				<Sparkles size={14} />
				<span>{searchingAll ? 'Searching wanted…' : 'Search all wanted'}</span>
			</button>
		</div>
	</div>

	<!-- Tabs & Filters -->
	<div class="flex flex-wrap items-center justify-between gap-3 border-b border-[#252936] pb-3">
		<div class="flex flex-wrap items-center gap-1.5" role="tablist" aria-label="Subtitles sections">
			<button
				bind:this={tabButtons.wanted}
				id="subtitles-tab-wanted"
				type="button"
				role="tab"
				aria-selected={activeTab === 'wanted'}
				aria-controls="subtitles-panel-wanted"
				tabindex={activeTab === 'wanted' ? 0 : -1}
				onclick={() => switchTab('wanted')}
				onkeydown={(e) => handleTabKeydown(e, 'wanted')}
				class={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-2 text-[13px] font-medium transition-colors ${
					activeTab === 'wanted'
						? 'bg-[#e5a00d]/15 text-[#f5b82e]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<Captions size={14} />
				<span>Wanted</span>
				{#if wantedLoaded}
					<span class="rounded bg-[#252936] px-1.5 py-0.5 text-[11px] tabular-nums">{wantedTotal}</span>
				{/if}
			</button>
			<button
				bind:this={tabButtons.history}
				id="subtitles-tab-history"
				type="button"
				role="tab"
				aria-selected={activeTab === 'history'}
				aria-controls="subtitles-panel-history"
				tabindex={activeTab === 'history' ? 0 : -1}
				onclick={() => switchTab('history')}
				onkeydown={(e) => handleTabKeydown(e, 'history')}
				class={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-2 text-[13px] font-medium transition-colors ${
					activeTab === 'history'
						? 'bg-[#e5a00d]/15 text-[#f5b82e]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<History size={14} />
				<span>History</span>
				{#if historyLoaded}
					<span class="rounded bg-[#252936] px-1.5 py-0.5 text-[11px] tabular-nums">{historyTotal}</span>
				{/if}
			</button>
			<button
				bind:this={tabButtons.blocklist}
				id="subtitles-tab-blocklist"
				type="button"
				role="tab"
				aria-selected={activeTab === 'blocklist'}
				aria-controls="subtitles-panel-blocklist"
				tabindex={activeTab === 'blocklist' ? 0 : -1}
				onclick={() => switchTab('blocklist')}
				onkeydown={(e) => handleTabKeydown(e, 'blocklist')}
				class={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-2 text-[13px] font-medium transition-colors ${
					activeTab === 'blocklist'
						? 'bg-[#e5a00d]/15 text-[#f5b82e]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<Ban size={14} />
				<span>Blocklist</span>
				{#if blocklistLoaded}
					<span class="rounded bg-[#252936] px-1.5 py-0.5 text-[11px] tabular-nums">{blocklistTotal}</span>
				{/if}
			</button>
		</div>

		{#if activeTab === 'wanted'}
			<div class="inline-flex overflow-hidden rounded-lg border border-[#252936] bg-[#13151b] p-0.5 text-[12px]">
				<button
					type="button"
					onclick={() => switchFilter('all')}
					class={`rounded-md px-3 py-1 font-medium ${mediaFilter === 'all' ? 'bg-[#252936] text-[#eef0f4]' : 'text-[#8e96a6]'}`}
				>
					All
				</button>
				<button
					type="button"
					onclick={() => switchFilter('movie')}
					class={`rounded-md px-3 py-1 font-medium ${mediaFilter === 'movie' ? 'bg-[#252936] text-[#eef0f4]' : 'text-[#8e96a6]'}`}
				>
					Movies
				</button>
				<button
					type="button"
					onclick={() => switchFilter('series')}
					class={`rounded-md px-3 py-1 font-medium ${mediaFilter === 'series' ? 'bg-[#252936] text-[#eef0f4]' : 'text-[#8e96a6]'}`}
				>
					Episodes
				</button>
			</div>
		{/if}
	</div>

	{#if activeTab === 'wanted'}
		<div
			id="subtitles-panel-wanted"
			role="tabpanel"
			aria-labelledby="subtitles-tab-wanted"
			class="space-y-4"
		>
			{#if loading && !wantedLoaded}
				<div class="space-y-3 animate-pulse">
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
				</div>
			{:else if wanted.length === 0}
				<div class="rounded-2xl border border-[#252936] bg-[#13151b] p-12 text-center">
					<Captions size={28} class="mx-auto text-[#8e96a6]" />
					<h2 class="mt-3 text-base font-semibold text-[#eef0f4]">No missing subtitles</h2>
					<p class="mt-1 text-[13px] text-[#8e96a6]">
						All imported media files match their assigned subtitle profiles. Configure providers or default profiles in
						<a href={resolve('/settings')} class="text-[#f5b82e] hover:underline">Settings → Subtitles</a>.
					</p>
				</div>
			{:else}
				<div class={`overflow-x-auto rounded-2xl border border-[#252936] bg-[#13151b] transition-opacity ${loading ? 'opacity-60' : ''}`}>
					<table class="w-full text-left text-[13px]">
						<thead class="border-b border-[#252936] bg-[#161922] text-[11px] font-semibold uppercase tracking-[0.06em] text-[#8e96a6]">
							<tr>
								<th class="px-4 py-3">Media</th>
								<th class="px-4 py-3">Profile</th>
								<th class="px-4 py-3">Missing languages</th>
								<th class="px-4 py-3 text-right">Actions</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-[#1f2330]">
							{#each wanted as item (`${item.mediaType}:${item.movieId ?? 0}:${item.episodeId ?? 0}`)}
								{@const key = item.mediaType === 'movie' ? `m:${item.movieId}` : `e:${item.episodeId}`}
								<tr class="hover:bg-[#161922]/50">
									<td class="px-4 py-3">
										<div class="flex items-center gap-2.5">
											{#if item.mediaType === 'movie'}
												<Film size={15} class="shrink-0 text-[#e5a00d]" />
												<a
													href={resolve(`/movies/${item.movieId}`)}
													class="font-medium text-[#eef0f4] hover:text-[#f5b82e]"
												>
													{item.title}
													{#if item.year}
														<span class="ml-1 font-normal text-[#8e96a6]">({item.year})</span>
													{/if}
												</a>
											{:else}
												<Tv size={15} class="shrink-0 text-sky-400" />
												<a
													href={resolve(`/series/${item.seriesId}`)}
													class="font-medium text-[#eef0f4] hover:text-[#f5b82e]"
												>
													{item.seriesTitle}
													<span class="ml-1 font-mono text-[12px] text-[#e5a00d]">{epLabel(item)}</span>
													<span class="ml-1 font-normal text-[#8e96a6]">{item.title}</span>
												</a>
											{/if}
										</div>
									</td>
									<td class="px-4 py-3 whitespace-nowrap text-[#c3c8d4]">{item.profileName}</td>
									<td class="px-4 py-3">
										<div class="flex flex-wrap gap-1.5">
											{#each item.missing as lang (`${lang.code2}:${lang.forced}:${lang.hi}`)}
												<span class="rounded-md border border-amber-500/35 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300">
													{lang.name || lang.code2.toUpperCase()}{lang.hi ? ' · HI' : ''}{lang.forced ? ' · Forced' : ''}
												</span>
											{/each}
										</div>
									</td>
									<td class="px-4 py-3 text-right whitespace-nowrap">
										<div class="inline-flex items-center gap-1.5">
											<button
												type="button"
												disabled={autoSearchingKey === key}
												onclick={() => void runAutoForItem(item)}
												class="inline-flex items-center gap-1 rounded-lg border border-[#2c3140] bg-[#1a1d26] px-2.5 py-1.5 text-[12px] font-medium text-[#eef0f4] hover:border-[#e5a00d]/50 disabled:opacity-50"
											>
												<Sparkles size={12} />
												<span>{autoSearchingKey === key ? 'Searching…' : 'Auto'}</span>
											</button>
											<button
												type="button"
												onclick={() => {
													modalTarget = {
														mediaType: item.mediaType,
														movieId: item.movieId,
														seriesId: item.seriesId,
														episodeId: item.episodeId,
														title:
															item.mediaType === 'movie'
																? item.title
																: `${item.seriesTitle} · ${epLabel(item)} ${item.title}`
													};
												}}
												class="inline-flex items-center gap-1 rounded-lg bg-[#e5a00d]/15 px-2.5 py-1.5 text-[12px] font-semibold text-[#f5b82e] hover:bg-[#e5a00d] hover:text-[#0b0c0f]"
											>
												<Search size={12} />
												<span>Search</span>
											</button>
										</div>
									</td>
								</tr>
							{/each}
						</tbody>
					</table>
				</div>
				{@render paginationBar(wantedPage, wantedPageSize, wantedTotal, wanted.length)}
			{/if}
		</div>
	{:else if activeTab === 'history'}
		<div
			id="subtitles-panel-history"
			role="tabpanel"
			aria-labelledby="subtitles-tab-history"
			class="space-y-4"
		>
			{#if loading && !historyLoaded}
				<div class="space-y-3 animate-pulse">
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
				</div>
			{:else if history.length === 0}
				<div class="rounded-2xl border border-[#252936] bg-[#13151b] p-12 text-center text-[13px] text-[#8e96a6]">
					No subtitle activity recorded yet.
				</div>
			{:else}
				<div class={`overflow-x-auto rounded-2xl border border-[#252936] bg-[#13151b] transition-opacity ${loading ? 'opacity-60' : ''}`}>
					<table class="w-full text-left text-[13px]">
						<thead class="border-b border-[#252936] bg-[#161922] text-[11px] font-semibold uppercase tracking-[0.06em] text-[#8e96a6]">
							<tr>
								<th class="px-4 py-3">Date</th>
								<th class="px-4 py-3">Action</th>
								<th class="px-4 py-3">Provider</th>
								<th class="px-4 py-3">Language</th>
								<th class="px-4 py-3">Score</th>
								<th class="px-4 py-3">Description</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-[#1f2330]">
							{#each history as row (row.id)}
								<tr class="hover:bg-[#161922]/50">
									<td class="px-4 py-3 whitespace-nowrap text-[#8e96a6] tabular-nums">
										{formatDateTime(row.createdAt)}
									</td>
									<td class="px-4 py-3 whitespace-nowrap">
										<span
											class={`rounded-md px-2 py-0.5 text-[11px] font-semibold capitalize ${
												row.action === 'deleted'
													? 'bg-rose-500/15 text-rose-300'
													: 'bg-emerald-500/15 text-emerald-300'
											}`}
										>
											{row.action}
										</span>
									</td>
									<td class="px-4 py-3 whitespace-nowrap text-[#c3c8d4]">{row.provider}</td>
									<td class="px-4 py-3 whitespace-nowrap text-[#eef0f4]">{row.languageName}</td>
									<td class="px-4 py-3 whitespace-nowrap tabular-nums text-[#c3c8d4]">
										{row.score > 0 ? `${Math.round(row.score)}%` : '—'}
									</td>
									<td class="px-4 py-3 text-[#c3c8d4]">{row.description}</td>
								</tr>
							{/each}
						</tbody>
					</table>
				</div>
				{@render paginationBar(historyPage, historyPageSize, historyTotal, history.length)}
			{/if}
		</div>
	{:else}
		<div
			id="subtitles-panel-blocklist"
			role="tabpanel"
			aria-labelledby="subtitles-tab-blocklist"
			class="space-y-4"
		>
			{#if loading && !blocklistLoaded}
				<div class="space-y-3 animate-pulse">
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
					<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
				</div>
			{:else if blocklist.length === 0}
				<div class="rounded-2xl border border-[#252936] bg-[#13151b] p-12 text-center text-[13px] text-[#8e96a6]">
					No blocklisted subtitles.
				</div>
			{:else}
				<div class={`overflow-x-auto rounded-2xl border border-[#252936] bg-[#13151b] transition-opacity ${loading ? 'opacity-60' : ''}`}>
					<table class="w-full text-left text-[13px]">
						<thead class="border-b border-[#252936] bg-[#161922] text-[11px] font-semibold uppercase tracking-[0.06em] text-[#8e96a6]">
							<tr>
								<th class="px-4 py-3">Date</th>
								<th class="px-4 py-3">Media</th>
								<th class="px-4 py-3">Provider</th>
								<th class="px-4 py-3">Subtitle ID</th>
								<th class="px-4 py-3">Language</th>
								<th class="px-4 py-3 text-right">Action</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-[#1f2330]">
							{#each blocklist as b (b.id)}
								<tr class="hover:bg-[#161922]/50">
									<td class="px-4 py-3 whitespace-nowrap text-[#8e96a6] tabular-nums">
										{formatDateTime(b.createdAt)}
									</td>
									<td class="px-4 py-3 capitalize text-[#c3c8d4]">{b.mediaType}</td>
									<td class="px-4 py-3 text-[#c3c8d4]">{b.provider}</td>
									<td class="px-4 py-3 font-mono text-[12px] text-[#eef0f4]">{b.providerSubId}</td>
									<td class="px-4 py-3 text-[#eef0f4]">{b.languageName}</td>
									<td class="px-4 py-3 text-right">
										<button
											type="button"
											disabled={deletingBlocklistId !== null}
											onclick={() => void removeBlocklistItem(b.id)}
											class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[12px] text-rose-300 hover:bg-rose-500/20 disabled:cursor-not-allowed disabled:opacity-40"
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
				{@render paginationBar(blocklistPage, blocklistPageSize, blocklistTotal, blocklist.length)}
			{/if}
		</div>
	{/if}
</div>

<SubtitleModal
	open={Boolean(modalTarget)}
	mediaType={modalTarget?.mediaType ?? 'movie'}
	movieId={modalTarget?.movieId ?? 0}
	seriesId={modalTarget?.seriesId ?? 0}
	episodeId={modalTarget?.episodeId ?? 0}
	title={modalTarget?.title ?? ''}
	onclose={() => (modalTarget = null)}
	onchanged={() => void loadCurrentTab({ refresh: true })}
/>
