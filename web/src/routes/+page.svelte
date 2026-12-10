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
		Film,
		ArrowUpDown
	} from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { eventStore } from '$lib/events.svelte';
	import type { MovieResource, QualityProfileResource } from '$lib/types';
	import {
		formatBytes,
		getMovieStatusBadge,
		moviePosterUrl
	} from '$lib/utils';
	import FilmPoster from '$lib/components/FilmPoster.svelte';
	import StatusPill from '$lib/components/StatusPill.svelte';

	type FilterMode = 'all' | 'monitored' | 'missing' | 'cutoff' | 'downloaded';
	type SortField = 'sortTitle' | 'year' | 'added' | 'sizeOnDisk';

	let movies = $state<MovieResource[]>([]);
	let profiles = $state<QualityProfileResource[]>([]);
	let loading = $state(true);
	let error = $state('');

	let search = $state('');
	let filterMode = $state<FilterMode>('all');
	let sortField = $state<SortField>('sortTitle');
	let sortDir = $state<'ascending' | 'descending'>('ascending');
	let viewMode = $state<'grid' | 'table'>('grid');

	const profileNames = $derived.by(() => {
		const m: Record<number, string> = {};
		for (const p of profiles) m[p.id] = p.name;
		return m;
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
			const [movieList, profileList] = await Promise.all([
				api.listMovies(),
				api.listQualityProfiles()
			]);
			movies = movieList;
			profiles = profileList;
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to load movies';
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

	let lastSeenRevision = $state.snapshot(eventStore.moviesRevision);
	$effect(() => {
		const rev = eventStore.moviesRevision;
		if (rev > lastSeenRevision) {
			lastSeenRevision = rev;
			scheduleSilentReload();
		}
	});

	const counts = $derived.by(() => {
		let monitored = 0;
		let missing = 0;
		let cutoff = 0;
		let downloaded = 0;
		for (const m of movies) {
			if (m.monitored) monitored += 1;
			if (m.hasFile) {
				downloaded += 1;
				if (m.movieFile?.qualityCutoffNotMet) cutoff += 1;
			} else if (m.monitored) {
				missing += 1;
			}
		}
		return { all: movies.length, monitored, missing, cutoff, downloaded };
	});

	const visibleMovies = $derived.by(() => {
		const q = search.trim().toLowerCase();
		const filtered = movies.filter((m) => {
			if (filterMode === 'monitored' && !m.monitored) return false;
			if (filterMode === 'missing' && (m.hasFile || !m.monitored)) return false;
			if (filterMode === 'cutoff' && !(m.hasFile && m.movieFile?.qualityCutoffNotMet)) return false;
			if (filterMode === 'downloaded' && !m.hasFile) return false;
			if (q) {
				const haystack = `${m.title} ${m.originalTitle ?? ''} ${m.year} ${m.studio ?? ''}`.toLowerCase();
				if (!haystack.includes(q)) return false;
			}
			return true;
		});

		const factor = sortDir === 'ascending' ? 1 : -1;
		filtered.sort((a, b) => {
			switch (sortField) {
				case 'year':
					return factor * (a.year - b.year);
				case 'added':
					return factor * a.added.localeCompare(b.added);
				case 'sizeOnDisk':
					return factor * (a.sizeOnDisk - b.sizeOnDisk);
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
			sortDir = field === 'sortTitle' ? 'ascending' : 'descending';
		}
	}

	const filterPills: { key: FilterMode; label: string }[] = [
		{ key: 'all', label: 'All' },
		{ key: 'monitored', label: 'Monitored' },
		{ key: 'missing', label: 'Missing' },
		{ key: 'cutoff', label: 'Cutoff unmet' },
		{ key: 'downloaded', label: 'Downloaded' }
	];

	function statusTextClass(tone: 'emerald' | 'amber' | 'sky' | 'rose' | 'zinc'): string {
		switch (tone) {
			case 'emerald':
				return 'text-emerald-400';
			case 'amber':
				return 'text-[#f5b82e]';
			case 'rose':
				return 'text-rose-400';
			case 'sky':
				return 'text-sky-400';
			default:
				return 'text-[#8e96a6]';
		}
	}
</script>

<div class="space-y-6">
	<!-- Header -->
	<div class="flex flex-wrap items-center justify-between gap-4">
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Movies library</h1>
		<a
			href={resolve('/add')}
			class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
		>
			<PlusCircle size={16} />
			<span>Add movie</span>
		</a>
	</div>

	<!-- Filter & Search Bar -->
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
					placeholder="Search library... (press /)"
					class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-1.5 pr-3 pl-8 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
				/>
			</div>

			<div class="flex items-center gap-1.5">
				<select
					aria-label="Sort movies by"
					bind:value={sortField}
					class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-2.5 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
				>
					<option value="sortTitle">Sort: Title</option>
					<option value="year">Sort: Year</option>
					<option value="added">Sort: Date added</option>
					<option value="sizeOnDisk">Sort: File size</option>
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
	{:else if movies.length === 0}
		<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 px-6 py-20 text-center">
			<div class="flex h-12 w-12 items-center justify-center rounded-xl border border-[#252936] bg-[#1a1d26] text-[#e5a00d]">
				<Film size={22} />
			</div>
			<h2 class="mt-4 text-lg font-semibold text-[#eef0f4]">Your library is empty</h2>
			<p class="mt-1.5 max-w-md text-sm text-[#8e96a6]">
				Add your first film via TMDB lookup or import an existing library from Radarr.
			</p>
			<div class="mt-6 flex flex-wrap justify-center gap-3">
				<a
					href={resolve('/add')}
					class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<PlusCircle size={16} />
					<span>Add first movie</span>
				</a>
				<a
					href={resolve('/migration')}
					class="inline-flex items-center gap-2 rounded-lg border border-[#252936] bg-[#1a1d26] px-4 py-2 text-sm font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
				>
					<span>Import from Radarr</span>
				</a>
			</div>
		</div>
	{:else if visibleMovies.length === 0}
		<div class="rounded-xl border border-[#252936] bg-[#13151b] py-14 text-center">
			<p class="text-sm font-medium text-[#eef0f4]">No movies match the current filter</p>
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
			{#each visibleMovies as movie (movie.id)}
				{@const badge = getMovieStatusBadge(movie)}
				<a
					href={resolve('/movies/[id]', { id: String(movie.id) })}
					class="group flex flex-col overflow-hidden rounded-xl border border-[#252936] bg-[#13151b] transition-[transform,border-color,box-shadow] duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:-translate-y-0.5 hover:border-[#363d52] hover:shadow-xl hover:shadow-black/50"
				>
					<div class="aspect-[2/3] overflow-hidden border-b border-[#252936]/80">
						<FilmPoster
							src={moviePosterUrl(movie)}
							title={movie.title}
							year={movie.year}
							studio={movie.studio}
							tmdbId={movie.tmdbId}
							class="h-full w-full"
							imgClass="transition-transform duration-[220ms] ease-[cubic-bezier(0.22,1,0.36,1)] group-hover:scale-[1.02]"
						/>
					</div>

					<div class="flex flex-1 flex-col justify-between p-3.5">
						<h2 class="line-clamp-1 text-sm font-semibold text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] group-hover:text-[#f5b82e]">
							{movie.title}
						</h2>
						<p class="mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[13px] text-[#8e96a6] tabular-nums">
							<span>{movie.year || '-'}</span>
							<span aria-hidden="true">·</span>
							{#if movie.hasFile}
								<span class={statusTextClass(badge.tone)}>
									{movie.movieFile?.quality?.quality.name || badge.label}
								</span>
								{#if movie.sizeOnDisk > 0}
									<span aria-hidden="true">·</span>
									<span>{formatBytes(movie.sizeOnDisk)}</span>
								{/if}
							{:else}
								<span class={statusTextClass(badge.tone)}>{badge.label}</span>
								<span aria-hidden="true">·</span>
								<span>{movie.monitored ? 'Monitored' : 'Unmonitored'}</span>
							{/if}
						</p>
					</div>
				</a>
			{/each}
		</div>
	{:else}
		<div class="overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b]" role="region" aria-label="Movies table">
			<table class="w-full min-w-[760px] border-collapse text-left text-sm">
				<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
					<tr>
						<th scope="col" class="px-4 py-3" aria-sort={sortField === 'sortTitle' ? sortDir : undefined}>
							<button type="button" onclick={() => toggleTableSort('sortTitle')} class="inline-flex items-center gap-1 font-semibold hover:text-[#eef0f4]">
								Title <ArrowUpDown size={12} aria-hidden="true" />
							</button>
						</th>
						<th scope="col" class="px-4 py-3" aria-sort={sortField === 'year' ? sortDir : undefined}>
							<button type="button" onclick={() => toggleTableSort('year')} class="inline-flex items-center gap-1 font-semibold hover:text-[#eef0f4]">
								Year <ArrowUpDown size={12} aria-hidden="true" />
							</button>
						</th>
						<th scope="col" class="px-4 py-3 font-semibold">Profile</th>
						<th scope="col" class="px-4 py-3 font-semibold">Status</th>
						<th scope="col" class="px-4 py-3 font-semibold">Quality</th>
						<th scope="col" class="px-4 py-3 text-right" aria-sort={sortField === 'sizeOnDisk' ? sortDir : undefined}>
							<button type="button" onclick={() => toggleTableSort('sizeOnDisk')} class="inline-flex items-center gap-1 font-semibold hover:text-[#eef0f4]">
								Size <ArrowUpDown size={12} aria-hidden="true" />
							</button>
						</th>
					</tr>
				</thead>
				<tbody class="divide-y divide-[#252936]/70">
					{#each visibleMovies as movie (movie.id)}
						{@const badge = getMovieStatusBadge(movie)}
						<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/70">
							<td class="px-4 py-3">
								<a href={resolve('/movies/[id]', { id: String(movie.id) })} class="flex items-center gap-2 font-medium text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]">
									{#if movie.monitored}
										<BookmarkCheck size={14} class="shrink-0 text-[#e5a00d]" />
									{:else}
										<Bookmark size={14} class="shrink-0 text-[#61697a]" />
									{/if}
									<span>{movie.title}</span>
								</a>
							</td>
							<td class="px-4 py-3 text-[13px] text-[#8e96a6] tabular-nums">{movie.year || '-'}</td>
							<td class="px-4 py-3 text-[13px] text-[#8e96a6]">{profileNames[movie.qualityProfileId] ?? `#${movie.qualityProfileId}`}</td>
							<td class="px-4 py-3"><StatusPill tone={badge.tone}>{badge.label}</StatusPill></td>
							<td class="px-4 py-3 text-[13px] text-[#eef0f4]">
								{movie.movieFile?.quality?.quality.name ?? '-'}
							</td>
							<td class="px-4 py-3 text-right text-[13px] text-[#8e96a6] tabular-nums">
								{movie.sizeOnDisk > 0 ? formatBytes(movie.sizeOnDisk) : '-'}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{/if}
</div>
