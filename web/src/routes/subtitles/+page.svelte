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
		Tv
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

	let activeTab = $state<ActiveTab>('wanted');
	let mediaFilter = $state<MediaFilter>('all');
	let loading = $state(true);
	let searchingAll = $state(false);
	let autoSearchingKey = $state('');

	let wanted = $state<SubtitleWantedResource[]>([]);
	let history = $state<SubtitleHistoryResource[]>([]);
	let historyTotal = $state(0);
	let blocklist = $state<SubtitleBlocklistResource[]>([]);

	let modalTarget = $state<{
		mediaType: 'movie' | 'series';
		movieId?: number;
		seriesId?: number;
		episodeId?: number;
		title: string;
	} | null>(null);

	onMount(() => {
		void loadCurrentTab();
	});

	async function loadCurrentTab() {
		loading = true;
		try {
			if (activeTab === 'wanted') {
				wanted = await subtitlesApi.listWanted(mediaFilter);
			} else if (activeTab === 'history') {
				const page = await subtitlesApi.listHistory(1, 50);
				history = page.records;
				historyTotal = page.totalRecords;
			} else {
				blocklist = await subtitlesApi.listBlocklist();
			}
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to load subtitle data');
		} finally {
			loading = false;
		}
	}

	function switchTab(tab: ActiveTab) {
		activeTab = tab;
		void loadCurrentTab();
	}

	function switchFilter(filter: MediaFilter) {
		mediaFilter = filter;
		if (activeTab === 'wanted') {
			void loadCurrentTab();
		}
	}

	async function runSearchAllWanted() {
		searchingAll = true;
		try {
			const sum = await subtitlesApi.searchAllWanted();
			toastStore.success(
				`Scanned ${sum.scanned} item(s), downloaded ${sum.downloaded} subtitle(s)`
			);
			await loadCurrentTab();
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
			await loadCurrentTab();
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Auto-search failed');
		} finally {
			autoSearchingKey = '';
		}
	}

	async function removeBlocklistItem(id: number) {
		try {
			await subtitlesApi.deleteBlocklist(id);
			blocklist = blocklist.filter((b) => b.id !== id);
			toastStore.success('Removed from subtitle blocklist');
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to remove entry');
		}
	}

	function epLabel(item: SubtitleWantedResource): string {
		const s = String(item.seasonNumber ?? 0).padStart(2, '0');
		const e = String(item.episodeNumber ?? 0).padStart(2, '0');
		return `S${s}E${e}`;
	}
</script>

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
				onclick={() => void loadCurrentTab()}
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
		<div class="flex items-center gap-1.5">
			<button
				type="button"
				onclick={() => switchTab('wanted')}
				class={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-2 text-[13px] font-medium transition-colors ${
					activeTab === 'wanted'
						? 'bg-[#e5a00d]/15 text-[#f5b82e]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<Captions size={14} />
				<span>Wanted</span>
				{#if activeTab === 'wanted'}
					<span class="rounded bg-[#252936] px-1.5 py-0.5 text-[11px] tabular-nums">{wanted.length}</span>
				{/if}
			</button>
			<button
				type="button"
				onclick={() => switchTab('history')}
				class={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-2 text-[13px] font-medium transition-colors ${
					activeTab === 'history'
						? 'bg-[#e5a00d]/15 text-[#f5b82e]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<History size={14} />
				<span>History</span>
				{#if activeTab === 'history'}
					<span class="rounded bg-[#252936] px-1.5 py-0.5 text-[11px] tabular-nums">{historyTotal}</span>
				{/if}
			</button>
			<button
				type="button"
				onclick={() => switchTab('blocklist')}
				class={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-2 text-[13px] font-medium transition-colors ${
					activeTab === 'blocklist'
						? 'bg-[#e5a00d]/15 text-[#f5b82e]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<Ban size={14} />
				<span>Blocklist</span>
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

	{#if loading}
		<div class="space-y-3 animate-pulse">
			<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
			<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
			<div class="h-16 rounded-xl border border-[#252936] bg-[#13151b]"></div>
		</div>
	{:else if activeTab === 'wanted'}
		{#if wanted.length === 0}
			<div class="rounded-2xl border border-[#252936] bg-[#13151b] p-12 text-center">
				<Captions size={28} class="mx-auto text-[#6d7485]" />
				<h2 class="mt-3 text-base font-semibold text-[#eef0f4]">No missing subtitles</h2>
				<p class="mt-1 text-[13px] text-[#8e96a6]">
					All imported media files match their assigned subtitle profiles. Configure providers or default profiles in
					<a href={resolve('/settings')} class="text-[#f5b82e] hover:underline">Settings → Subtitles</a>.
				</p>
			</div>
		{:else}
			<div class="overflow-x-auto rounded-2xl border border-[#252936] bg-[#13151b]">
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
		{/if}
	{:else if activeTab === 'history'}
		{#if history.length === 0}
			<div class="rounded-2xl border border-[#252936] bg-[#13151b] p-12 text-center text-[13px] text-[#8e96a6]">
				No subtitle activity recorded yet.
			</div>
		{:else}
			<div class="overflow-x-auto rounded-2xl border border-[#252936] bg-[#13151b]">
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
		{/if}
	{:else}
		{#if blocklist.length === 0}
			<div class="rounded-2xl border border-[#252936] bg-[#13151b] p-12 text-center text-[13px] text-[#8e96a6]">
				No blocklisted subtitles.
			</div>
		{:else}
			<div class="overflow-x-auto rounded-2xl border border-[#252936] bg-[#13151b]">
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
										onclick={() => void removeBlocklistItem(b.id)}
										class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[12px] text-rose-300 hover:bg-rose-500/20"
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
		{/if}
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
	onchanged={() => void loadCurrentTab()}
/>
