<script lang="ts">
	import { onMount } from 'svelte';
	import { resolve } from '$app/paths';
	import {
		Search,
		LayoutGrid,
		List,
		PlusCircle,
		BookmarkCheck,
		Bookmark,
		Tv,
		ArrowUpDown
	} from '@lucide/svelte';
	import { ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { eventStore } from '$lib/events.svelte';
	import type { QualityProfileResource, SeriesResource } from '$lib/types';
	import { formatBytes, seriesPosterUrl, seriesProgress } from '$lib/utils';
	import FilmPoster from '$lib/components/FilmPoster.svelte';
	import StatusPill from '$lib/components/StatusPill.svelte';

	type FilterMode = 'all' | 'continuing' | 'ended' | 'missing';
	type SortField = 'title' | 'year' | 'nextAiring' | 'completion';

	let seriesList = $state<SeriesResource[]>([]);
	let profiles = $state<QualityProfileResource[]>([]);
	let loading = $state(true);
	let error = $state('');

	let search = $state('');
	let filterMode = $state<FilterMode>('all');
	let sortField = $state<SortField>('title');
	let sortDir = $state<'ascending' | 'descending'>('ascending');
	let viewMode = $state<'grid' | 'table'>('grid');

	const profileNames = $derived.by(() => {
		const map: Record<number, string> = {};
		for (const p of profiles) map[p.id] = p.name;
		return map;
	});

	let loadInFlight = false;
	let loadQueued = false;
	let reloadTimer: ReturnType<typeof setTimeout> | null = null;

	async function loadLibrary(silent = false) {
		if (loadInFlight) {
			loadQueued = true;
			return;
		}
		loadInFlight = true;
		if (!silent) loading = true;
		error = '';
		try {
			const [list, profs] = await Promise.all([
				sonarrApi.listSeries(),
				sonarrApi.listQualityProfiles().catch(() => [] as QualityProfileResource[])
			]);
			seriesList = list;
			profiles = profs;
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to load TV series';
		} finally {
			loading = false;
			loadInFlight = false;
			if (loadQueued) {
				loadQueued = false;
				void loadLibrary(true);
			}
		}
	}

	function scheduleSilentReload() {
		if (reloadTimer) clearTimeout(reloadTimer);
		reloadTimer = setTimeout(() => {
			reloadTimer = null;
			void loadLibrary(true);
		}, 350);
	}

	onMount(() => {
		void loadLibrary();
		return () => {
			if (reloadTimer) {
				clearTimeout(reloadTimer);
				reloadTimer = null;
			}
		};
	});

	let lastSeenRevision = $state.snapshot(eventStore.seriesRevision);
	$effect(() => {
		const rev = eventStore.seriesRevision;
		if (rev > lastSeenRevision) {
			lastSeenRevision = rev;
			scheduleSilentReload();
		}
	});

	function isMissingEpisodes(s: SeriesResource): boolean {
		const { have, total } = seriesProgress(s);
		return s.monitored && total > 0 && have < total;
	}

	const counts = $derived.by(() => {
		let continuing = 0;
		let ended = 0;
		let missing = 0;
		for (const s of seriesList) {
			if (s.status === 'continuing') continuing += 1;
			if (s.status === 'ended') ended += 1;
			if (isMissingEpisodes(s)) missing += 1;
		}
		return { all: seriesList.length, continuing, ended, missing };
	});

	const visibleSeries = $derived.by(() => {
		const q = search.trim().toLowerCase();
		const filtered = seriesList.filter((s) => {
			if (filterMode === 'continuing' && s.status !== 'continuing') return false;
			if (filterMode === 'ended' && s.status !== 'ended') return false;
			if (filterMode === 'missing' && !isMissingEpisodes(s)) return false;
			if (q) {
				const haystack = `${s.title} ${s.originalTitle ?? ''} ${s.year} ${s.network ?? ''}`.toLowerCase();
				if (!haystack.includes(q)) return false;
			}
			return true;
		});

		const factor = sortDir === 'ascending' ? 1 : -1;
		filtered.sort((a, b) => {
			switch (sortField) {
				case 'year':
					return factor * (a.year - b.year);
				case 'nextAiring': {
					const aTime = a.nextAiring ? Date.parse(a.nextAiring) : Number.MAX_SAFE_INTEGER;
					const bTime = b.nextAiring ? Date.parse(b.nextAiring) : Number.MAX_SAFE_INTEGER;
					return factor * (aTime - bTime);
				}
				case 'completion':
					return factor * (seriesProgress(a).pct - seriesProgress(b).pct);
				default:
					return factor * (a.sortTitle || a.title).localeCompare(b.sortTitle || b.title);
			}
		});
		return filtered;
	});

	function toggleTableSort(field: SortField) {
		if (sortField === field) {
			sortDir = sortDir === 'ascending' ? 'descending' : 'ascending';
		} else {
			sortField = field;
			sortDir = field === 'title' || field === 'nextAiring' ? 'ascending' : 'descending';
		}
	}

	const filterPills: { key: FilterMode; label: string }[] = [
		{ key: 'all', label: 'All' },
		{ key: 'continuing', label: 'Continuing' },
		{ key: 'ended', label: 'Ended' },
		{ key: 'missing', label: 'Missing' }
	];

	function statusTone(status: string): 'emerald' | 'amber' | 'sky' | 'rose' | 'zinc' {
		switch (status) {
			case 'continuing':
				return 'sky';
			case 'ended':
				return 'emerald';
			case 'upcoming':
				return 'amber';
			case 'deleted':
				return 'rose';
			default:
				return 'zinc';
		}
	}

	function statusLabel(status: string): string {
		if (!status) return 'Unknown';
		return status.charAt(0).toUpperCase() + status.slice(1);
	}
</script>

<div class="space-y-6">
	<div class="flex flex-wrap items-center justify-between gap-4">
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Series library</h1>
		<a
			href={resolve('/add?type=series')}
			class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
		>
			<PlusCircle size={16} />
			<span>Add series</span>
		</a>
	</div>

	<div class="flex flex-col gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-3.5 lg:flex-row lg:items-center lg:justify-between">
		<div class="flex flex-wrap items-center gap-1.5">
			{#each filterPills as pill (pill.key)}
				{@const active = filterMode === pill.key}
				<button
					type="button"
					onclick={() => (filterMode = pill.key)}
					class={`inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						active
							? 'bg-[#e5a00d]/16 text-[#f5b82e] ring-1 ring-[#e5a00d]/35'
							: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
					}`}
				>
					<span>{pill.label}</span>
					<span class="text-[13px] opacity-80 tabular-nums">{counts[pill.key]}</span>
				</button>
			{/each}
		</div>

		<div class="flex flex-wrap items-center gap-2.5">
			<div class="relative w-full sm:w-64">
				<Search
					size={14}
					class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
				/>
				<input
					type="search"
					data-global-search="true"
					bind:value={search}
					placeholder="Search series... (press /)"
					class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-1.5 pr-3 pl-8 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
				/>
			</div>

			<div class="flex items-center gap-1.5">
				<select
					aria-label="Sort series by"
					bind:value={sortField}
					class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-2.5 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
				>
					<option value="title">Sort: Title</option>
					<option value="year">Sort: Year</option>
					<option value="nextAiring">Sort: Next airing</option>
					<option value="completion">Sort: Completion</option>
				</select>
				<button
					type="button"
					onclick={() => (sortDir = sortDir === 'ascending' ? 'descending' : 'ascending')}
					aria-label="Toggle sort direction"
					class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-2.5 py-1.5 text-[13px] text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4]"
				>
					{sortDir === 'ascending' ? 'Asc' : 'Desc'}
				</button>
			</div>

			<div class="inline-flex rounded-lg border border-[#252936] bg-[#0b0c0f] p-0.5" role="group" aria-label="View mode">
				<button
					type="button"
					onclick={() => (viewMode = 'grid')}
					aria-label="Poster grid view"
					aria-pressed={viewMode === 'grid'}
					class={`rounded-md p-1.5 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						viewMode === 'grid' ? 'bg-[#1a1d26] text-[#e5a00d]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					<LayoutGrid size={15} />
				</button>
				<button
					type="button"
					onclick={() => (viewMode = 'table')}
					aria-label="Table view"
					aria-pressed={viewMode === 'table'}
					class={`rounded-md p-1.5 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
						viewMode === 'table' ? 'bg-[#1a1d26] text-[#e5a00d]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
					}`}
				>
					<List size={15} />
				</button>
			</div>
		</div>
	</div>

	{#if error}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{error}
		</div>
	{:else if loading}
		<div class="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
			{#each Array(12) as _, i (i)}
				<div class="animate-pulse overflow-hidden rounded-xl border border-[#252936] bg-[#13151b]">
					<div class="aspect-[2/3] bg-[#1a1d26]"></div>
					<div class="space-y-2 p-3.5">
						<div class="h-3.5 w-3/4 rounded bg-[#1a1d26]"></div>
						<div class="h-3 w-1/2 rounded bg-[#1a1d26]"></div>
					</div>
				</div>
			{/each}
		</div>
	{:else if seriesList.length === 0}
		<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 px-6 py-20 text-center">
			<div class="flex h-12 w-12 items-center justify-center rounded-xl border border-[#252936] bg-[#1a1d26] text-[#e5a00d]">
				<Tv size={22} />
			</div>
			<h2 class="mt-4 text-lg font-semibold text-[#eef0f4]">No TV series in library</h2>
			<p class="mt-1.5 max-w-md text-sm text-[#8e96a6]">
				Add your first TV series via TVDB or IMDb lookup, or import an existing library from Sonarr.
			</p>
			<div class="mt-6 flex flex-wrap justify-center gap-3">
				<a
					href={resolve('/add?type=series')}
					class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<PlusCircle size={16} />
					<span>Add TV series</span>
				</a>
				<a
					href={resolve('/migration?source=sonarr')}
					class="inline-flex items-center gap-2 rounded-lg border border-[#252936] bg-[#1a1d26] px-4 py-2 text-sm font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
				>
					<span>Import Sonarr backup</span>
				</a>
			</div>
		</div>
	{:else if visibleSeries.length === 0}
		<div class="rounded-xl border border-[#252936] bg-[#13151b] py-14 text-center">
			<p class="text-sm font-medium text-[#eef0f4]">No series match the current filter</p>
			<button
				type="button"
				onclick={() => {
					search = '';
					filterMode = 'all';
				}}
				class="mt-3 text-[13px] font-medium text-[#e5a00d] hover:underline"
			>
				Reset filters
			</button>
		</div>
	{:else if viewMode === 'grid'}
		<div class="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
			{#each visibleSeries as series (series.id)}
				{@const prog = seriesProgress(series)}
				<a
					href={resolve('/series/[id]', { id: String(series.id) })}
					class="group flex flex-col overflow-hidden rounded-xl border border-[#252936] bg-[#13151b] transition-[transform,border-color,box-shadow] duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:-translate-y-0.5 hover:border-[#363d52] hover:shadow-xl hover:shadow-black/50"
				>
					<div class="aspect-[2/3] overflow-hidden border-b border-[#252936]/80">
						<FilmPoster
							src={seriesPosterUrl(series)}
							title={series.title}
							year={series.year}
							studio={series.network}
							tmdbId={series.tvdbId}
							class="h-full w-full"
							imgClass="transition-transform duration-[220ms] ease-[cubic-bezier(0.22,1,0.36,1)] group-hover:scale-[1.02]"
						/>
					</div>

					<div class="flex flex-1 flex-col justify-between p-3.5">
						<div>
							<h2 class="line-clamp-1 text-sm font-semibold text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] group-hover:text-[#f5b82e]">
								{series.title}
							</h2>
							<p class="mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[13px] text-[#8e96a6] tabular-nums">
								<span>{series.year || '-'}</span>
								{#if series.network}
									<span aria-hidden="true">·</span>
									<span class="truncate">{series.network}</span>
								{/if}
							</p>
						</div>

						<div class="mt-2.5 space-y-1.5">
							<div class="flex items-center justify-between text-[13px] tabular-nums">
								<span class={prog.total > 0 && prog.have === prog.total ? 'text-emerald-400' : 'text-[#8e96a6]'}>
									{prog.have} / {prog.total}
								</span>
								<span class="text-[#61697a]">{statusLabel(series.status)}</span>
							</div>
							<div class="h-1 w-full overflow-hidden rounded-full bg-[#0b0c0f]">
								<div
									class={`h-full rounded-full transition-[width] duration-[200ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
										prog.total > 0 && prog.have >= prog.total
											? 'bg-emerald-400'
											: series.monitored
												? 'bg-[#e5a00d]'
												: 'bg-[#61697a]'
									}`}
									style={`width: ${prog.pct}%`}
								></div>
							</div>
						</div>
					</div>
				</a>
			{/each}
		</div>
	{:else}
		<div class="overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b]" role="region" aria-label="Series table">
			<table class="w-full min-w-[780px] border-collapse text-left text-sm">
				<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
					<tr>
						<th scope="col" class="px-4 py-3" aria-sort={sortField === 'title' ? sortDir : undefined}>
							<button type="button" onclick={() => toggleTableSort('title')} class="inline-flex items-center gap-1 font-semibold hover:text-[#eef0f4]">
								Title <ArrowUpDown size={12} aria-hidden="true" />
							</button>
						</th>
						<th scope="col" class="px-4 py-3" aria-sort={sortField === 'year' ? sortDir : undefined}>
							<button type="button" onclick={() => toggleTableSort('year')} class="inline-flex items-center gap-1 font-semibold hover:text-[#eef0f4]">
								Year <ArrowUpDown size={12} aria-hidden="true" />
							</button>
						</th>
						<th scope="col" class="px-4 py-3 font-semibold">Network</th>
						<th scope="col" class="px-4 py-3 font-semibold">Profile</th>
						<th scope="col" class="px-4 py-3 font-semibold">Status</th>
						<th scope="col" class="px-4 py-3" aria-sort={sortField === 'completion' ? sortDir : undefined}>
							<button type="button" onclick={() => toggleTableSort('completion')} class="inline-flex items-center gap-1 font-semibold hover:text-[#eef0f4]">
								Episodes <ArrowUpDown size={12} aria-hidden="true" />
							</button>
						</th>
						<th scope="col" class="px-4 py-3 text-right font-semibold">Size</th>
					</tr>
				</thead>
				<tbody class="divide-y divide-[#252936]/70">
					{#each visibleSeries as series (series.id)}
						{@const prog = seriesProgress(series)}
						<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/70">
							<td class="px-4 py-3">
								<a href={resolve('/series/[id]', { id: String(series.id) })} class="flex items-center gap-2 font-medium text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]">
									{#if series.monitored}
										<BookmarkCheck size={14} class="shrink-0 text-[#e5a00d]" />
									{:else}
										<Bookmark size={14} class="shrink-0 text-[#61697a]" />
									{/if}
									<span>{series.title}</span>
								</a>
							</td>
							<td class="px-4 py-3 text-[13px] text-[#8e96a6] tabular-nums">{series.year || '-'}</td>
							<td class="px-4 py-3 text-[13px] text-[#8e96a6]">{series.network || '-'}</td>
							<td class="px-4 py-3 text-[13px] text-[#8e96a6]">{profileNames[series.qualityProfileId] ?? `#${series.qualityProfileId}`}</td>
							<td class="px-4 py-3"><StatusPill tone={statusTone(series.status)}>{statusLabel(series.status)}</StatusPill></td>
							<td class="px-4 py-3 text-[13px] text-[#eef0f4] tabular-nums">{prog.have} / {prog.total}</td>
							<td class="px-4 py-3 text-right text-[13px] text-[#8e96a6] tabular-nums">
								{series.statistics?.sizeOnDisk ? formatBytes(series.statistics.sizeOnDisk) : '-'}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{/if}
</div>
