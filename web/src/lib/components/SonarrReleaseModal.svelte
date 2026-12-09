<script lang="ts">
	import {
		Download,
		CheckCircle2,
		XCircle,
		ArrowUpDown,
		RefreshCw,
		Search,
		Loader2
	} from '@lucide/svelte';
	import { ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { toastStore } from '$lib/toast.svelte';
	import type { SonarrReleaseResource } from '$lib/types';
	import { formatAge, formatBytes } from '$lib/utils';
	import ModalDialog from './ModalDialog.svelte';
	import StatusPill from './StatusPill.svelte';

	export type SonarrReleaseTarget =
		| { kind: 'episode'; episodeId: number; label: string }
		| { kind: 'season'; seriesId: number; seasonNumber: number; label: string };

	interface Props {
		open: boolean;
		target: SonarrReleaseTarget | null;
		onclose: () => void;
		ongrabbed?: () => void;
	}

	let { open, target, onclose, ongrabbed }: Props = $props();

	type SortKey = 'weight' | 'quality' | 'score' | 'size' | 'seeders' | 'age';

	let releases = $state<SonarrReleaseResource[]>([]);
	let loading = $state(false);
	let error = $state('');
	let grabbingGuid = $state('');
	let filterText = $state('');
	let sortKey = $state<SortKey>('weight');
	let sortDir = $state<'ascending' | 'descending'>('ascending');
	let lastLoadedKey = $state('');

	const targetKey = $derived(
		!target
			? ''
			: target.kind === 'episode'
				? `ep:${target.episodeId}`
				: `season:${target.seriesId}:${target.seasonNumber}`
	);

	$effect(() => {
		if (open && target && targetKey && lastLoadedKey !== targetKey) {
			void loadReleases();
		}
		if (!open) {
			lastLoadedKey = '';
			filterText = '';
		}
	});

	async function loadReleases() {
		if (!target) return;
		loading = true;
		error = '';
		lastLoadedKey = targetKey;
		try {
			releases =
				target.kind === 'episode'
					? await sonarrApi.searchEpisodeReleases(target.episodeId)
					: await sonarrApi.searchSeasonReleases(target.seriesId, target.seasonNumber);
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to search indexers';
			releases = [];
		} finally {
			loading = false;
		}
	}

	function toggleSort(key: SortKey) {
		if (sortKey === key) {
			sortDir = sortDir === 'ascending' ? 'descending' : 'ascending';
		} else {
			sortKey = key;
			sortDir = key === 'weight' || key === 'age' ? 'ascending' : 'descending';
		}
	}

	const filteredSorted = $derived.by(() => {
		const q = filterText.trim().toLowerCase();
		const list = q
			? releases.filter(
					(r) =>
						r.title.toLowerCase().includes(q) ||
						r.indexer.toLowerCase().includes(q) ||
						(r.quality?.quality.name.toLowerCase().includes(q) ?? false)
				)
			: [...releases];

		const factor = sortDir === 'ascending' ? 1 : -1;
		list.sort((a, b) => {
			switch (sortKey) {
				case 'quality':
					return factor * (a.qualityWeight - b.qualityWeight);
				case 'score':
					return factor * (a.customFormatScore - b.customFormatScore);
				case 'size':
					return factor * (a.size - b.size);
				case 'seeders':
					return factor * ((a.seeders ?? -1) - (b.seeders ?? -1));
				case 'age':
					return factor * (a.ageMinutes - b.ageMinutes);
				default:
					return factor * (a.releaseWeight - b.releaseWeight);
			}
		});
		return list;
	});

	async function handleGrab(rel: SonarrReleaseResource) {
		grabbingGuid = rel.guid;
		try {
			await sonarrApi.grabRelease(rel.guid, rel.indexerId);
			toastStore.success('Grabbed release', rel.title);
			ongrabbed?.();
			onclose();
		} catch (err) {
			const msg = err instanceof ApiError ? err.message : 'Grab failed';
			toastStore.error('Failed to grab release', msg);
		} finally {
			grabbingGuid = '';
		}
	}
</script>

<ModalDialog
	{open}
	size="xl"
	title={target ? `Interactive search: ${target.label}` : 'Interactive search'}
	subtitle="Query configured indexers and inspect quality, Custom Format score, and rejections."
	{onclose}
>
	<div class="space-y-4">
		<div class="flex flex-wrap items-center justify-between gap-3">
			<div class="relative min-w-[220px] flex-1">
				<Search
					size={14}
					class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
				/>
				<input
					type="search"
					bind:value={filterText}
					placeholder="Filter releases by title, indexer, or quality..."
					class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-1.5 pr-3 pl-8 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
				/>
			</div>
			<div class="flex items-center gap-2.5">
				<span class="text-[13px] text-[#8e96a6] tabular-nums">
					{filteredSorted.length} {filteredSorted.length === 1 ? 'release' : 'releases'}
				</span>
				<button
					type="button"
					onclick={() => void loadReleases()}
					disabled={loading}
					class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a] hover:bg-[#212531] disabled:opacity-50"
				>
					<RefreshCw size={13} class={loading ? 'animate-spin' : ''} />
					<span>Search again</span>
				</button>
			</div>
		</div>

		{#if loading}
			<div class="flex flex-col items-center justify-center gap-3 py-16 text-[#8e96a6]">
				<Loader2 size={24} class="animate-spin text-[#e5a00d]" />
				<p class="text-sm">Querying configured indexers...</p>
			</div>
		{:else if error}
			<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
				{error}
			</div>
		{:else if filteredSorted.length === 0}
			<div class="rounded-xl border border-dashed border-[#252936] bg-[#0b0c0f]/50 py-14 text-center">
				<p class="text-sm font-medium text-[#eef0f4]">No matching releases returned</p>
				<p class="mt-1 text-[13px] text-[#8e96a6]">
					Check your enabled indexers under Settings or broaden your filter.
				</p>
			</div>
		{:else}
			<div class="overflow-x-auto rounded-xl border border-[#252936]" role="region" aria-label="Release search results">
				<table class="w-full min-w-[820px] border-collapse text-left text-[13px]">
					<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
						<tr>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap" aria-sort={sortKey === 'weight' ? sortDir : undefined}>
								<button type="button" onclick={() => toggleSort('weight')} class="inline-flex items-center gap-1 whitespace-nowrap font-semibold hover:text-[#eef0f4]">
									Release <ArrowUpDown size={12} aria-hidden="true" />
								</button>
							</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap font-semibold">Indexer</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap" aria-sort={sortKey === 'quality' ? sortDir : undefined}>
								<button type="button" onclick={() => toggleSort('quality')} class="inline-flex items-center gap-1 whitespace-nowrap font-semibold hover:text-[#eef0f4]">
									Quality <ArrowUpDown size={12} aria-hidden="true" />
								</button>
							</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap" aria-sort={sortKey === 'score' ? sortDir : undefined}>
								<button type="button" onclick={() => toggleSort('score')} class="inline-flex items-center gap-1 whitespace-nowrap font-semibold hover:text-[#eef0f4]">
									CF score <ArrowUpDown size={12} aria-hidden="true" />
								</button>
							</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap" aria-sort={sortKey === 'size' ? sortDir : undefined}>
								<button type="button" onclick={() => toggleSort('size')} class="inline-flex items-center gap-1 whitespace-nowrap font-semibold hover:text-[#eef0f4]">
									Size <ArrowUpDown size={12} aria-hidden="true" />
								</button>
							</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap" aria-sort={sortKey === 'seeders' ? sortDir : undefined}>
								<button type="button" onclick={() => toggleSort('seeders')} class="inline-flex items-center gap-1 whitespace-nowrap font-semibold hover:text-[#eef0f4]">
									Peers <ArrowUpDown size={12} aria-hidden="true" />
								</button>
							</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap" aria-sort={sortKey === 'age' ? sortDir : undefined}>
								<button type="button" onclick={() => toggleSort('age')} class="inline-flex items-center gap-1 whitespace-nowrap font-semibold hover:text-[#eef0f4]">
									Age <ArrowUpDown size={12} aria-hidden="true" />
								</button>
							</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap font-semibold">Status</th>
							<th scope="col" class="px-3 py-2.5 whitespace-nowrap text-right font-semibold">Action</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each filteredSorted as rel (`${rel.guid}:${rel.indexerId}`)}
							<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/65">
								<td class="max-w-[280px] px-3 py-2.5 align-top">
									<div class="font-mono text-[13px] font-medium text-[#eef0f4] break-all">
										{rel.title}
									</div>
									{#if rel.customFormats && rel.customFormats.length > 0}
										<p class="mt-1 text-[13px] text-[#8e96a6]">
											{rel.customFormats.map((cf) => cf.name).join(' · ')}
										</p>
									{/if}
									{#if rel.rejections && rel.rejections.length > 0}
										<ul class="mt-1.5 space-y-0.5 text-[13px] text-rose-300">
											{#each rel.rejections as reason, rIdx (rIdx)}
												<li>{reason}</li>
											{/each}
										</ul>
									{/if}
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap text-[#8e96a6]">
									<div>{rel.indexer}</div>
									<div class="text-[13px] capitalize text-[#61697a]">{rel.protocol}</div>
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap text-[#eef0f4]">
									{rel.quality?.quality.name ?? 'Unknown'}
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap tabular-nums">
									<span
										class={rel.customFormatScore > 0
											? 'text-emerald-300'
											: rel.customFormatScore < 0
												? 'text-rose-300'
												: 'text-[#8e96a6]'}
									>
										{rel.customFormatScore > 0 ? `+${rel.customFormatScore}` : rel.customFormatScore}
									</span>
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap text-[#eef0f4] tabular-nums">
									{formatBytes(rel.size)}
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap tabular-nums">
									{#if rel.protocol === 'torrent'}
										<span class="text-emerald-300">{rel.seeders ?? 0}</span>
										<span class="text-[#61697a]">/</span>
										<span class="text-[#8e96a6]">{rel.leechers ?? 0}</span>
									{:else}
										<span class="text-[#61697a]">-</span>
									{/if}
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap text-[#8e96a6] tabular-nums">
									{formatAge(rel.age, rel.ageHours, rel.ageMinutes)}
								</td>
								<td class="px-3 py-2.5 align-top whitespace-nowrap">
									{#if rel.approved}
										<StatusPill tone="emerald">
											<CheckCircle2 size={12} />
											Approved
										</StatusPill>
									{:else}
										<StatusPill tone="rose">
											<XCircle size={12} />
											Rejected
										</StatusPill>
									{/if}
								</td>
								<td class="px-3 py-2.5 align-top text-right whitespace-nowrap">
									<button
										type="button"
										disabled={grabbingGuid === rel.guid}
										onclick={() => void handleGrab(rel)}
										class="inline-flex items-center gap-1 rounded-lg bg-[#e5a00d] px-2.5 py-1 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
									>
										<Download size={12} />
										<span>{grabbingGuid === rel.guid ? 'Grabbing...' : 'Grab'}</span>
									</button>
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		{/if}
	</div>
</ModalDialog>
