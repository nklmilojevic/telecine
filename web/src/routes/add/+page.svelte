<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { resolve } from '$app/paths';
	import { page } from '$app/state';
	import { Search, Plus, CheckCircle2, Loader2, Film, Tv } from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		MovieResource,
		QualityProfileResource,
		RootFolderResource,
		SeriesMonitorMode,
		SeriesResource,
		SeriesType
	} from '$lib/types';
	import {
		formatBytes,
		formatRuntime,
		moviePosterUrl,
		seriesPosterUrl
	} from '$lib/utils';
	import FilmPoster from '$lib/components/FilmPoster.svelte';
	import ModalDialog from '$lib/components/ModalDialog.svelte';

	type MediaMode = 'movies' | 'series';

	let mediaMode = $state<MediaMode>('movies');

	let query = $state('');
	let movieResults = $state<MovieResource[]>([]);
	let seriesResults = $state<SeriesResource[]>([]);
	let searching = $state(false);
	let debouncePending = $state(false);
	let searchedOnce = $state(false);
	let searchError = $state('');

	let movieRootFolders = $state<RootFolderResource[]>([]);
	let tvRootFolders = $state<RootFolderResource[]>([]);
	let movieProfiles = $state<QualityProfileResource[]>([]);
	let tvProfiles = $state<QualityProfileResource[]>([]);

	// Add movie modal state
	let selectedMovie = $state<MovieResource | null>(null);
	let rootFolderPath = $state('');
	let qualityProfileId = $state(1);
	let minimumAvailability = $state('announced');
	let monitored = $state(true);
	let searchForMovie = $state(true);

	// Add series modal state
	let selectedSeries = $state<SeriesResource | null>(null);
	let tvRootFolderPath = $state('');
	let tvQualityProfileId = $state(1);
	let seriesType = $state<SeriesType>('standard');
	let monitorMode = $state<SeriesMonitorMode>('all');
	let seasonFolder = $state(true);
	let searchForMissingEpisodes = $state(true);

	let adding = $state(false);
	let addError = $state('');

	let debounceTimer: ReturnType<typeof setTimeout> | null = null;
	let lookupSeq = 0;

	onMount(() => {
		const initialType = page.url.searchParams.get('type');
		if (initialType === 'series' || initialType === 'tv') {
			mediaMode = 'series';
		}

		void (async () => {
			const [mRootsRes, tvRootsRes, mProfsRes, tvProfsRes] = await Promise.allSettled([
				api.listRootFolders(),
				sonarrApi.listRootFolders(),
				api.listQualityProfiles(),
				sonarrApi.listQualityProfiles()
			]);

			if (mRootsRes.status === 'fulfilled') {
				movieRootFolders = mRootsRes.value;
				if (movieRootFolders.length > 0) rootFolderPath = movieRootFolders[0].path;
			}
			if (tvRootsRes.status === 'fulfilled') {
				tvRootFolders = tvRootsRes.value;
				if (tvRootFolders.length > 0) tvRootFolderPath = tvRootFolders[0].path;
			}
			if (mProfsRes.status === 'fulfilled') {
				movieProfiles = mProfsRes.value;
				if (movieProfiles.length > 0) qualityProfileId = movieProfiles[0].id;
			}
			if (tvProfsRes.status === 'fulfilled' && tvProfsRes.value.length > 0) {
				tvProfiles = tvProfsRes.value;
			} else {
				tvProfiles = movieProfiles;
			}
			if (tvProfiles.length > 0) {
				tvQualityProfileId = tvProfiles[0].id;
			}
		})();

		return () => {
			if (debounceTimer) {
				clearTimeout(debounceTimer);
				debounceTimer = null;
			}
			debouncePending = false;
			lookupSeq += 1;
		};
	});

	function switchMode(next: MediaMode) {
		if (mediaMode === next) return;
		mediaMode = next;
		if (debounceTimer) {
			clearTimeout(debounceTimer);
			debounceTimer = null;
		}
		debouncePending = false;
		lookupSeq += 1;
		searchError = '';
		if (query.trim()) {
			void runLookup(query);
		} else {
			searching = false;
			movieResults = [];
			seriesResults = [];
			searchedOnce = false;
		}
	}

	async function runLookup(term: string) {
		const seq = ++lookupSeq;
		const trimmed = term.trim();
		if (!trimmed) {
			searching = false;
			searchError = '';
			movieResults = [];
			seriesResults = [];
			searchedOnce = false;
			return;
		}
		const mode = mediaMode;
		searching = true;
		searchError = '';
		searchedOnce = true;
		try {
			if (mode === 'movies') {
				const res = await api.lookupMovies(trimmed);
				if (seq !== lookupSeq) return;
				movieResults = res;
			} else {
				const res = await sonarrApi.lookupSeries(trimmed);
				if (seq !== lookupSeq) return;
				seriesResults = res;
			}
		} catch (err) {
			if (seq !== lookupSeq) return;
			searchError = err instanceof ApiError ? err.message : 'Lookup failed';
			movieResults = [];
			seriesResults = [];
		} finally {
			if (seq === lookupSeq) {
				searching = false;
			}
		}
	}

	function handleInput(e: Event & { currentTarget: HTMLInputElement }) {
		if (debounceTimer) {
			clearTimeout(debounceTimer);
			debounceTimer = null;
		}
		lookupSeq += 1;
		searching = false;
		const nextQuery = e.currentTarget.value;
		if (!nextQuery.trim()) {
			debouncePending = false;
			searchError = '';
			movieResults = [];
			seriesResults = [];
			searchedOnce = false;
			return;
		}
		searchError = '';
		debouncePending = true;
		debounceTimer = setTimeout(() => {
			debounceTimer = null;
			debouncePending = false;
			void runLookup(nextQuery);
		}, 350);
	}

	function handleSearchSubmit(e: SubmitEvent) {
		e.preventDefault();
		if (debounceTimer) {
			clearTimeout(debounceTimer);
			debounceTimer = null;
		}
		debouncePending = false;
		void runLookup(query);
	}

	function openAddMovieModal(movie: MovieResource) {
		selectedMovie = movie;
		addError = '';
		if (!rootFolderPath && movieRootFolders.length > 0) rootFolderPath = movieRootFolders[0].path;
		if (movieProfiles.length > 0 && !movieProfiles.some((p) => p.id === qualityProfileId)) {
			qualityProfileId = movieProfiles[0].id;
		}
	}

	function openAddSeriesModal(series: SeriesResource) {
		selectedSeries = series;
		addError = '';
		seriesType = (series.seriesType as SeriesType) || 'standard';
		if (!tvRootFolderPath && tvRootFolders.length > 0) tvRootFolderPath = tvRootFolders[0].path;
		if (tvProfiles.length > 0 && !tvProfiles.some((p) => p.id === tvQualityProfileId)) {
			tvQualityProfileId = tvProfiles[0].id;
		}
	}

	async function handleAddMovieSubmit(e: SubmitEvent) {
		e.preventDefault();
		if (!selectedMovie) return;
		adding = true;
		addError = '';
		try {
			const created = await api.addMovie({
				...selectedMovie,
				rootFolderPath,
				qualityProfileId,
				minimumAvailability,
				monitored,
				addOptions: {
					searchForMovie
				}
			});
			toastStore.success('Added movie', created.title);
			selectedMovie = null;
			await goto(resolve('/movies/[id]', { id: String(created.id) }));
		} catch (err) {
			addError = err instanceof ApiError ? err.message : 'Failed to add movie';
		} finally {
			adding = false;
		}
	}

	async function handleAddSeriesSubmit(e: SubmitEvent) {
		e.preventDefault();
		if (!selectedSeries) return;
		adding = true;
		addError = '';
		try {
			const created = await sonarrApi.addSeries({
				tvdbId: selectedSeries.tvdbId,
				title: selectedSeries.title,
				qualityProfileId: tvQualityProfileId,
				rootFolderPath: tvRootFolderPath,
				monitored: monitorMode !== 'none',
				seasonFolder,
				seriesType,
				tags: selectedSeries.tags ?? [],
				seasons: selectedSeries.seasons ?? [],
				addOptions: {
					monitor: monitorMode,
					searchForMissingEpisodes,
					searchForCutoffUnmetEpisodes: false
				}
			});
			toastStore.success('Added series', created.title);
			selectedSeries = null;
			await goto(resolve('/series/[id]', { id: String(created.id) }));
		} catch (err) {
			addError = err instanceof ApiError ? err.message : 'Failed to add series';
		} finally {
			adding = false;
		}
	}

	const activeResultsCount = $derived(
		mediaMode === 'movies' ? movieResults.length : seriesResults.length
	);
