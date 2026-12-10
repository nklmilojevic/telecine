<script lang="ts">
	import {
		Captions,
		Download,
		Search,
		Sparkles,
		Trash2,
		Ban,
		CheckCircle2,
		AlertTriangle
	} from '@lucide/svelte';
	import ModalDialog from './ModalDialog.svelte';
	import { subtitlesApi } from '$lib/api/subtitles';
	import { ApiError } from '$lib/api';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		MediaSubtitlesResource,
		SubtitleCandidateResource,
		SubtitleLanguageInfo,
		SubtitleProfileResource
	} from '$lib/types';

	interface Props {
		open: boolean;
		mediaType: 'movie' | 'series';
		movieId?: number;
		seriesId?: number;
		episodeId?: number;
		title: string;
		onclose: () => void;
		onchanged?: () => void;
	}

	let {
		open,
		mediaType,
		movieId = 0,
		seriesId = 0,
		episodeId = 0,
		title,
		onclose,
		onchanged
	}: Props = $props();

	let loading = $state(false);
	let searching = $state(false);
	let autoSearching = $state(false);
	let downloadingId = $state('');
	let deletingPath = $state('');
	let error = $state('');

	let info = $state<MediaSubtitlesResource | null>(null);
	let profiles = $state<SubtitleProfileResource[]>([]);
	let languages = $state<SubtitleLanguageInfo[]>([]);
	let selectedProfileId = $state(0);
	let filterLang = $state('');
	let candidates = $state<SubtitleCandidateResource[]>([]);
	let hasSearched = $state(false);

	$effect(() => {
		if (open) {
			candidates = [];
			hasSearched = false;
			error = '';
			void loadState();
		}
	});

	async function loadState() {
		loading = true;
		error = '';
		try {
			const [subInfo, profs, langs] = await Promise.all([
				mediaType === 'movie'
					? subtitlesApi.getMovieSubtitles(movieId)
					: subtitlesApi.getEpisodeSubtitles(episodeId),
				subtitlesApi.listProfiles(),
				subtitlesApi.listLanguages()
			]);
			info = subInfo;
			profiles = profs;
			languages = langs;
			selectedProfileId = subInfo.profileId || 0;
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to load subtitle details.';
		} finally {
			loading = false;
		}
	}

	async function handleProfileChange() {
		try {
			if (mediaType === 'movie' && movieId > 0) {
				await subtitlesApi.setMovieProfile(movieId, selectedProfileId);
			} else if (mediaType === 'series' && seriesId > 0) {
				await subtitlesApi.setSeriesProfile(seriesId, selectedProfileId);
			}
			toastStore.success('Subtitle profile updated');
			await loadState();
			onchanged?.();
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to update subtitle profile');
		}
	}

	async function runInteractiveSearch() {
		searching = true;
		error = '';
		try {
			candidates =
				mediaType === 'movie'
					? await subtitlesApi.searchMovieSubtitles(movieId, filterLang)
					: await subtitlesApi.searchEpisodeSubtitles(episodeId, filterLang);
			hasSearched = true;
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Subtitle search failed.';
		} finally {
			searching = false;
		}
	}

	async function runAutoSearch() {
		autoSearching = true;
		error = '';
		try {
			const res =
				mediaType === 'movie'
					? await subtitlesApi.autoSearchMovie(movieId)
					: await subtitlesApi.autoSearchEpisode(episodeId);
			if (res.downloaded.length > 0) {
				toastStore.success(`Downloaded ${res.downloaded.length} subtitle(s)`);
			} else if (res.errors && res.errors.length > 0) {
				toastStore.error(res.errors[0]);
			} else {
				toastStore.info('No matching subtitles met the minimum score threshold');
			}
			await loadState();
			onchanged?.();
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Auto-search failed');
		} finally {
			autoSearching = false;
		}
	}

	async function downloadCandidate(cand: SubtitleCandidateResource) {
		downloadingId = `${cand.provider}:${cand.id}`;
		try {
			await (mediaType === 'movie'
				? subtitlesApi.downloadMovieSubtitle(movieId, cand)
				: subtitlesApi.downloadEpisodeSubtitle(episodeId, cand));
			toastStore.success(`Downloaded ${cand.languageName} subtitle from ${cand.provider}`);
			await loadState();
			onchanged?.();
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to download subtitle');
		} finally {
			downloadingId = '';
		}
	}

	async function blocklistCandidate(cand: SubtitleCandidateResource) {
		try {
			await subtitlesApi.addBlocklist({
				mediaType,
				movieId: mediaType === 'movie' ? movieId : undefined,
				episodeId: mediaType === 'series' ? episodeId : undefined,
				provider: cand.provider,
				providerSubId: cand.id,
				language: cand.language
			});
			candidates = candidates.filter(
				(c) => !(c.provider === cand.provider && c.id === cand.id)
			);
			toastStore.info('Subtitle added to blocklist');
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to blocklist subtitle');
		}
	}

	async function deleteSidecar(path: string) {
		deletingPath = path;
		try {
			await (mediaType === 'movie'
				? subtitlesApi.deleteMovieSubtitle(movieId, path)
				: subtitlesApi.deleteEpisodeSubtitle(episodeId, path));
			toastStore.success('Subtitle sidecar deleted');
			await loadState();
			onchanged?.();
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to delete subtitle');
		} finally {
			deletingPath = '';
		}
	}

	function providerLabel(kind: string): string {
		if (kind === 'opensubtitlescom') return 'OpenSubtitles';
		if (kind === 'gestdown') return 'Gestdown';
		if (kind === 'tvsubtitles') return 'TVSubtitles';
		return kind;
	}
