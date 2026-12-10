<script lang="ts">
	import { goto } from '$app/navigation';
	import { resolve } from '$app/paths';
	import { page } from '$app/state';
	import {
		ArrowLeft,
		RefreshCw,
		FolderSearch,
		Search,
		SlidersHorizontal,
		Pencil,
		Trash2,
		Star,
		BookmarkCheck,
		Bookmark,
		HardDrive,
		Captions
	} from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { eventStore } from '$lib/events.svelte';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		HistoryResource,
		MovieResource,
		QualityProfileResource,
		RootFolderResource
	} from '$lib/types';
	import {
		formatBytes,
		formatChannels,
		formatDateTime,
		formatRuntime,
		getMovieStatusBadge,
		movieFanartUrl,
		moviePosterUrl,
		parsePositiveSafeIntegerId
	} from '$lib/utils';
	import FilmPoster from '$lib/components/FilmPoster.svelte';
	import StatusPill from '$lib/components/StatusPill.svelte';
	import ModalDialog from '$lib/components/ModalDialog.svelte';
	import InteractiveSearchModal from '$lib/components/InteractiveSearchModal.svelte';
	import SubtitleModal from '$lib/components/SubtitleModal.svelte';

	let subtitlesOpen = $state(false);

	let movie = $state<MovieResource | null>(null);
	let history = $state<HistoryResource[]>([]);
	let profiles = $state<QualityProfileResource[]>([]);
	let rootFolders = $state<RootFolderResource[]>([]);
	let loading = $state(true);
	let error = $state('');

	let interactiveOpen = $state(false);
	let editOpen = $state(false);
	let deleteOpen = $state(false);

	// Edit state
	let editMonitored = $state(true);
	let editProfileId = $state(1);
	let editMinAvailability = $state('announced');
	let editRootFolder = $state('');
	let editMoveFiles = $state(false);
	let savingEdit = $state(false);

	// Delete state
	let deleteFiles = $state(false);
	let addImportExclusion = $state(false);
	let deleting = $state(false);

	let visitToken = 0;
	let activeMovieId: number | null = null;
	let detailInFlight = false;
	let activeLoadVisit = 0;
	let queuedRefreshVisit = 0;

	async function loadDetail(silent: boolean, visit: number, targetId: number | null) {
		if (targetId === null) {
			if (visit === visitToken) {
				movie = null;
				history = [];
				error = 'Invalid movie ID';
				loading = false;
			}
			return;
		}
		detailInFlight = true;
		activeLoadVisit = visit;
		if (!silent) {
			loading = true;
			error = '';
		}
		const movieRequest = api.getMovie(targetId);
		try {
			const [m, hist, profs, roots] = await Promise.all([
				movieRequest,
				api.getMovieHistory(targetId),
				api.listQualityProfiles(),
				api.listRootFolders()
			]);
			if (visit !== visitToken) return;
			movie = m;
			history = hist;
			profiles = profs;
			rootFolders = roots;
			error = '';
		} catch (err) {
			const movieError = await movieRequest.then(() => null, (reason: unknown) => reason);
			if (visit !== visitToken) return;
			if (movieError instanceof ApiError && movieError.status === 404) {
				movie = null;
				history = [];
				error = 'Movie not found';
			} else if (!silent || !movie) {
				error = err instanceof ApiError ? err.message : 'Failed to load movie';
			}
		} finally {
			if (visit === visitToken) {
				if (activeLoadVisit === visit) {
					detailInFlight = false;
				}
				loading = false;
				if (queuedRefreshVisit === visit) {
					queuedRefreshVisit = 0;
					void loadDetail(true, visit, targetId);
				}
			}
		}
	}

	function scheduleSilentRefresh() {
		const visit = visitToken;
		const targetId = activeMovieId;
		if (targetId === null) return;
		if (detailInFlight && activeLoadVisit === visit) {
			queuedRefreshVisit = visit;
			return;
		}
		void loadDetail(true, visit, targetId);
	}

	$effect(() => {
		const rawId = page.params.id;
		const visit = ++visitToken;
		const targetId = parsePositiveSafeIntegerId(rawId);
		activeMovieId = targetId;
		interactiveOpen = false;
		subtitlesOpen = false;
		editOpen = false;
		deleteOpen = false;
		deleteFiles = false;
		addImportExclusion = false;
		editMoveFiles = false;
		savingEdit = false;
		deleting = false;
		movie = null;
		history = [];
		detailInFlight = false;
		activeLoadVisit = 0;
		queuedRefreshVisit = 0;
		void loadDetail(false, visit, targetId);

		return () => {
			if (visitToken === visit) {
				visitToken += 1;
			}
			activeMovieId = null;
			detailInFlight = false;
			activeLoadVisit = 0;
			queuedRefreshVisit = 0;
		};
	});

	let lastSeenRevision = $state.snapshot(eventStore.moviesRevision);
	$effect(() => {
		const rev = eventStore.moviesRevision;
		if (rev > lastSeenRevision) {
			lastSeenRevision = rev;
			scheduleSilentRefresh();
		}
	});

	function openEditModal() {
		if (!movie) return;
		editMonitored = movie.monitored;
		editProfileId = movie.qualityProfileId;
		editMinAvailability = movie.minimumAvailability || 'announced';
		editRootFolder = movie.rootFolderPath || rootFolders[0]?.path || '';
		editMoveFiles = false;
		editOpen = true;
	}

	function openDeleteModal() {
		deleteFiles = false;
		addImportExclusion = false;
		deleteOpen = true;
	}

	async function triggerCommand(name: string, label: string) {
		const target = movie;
		if (!target) return;
		try {
			await api.postCommand({
				name,
				movieId: target.id,
				movieIds: [target.id]
			});
			toastStore.info(`${label} queued`, target.title);
		} catch (err) {
			toastStore.error(`${label} failed`, err instanceof ApiError ? err.message : 'Command error');
		}
	}

	async function toggleMonitored() {
		const target = movie;
		if (!target) return;
		const visit = visitToken;
		try {
			const updated = await api.updateMovie({ ...target, monitored: !target.monitored });
			if (visit === visitToken) {
				movie = updated;
			}
			toastStore.success(updated.monitored ? 'Movie monitored' : 'Movie unmonitored', updated.title);
		} catch (err) {
			toastStore.error('Update failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function saveEdit(e: SubmitEvent) {
		e.preventDefault();
		const target = movie;
		if (!target) return;
		const visit = visitToken;
		savingEdit = true;
		try {
			const nextPath =
				editRootFolder && target.folderName
					? `${editRootFolder.replace(/\/+$/, '')}/${target.folderName}`
					: target.path;
			const updated = await api.updateMovie(
				{
					...target,
					monitored: editMonitored,
					qualityProfileId: editProfileId,
					minimumAvailability: editMinAvailability,
					rootFolderPath: editRootFolder,
					path: nextPath
				},
				editMoveFiles
			);
			if (visit === visitToken) {
				movie = updated;
				editOpen = false;
			}
			toastStore.success('Saved movie settings', updated.title);
		} catch (err) {
			toastStore.error('Failed to update movie', err instanceof ApiError ? err.message : 'Error');
		} finally {
			if (visit === visitToken) {
				savingEdit = false;
			}
		}
	}

	async function confirmDelete() {
		const target = movie;
		if (!target) return;
		const visit = visitToken;
		deleting = true;
		try {
			await api.deleteMovie(target.id, deleteFiles, addImportExclusion);
			toastStore.success('Deleted movie', target.title);
			if (visit === visitToken) {
				deleteOpen = false;
				await goto(resolve('/'));
			}
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			if (visit === visitToken) {
				deleting = false;
			}
		}
	}

	const backdropUrl = $derived(movie ? movieFanartUrl(movie) || moviePosterUrl(movie) : '');
	const statusBadge = $derived(movie ? getMovieStatusBadge(movie) : null);
	const videoSummary = $derived.by(() => {
		const mi = movie?.movieFile?.mediaInfo;
		if (!mi) return '-';
		const codec = mi.videoCodec
			? `${mi.videoCodec}${mi.videoBitDepth >= 10 ? ` ${mi.videoBitDepth}-bit` : ''}`
			: '';
		const hdr = mi.videoDynamicRangeType || mi.videoDynamicRange || '';
		return [codec, hdr].filter(Boolean).join(' · ') || '-';
	});
	const audioSummary = $derived.by(() => {
		const mi = movie?.movieFile?.mediaInfo;
		if (!mi?.audioCodec) return '-';
		const ch = formatChannels(mi.audioChannels);
		return ch ? `${mi.audioCodec} ${ch}` : mi.audioCodec;
	});
	const profileName = $derived.by(() => {
		const m = movie;
		if (!m) return '';
		return profiles.find((p) => p.id === m.qualityProfileId)?.name ?? `#${m.qualityProfileId}`;
	});

	function statusColorClass(tone: 'emerald' | 'amber' | 'sky' | 'rose' | 'zinc'): string {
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
	<div>
		<a
			href={resolve('/')}
			class="inline-flex items-center gap-1.5 text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
		>
			<ArrowLeft size={14} />
			<span>Back to library</span>
		</a>
	</div>

	{#if loading}
		<div class="animate-pulse space-y-6">
			<div class="h-64 rounded-2xl border border-[#252936] bg-[#13151b]"></div>
			<div class="h-40 rounded-2xl border border-[#252936] bg-[#13151b]"></div>
		</div>
	{:else if error || !movie}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-6 text-sm text-rose-300">
			{error || 'Movie not found'}
		</div>
	{:else}
		<!-- Overview Header -->
		<section class="relative overflow-hidden rounded-2xl border border-[#252936] bg-[#13151b]">
			{#if backdropUrl}
				<img
					src={backdropUrl}
					alt=""
					aria-hidden="true"
					class="pointer-events-none absolute inset-0 h-full w-full scale-105 object-cover opacity-20 blur-xl"
				/>
			{/if}
			<div class="pointer-events-none absolute inset-0 bg-gradient-to-r from-[#0b0c0f]/95 via-[#0b0c0f]/82 to-[#0b0c0f]/70"></div>

			<div class="relative z-10 flex flex-col gap-6 p-6 sm:p-8 lg:flex-row">
				<div class="w-40 shrink-0 sm:w-48">
					<div class="aspect-[2/3] overflow-hidden rounded-xl border border-[#32384a] shadow-2xl shadow-black/70">
						<FilmPoster
							src={moviePosterUrl(movie)}
							title={movie.title}
							year={movie.year}
							studio={movie.studio}
							tmdbId={movie.tmdbId}
							class="h-full w-full"
						/>
					</div>
				</div>

				<div class="flex min-w-0 flex-1 flex-col justify-between gap-5">
					<div class="space-y-3">
						<div>
							<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">
								{movie.title}
								{#if movie.year}
									<span class="ml-2 font-normal text-[#8e96a6] tabular-nums">
										{movie.year}
									</span>
								{/if}
							</h1>
							{#if movie.originalTitle && movie.originalTitle !== movie.title}
								<p class="mt-0.5 text-[13px] text-[#8e96a6]">{movie.originalTitle}</p>
							{/if}
						</div>

						<div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-[13px] text-[#8e96a6] tabular-nums">
							{#if statusBadge}
								<span class={`font-medium ${statusColorClass(statusBadge.tone)}`}>
									{statusBadge.label}
								</span>
								<span aria-hidden="true">·</span>
							{/if}
							<button
								type="button"
								onclick={() => void toggleMonitored()}
								class="inline-flex items-center gap-1 text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
							>
								{#if movie.monitored}
									<BookmarkCheck size={13} class="text-[#e5a00d]" />
									<span>Monitored</span>
								{:else}
									<Bookmark size={13} class="text-[#8e96a6]" />
									<span>Unmonitored</span>
								{/if}
							</button>
							{#if movie.certification}
								<span aria-hidden="true">·</span>
								<span>{movie.certification}</span>
							{/if}
							<span aria-hidden="true">·</span>
							<span>{formatRuntime(movie.runtime)}</span>
							<span aria-hidden="true">·</span>
							<span>{profileName}</span>
							{#if movie.genres.length > 0}
								<span aria-hidden="true">·</span>
								<span>{movie.genres.join(', ')}</span>
							{/if}
						</div>

						<div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-[13px] text-[#8e96a6] tabular-nums">
							{#if movie.ratings?.imdb?.value}
								<span class="inline-flex items-center gap-1 text-[#f5b82e]">
									<Star size={13} class="fill-[#e5a00d] text-[#e5a00d]" />
									IMDb {movie.ratings.imdb.value.toFixed(1)}
								</span>
								<span aria-hidden="true">·</span>
							{/if}
							{#if movie.ratings?.tmdb?.value}
								<span class="text-sky-300">
									TMDB {movie.ratings.tmdb.value.toFixed(1)}
								</span>
								<span aria-hidden="true">·</span>
							{/if}
							{#if movie.studio}
								<span>{movie.studio}</span>
								<span aria-hidden="true">·</span>
							{/if}
							<span>TMDB #{movie.tmdbId}</span>
						</div>

						{#if movie.overview}
							<p class="max-w-[65ch] text-sm leading-relaxed text-[#c6ccd7]">
								{movie.overview}
							</p>
						{/if}
					</div>

					<!-- Action Bar -->
					<div class="flex flex-wrap items-center gap-3 pt-2">
						<button
							type="button"
							onclick={() => (interactiveOpen = true)}
							class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
						>
							<SlidersHorizontal size={14} />
							<span>Interactive search</span>
						</button>

						<button
							type="button"
							onclick={() => (subtitlesOpen = true)}
							class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3.5 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#e5a00d]/50 hover:text-[#f5b82e]"
						>
							<Captions size={14} />
							<span>Subtitles</span>
						</button>

						<div class="grid w-full grid-cols-2 gap-px overflow-hidden rounded-lg border border-[#252936] bg-[#252936] sm:inline-flex sm:w-auto sm:flex-nowrap">
							<button
								type="button"
								onclick={() => void triggerCommand('RefreshMovie', 'Refresh metadata')}
								class="inline-flex items-center justify-center gap-1.5 bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#212531]"
							>
								<RefreshCw size={14} />
								<span>Refresh</span>
							</button>
							<button
								type="button"
								onclick={() => void triggerCommand('RescanMovie', 'Rescan disk')}
								class="inline-flex items-center justify-center gap-1.5 bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#212531]"
							>
								<FolderSearch size={14} />
								<span>Rescan</span>
							</button>
							<button
								type="button"
								onclick={() => void triggerCommand('MoviesSearch', 'Automatic search')}
								class="inline-flex items-center justify-center gap-1.5 bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#212531]"
							>
								<Search size={14} />
								<span>Auto search</span>
							</button>
							<button
								type="button"
								onclick={openEditModal}
								class="inline-flex items-center justify-center gap-1.5 bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#212531]"
							>
								<Pencil size={14} />
								<span>Edit</span>
							</button>
						</div>

						<button
							type="button"
							onclick={openDeleteModal}
							class="inline-flex items-center gap-1.5 px-2 py-2 text-[13px] font-medium text-rose-400 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-rose-300 sm:ml-auto"
						>
							<Trash2 size={14} />
							<span>Delete</span>
						</button>
					</div>
				</div>
			</div>
		</section>

		<!-- MediaInfo & MovieFile Section -->
		<section class="rounded-2xl border border-[#252936] bg-[#13151b] p-6">
			<div class="flex flex-wrap items-center justify-between gap-3 border-b border-[#252936] pb-4">
				<div class="flex items-center gap-2.5">
					<HardDrive size={17} class="text-[#e5a00d]" />
					<h2 class="text-lg font-semibold text-[#eef0f4]">File &amp; technical MediaInfo</h2>
				</div>
				{#if movie.movieFile}
					<p class="text-[13px] text-[#8e96a6] tabular-nums">
						{#if movie.movieFile.quality?.quality.name}
							<span class="font-medium text-emerald-400">{movie.movieFile.quality.quality.name}</span>
							<span class="mx-1.5" aria-hidden="true">·</span>
						{/if}
						<span>CF score {movie.movieFile.customFormatScore}</span>
					</p>
				{/if}
			</div>

			{#if movie.movieFile}
				<div class="divide-y divide-[#252936]">
					<dl class="grid gap-x-6 gap-y-4 py-4 sm:grid-cols-2 lg:grid-cols-3">
						<div>
							<dt class="text-[13px] text-[#8e96a6]">Video</dt>
							<dd class="mt-0.5 text-sm font-medium text-[#eef0f4]">{videoSummary}</dd>
						</div>
						<div>
							<dt class="text-[13px] text-[#8e96a6]">Audio</dt>
							<dd class="mt-0.5 text-sm font-medium text-[#eef0f4]">{audioSummary}</dd>
						</div>
						<div>
							<dt class="text-[13px] text-[#8e96a6]">Size</dt>
							<dd class="mt-0.5 text-sm font-medium text-[#eef0f4] tabular-nums">
								{formatBytes(movie.movieFile.size)}
							</dd>
						</div>
						<div>
							<dt class="text-[13px] text-[#8e96a6]">Release group</dt>
							<dd class="mt-0.5 text-sm font-medium text-[#eef0f4]">
								{movie.movieFile.releaseGroup || '-'}
							</dd>
						</div>
						<div>
							<dt class="text-[13px] text-[#8e96a6]">Edition</dt>
							<dd class="mt-0.5 text-sm font-medium text-[#eef0f4]">
								{movie.movieFile.edition || 'Standard'}
							</dd>
						</div>
						<div>
							<dt class="text-[13px] text-[#8e96a6]">Languages</dt>
							<dd class="mt-0.5 text-sm font-medium text-[#eef0f4]">
								{movie.movieFile.languages.map((l) => l.name).join(', ') || 'Unknown'}
							</dd>
						</div>
					</dl>

					<div class="pt-4">
						<p class="text-[13px] text-[#8e96a6]">File path</p>
						<p class="mt-1 font-mono text-[13px] text-[#eef0f4] break-all">
							{movie.movieFile.path}
						</p>
					</div>

					{#if movie.movieFile.customFormats.length > 0}
						<div class="pt-4 text-[13px] text-[#8e96a6]">
							<span>Matched custom formats: </span>
							<span class="text-[#f5b82e]">
								{movie.movieFile.customFormats.map((cf) => cf.name).join(', ')}
							</span>
						</div>
					{/if}
				</div>
			{:else}
				<div class="mt-4 border-t border-dashed border-[#252936] py-10 text-center">
					<p class="text-sm font-medium text-[#eef0f4]">No movie file on disk</p>
					<p class="mt-1 text-[13px] text-[#8e96a6]">
						Expected path: <code class="font-mono text-[#c6ccd7]">{movie.path || 'Not set'}</code>
					</p>
				</div>
			{/if}
		</section>

		<!-- Movie History Table -->
		<section class="rounded-2xl border border-[#252936] bg-[#13151b] p-6">
			<h2 class="text-lg font-semibold text-[#eef0f4]">Movie history</h2>
			{#if history.length === 0}
				<p class="mt-3 text-sm text-[#8e96a6]">No history events recorded for this title yet.</p>
			{:else}
				<div class="mt-4 overflow-x-auto rounded-xl border border-[#252936]">
					<table class="w-full min-w-[640px] border-collapse text-left text-[13px]">
						<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
							<tr>
								<th scope="col" class="px-3.5 py-2.5 font-semibold">Event</th>
								<th scope="col" class="px-3.5 py-2.5 font-semibold">Source title</th>
								<th scope="col" class="px-3.5 py-2.5 font-semibold">Quality</th>
								<th scope="col" class="px-3.5 py-2.5 font-semibold">Date</th>
							</tr>
						</thead>
						<tbody class="divide-y divide-[#252936]/70">
							{#each history as ev (ev.id)}
								<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/60">
									<td class="px-3.5 py-2.5">
										<StatusPill
											tone={ev.eventType.includes('Failed')
												? 'rose'
												: ev.eventType.includes('Imported')
													? 'emerald'
													: 'sky'}
										>
											{ev.eventType}
										</StatusPill>
									</td>
									<td class="px-3.5 py-2.5 font-mono text-[#eef0f4] break-all">{ev.sourceTitle}</td>
									<td class="px-3.5 py-2.5 text-[#8e96a6]">{ev.quality?.quality.name ?? '-'}</td>
									<td class="px-3.5 py-2.5 text-[#8e96a6] tabular-nums">{formatDateTime(ev.date)}</td>
								</tr>
							{/each}
						</tbody>
					</table>
				</div>
			{/if}
		</section>

		<InteractiveSearchModal
			open={interactiveOpen}
			movieId={movie.id}
			movieTitle={movie.title}
			movieYear={movie.year}
			onclose={() => (interactiveOpen = false)}
			ongrabbed={() => scheduleSilentRefresh()}
		/>

		<!-- Edit Movie Modal -->
		<ModalDialog
			open={editOpen}
			size="md"
			title={`Edit ${movie.title}`}
			subtitle="Update monitoring, quality profile, minimum availability, or root folder."
			onclose={() => (editOpen = false)}
		>
			<form id="edit-movie-form" onsubmit={saveEdit} class="space-y-4">
				<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
					<input type="checkbox" bind:checked={editMonitored} class="accent-[#e5a00d]" />
					<span>Monitored</span>
				</label>

				<div>
					<label for="edit-profile" class="block text-[13px] font-medium text-[#8e96a6]">Quality profile</label>
					<select
						id="edit-profile"
						bind:value={editProfileId}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
					>
						{#each profiles as prof (prof.id)}
							<option value={prof.id}>{prof.name}</option>
						{/each}
					</select>
				</div>

				<div>
					<label for="edit-avail" class="block text-[13px] font-medium text-[#8e96a6]">Minimum availability</label>
					<select
						id="edit-avail"
						bind:value={editMinAvailability}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
					>
						<option value="announced">Announced</option>
						<option value="inCinemas">In Cinemas</option>
						<option value="released">Released</option>
					</select>
				</div>

				<div>
					<label for="edit-root" class="block text-[13px] font-medium text-[#8e96a6]">Root folder</label>
					<select
						id="edit-root"
						bind:value={editRootFolder}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
					>
						{#each rootFolders as rf (rf.id)}
							<option value={rf.path}>{rf.path}</option>
						{/each}
					</select>
				</div>

				<label class="flex items-center gap-2.5 text-[13px] text-[#8e96a6]">
					<input type="checkbox" bind:checked={editMoveFiles} class="accent-[#e5a00d]" />
					<span>Move files on disk if root folder changed</span>
				</label>
			</form>

			{#snippet footer()}
				<button
					type="button"
					onclick={() => (editOpen = false)}
					class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
				>
					Cancel
				</button>
				<button
					type="submit"
					form="edit-movie-form"
					disabled={savingEdit}
					class="rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
				>
					{savingEdit ? 'Saving...' : 'Save changes'}
				</button>
			{/snippet}
		</ModalDialog>

		<!-- Delete Movie Modal -->
		<ModalDialog
			open={deleteOpen}
			size="sm"
			title={`Delete ${movie.title}?`}
			subtitle="Remove this film from your Telecine catalog."
			onclose={() => (deleteOpen = false)}
		>
			<div class="space-y-3">
				<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
					<input type="checkbox" bind:checked={deleteFiles} class="accent-rose-500" />
					<span>Delete movie folder and files from disk</span>
				</label>
				<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
					<input type="checkbox" bind:checked={addImportExclusion} class="accent-[#e5a00d]" />
					<span>Prevent re-adding via import lists (exclusion)</span>
				</label>
			</div>

			{#snippet footer()}
				<button
					type="button"
					onclick={() => (deleteOpen = false)}
					class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
				>
					Cancel
				</button>
				<button
					type="button"
					disabled={deleting}
					onclick={() => void confirmDelete()}
					class="rounded-lg bg-rose-600 px-4 py-2 text-[13px] font-semibold text-white transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500 disabled:opacity-50"
				>
					{deleting ? 'Deleting...' : 'Delete movie'}
				</button>
			{/snippet}
		</ModalDialog>

		<SubtitleModal
			open={subtitlesOpen}
			mediaType="movie"
			movieId={movie.id}
			title={movie.title}
			onclose={() => (subtitlesOpen = false)}
		/>
	{/if}
</div>