</script>

<div class="space-y-6">
	<div class="flex flex-wrap items-center justify-between gap-4">
		<div>
			<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Add media</h1>
			<p class="mt-1 text-sm text-[#8e96a6]">
				{#if mediaMode === 'movies'}
					Search by title, <code class="font-mono text-[13px] text-[#f5b82e]">tmdb:12345</code>, or <code class="font-mono text-[13px] text-[#f5b82e]">imdb:tt1234567</code>.
				{:else}
					Search by title, <code class="font-mono text-[13px] text-[#f5b82e]">tvdb:81189</code>, or <code class="font-mono text-[13px] text-[#f5b82e]">imdb:tt0903747</code>.
				{/if}
			</p>
		</div>

		<div class="inline-flex rounded-xl border border-[#252936] bg-[#13151b] p-1" role="tablist" aria-label="Media type">
			<button
				type="button"
				role="tab"
				aria-selected={mediaMode === 'movies'}
				onclick={() => switchMode('movies')}
				class={`inline-flex items-center gap-2 rounded-lg px-4 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					mediaMode === 'movies' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
				}`}
			>
				<Film size={14} />
				<span>Movies</span>
			</button>
			<button
				type="button"
				role="tab"
				aria-selected={mediaMode === 'series'}
				onclick={() => switchMode('series')}
				class={`inline-flex items-center gap-2 rounded-lg px-4 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					mediaMode === 'series' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
				}`}
			>
				<Tv size={14} />
				<span>TV series</span>
			</button>
		</div>
	</div>

	<form onsubmit={handleSearchSubmit} class="flex gap-2.5">
		<div class="relative flex-1">
			<Search
				size={16}
				class="pointer-events-none absolute top-1/2 left-3.5 -translate-y-1/2 text-[#61697a]"
			/>
			<input
				type="search"
				data-global-search="true"
				bind:value={query}
				oninput={handleInput}
				placeholder={mediaMode === 'movies' ? 'Search for a film...' : 'Search for a TV series...'}
				class="w-full rounded-xl border border-[#252936] bg-[#13151b] py-3 pr-4 pl-10 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
			/>
		</div>
		<button
			type="submit"
			disabled={searching || !query.trim()}
			class="inline-flex items-center gap-2 rounded-xl bg-[#e5a00d] px-5 py-3 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			{#if searching}
				<Loader2 size={16} class="animate-spin" />
			{:else}
				<Search size={16} />
			{/if}
			<span>Search</span>
		</button>
	</form>

	{#if searchError}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{searchError}
		</div>
	{:else if searching || debouncePending}
		<div class="grid gap-4 md:grid-cols-2">
			{#each Array(4) as _, i (i)}
				<div class="flex animate-pulse gap-4 rounded-xl border border-[#252936] bg-[#13151b] p-4">
					<div class="h-36 w-24 shrink-0 rounded-lg bg-[#1a1d26]"></div>
					<div class="flex-1 space-y-2.5 py-1">
						<div class="h-4 w-2/3 rounded bg-[#1a1d26]"></div>
						<div class="h-3 w-1/3 rounded bg-[#1a1d26]"></div>
						<div class="h-12 w-full rounded bg-[#1a1d26]"></div>
					</div>
				</div>
			{/each}
		</div>
	{:else if !searchedOnce}
		<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/50 py-16 text-center">
			{#if mediaMode === 'movies'}
				<Film size={28} class="text-[#61697a]" />
			{:else}
				<Tv size={28} class="text-[#61697a]" />
			{/if}
			<p class="mt-3 text-sm font-medium text-[#eef0f4]">Start typing to query metadata</p>
			<p class="mt-1 text-[13px] text-[#8e96a6]">Results include release year, synopsis, and library match status.</p>
		</div>
	{:else if activeResultsCount === 0}
		<div class="rounded-xl border border-[#252936] bg-[#13151b] py-12 text-center text-sm text-[#8e96a6]">
			No {mediaMode === 'movies' ? 'films' : 'series'} found for "{query}".
		</div>
	{:else if mediaMode === 'movies'}
		<div class="grid gap-4 lg:grid-cols-2">
			{#each movieResults as item (item.tmdbId || item.title)}
				{@const inLibrary = item.id > 0}
				<div class="flex gap-4 rounded-xl border border-[#252936] bg-[#13151b] p-4 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]">
					<div class="h-40 w-28 shrink-0 overflow-hidden rounded-lg border border-[#252936]">
						<FilmPoster
							src={moviePosterUrl(item)}
							title={item.title}
							year={item.year}
							studio={item.studio}
							tmdbId={item.tmdbId}
							class="h-full w-full"
						/>
					</div>

					<div class="flex min-w-0 flex-1 flex-col justify-between gap-3">
						<div>
							<div class="flex flex-wrap items-start justify-between gap-2">
								<h2 class="text-lg font-semibold text-[#eef0f4]">
									{item.title}
									{#if item.year}
										<span class="ml-1.5 text-sm font-normal text-[#8e96a6] tabular-nums">{item.year}</span>
									{/if}
								</h2>
								{#if inLibrary}
									<span class="inline-flex items-center gap-1 text-[13px] font-medium text-emerald-400">
										<CheckCircle2 size={13} />
										In library
									</span>
								{/if}
							</div>

							<div class="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[13px] text-[#8e96a6] tabular-nums">
								{#if item.runtime > 0}
									<span>{formatRuntime(item.runtime)}</span>
									<span aria-hidden="true">·</span>
								{/if}
								{#if item.studio}
									<span>{item.studio}</span>
									<span aria-hidden="true">·</span>
								{/if}
								<span>TMDB #{item.tmdbId}</span>
							</div>

							<p class="mt-2 line-clamp-3 text-[13px] leading-relaxed text-[#8e96a6]">
								{item.overview || 'No synopsis available.'}
							</p>
						</div>

						<div class="flex items-center justify-end">
							{#if inLibrary}
								<a
									href={resolve('/movies/[id]', { id: String(item.id) })}
									class="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/35 bg-emerald-500/12 px-3 py-1.5 text-[13px] font-medium text-emerald-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-emerald-500/20"
								>
									Open in library
								</a>
							{:else}
								<button
									type="button"
									onclick={() => openAddMovieModal(item)}
									class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-3.5 py-1.5 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
								>
									<Plus size={14} />
									<span>Add to library</span>
								</button>
							{/if}
						</div>
					</div>
				</div>
			{/each}
		</div>
	{:else}
		<div class="grid gap-4 lg:grid-cols-2">
			{#each seriesResults as item (item.tvdbId || item.title)}
				{@const inLibrary = item.id > 0}
				<div class="flex gap-4 rounded-xl border border-[#252936] bg-[#13151b] p-4 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]">
					<div class="h-40 w-28 shrink-0 overflow-hidden rounded-lg border border-[#252936]">
						<FilmPoster
							src={seriesPosterUrl(item)}
							title={item.title}
							year={item.year}
							studio={item.network}
							tmdbId={item.tvdbId}
							class="h-full w-full"
						/>
					</div>

					<div class="flex min-w-0 flex-1 flex-col justify-between gap-3">
						<div>
							<div class="flex flex-wrap items-start justify-between gap-2">
								<h2 class="text-lg font-semibold text-[#eef0f4]">
									{item.title}
									{#if item.year}
										<span class="ml-1.5 text-sm font-normal text-[#8e96a6] tabular-nums">{item.year}</span>
									{/if}
								</h2>
								{#if inLibrary}
									<span class="inline-flex items-center gap-1 text-[13px] font-medium text-emerald-400">
										<CheckCircle2 size={13} />
										In library
									</span>
								{/if}
							</div>

							<div class="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[13px] text-[#8e96a6] tabular-nums">
								{#if item.network}
									<span>{item.network}</span>
									<span aria-hidden="true">·</span>
								{/if}
								{#if item.runtime > 0}
									<span>{formatRuntime(item.runtime)}</span>
									<span aria-hidden="true">·</span>
								{/if}
								<span>TVDB #{item.tvdbId}</span>
							</div>

							<p class="mt-2 line-clamp-3 text-[13px] leading-relaxed text-[#8e96a6]">
								{item.overview || 'No synopsis available.'}
							</p>
						</div>

						<div class="flex items-center justify-end">
							{#if inLibrary}
								<a
									href={resolve('/series/[id]', { id: String(item.id) })}
									class="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/35 bg-emerald-500/12 px-3 py-1.5 text-[13px] font-medium text-emerald-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-emerald-500/20"
								>
									Open in library
								</a>
							{:else}
								<button
									type="button"
									onclick={() => openAddSeriesModal(item)}
									class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-3.5 py-1.5 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
								>
									<Plus size={14} />
									<span>Add to library</span>
								</button>
							{/if}
						</div>
					</div>
				</div>
			{/each}
		</div>
	{/if}
</div>

<!-- Add Movie Modal -->
<ModalDialog
	open={Boolean(selectedMovie)}
	size="md"
	title={selectedMovie ? `Add ${selectedMovie.title} (${selectedMovie.year || 'TBA'})` : 'Add movie'}
	subtitle="Choose root folder, quality profile, and monitoring options."
	onclose={() => (selectedMovie = null)}
>
	<form id="add-movie-form" onsubmit={handleAddMovieSubmit} class="space-y-4">
		<div>
			<label for="add-root-folder" class="block text-[13px] font-medium text-[#eef0f4]">Root folder</label>
			{#if movieRootFolders.length === 0}
				<p class="mt-1.5 rounded-lg border border-amber-500/35 bg-[#e5a00d]/10 px-3 py-2 text-[13px] text-[#f5b82e]">
					No root folders configured. Add one in <a href={resolve('/settings')} class="underline">Settings</a> first, or type a valid path below.
				</p>
				<input
					id="add-root-folder"
					type="text"
					bind:value={rootFolderPath}
					required
					placeholder="/movies"
					class="mt-2 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
				/>
			{:else}
				<select
					id="add-root-folder"
					bind:value={rootFolderPath}
					required
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
				>
					{#each movieRootFolders as rf (rf.id)}
						<option value={rf.path}>
							{rf.path} {rf.freeSpace !== null ? `(${formatBytes(rf.freeSpace)} free)` : ''}
						</option>
					{/each}
				</select>
			{/if}
		</div>

		<div>
			<label for="add-profile" class="block text-[13px] font-medium text-[#eef0f4]">Quality profile</label>
			<select
				id="add-profile"
				bind:value={qualityProfileId}
				required
				class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
			>
				{#each movieProfiles as prof (prof.id)}
					<option value={prof.id}>{prof.name}</option>
				{/each}
			</select>
		</div>

		<div>
			<label for="add-avail" class="block text-[13px] font-medium text-[#eef0f4]">Minimum availability</label>
			<select
				id="add-avail"
				bind:value={minimumAvailability}
				class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
			>
				<option value="announced">Announced</option>
				<option value="inCinemas">In Cinemas</option>
				<option value="released">Released</option>
			</select>
		</div>

		<div class="space-y-2 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-3.5">
			<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
				<input type="checkbox" bind:checked={monitored} class="accent-[#e5a00d]" />
				<span>Monitor movie for releases</span>
			</label>
			<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
				<input type="checkbox" bind:checked={searchForMovie} class="accent-[#e5a00d]" />
				<span>Start search for movie immediately on add</span>
			</label>
		</div>

		{#if addError}
			<div class="rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[13px] text-rose-300">
				{addError}
			</div>
		{/if}
	</form>

	{#snippet footer()}
		<button
			type="button"
			onclick={() => (selectedMovie = null)}
			class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
		>
			Cancel
		</button>
		<button
			type="submit"
			form="add-movie-form"
			disabled={adding || !rootFolderPath}
			class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			<Plus size={14} />
			<span>{adding ? 'Adding...' : 'Add movie'}</span>
		</button>
	{/snippet}
</ModalDialog>

<!-- Add Series Modal -->
<ModalDialog
	open={Boolean(selectedSeries)}
	size="md"
	title={selectedSeries ? `Add ${selectedSeries.title} (${selectedSeries.year || 'TBA'})` : 'Add TV series'}
	subtitle="Choose TV root folder, quality profile, series type, and monitoring rules."
	onclose={() => (selectedSeries = null)}
>
	<form id="add-series-form" onsubmit={handleAddSeriesSubmit} class="space-y-4">
		<div>
			<label for="add-tv-root" class="block text-[13px] font-medium text-[#eef0f4]">TV root folder</label>
			{#if tvRootFolders.length === 0}
				<p class="mt-1.5 rounded-lg border border-amber-500/35 bg-[#e5a00d]/10 px-3 py-2 text-[13px] text-[#f5b82e]">
					No TV root folders configured. Add one in <a href={resolve('/settings')} class="underline">Settings</a> first, or type a valid path below.
				</p>
				<input
					id="add-tv-root"
					type="text"
					bind:value={tvRootFolderPath}
					required
					placeholder="/tv"
					class="mt-2 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
				/>
			{:else}
				<select
					id="add-tv-root"
					bind:value={tvRootFolderPath}
					required
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
				>
					{#each tvRootFolders as rf (rf.id)}
						<option value={rf.path}>
							{rf.path} {rf.freeSpace !== null ? `(${formatBytes(rf.freeSpace)} free)` : ''}
						</option>
					{/each}
				</select>
			{/if}
		</div>

		<div class="grid gap-4 sm:grid-cols-2">
			<div>
				<label for="add-tv-profile" class="block text-[13px] font-medium text-[#eef0f4]">Quality profile</label>
				<select
					id="add-tv-profile"
					bind:value={tvQualityProfileId}
					required
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
				>
					{#each tvProfiles as prof (prof.id)}
						<option value={prof.id}>{prof.name}</option>
					{/each}
				</select>
			</div>

			<div>
				<label for="add-tv-type" class="block text-[13px] font-medium text-[#eef0f4]">Series type</label>
				<select
					id="add-tv-type"
					bind:value={seriesType}
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
				>
					<option value="standard">Standard</option>
					<option value="daily">Daily</option>
					<option value="anime">Anime</option>
				</select>
			</div>
		</div>

		<div>
			<label for="add-tv-monitor" class="block text-[13px] font-medium text-[#eef0f4]">Monitor</label>
			<select
				id="add-tv-monitor"
				bind:value={monitorMode}
				class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
			>
				<option value="all">All episodes</option>
				<option value="future">Future episodes</option>
				<option value="missing">Missing episodes</option>
				<option value="firstSeason">First season</option>
				<option value="latestSeason">Latest season</option>
				<option value="pilot">Pilot episode</option>
				<option value="none">None</option>
			</select>
		</div>

		<div class="space-y-2 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-3.5">
			<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
				<input type="checkbox" bind:checked={seasonFolder} class="accent-[#e5a00d]" />
				<span>Use season folders</span>
			</label>
			<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
				<input type="checkbox" bind:checked={searchForMissingEpisodes} class="accent-[#e5a00d]" />
				<span>Search for missing episodes on add</span>
			</label>
		</div>

		{#if addError}
			<div class="rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[13px] text-rose-300">
				{addError}
			</div>
		{/if}
	</form>

	{#snippet footer()}
		<button
			type="button"
			onclick={() => (selectedSeries = null)}
			class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
		>
			Cancel
		</button>
		<button
			type="submit"
			form="add-series-form"
			disabled={adding || !tvRootFolderPath}
			class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			<Plus size={14} />
			<span>{adding ? 'Adding...' : 'Add series'}</span>
		</button>
	{/snippet}
</ModalDialog>