</script>

<ModalDialog
	{open}
	title="Subtitles"
	subtitle={title}
	size="xl"
	{onclose}
>
	<div class="space-y-5">
		{#if error}
			<div class="flex items-center gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3.5 py-2.5 text-[13px] text-rose-300">
				<AlertTriangle size={15} class="shrink-0" />
				<span>{error}</span>
			</div>
		{/if}

		{#if loading}
			<div class="space-y-3 animate-pulse">
				<div class="h-14 rounded-xl bg-[#1a1d26]"></div>
				<div class="h-24 rounded-xl bg-[#1a1d26]"></div>
			</div>
		{:else if info}
			<!-- Profile & Existing Subtitles -->
			<div class="grid gap-4 rounded-xl border border-[#252936] bg-[#0f1116] p-4 sm:grid-cols-2">
				<div class="space-y-2">
					<div class="flex items-center justify-between gap-2">
						<span class="text-[11px] font-semibold uppercase tracking-[0.06em] text-[#8e96a6]">
							Subtitle profile
						</span>
					</div>
					<div class="flex items-center gap-2">
						<select
							bind:value={selectedProfileId}
							onchange={() => void handleProfileChange()}
							class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
						>
							<option value={0}>Default profile</option>
							{#each profiles as prof (prof.id)}
								<option value={prof.id}>{prof.name}</option>
							{/each}
						</select>
					</div>
					{#if info.missing.length > 0}
						<div class="flex flex-wrap items-center gap-1.5 pt-1">
							<span class="text-[12px] text-[#8e96a6]">Missing:</span>
							{#each info.missing as m (`${m.code2}:${m.forced}:${m.hi}`)}
								<span class="rounded-md border border-amber-500/35 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300">
									{m.name || m.code2.toUpperCase()}{m.hi ? ' · HI' : ''}{m.forced ? ' · Forced' : ''}
								</span>
							{/each}
						</div>
					{:else if info.videoPath}
						<div class="flex items-center gap-1.5 pt-1 text-[12px] text-emerald-400">
							<CheckCircle2 size={13} />
							<span>All profile languages satisfied</span>
						</div>
					{/if}
				</div>

				<div class="space-y-2">
					<span class="text-[11px] font-semibold uppercase tracking-[0.06em] text-[#8e96a6]">
						Existing tracks ({info.existing.length})
					</span>
					{#if info.existing.length === 0}
						<p class="text-[13px] text-[#6d7485]">No embedded or sidecar subtitles detected.</p>
					{:else}
						<div class="flex flex-wrap gap-1.5">
							{#each info.existing as sub (`${sub.embedded}:${sub.language}:${sub.path ?? ''}:${sub.forced}:${sub.hi}`)}
								<div class="inline-flex items-center gap-1.5 rounded-lg border border-[#2c3140] bg-[#161922] px-2.5 py-1 text-[12px] text-[#eef0f4]">
									<Captions size={12} class={sub.embedded ? 'text-sky-400' : 'text-[#e5a00d]'} />
									<span>{sub.languageName}</span>
									<span class="text-[11px] text-[#8e96a6]">
										{sub.embedded ? 'Embedded' : (sub.format || 'SRT').toUpperCase()}
									</span>
									{#if sub.hi}
										<span class="rounded bg-[#252936] px-1 text-[10px] text-[#c3c8d4]">HI</span>
									{/if}
									{#if sub.forced}
										<span class="rounded bg-[#252936] px-1 text-[10px] text-[#c3c8d4]">Forced</span>
									{/if}
									{#if !sub.embedded && sub.path}
										<button
											type="button"
											title="Delete sidecar file"
											disabled={deletingPath === sub.path}
											onclick={() => void deleteSidecar(sub.path!)}
											class="ml-0.5 text-[#8e96a6] hover:text-rose-400 disabled:opacity-50"
										>
											<Trash2 size={12} />
										</button>
									{/if}
								</div>
							{/each}
						</div>
					{/if}
				</div>
			</div>

			{#if !info.videoPath}
				<div class="rounded-xl border border-amber-500/30 bg-amber-500/10 p-4 text-[13px] text-amber-200">
					No imported video file on disk yet. Subtitles can be searched once the media file is imported.
				</div>
			{:else}
				<!-- Search Controls -->
				<div class="flex flex-wrap items-center justify-between gap-3">
					<div class="flex flex-wrap items-center gap-2">
						<select
							bind:value={filterLang}
							class="rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
						>
							<option value="">Profile languages</option>
							{#each languages as lang (lang.code2)}
								<option value={lang.code2}>{lang.name} ({lang.code2})</option>
							{/each}
						</select>
						<button
							type="button"
							disabled={searching}
							onclick={() => void runInteractiveSearch()}
							class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-3.5 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors hover:bg-[#f5b82e] disabled:opacity-50"
						>
							<Search size={14} />
							<span>{searching ? 'Searching…' : 'Interactive search'}</span>
						</button>
					</div>

					<button
						type="button"
						disabled={autoSearching}
						onclick={() => void runAutoSearch()}
						class="inline-flex items-center gap-1.5 rounded-lg border border-[#2c3140] bg-[#1a1d26] px-3.5 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors hover:border-[#e5a00d]/50 hover:text-[#f5b82e] disabled:opacity-50"
					>
						<Sparkles size={14} />
						<span>{autoSearching ? 'Downloading…' : 'Auto-download missing'}</span>
					</button>
				</div>

				<!-- Candidates Table -->
				{#if hasSearched}
					{#if candidates.length === 0}
						<div class="rounded-xl border border-[#252936] bg-[#0f1116] p-8 text-center text-[13px] text-[#8e96a6]">
							No subtitle candidates found across enabled providers.
						</div>
					{:else}
						<div class="overflow-x-auto rounded-xl border border-[#252936]">
							<table class="w-full text-left text-[13px]">
								<thead class="border-b border-[#252936] bg-[#161922] text-[11px] font-semibold uppercase tracking-[0.06em] text-[#8e96a6]">
									<tr>
										<th class="px-3.5 py-2.5">Score</th>
										<th class="px-3.5 py-2.5">Provider</th>
										<th class="px-3.5 py-2.5">Lang</th>
										<th class="px-3.5 py-2.5">Release</th>
										<th class="px-3.5 py-2.5 text-right">Actions</th>
									</tr>
								</thead>
								<tbody class="divide-y divide-[#1f2330] bg-[#0f1116]">
									{#each candidates as cand (`${cand.provider}:${cand.id}`)}
										<tr class="hover:bg-[#161922]/60">
											<td class="px-3.5 py-2.5 tabular-nums">
												<span
													class={`inline-flex rounded-md px-2 py-0.5 text-[12px] font-semibold ${
														cand.score >= 85
															? 'bg-emerald-500/15 text-emerald-300'
															: cand.score >= 60
																? 'bg-amber-500/15 text-amber-300'
																: 'bg-[#252936] text-[#c3c8d4]'
													}`}
												>
													{cand.score}%
												</span>
											</td>
											<td class="px-3.5 py-2.5 whitespace-nowrap text-[#c3c8d4]">
												{providerLabel(cand.provider)}
											</td>
											<td class="px-3.5 py-2.5 whitespace-nowrap">
												<span class="font-medium text-[#eef0f4]">{cand.languageName}</span>
												{#if cand.hashMatched}
													<span class="ml-1 rounded bg-emerald-500/20 px-1.5 py-0.5 text-[10px] font-semibold text-emerald-300">
														HASH
													</span>
												{/if}
												{#if cand.hi}
													<span class="ml-1 rounded bg-[#252936] px-1.5 py-0.5 text-[10px] text-[#c3c8d4]">
														HI
													</span>
												{/if}
												{#if cand.forced}
													<span class="ml-1 rounded bg-[#252936] px-1.5 py-0.5 text-[10px] text-[#c3c8d4]">
														Forced
													</span>
												{/if}
											</td>
											<td class="max-w-md px-3.5 py-2.5">
												<div class="truncate font-mono text-[12px] text-[#eef0f4]" title={cand.releaseInfo}>
													{cand.releaseInfo || '—'}
												</div>
												{#if cand.matches && cand.matches.length > 0}
													<div class="mt-0.5 truncate text-[11px] text-[#6d7485]">
														Matched: {cand.matches.join(', ')}
													</div>
												{/if}
											</td>
											<td class="px-3.5 py-2.5 text-right whitespace-nowrap">
												<div class="inline-flex items-center gap-1.5">
													<button
														type="button"
														disabled={downloadingId === `${cand.provider}:${cand.id}`}
														onclick={() => void downloadCandidate(cand)}
														class="inline-flex items-center gap-1 rounded-md bg-[#e5a00d]/15 px-2.5 py-1 text-[12px] font-semibold text-[#f5b82e] transition-colors hover:bg-[#e5a00d] hover:text-[#0b0c0f] disabled:opacity-50"
													>
														<Download size={12} />
														<span>Download</span>
													</button>
													<button
														type="button"
														title="Blocklist this subtitle"
														onclick={() => void blocklistCandidate(cand)}
														class="rounded-md border border-[#2c3140] p-1.5 text-[#8e96a6] hover:border-rose-500/40 hover:text-rose-300"
													>
														<Ban size={12} />
													</button>
												</div>
											</td>
										</tr>
									{/each}
								</tbody>
							</table>
						</div>
					{/if}
				{/if}
			{/if}
		{/if}
	</div>
</ModalDialog>
