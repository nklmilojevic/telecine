<script lang="ts">
	import { onMount } from 'svelte';
	import { FolderSearch, FolderInput, CheckCircle2, AlertCircle, Loader2 } from '@lucide/svelte';
	import { api, ApiError } from '$lib/api';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		ManualImportReprocessResource,
		ManualImportResource,
		MovieResource
	} from '$lib/types';
	import { formatBytes } from '$lib/utils';
	import StatusPill from '$lib/components/StatusPill.svelte';

	interface EditableImportRow {
		item: ManualImportResource;
		selected: boolean;
		movieId: number;
	}

	let folderPath = $state('');
	let filterExisting = $state(true);
	let scanning = $state(false);
	let importing = $state(false);
	let scanError = $state('');
	let scannedOnce = $state(false);

	let movies = $state<MovieResource[]>([]);
	let rows = $state<EditableImportRow[]>([]);

	onMount(async () => {
		try {
			movies = await api.listMovies();
		} catch {
			// non-fatal
		}
	});

	async function handleScan(e: SubmitEvent) {
		e.preventDefault();
		const target = folderPath.trim();
		if (!target) return;
		scanning = true;
		scanError = '';
		scannedOnce = true;
		try {
			const items = await api.scanManualImport(target, filterExisting);
			rows = items.map((item) => ({
				item,
				selected: Boolean(item.movie?.id) && item.rejections.length === 0,
				movieId: item.movie?.id ?? 0
			}));
		} catch (err) {
			scanError = err instanceof ApiError ? err.message : 'Scan failed';
			rows = [];
		} finally {
			scanning = false;
		}
	}

	async function handleImport() {
		const chosen = rows.filter((r) => r.selected && r.movieId > 0);
		if (chosen.length === 0) return;

		importing = true;
		try {
			const payload: ManualImportReprocessResource[] = chosen.map((r) => ({
				id: r.item.id,
				path: r.item.path,
				movieId: r.movieId,
				quality: r.item.quality,
				languages: r.item.languages,
				releaseGroup: r.item.releaseGroup,
				downloadId: r.item.downloadId,
				customFormats: r.item.customFormats,
				customFormatScore: r.item.customFormatScore,
				indexerFlags: r.item.indexerFlags,
				rejections: []
			}));
			const result = await api.executeManualImport(payload);
			const rejected = result.filter((r) => r.rejections && r.rejections.length > 0);
			const importedCount = result.length - rejected.length;
			if (importedCount > 0) {
				toastStore.success(`Imported ${importedCount} file(s)`);
			}
			if (rejected.length > 0) {
				toastStore.warning(
					`${rejected.length} file(s) rejected`,
					rejected[0].rejections[0]?.reason
				);
			}
			// Refresh scan results
			if (folderPath.trim()) {
				const refreshed = await api.scanManualImport(folderPath.trim(), filterExisting);
				rows = refreshed.map((item) => ({
					item,
					selected: Boolean(item.movie?.id) && item.rejections.length === 0,
					movieId: item.movie?.id ?? 0
				}));
			}
		} catch (err) {
			toastStore.error('Manual import failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			importing = false;
		}
	}

	const selectedCount = $derived(rows.filter((r) => r.selected && r.movieId > 0).length);
</script>

<div class="space-y-6">
	<div>
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Manual import</h1>
		<p class="mt-1 text-sm text-[#8e96a6]">
			Scan a directory on disk, inspect parsed movie and quality matches, and import into your library.
		</p>
	</div>

	<form onsubmit={handleScan} class="space-y-3 rounded-xl border border-[#252936] bg-[#13151b] p-4">
		<div class="flex flex-col gap-3 sm:flex-row">
			<input
				type="text"
				bind:value={folderPath}
				required
				placeholder="/downloads/completed/Movie.Title.2024.2160p"
				class="flex-1 rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2.5 font-mono text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
			/>
			<button
				type="submit"
				disabled={scanning || !folderPath.trim()}
				class="inline-flex items-center justify-center gap-2 rounded-lg bg-[#e5a00d] px-5 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
			>
				{#if scanning}
					<Loader2 size={16} class="animate-spin" />
				{:else}
					<FolderSearch size={16} />
				{/if}
				<span>Scan folder</span>
			</button>
		</div>
		<label class="inline-flex items-center gap-2 text-[13px] text-[#8e96a6]">
			<input type="checkbox" bind:checked={filterExisting} class="accent-[#e5a00d]" />
			<span>Hide files already present in library</span>
		</label>
	</form>

	{#if scanError}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{scanError}
		</div>
	{:else if !scannedOnce}
		<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-16 text-center">
			<FolderInput size={28} class="text-[#61697a]" />
			<p class="mt-3 text-sm font-medium text-[#eef0f4]">Enter a folder path to inspect files</p>
			<p class="mt-1 text-[13px] text-[#8e96a6]">Telecine runs parser and MediaInfo checks before moving or hardlinking.</p>
		</div>
	{:else if rows.length === 0}
		<div class="rounded-xl border border-[#252936] bg-[#13151b] py-12 text-center text-sm text-[#8e96a6]">
			No importable video files found in <code class="font-mono text-[#eef0f4]">{folderPath}</code>.
		</div>
	{:else}
		<div class="space-y-4">
			<div class="flex items-center justify-between">
				<span class="text-[13px] text-[#8e96a6] tabular-nums">
					{rows.length} candidate file(s) · {selectedCount} ready to import
				</span>
				<button
					type="button"
					disabled={importing || selectedCount === 0}
					onclick={() => void handleImport()}
					class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
				>
					<FolderInput size={14} />
					<span>{importing ? 'Importing...' : `Import selected (${selectedCount})`}</span>
				</button>
			</div>

			<div class="overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b]">
				<table class="w-full min-w-[820px] border-collapse text-left text-[13px]">
					<thead class="border-b border-[#252936] bg-[#0f1116] text-[13px] font-medium text-[#8e96a6]">
						<tr>
							<th scope="col" class="px-3.5 py-3 font-semibold">Select</th>
							<th scope="col" class="px-3.5 py-3 font-semibold">File</th>
							<th scope="col" class="px-3.5 py-3 font-semibold">Matched movie</th>
							<th scope="col" class="px-3.5 py-3 font-semibold">Quality</th>
							<th scope="col" class="px-3.5 py-3 font-semibold">Size</th>
							<th scope="col" class="px-3.5 py-3 font-semibold">Status</th>
						</tr>
					</thead>
					<tbody class="divide-y divide-[#252936]/70">
						{#each rows as row (row.item.path)}
							<tr class="transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]/60">
								<td class="px-3.5 py-3">
									<input
										type="checkbox"
										bind:checked={row.selected}
										disabled={row.movieId <= 0}
										class="accent-[#e5a00d]"
									/>
								</td>
								<td class="max-w-xs px-3.5 py-3 font-mono text-[#eef0f4] break-all">
									{row.item.relativePath || row.item.name}
								</td>
								<td class="px-3.5 py-3">
									<select
										bind:value={row.movieId}
										class="w-full max-w-[240px] rounded-lg border border-[#252936] bg-[#0b0c0f] px-2.5 py-1.5 text-[13px] text-[#eef0f4]"
									>
										<option value={0}>Select movie</option>
										{#each movies as m (m.id)}
											<option value={m.id}>{m.title} ({m.year})</option>
										{/each}
									</select>
								</td>
								<td class="px-3.5 py-3 text-[#eef0f4]">
									{row.item.quality?.quality.name ?? 'Unknown'}
								</td>
								<td class="px-3.5 py-3 text-[#8e96a6] tabular-nums">
									{formatBytes(row.item.size)}
								</td>
								<td class="px-3.5 py-3">
									{#if row.item.rejections.length > 0 && row.movieId <= 0}
										<StatusPill tone="rose">
											<AlertCircle size={12} />
											{row.item.rejections[0].reason}
										</StatusPill>
									{:else if row.movieId > 0}
										<StatusPill tone="emerald">
											<CheckCircle2 size={12} />
											Ready
										</StatusPill>
									{:else}
										<StatusPill tone="amber">Select movie</StatusPill>
									{/if}
								</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</div>
		</div>
	{/if}
</div>
