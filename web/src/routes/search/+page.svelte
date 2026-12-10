<script lang="ts">
	import { onMount } from 'svelte';
	import {
		Search,
		Download,
		ExternalLink,
		Loader2,
		Copy,
		Check,
		Activity
	} from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { prowlarrApi } from '$lib/api/prowlarr';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		IndexerResource,
		IndexerStatSummary,
		ProwlarrSearchResult,
		ProwlarrSearchType
	} from '$lib/types';
	import { formatAge, formatBytes, resolveDirectReleaseHref } from '$lib/utils';

	let query = $state('');
	let searchType = $state<ProwlarrSearchType>('search');
	let selectedCategories = $state<number[]>([]);
	let selectedIndexerId = $state<number>(0);

	let results = $state<ProwlarrSearchResult[]>([]);
	let searching = $state(false);
	let searchedOnce = $state(false);
	let searchError = $state('');
	let grabbingGuid = $state('');

	let indexers = $state<IndexerResource[]>([]);
	let stats = $state<IndexerStatSummary[]>([]);
	let loadingStats = $state(true);
	let copiedTorznab = $state(false);

	const torznabUrl = $derived(
		typeof window !== 'undefined'
			? `${window.location.origin}/prowlarr/all/api`
			: '/prowlarr/all/api'
	);

	const categoryOptions = [
		{ id: 2000, label: 'Movies (2000)' },
		{ id: 5000, label: 'TV (5000)' },
		{ id: 5070, label: 'Anime (5070)' },
		{ id: 3000, label: 'Audio (3000)' }
	];

	const searchTypeOptions: { value: ProwlarrSearchType; label: string }[] = [
		{ value: 'search', label: 'All' },
		{ value: 'tvsearch', label: 'TV' },
		{ value: 'movie', label: 'Movies' }
	];

	async function loadMeta() {
		loadingStats = true;
		try {
			const [idxList, statRes] = await Promise.all([
				api.listIndexers().catch(() => [] as IndexerResource[]),
				prowlarrApi.getIndexerStats().catch(() => ({ indexers: [] as IndexerStatSummary[] }))
			]);
			indexers = idxList;
			stats = statRes.indexers;
		} finally {
			loadingStats = false;
		}
	}

	onMount(() => {
		void loadMeta();
	});

	function toggleCategory(catId: number) {
		if (selectedCategories.includes(catId)) {
			selectedCategories = selectedCategories.filter((c) => c !== catId);
		} else {
			selectedCategories = [...selectedCategories, catId];
		}
	}

	async function runSearch(e: SubmitEvent) {
		e.preventDefault();
		const q = query.trim();
		if (!q) return;
		searching = true;
		searchedOnce = true;
		searchError = '';
		try {
			results = await prowlarrApi.search({
				query: q,
				type: searchType,
				categories: selectedCategories,
				indexerIds: selectedIndexerId > 0 ? [selectedIndexerId] : undefined
			});
			void prowlarrApi
				.getIndexerStats()
				.then((s) => (stats = s.indexers))
				.catch(() => {});
		} catch (err) {
			searchError = err instanceof ApiError ? err.message : 'Indexer search failed';
			results = [];
		} finally {
			searching = false;
		}
	}

	async function handleGrab(res: ProwlarrSearchResult) {
		grabbingGuid = res.guid;
		try {
			await prowlarrApi.grab({
				guid: res.guid,
				indexerId: res.indexerId,
				title: res.title,
				downloadUrl: res.downloadUrl,
				magnetUrl: res.magnetUrl,
				protocol: res.protocol,
				mediaType: res.mediaType
			});
			toastStore.success('Grabbed release', res.title);
			void prowlarrApi
				.getIndexerStats()
				.then((s) => (stats = s.indexers))
				.catch(() => {});
		} catch (err) {
			toastStore.error('Grab failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			grabbingGuid = '';
		}
	}

	async function copyTorznabUrl() {
		await navigator.clipboard.writeText(torznabUrl);
		copiedTorznab = true;
		toastStore.info('Copied Torznab proxy URL');
		setTimeout(() => {
			copiedTorznab = false;
		}, 2000);
	}

	function formatResultAge(res: ProwlarrSearchResult): string {
		if (typeof res.ageHours === 'number' || typeof res.ageMinutes === 'number') {
			return formatAge(res.age ?? 0, res.ageHours ?? 0, res.ageMinutes ?? 0);
		}
		if (res.age > 0) return `${Math.floor(res.age)}d`;
		if (res.publishDate) {
			const mins = Math.max(1, Math.floor((Date.now() - Date.parse(res.publishDate)) / 60000));
			if (mins >= 1440) return `${Math.floor(mins / 1440)}d`;
			if (mins >= 60) return `${Math.floor(mins / 60)}h`;
			return `${mins}m`;
		}
		return '-';
	}

	function formatCategories(cats: ProwlarrSearchResult['categories']): string {
		if (!cats || cats.length === 0) return '';
		return cats
			.map((c) => (typeof c === 'number' ? String(c) : c.name || String(c.id)))
			.join(', ');
	}
</script>

<div class="space-y-6">
	<div>
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Indexer search</h1>
		<p class="mt-1 text-sm text-[#8e96a6]">
			Search across all configured Torznab and Newznab indexers and send releases directly to download clients.
		</p>
	</div>

	<form onsubmit={runSearch} class="space-y-3 rounded-xl border border-[#252936] bg-[#13151b] p-4">
		<div class="flex flex-col gap-3 lg:flex-row">
			<div class="relative flex-1">
				<Search
					size={16}
					class="pointer-events-none absolute top-1/2 left-3.5 -translate-y-1/2 text-[#61697a]"
				/>
				<input
					type="search"
					data-global-search="true"
					bind:value={query}
					placeholder="Search releases across indexers..."
					class="w-full rounded-xl border border-[#252936] bg-[#0b0c0f] py-2.5 pr-4 pl-10 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
				/>
			</div>

			<div class="inline-flex shrink-0 rounded-xl border border-[#252936] bg-[#0b0c0f] p-1" role="tablist" aria-label="Search type">
				{#each searchTypeOptions as opt (opt.value)}
					<button
						type="button"
						role="tab"
						aria-selected={searchType === opt.value}
						onclick={() => (searchType = opt.value)}
						class={`rounded-lg px-3.5 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							searchType === opt.value
								? 'bg-[#e5a00d] text-[#0b0c0f]'
								: 'text-[#8e96a6] hover:text-[#eef0f4]'
						}`}
					>
						{opt.label}
					</button>
				{/each}
			</div>

			<button
				type="submit"
				disabled={searching || !query.trim()}
				class="inline-flex shrink-0 items-center justify-center gap-2 rounded-xl bg-[#e5a00d] px-5 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
			>
				{#if searching}
					<Loader2 size={16} class="animate-spin" />
				{:else}
					<Search size={16} />
				{/if}
				<span>Search</span>
			</button>
		</div>

		<div class="flex flex-wrap items-center justify-between gap-3 pt-1">
			<div class="flex flex-wrap items-center gap-2">
				{#each categoryOptions as cat (cat.id)}
					{@const active = selectedCategories.includes(cat.id)}
					<button
						type="button"
						aria-pressed={active}
						onclick={() => toggleCategory(cat.id)}
						class={`rounded-lg border px-2.5 py-1 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							active
								? 'border-[#e5a00d]/50 bg-[#e5a00d]/15 text-[#f5b82e]'
								: 'border-[#252936] bg-[#0b0c0f] text-[#8e96a6] hover:text-[#eef0f4]'
						}`}
					>
						{cat.label}
					</button>
				{/each}
			</div>

			<div class="flex items-center gap-2">
				<label for="prowlarr-indexer-filter" class="text-[13px] text-[#8e96a6]">Indexer</label>
				<select
					id="prowlarr-indexer-filter"
					bind:value={selectedIndexerId}
					class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
				>
					<option value={0}>All indexers</option>
					{#each indexers as idx (idx.id)}
						<option value={idx.id}>{idx.name}</option>
					{/each}
				</select>
			</div>
		</div>
	</form>

	{#if searchError}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{searchError}
		</div>
	{:else if searching}
		<div class="flex flex-col items-center justify-center gap-3 rounded-2xl border border-[#252936] bg-[#13151b] py-16 text-[#8e96a6]">
			<Loader2 size={24} class="animate-spin text-[#e5a00d]" />
			<p class="text-sm">Querying configured indexers...</p>
		</div>
	{:else if !searchedOnce}
		<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/50 py-14 text-center">
			<Search size={26} class="text-[#61697a]" />
			<p class="mt-3 text-sm font-medium text-[#eef0f4]">Enter a release query above</p>
			<p class="mt-1 text-[13px] text-[#8e96a6]">Filter by media type, Torznab category, or individual indexer.</p>
		</div>
	{:else if results.length === 0}
		<div class="rounded-xl border border-[#252936] bg-[#13151b] py-12 text-center text-sm text-[#8e96a6]">
			No releases returned for "{query}".
		</div>
	{:else}
		<div class="space-y-2">
			<p class="text-[13px] text-[#8e96a6] tabular-nums">
				{results.length} {results.length === 1 ? 'result' : 'results'}
			</p>
			<div class="overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b]">
				<table class="w-full min-w-[820px] border-collapse text-left text-[13px]">
					<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
						<tr>
							<th scope="col" class="px-4 py-3 font-semibold">Release</th>
							<th scope="col" class="px-4 py-3 font-semibold">Indexer</th>
							<th scope="col" class="px-4 py-3 font-semibold">Protocol</th>
							<th scope="col" class="px-4 py-3 font-semibold">Size</th>
							<th scope="col" class="px-4 py-3 font-semibold">Age</th>
							<th scope="col" class="px-4 py-3 font-semibold">Peers</th>
							<th scope="col" class="px-4 py-3 text-right font-semibold">Actions</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each results as res (`${res.guid}:${res.indexerId}`)}
							{@const directHref = resolveDirectReleaseHref(res.magnetUrl, res.downloadUrl)}
							<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/65">
								<td class="max-w-[360px] px-4 py-3 align-top">
									<div class="font-mono font-medium text-[#eef0f4] break-all">
										{res.title}
									</div>
									{#if formatCategories(res.categories)}
										<p class="mt-0.5 text-[13px] text-[#61697a]">
											{formatCategories(res.categories)}
										</p>
									{/if}
								</td>
								<td class="px-4 py-3 align-top whitespace-nowrap text-[#8e96a6]">
									{res.indexer}
								</td>
								<td class="px-4 py-3 align-top whitespace-nowrap capitalize text-[#8e96a6]">
									{res.protocol}
								</td>
								<td class="px-4 py-3 align-top whitespace-nowrap text-[#eef0f4] tabular-nums">
									{formatBytes(res.size)}
								</td>
								<td class="px-4 py-3 align-top whitespace-nowrap text-[#8e96a6] tabular-nums">
									{formatResultAge(res)}
								</td>
								<td class="px-4 py-3 align-top whitespace-nowrap tabular-nums">
									{#if res.protocol === 'torrent'}
										<span class="text-emerald-300">{res.seeders ?? 0}</span>
										<span class="text-[#61697a]">/</span>
										<span class="text-[#8e96a6]">{res.leechers ?? 0}</span>
									{:else}
										<span class="text-[#61697a]">-</span>
									{/if}
								</td>
								<td class="px-4 py-3 align-top text-right whitespace-nowrap">
									<div class="inline-flex items-center gap-1.5">
										{#if directHref}
											<a
												href={directHref}
												target="_blank"
												rel="external noopener noreferrer"
												title="Direct link"
												aria-label={`Open link for ${res.title}`}
												class="rounded-lg border border-[#252936] bg-[#1a1d26] p-1.5 text-[#8e96a6] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4]"
											>
												<ExternalLink size={13} />
											</a>
										{/if}
										<button
											type="button"
											disabled={grabbingGuid === res.guid}
											onclick={() => void handleGrab(res)}
											class="inline-flex items-center gap-1 rounded-lg bg-[#e5a00d] px-2.5 py-1 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
										>
											<Download size={12} />
											<span>{grabbingGuid === res.guid ? 'Grabbing...' : 'Grab'}</span>
										</button>
									</div>
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		</div>
	{/if}

	<!-- Indexer Stats & Torznab Proxy Strip -->
	<section class="space-y-4 rounded-2xl border border-[#252936] bg-[#13151b] p-5">
		<div class="flex flex-wrap items-center justify-between gap-4 border-b border-[#252936] pb-4">
			<div class="flex items-center gap-2">
				<Activity size={17} class="text-[#e5a00d]" />
				<h2 class="text-lg font-semibold text-[#eef0f4]">Indexer stats &amp; Torznab proxy</h2>
			</div>

			<div class="flex min-w-0 flex-wrap items-center gap-2">
				<code class="max-w-full break-all rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 font-mono text-[13px] text-[#f5b82e]">
					{torznabUrl}
				</code>
				<button
					type="button"
					onclick={() => void copyTorznabUrl()}
					class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
				>
					{#if copiedTorznab}
						<Check size={13} class="text-emerald-400" />
						<span>Copied</span>
					{:else}
						<Copy size={13} />
						<span>Copy URL</span>
					{/if}
				</button>
			</div>
		</div>

		{#if loadingStats}
			<div class="h-24 animate-pulse rounded-xl bg-[#0b0c0f]"></div>
		{:else if stats.length === 0}
			<p class="text-[13px] text-[#8e96a6]">No indexer telemetry recorded yet.</p>
		{:else}
			<div class="overflow-x-auto">
				<table class="w-full min-w-[600px] border-collapse text-left text-[13px]">
					<thead class="border-b border-[#252936] text-[#8e96a6]">
						<tr>
							<th scope="col" class="py-2 pr-4 font-semibold">Indexer</th>
							<th scope="col" class="px-3 py-2 text-right font-semibold">Queries</th>
							<th scope="col" class="px-3 py-2 text-right font-semibold">Grabs</th>
							<th scope="col" class="px-3 py-2 text-right font-semibold">Failed</th>
							<th scope="col" class="py-2 pl-3 text-right font-semibold">Avg latency</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each stats as row (row.indexerId)}
							<tr>
								<td class="py-2 pr-4 font-medium text-[#eef0f4]">{row.indexerName}</td>
								<td class="px-3 py-2 text-right text-[#eef0f4] tabular-nums">{row.numberOfQueries}</td>
								<td class="px-3 py-2 text-right text-emerald-400 tabular-nums">{row.numberOfGrabs}</td>
								<td class={`px-3 py-2 text-right tabular-nums ${row.numberOfFailedQueries > 0 ? 'text-rose-400' : 'text-[#8e96a6]'}`}>
									{row.numberOfFailedQueries}
								</td>
								<td class="py-2 pl-3 text-right text-[#8e96a6] tabular-nums">
									{Math.round(row.averageResponseTime)} ms
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		{/if}
	</section>
</div>
