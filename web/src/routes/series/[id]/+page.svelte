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
		ChevronDown,
		ChevronRight,
		Captions
	} from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { eventStore } from '$lib/events.svelte';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		EpisodeResource,
		QualityProfileResource,
		RootFolderResource,
		SeriesResource,
		SeriesType,
		TagResource
	} from '$lib/types';
	import {
		episodeCode,
		episodeHasFile,
		findContainingRootFolder,
		formatBytes,
		formatDate,
		formatRuntime,
		isEpisodeAired,
		parsePositiveSafeIntegerId,
		rebasePathForRoot,
		seriesFanartUrl,
		seriesPosterUrl,
		seriesProgress
	} from '$lib/utils';
	import FilmPoster from '$lib/components/FilmPoster.svelte';
	import StatusPill from '$lib/components/StatusPill.svelte';
	import ModalDialog from '$lib/components/ModalDialog.svelte';
	import SonarrReleaseModal, {
		type SonarrReleaseTarget
	} from '$lib/components/SonarrReleaseModal.svelte';
	import SubtitleModal from '$lib/components/SubtitleModal.svelte';

	let subtitleEpisodeTarget = $state<{ episodeId: number; title: string } | null>(null);

	let series = $state<SeriesResource | null>(null);
	let episodes = $state<EpisodeResource[]>([]);
	let profiles = $state<QualityProfileResource[]>([]);
	let rootFolders = $state<RootFolderResource[]>([]);
	let tags = $state<TagResource[]>([]);
	let loading = $state(true);
	let error = $state('');

	let expandedSeasons = $state<Record<number, boolean>>({});
	let releaseTarget = $state<SonarrReleaseTarget | null>(null);
	let editOpen = $state(false);
	let deleteOpen = $state(false);
	let pendingDeleteFile = $state<{ fileId: number; label: string } | null>(null);

	// Edit state
	let editSeriesId = $state<number | null>(null);
	let editMonitored = $state(true);
	let editProfileId = $state(1);
	let editSeriesType = $state<SeriesType>('standard');
	let editSeasonFolder = $state(true);
	let editRootFolder = $state('');
	let initialEditRootFolder = $state('');
	let editRootUnmatched = $state(false);
	let savingEdit = $state(false);

	// Delete state
	let deleteFiles = $state(false);
	let deleting = $state(false);
	let deletingFile = $state(false);

	let visitToken = 0;
	let activeSeriesId: number | null = null;
	let detailInFlight = false;
	let activeLoadVisit = 0;
	let queuedRefreshVisit = 0;

	async function loadDetail(silent: boolean, visit: number, targetId: number | null) {
		if (targetId === null) {
			if (visit === visitToken) {
				series = null;
				episodes = [];
				error = 'Invalid series ID';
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
		const seriesRequest = sonarrApi.getSeries(targetId);
		try {
			const [s, eps, profs, roots, tagList] = await Promise.all([
				seriesRequest,
				sonarrApi.listEpisodes(targetId, true),
				sonarrApi.listQualityProfiles().catch(() => [] as QualityProfileResource[]),
				sonarrApi.listRootFolders().catch(() => [] as RootFolderResource[]),
				api.listTags().catch(() => [] as TagResource[])
			]);
			if (visit !== visitToken) return;
			series = s;
			episodes = eps;
			profiles = profs;
			rootFolders = roots;
			tags = tagList;
			error = '';

			if (Object.keys(expandedSeasons).length === 0) {
				const seasonNums = Array.from(
					new Set([
						...(s.seasons?.map((sn) => sn.seasonNumber) ?? []),
						...eps.map((ep) => ep.seasonNumber)
					])
				).filter((n) => n > 0);
				if (seasonNums.length > 0) {
					const latest = Math.max(...seasonNums);
					expandedSeasons = { [latest]: true };
				} else if (eps.length > 0) {
					expandedSeasons = { [eps[0].seasonNumber]: true };
				}
			}
		} catch (err) {
			const seriesError = await seriesRequest.then(() => null, (reason: unknown) => reason);
			if (visit !== visitToken) return;
			if (seriesError instanceof ApiError && seriesError.status === 404) {
				series = null;
				episodes = [];
				error = 'Series not found';
			} else if (!silent || !series) {
				error = err instanceof ApiError ? err.message : 'Failed to load series';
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
		const targetId = activeSeriesId;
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
		activeSeriesId = targetId;
		expandedSeasons = {};
		editOpen = false;
		editSeriesId = null;
		editRootFolder = '';
		initialEditRootFolder = '';
		editRootUnmatched = false;
		savingEdit = false;
		deleteOpen = false;
		deleteFiles = false;
		deleting = false;
		pendingDeleteFile = null;
		deletingFile = false;
		releaseTarget = null;
		subtitleEpisodeTarget = null;
		series = null;
		episodes = [];
		detailInFlight = false;
		activeLoadVisit = 0;
		queuedRefreshVisit = 0;
		void loadDetail(false, visit, targetId);

		return () => {
			if (visitToken === visit) {
				visitToken += 1;
			}
			activeSeriesId = null;
			detailInFlight = false;
			activeLoadVisit = 0;
			queuedRefreshVisit = 0;
		};
	});

	let lastSeenRevision = $state.snapshot(eventStore.seriesRevision);
	$effect(() => {
		const rev = eventStore.seriesRevision;
		if (rev > lastSeenRevision) {
			lastSeenRevision = rev;
			scheduleSilentRefresh();
		}
	});

	function toggleSeasonExpanded(seasonNum: number) {
		expandedSeasons = {
			...expandedSeasons,
			[seasonNum]: !expandedSeasons[seasonNum]
		};
	}

	function openEditModal() {
		const target = series;
		if (!target) return;
		const configuredRootPaths = rootFolders.map((rf) => rf.path);
		const matchedRoot =
			(target.rootFolderPath &&
				configuredRootPaths.find((p) => p === target.rootFolderPath)) ||
			findContainingRootFolder(target.path, configuredRootPaths);
		editSeriesId = target.id;
		editMonitored = target.monitored;
		editProfileId = target.qualityProfileId;
		editSeriesType = (target.seriesType as SeriesType) || 'standard';
		editSeasonFolder = target.seasonFolder;
		editRootUnmatched = !matchedRoot;
		editRootFolder = matchedRoot ?? '';
		initialEditRootFolder = editRootFolder;
		editOpen = true;
	}

	function closeEditModal() {
		editOpen = false;
		editSeriesId = null;
	}

	async function triggerCommand(
		body: {
			name: 'SeriesSearch' | 'SeasonSearch' | 'EpisodeSearch' | 'RefreshSeries' | 'RescanSeries';
			seriesId?: number;
			seasonNumber?: number;
			episodeIds?: number[];
		},
		label: string
	) {
		const title = series?.title;
		try {
			await sonarrApi.postCommand(body);
			toastStore.info(`${label} queued`, title);
		} catch (err) {
			toastStore.error(`${label} failed`, err instanceof ApiError ? err.message : 'Command error');
		}
	}

	async function toggleSeriesMonitored() {
		const target = series;
		if (!target) return;
		const visit = visitToken;
		try {
			const updated = await sonarrApi.updateSeries({
				...target,
				monitored: !target.monitored
			});
			if (visit === visitToken) {
				series = updated;
			}
			toastStore.success(
				updated.monitored ? 'Series monitored' : 'Series unmonitored',
				updated.title
			);
		} catch (err) {
			toastStore.error('Update failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function toggleSeasonMonitored(seasonNumber: number, nextMonitored: boolean, seasonEpisodeIds: number[]) {
		const target = series;
		if (!target) return;
		const visit = visitToken;
		try {
			const updatedSeasons = (target.seasons ?? []).map((sn) =>
				sn.seasonNumber === seasonNumber ? { ...sn, monitored: nextMonitored } : sn
			);
			const requests: Promise<unknown>[] = [
				sonarrApi.updateSeries({ ...target, seasons: updatedSeasons })
			];
			if (seasonEpisodeIds.length > 0) {
				requests.push(sonarrApi.setEpisodesMonitored(seasonEpisodeIds, nextMonitored));
			}
			const [updatedSeries] = await Promise.all(requests);
			if (visit === visitToken) {
				series = updatedSeries as SeriesResource;
				episodes = episodes.map((ep) =>
					ep.seasonNumber === seasonNumber ? { ...ep, monitored: nextMonitored } : ep
				);
			}
			toastStore.success(
				`${seasonNumber === 0 ? 'Specials' : `Season ${seasonNumber}`} ${nextMonitored ? 'monitored' : 'unmonitored'}`
			);
		} catch (err) {
			toastStore.error('Season update failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function toggleEpisodeMonitored(ep: EpisodeResource) {
		const next = !ep.monitored;
		const visit = visitToken;
		try {
			await sonarrApi.setEpisodesMonitored([ep.id], next);
			if (visit === visitToken) {
				episodes = episodes.map((item) => (item.id === ep.id ? { ...item, monitored: next } : item));
			}
			toastStore.success(
				`${episodeCode(ep.seasonNumber, ep.episodeNumber)} ${next ? 'monitored' : 'unmonitored'}`
			);
		} catch (err) {
			toastStore.error('Episode update failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function saveEdit(e: SubmitEvent) {
		e.preventDefault();
		const target = series;
		if (!target || editSeriesId === null || editSeriesId !== activeSeriesId || editSeriesId !== target.id) {
			return;
		}
		const visit = visitToken;
		savingEdit = true;
		try {
			const rootChanged = editRootFolder !== initialEditRootFolder && Boolean(editRootFolder);
			let nextPath = target.path;
			let nextRootFolderPath = target.rootFolderPath;
			if (rootChanged) {
				const currentRoot = initialEditRootFolder || target.rootFolderPath;
				nextPath = rebasePathForRoot(target.path, currentRoot, editRootFolder);
				nextRootFolderPath = editRootFolder;
			}
			const updated = await sonarrApi.updateSeries({
				...target,
				monitored: editMonitored,
				qualityProfileId: editProfileId,
				seriesType: editSeriesType,
				seasonFolder: editSeasonFolder,
				rootFolderPath: nextRootFolderPath,
				path: nextPath
			});
			if (visit === visitToken) {
				series = updated;
				closeEditModal();
			}
			toastStore.success('Saved series settings', updated.title);
		} catch (err) {
			toastStore.error('Failed to update series', err instanceof ApiError ? err.message : 'Error');
		} finally {
			if (visit === visitToken) {
				savingEdit = false;
			}
		}
	}

	async function confirmDeleteSeries() {
		const target = series;
		if (!target) return;
		const visit = visitToken;
		deleting = true;
		try {
			await sonarrApi.deleteSeries(target.id, deleteFiles);
			toastStore.success('Deleted series', target.title);
			if (visit === visitToken) {
				deleteOpen = false;
				await goto(resolve('/series'));
			}
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			if (visit === visitToken) {
				deleting = false;
			}
		}
	}

	async function confirmDeleteEpisodeFile() {
		const targetFile = pendingDeleteFile;
		if (!targetFile) return;
		const visit = visitToken;
		deletingFile = true;
		try {
			await sonarrApi.deleteEpisodeFile(targetFile.fileId);
			toastStore.success('Deleted episode file', targetFile.label);
			if (visit === visitToken) {
				pendingDeleteFile = null;
				scheduleSilentRefresh();
			}
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			if (visit === visitToken) {
				deletingFile = false;
			}
		}
	}

	const backdropUrl = $derived(series ? seriesFanartUrl(series) || seriesPosterUrl(series) : '');
	const progress = $derived(series ? seriesProgress(series) : { have: 0, total: 0, pct: 0 });
	const profileName = $derived.by(() => {
		if (!series) return '';
		const qid = series.qualityProfileId;
		return profiles.find((p) => p.id === qid)?.name ?? `#${qid}`;
	});
	const tagLabels = $derived.by(() => {
		if (!series?.tags?.length) return [];
		const map = new Map(tags.map((t) => [t.id, t.label]));
		return series.tags.map((id) => map.get(id) ?? `#${id}`);
	});

	interface SeasonGroup {
		seasonNumber: number;
		monitored: boolean;
		episodes: EpisodeResource[];
		fileCount: number;
		sizeOnDisk: number;
	}

	const seasonGroups = $derived.by(() => {
		const map = new Map<number, SeasonGroup>();
		for (const sn of series?.seasons ?? []) {
			map.set(sn.seasonNumber, {
				seasonNumber: sn.seasonNumber,
				monitored: sn.monitored,
				episodes: [],
				fileCount: sn.statistics?.episodeFileCount ?? 0,
				sizeOnDisk: sn.statistics?.sizeOnDisk ?? 0
			});
		}
		for (const ep of episodes) {
			let group = map.get(ep.seasonNumber);
			if (!group) {
				group = {
					seasonNumber: ep.seasonNumber,
					monitored: ep.monitored,
					episodes: [],
					fileCount: 0,
					sizeOnDisk: 0
				};
				map.set(ep.seasonNumber, group);
			}
			group.episodes.push(ep);
		}
		const list = Array.from(map.values()).map((g) => {
			g.episodes.sort((a, b) => a.episodeNumber - b.episodeNumber);
			if (g.episodes.length > 0) {
				g.fileCount = g.episodes.filter((e) => episodeHasFile(e)).length;
				g.sizeOnDisk = g.episodes.reduce((acc, e) => acc + (e.episodeFile?.size ?? 0), 0);
			}
			return g;
		});
		list.sort((a, b) => {
			if (a.seasonNumber === 0 && b.seasonNumber !== 0) return 1;
			if (b.seasonNumber === 0 && a.seasonNumber !== 0) return -1;
			return b.seasonNumber - a.seasonNumber;
		});
		return list;
	});

	function episodeStatus(ep: EpisodeResource): {
		label: string;
		tone: 'emerald' | 'amber' | 'sky' | 'rose' | 'zinc';
	} {
		if (episodeHasFile(ep)) {
			const qName = ep.episodeFile?.quality?.quality.name;
			if (ep.episodeFile?.qualityCutoffNotMet) {
				return { label: qName ? `${qName} (Cutoff unmet)` : 'Cutoff unmet', tone: 'amber' };
			}
			return { label: qName || 'Downloaded', tone: 'emerald' };
		}
		if (!ep.monitored) return { label: 'Unmonitored', tone: 'zinc' };
		if (isEpisodeAired(ep)) return { label: 'Missing', tone: 'rose' };
		return { label: 'Unaired', tone: 'sky' };
	}

	function formatEpisodeNum(n: number): string {
		return `E${String(n).padStart(2, '0')}`;
	}
</script>

<div class="space-y-6">
	<div>
		<a
			href={resolve('/series')}
			class="inline-flex items-center gap-1.5 text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
		>
			<ArrowLeft size={14} />
			<span>Back to series</span>
		</a>
	</div>

	{#if loading}
		<div class="animate-pulse space-y-6">
			<div class="h-64 rounded-2xl border border-[#252936] bg-[#13151b]"></div>
			<div class="h-40 rounded-2xl border border-[#252936] bg-[#13151b]"></div>
		</div>
	{:else if error || !series}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-6 text-sm text-rose-300">
			{error || 'Series not found'}
		</div>
	{:else}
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
							src={seriesPosterUrl(series)}
							title={series.title}
							year={series.year}
							studio={series.network}
							tmdbId={series.tvdbId}
							class="h-full w-full"
						/>
					</div>
				</div>

				<div class="flex min-w-0 flex-1 flex-col justify-between gap-5">
					<div class="space-y-3">
						<div>
							<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">
								{series.title}
								{#if series.year}
									<span class="ml-2 font-normal text-[#8e96a6] tabular-nums">
										{series.year}
									</span>
								{/if}
							</h1>
							{#if series.originalTitle && series.originalTitle !== series.title}
								<p class="mt-0.5 text-[13px] text-[#8e96a6]">{series.originalTitle}</p>
							{/if}
						</div>

						<div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-[13px] text-[#8e96a6] tabular-nums">
							<span class="font-medium capitalize text-[#eef0f4]">{series.status}</span>
							<span aria-hidden="true">·</span>
							<button
								type="button"
								onclick={() => void toggleSeriesMonitored()}
								class="inline-flex items-center gap-1 text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
							>
								{#if series.monitored}
									<BookmarkCheck size={13} class="text-[#e5a00d]" />
									<span>Monitored</span>
								{:else}
									<Bookmark size={13} class="text-[#8e96a6]" />
									<span>Unmonitored</span>
								{/if}
							</button>
							{#if series.network}
								<span aria-hidden="true">·</span>
								<span>{series.network}</span>
							{/if}
							<span aria-hidden="true">·</span>
							<span>{formatRuntime(series.runtime)}</span>
							<span aria-hidden="true">·</span>
							<span class="capitalize">{series.seriesType}</span>
							<span aria-hidden="true">·</span>
							<span>{profileName}</span>
						</div>

						<div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-[13px] text-[#8e96a6] tabular-nums">
							<span class="text-[#eef0f4]">{progress.have} / {progress.total} episodes</span>
							{#if series.statistics?.sizeOnDisk}
								<span aria-hidden="true">·</span>
								<span>{formatBytes(series.statistics.sizeOnDisk)}</span>
							{/if}
							{#if series.ratings?.imdb?.value}
								<span aria-hidden="true">·</span>
								<span class="inline-flex items-center gap-1 text-[#f5b82e]">
									<Star size={13} class="fill-[#e5a00d] text-[#e5a00d]" />
									IMDb {series.ratings.imdb.value.toFixed(1)}
								</span>
							{/if}
							<span aria-hidden="true">·</span>
							<span>TVDB #{series.tvdbId}</span>
							{#if series.path}
								<span aria-hidden="true">·</span>
								<code class="font-mono text-[#c6ccd7]">{series.path}</code>
							{/if}
							{#if tagLabels.length > 0}
								<span aria-hidden="true">·</span>
								<span>Tags: {tagLabels.join(', ')}</span>
							{/if}
						</div>

						{#if series.overview}
							<p class="max-w-[65ch] text-sm leading-relaxed text-[#c6ccd7]">
								{series.overview}
							</p>
						{/if}
					</div>

					<div class="flex flex-wrap items-center gap-3 pt-2">
						<button
							type="button"
							onclick={() =>
								void triggerCommand(
									{ name: 'SeriesSearch', seriesId: series?.id },
									'Search monitored'
								)}
							class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
						>
							<Search size={14} />
							<span>Search monitored</span>
						</button>

						<div class="grid w-full grid-cols-2 gap-px overflow-hidden rounded-lg border border-[#252936] bg-[#252936] sm:inline-flex sm:w-auto sm:flex-nowrap">
							<button
								type="button"
								onclick={() =>
									void triggerCommand(
										{ name: 'RefreshSeries', seriesId: series?.id },
										'Refresh series'
									)}
								class="inline-flex items-center justify-center gap-1.5 bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#212531]"
							>
								<RefreshCw size={14} />
								<span>Refresh</span>
							</button>
							<button
								type="button"
								onclick={() =>
									void triggerCommand(
										{ name: 'RescanSeries', seriesId: series?.id },
										'Rescan disk'
									)}
								class="inline-flex items-center justify-center gap-1.5 bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#212531]"
							>
								<FolderSearch size={14} />
								<span>Rescan</span>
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
							onclick={() => (deleteOpen = true)}
							class="inline-flex items-center gap-1.5 px-2 py-2 text-[13px] font-medium text-rose-400 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-rose-300 sm:ml-auto"
						>
							<Trash2 size={14} />
							<span>Delete</span>
						</button>
					</div>
				</div>
			</div>
		</section>

		<!-- Seasons & Episodes -->
		<section class="space-y-4">
			<h2 class="text-lg font-semibold text-[#eef0f4]">Seasons &amp; episodes</h2>

			{#if seasonGroups.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No seasons or episodes synced for this series yet. Try Refresh to pull metadata.
				</div>
			{:else}
				<div class="space-y-3">
					{#each seasonGroups as season (season.seasonNumber)}
						{@const expanded = Boolean(expandedSeasons[season.seasonNumber])}
						{@const seasonTitle = season.seasonNumber === 0 ? 'Specials' : `Season ${season.seasonNumber}`}
						<div class="overflow-hidden rounded-xl border border-[#252936] bg-[#13151b]">
							<div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5">
								<div class="flex items-center gap-3">
									<button
										type="button"
										onclick={() =>
											void toggleSeasonMonitored(
												season.seasonNumber,
												!season.monitored,
												season.episodes.map((e) => e.id)
											)}
										aria-label={season.monitored ? `Unmonitor ${seasonTitle}` : `Monitor ${seasonTitle}`}
										class="text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
									>
										{#if season.monitored}
											<BookmarkCheck size={16} class="text-[#e5a00d]" />
										{:else}
											<Bookmark size={16} />
										{/if}
									</button>

									<button
										type="button"
										aria-expanded={expanded}
										onclick={() => toggleSeasonExpanded(season.seasonNumber)}
										class="inline-flex items-center gap-2 text-left text-base font-semibold text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
									>
										{#if expanded}
											<ChevronDown size={16} class="text-[#8e96a6]" />
										{:else}
											<ChevronRight size={16} class="text-[#8e96a6]" />
										{/if}
										<span>{seasonTitle}</span>
									</button>

									<span class="text-[13px] text-[#8e96a6] tabular-nums">
										{season.fileCount} / {season.episodes.length}
										{#if season.sizeOnDisk > 0}
											· {formatBytes(season.sizeOnDisk)}
										{/if}
									</span>
								</div>

								<div class="flex flex-wrap items-center gap-2">
									<button
										type="button"
										onclick={() =>
											void triggerCommand(
												{
													name: 'SeasonSearch',
													seriesId: series?.id,
													seasonNumber: season.seasonNumber
												},
												`Search ${seasonTitle}`
											)}
										class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a] hover:bg-[#212531]"
									>
										<Search size={13} />
										<span>Search season</span>
									</button>
									<button
										type="button"
										onclick={() => {
											if (!series) return;
											releaseTarget = {
												kind: 'season',
												seriesId: series.id,
												seasonNumber: season.seasonNumber,
												label: `${series.title} · ${seasonTitle}`
											};
										}}
										class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a] hover:bg-[#212531]"
									>
										<SlidersHorizontal size={13} />
										<span>Interactive search</span>
									</button>
								</div>
							</div>

							{#if expanded}
								{#if season.episodes.length === 0}
									<div class="border-t border-[#252936] px-4 py-6 text-center text-[13px] text-[#8e96a6]">
										No episodes in {seasonTitle}.
									</div>
								{:else}
									<div class="overflow-x-auto border-t border-[#252936]">
										<table class="w-full min-w-[760px] border-collapse text-left text-[13px]">
											<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
												<tr>
													<th scope="col" class="px-3.5 py-2.5 font-semibold">Mon</th>
													<th scope="col" class="px-3.5 py-2.5 font-semibold">#</th>
													<th scope="col" class="px-3.5 py-2.5 font-semibold">Title</th>
													<th scope="col" class="px-3.5 py-2.5 font-semibold">Air date</th>
													<th scope="col" class="px-3.5 py-2.5 font-semibold">Status</th>
													<th scope="col" class="px-3.5 py-2.5 text-right font-semibold">Actions</th>
												</tr>
											</thead>
											<tbody class="divide-y divide-[#252936]/70">
												{#each season.episodes as ep (ep.id)}
													{@const st = episodeStatus(ep)}
													{@const hasFile = episodeHasFile(ep)}
													<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/60">
														<td class="px-3.5 py-2.5">
															<button
																type="button"
																onclick={() => void toggleEpisodeMonitored(ep)}
																aria-label={ep.monitored ? `Unmonitor ${ep.title}` : `Monitor ${ep.title}`}
																class="text-[#8e96a6] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
															>
																{#if ep.monitored}
																	<BookmarkCheck size={14} class="text-[#e5a00d]" />
																{:else}
																	<Bookmark size={14} />
																{/if}
															</button>
														</td>
														<td class="px-3.5 py-2.5 font-mono text-[#8e96a6] tabular-nums">
															{formatEpisodeNum(ep.episodeNumber)}
														</td>
														<td class="px-3.5 py-2.5">
															<div class="font-medium text-[#eef0f4]">
																{ep.title || `Episode ${ep.episodeNumber}`}
																{#if ep.finaleType}
																	<span class="ml-1.5 text-[#e5a00d] capitalize">({ep.finaleType} finale)</span>
																{/if}
															</div>
															{#if ep.episodeFile?.relativePath}
																<div class="mt-0.5 font-mono text-[13px] text-[#61697a] break-all">
																	{ep.episodeFile.relativePath}
																</div>
															{/if}
														</td>
														<td class="px-3.5 py-2.5 whitespace-nowrap text-[#8e96a6] tabular-nums">
															{formatDate(ep.airDateUtc || ep.airDate)}
														</td>
														<td class="px-3.5 py-2.5 whitespace-nowrap">
															<div class="flex items-center gap-2">
																<StatusPill tone={st.tone}>{st.label}</StatusPill>
																{#if hasFile && ep.episodeFile?.size}
																	<span class="text-[#8e96a6] tabular-nums">
																		{formatBytes(ep.episodeFile.size)}
																	</span>
																{/if}
															</div>
														</td>
														<td class="px-3.5 py-2.5 text-right whitespace-nowrap">
															<div class="inline-flex items-center justify-end gap-1.5">
																<button
																	type="button"
																	onclick={() =>
																		void triggerCommand(
																			{ name: 'EpisodeSearch', episodeIds: [ep.id] },
																			`Search ${episodeCode(ep.seasonNumber, ep.episodeNumber)}`
																		)}
																	title="Automatic search"
																	aria-label={`Auto search ${episodeCode(ep.seasonNumber, ep.episodeNumber)}`}
																	class="rounded-lg border border-[#252936] bg-[#1a1d26] p-1.5 text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
																>
																	<Search size={13} />
																</button>
																<button
																	type="button"
																	onclick={() => {
																		if (!series) return;
																		releaseTarget = {
																			kind: 'episode',
																			episodeId: ep.id,
																			label: `${series.title} · ${episodeCode(ep.seasonNumber, ep.episodeNumber)} ${ep.title}`
																		};
																	}}
																	title="Interactive search"
																	aria-label={`Interactive search ${episodeCode(ep.seasonNumber, ep.episodeNumber)}`}
																	class="rounded-lg border border-[#252936] bg-[#1a1d26] p-1.5 text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
																>
																	<SlidersHorizontal size={13} />
																</button>
																{#if ep.episodeFileId && ep.episodeFileId > 0}
																	{@const fileId = ep.episodeFileId}
																	<button
																		type="button"
																		onclick={() => {
																			if (!series) return;
																			subtitleEpisodeTarget = {
																				episodeId: ep.id,
																				title: `${series.title} · ${episodeCode(ep.seasonNumber, ep.episodeNumber)} ${ep.title}`
																			};
																		}}
																		title="Subtitles"
																		aria-label={`Subtitles for ${episodeCode(ep.seasonNumber, ep.episodeNumber)}`}
																		class="rounded-lg border border-[#252936] bg-[#1a1d26] p-1.5 text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#e5a00d]/50 hover:text-[#f5b82e]"
																	>
																		<Captions size={13} />
																	</button>
																	<button
																		type="button"
																		onclick={() => {
																			pendingDeleteFile = {
																				fileId,
																				label: `${episodeCode(ep.seasonNumber, ep.episodeNumber)} ${ep.title}`
																			};
																		}}
																		title="Delete episode file"
																		aria-label={`Delete file for ${episodeCode(ep.seasonNumber, ep.episodeNumber)}`}
																		class="rounded-lg border border-rose-500/30 bg-rose-500/10 p-1.5 text-rose-300 transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
																	>
																		<Trash2 size={13} />
																	</button>
																{/if}
															</div>
														</td>
													</tr>
												{/each}
											</tbody>
										</table>
									</div>
								{/if}
							{/if}
						</div>
					{/each}
				</div>
			{/if}
		</section>

		<SonarrReleaseModal
			open={Boolean(releaseTarget)}
			target={releaseTarget}
			onclose={() => (releaseTarget = null)}
			ongrabbed={() => scheduleSilentRefresh()}
		/>

		<SubtitleModal
			open={Boolean(subtitleEpisodeTarget)}
			mediaType="series"
			seriesId={series.id}
			episodeId={subtitleEpisodeTarget?.episodeId ?? 0}
			title={subtitleEpisodeTarget?.title ?? ''}
			onclose={() => (subtitleEpisodeTarget = null)}
		/>

		<!-- Edit Series Modal -->
		<ModalDialog
			open={editOpen}
			size="md"
			title={`Edit ${series.title}`}
			subtitle="Update monitoring, quality profile, series type, season folders, or root folder."
			onclose={closeEditModal}
		>
			<form id="edit-series-form" onsubmit={saveEdit} class="space-y-4">
				<div class="flex flex-wrap gap-6">
					<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
						<input type="checkbox" bind:checked={editMonitored} class="accent-[#e5a00d]" />
						<span>Monitored</span>
					</label>
					<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
						<input type="checkbox" bind:checked={editSeasonFolder} class="accent-[#e5a00d]" />
						<span>Use season folders</span>
					</label>
				</div>

				<div>
					<label for="edit-series-profile" class="block text-[13px] font-medium text-[#8e96a6]">Quality profile</label>
					<select
						id="edit-series-profile"
						bind:value={editProfileId}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
					>
						{#each profiles as prof (prof.id)}
							<option value={prof.id}>{prof.name}</option>
						{/each}
					</select>
				</div>

				<div>
					<label for="edit-series-type" class="block text-[13px] font-medium text-[#8e96a6]">Series type</label>
					<select
						id="edit-series-type"
						bind:value={editSeriesType}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
					>
						<option value="standard">Standard</option>
						<option value="daily">Daily</option>
						<option value="anime">Anime</option>
					</select>
				</div>

				<div>
					<label for="edit-series-root" class="block text-[13px] font-medium text-[#8e96a6]">Root folder (catalog path)</label>
					<select
						id="edit-series-root"
						bind:value={editRootFolder}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
					>
						{#if editRootUnmatched}
							<option value="">Keep current path{series.path ? ` (${series.path})` : ''}</option>
						{/if}
						{#each rootFolders as rf (rf.id)}
							<option value={rf.path}>{rf.path}</option>
						{/each}
					</select>
					<p class="mt-1.5 text-[12px] text-[#8e96a6]">
						Changing the root folder updates the catalog path only. Relocate existing series files on disk separately.
					</p>
				</div>
			</form>

			{#snippet footer()}
				<button
					type="button"
					onclick={closeEditModal}
					class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
				>
					Cancel
				</button>
				<button
					type="submit"
					form="edit-series-form"
					disabled={savingEdit}
					class="rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
				>
					{savingEdit ? 'Saving...' : 'Save changes'}
				</button>
			{/snippet}
		</ModalDialog>

		<!-- Delete Series Modal -->
		<ModalDialog
			open={deleteOpen}
			size="sm"
			title={`Delete ${series.title}?`}
			subtitle="Remove this TV series from your Telecine catalog."
			onclose={() => (deleteOpen = false)}
		>
			<div class="space-y-3">
				<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
					<input type="checkbox" bind:checked={deleteFiles} class="accent-rose-500" />
					<span>Delete series folder and episode files from disk</span>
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
					onclick={() => void confirmDeleteSeries()}
					class="rounded-lg bg-rose-600 px-4 py-2 text-[13px] font-semibold text-white transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500 disabled:opacity-50"
				>
					{deleting ? 'Deleting...' : 'Delete series'}
				</button>
			{/snippet}
		</ModalDialog>

		<!-- Delete Episode File Confirmation Modal -->
		<ModalDialog
			open={Boolean(pendingDeleteFile)}
			size="sm"
			title="Delete episode file?"
			subtitle={pendingDeleteFile?.label}
			onclose={() => (pendingDeleteFile = null)}
		>
			<p class="text-sm text-[#8e96a6]">
				This permanently deletes the video file from disk and marks the episode as missing.
			</p>

			{#snippet footer()}
				<button
					type="button"
					onclick={() => (pendingDeleteFile = null)}
					class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
				>
					Cancel
				</button>
				<button
					type="button"
					disabled={deletingFile}
					onclick={() => void confirmDeleteEpisodeFile()}
					class="rounded-lg bg-rose-600 px-4 py-2 text-[13px] font-semibold text-white transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500 disabled:opacity-50"
				>
					{deletingFile ? 'Deleting...' : 'Delete file'}
				</button>
			{/snippet}
		</ModalDialog>
	{/if}
</div>
