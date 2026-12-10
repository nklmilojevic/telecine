<script lang="ts">
	import { Save, AlertCircle } from '@lucide/svelte';
	import { ApiError } from '$lib/api';
	import type { LanguageResource, QualityProfileResource } from '$lib/types';
	import ModalDialog from './ModalDialog.svelte';

	interface Props {
		open: boolean;
		schema: QualityProfileResource | null;
		editing: QualityProfileResource | null;
		languages: LanguageResource[];
		onclose: () => void;
		onsave: (profile: QualityProfileResource, isNew: boolean) => Promise<void>;
	}

	let { open, schema, editing, languages, onclose, onsave }: Props = $props();

	let draft = $state<QualityProfileResource | null>(null);
	let saving = $state(false);
	let error = $state('');

	$effect(() => {
		if (!open) return;
		error = '';
		const src = editing ?? schema;
		if (src) {
			const nextDraft = JSON.parse(JSON.stringify(src)) as QualityProfileResource;
			if (!editing) {
				nextDraft.name = '';
			}
			if (!nextDraft.language) {
				nextDraft.language = languages[0] ?? { id: 1, name: 'English' };
			}
			if (!Array.isArray(nextDraft.formatItems)) {
				nextDraft.formatItems = [];
			}
			draft = nextDraft;
		} else {
			draft = null;
		}
	});

	const allowedCutoffOptions = $derived.by(() => {
		if (!draft) return [];
		const opts: { id: number; label: string }[] = [];
		for (const item of draft.items) {
			if (!item.allowed) continue;
			if (item.quality) {
				opts.push({ id: item.quality.id, label: item.quality.name });
			} else if (item.id && item.name) {
				opts.push({ id: item.id, label: item.name });
			}
		}
		return opts;
	});

	async function handleSubmit(e: SubmitEvent) {
		e.preventDefault();
		if (!draft) return;
		saving = true;
		error = '';
		try {
			const payload = JSON.parse(JSON.stringify(draft)) as QualityProfileResource;
			if (
				allowedCutoffOptions.length > 0 &&
				!allowedCutoffOptions.some((opt) => opt.id === payload.cutoff)
			) {
				payload.cutoff = allowedCutoffOptions[0].id;
			}
			await onsave(payload, !editing);
			onclose();
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to save quality profile';
		} finally {
			saving = false;
		}
	}
</script>

<ModalDialog
	{open}
	size="lg"
	title={editing ? `Edit quality profile: ${editing.name}` : 'New quality profile'}
	subtitle="Define allowed qualities, upgrade cutoff, and Custom Format scoring thresholds."
	{onclose}
>
	{#if draft}
		<form id="qp-form" onsubmit={handleSubmit} class="space-y-5">
			<div class="grid gap-4 sm:grid-cols-2">
				<div>
					<label for="qp-name" class="block text-[13px] font-medium text-[#eef0f4]">Name</label>
					<input
						id="qp-name"
						type="text"
						bind:value={draft.name}
						required
						placeholder="HD Bluray + WEB"
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					/>
				</div>
				<div>
					<label for="qp-lang" class="block text-[13px] font-medium text-[#eef0f4]">Language</label>
					<select
						id="qp-lang"
						value={draft.language.id}
						onchange={(e) => {
							const id = Number(e.currentTarget.value);
							const found = languages.find((l) => l.id === id);
							if (draft && found) {
								draft.language = { id: found.id, name: found.name };
							}
						}}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					>
						{#each languages as lang (lang.id)}
							<option value={lang.id}>{lang.name}</option>
						{/each}
					</select>
				</div>
			</div>

			<div class="grid gap-4 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-4 sm:grid-cols-2">
				<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
					<input type="checkbox" bind:checked={draft.upgradeAllowed} class="accent-[#e5a00d]" />
					<span>Upgrades allowed</span>
				</label>
				<div>
					<label for="qp-cutoff" class="block text-[13px] font-medium text-[#8e96a6]">
						Upgrade until quality
					</label>
					<select
						id="qp-cutoff"
						bind:value={draft.cutoff}
						disabled={!draft.upgradeAllowed}
						class="mt-1 w-full rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 text-sm text-[#eef0f4] disabled:opacity-50"
					>
						{#each allowedCutoffOptions as opt (opt.id)}
							<option value={opt.id}>{opt.label}</option>
						{/each}
					</select>
				</div>
			</div>

			<div class="grid gap-3 sm:grid-cols-3">
				<div>
					<label for="qp-min-cf" class="block text-[13px] font-medium text-[#8e96a6]">
						Min CF score
					</label>
					<input
						id="qp-min-cf"
						type="number"
						bind:value={draft.minFormatScore}
						class="mt-1 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 text-sm text-[#eef0f4] tabular-nums"
					/>
				</div>
				<div>
					<label for="qp-cutoff-cf" class="block text-[13px] font-medium text-[#8e96a6]">
						Cutoff CF score
					</label>
					<input
						id="qp-cutoff-cf"
						type="number"
						bind:value={draft.cutoffFormatScore}
						class="mt-1 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 text-sm text-[#eef0f4] tabular-nums"
					/>
				</div>
				<div>
					<label for="qp-min-up-cf" class="block text-[13px] font-medium text-[#8e96a6]">
						Min upgrade CF score
					</label>
					<input
						id="qp-min-up-cf"
						type="number"
						bind:value={draft.minUpgradeFormatScore}
						class="mt-1 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 text-sm text-[#eef0f4] tabular-nums"
					/>
				</div>
			</div>

			<div>
				<p class="mb-2 text-[13px] font-semibold text-[#8e96a6]">
					Allowed qualities (lowest to highest priority)
				</p>
				<div class="grid max-h-56 grid-cols-2 gap-1.5 overflow-y-auto rounded-xl border border-[#252936] bg-[#0b0c0f]/70 p-3 sm:grid-cols-3">
					{#each draft.items as item, idx (item.quality?.id ?? item.id ?? idx)}
						{@const label = item.quality?.name ?? item.name ?? `Item ${idx}`}
						<label class="flex cursor-pointer items-center gap-2 rounded px-2 py-1 text-[13px] hover:bg-[#1a1d26]">
							<input type="checkbox" bind:checked={item.allowed} class="accent-[#e5a00d]" />
							<span class={item.allowed ? 'text-[#eef0f4]' : 'text-[#61697a]'}>{label}</span>
						</label>
					{/each}
				</div>
			</div>

			{#if draft.formatItems.length > 0}
				<div>
					<p class="mb-2 text-[13px] font-semibold text-[#8e96a6]">
						Custom format scores
					</p>
					<div class="max-h-48 divide-y divide-[#252936]/70 overflow-y-auto rounded-xl border border-[#252936] bg-[#0b0c0f]/70">
						{#each draft.formatItems as fi (fi.format)}
							<div class="flex items-center justify-between px-3 py-2 text-[13px]">
								<span class="text-[#eef0f4]">{fi.name}</span>
								<input
									type="number"
									bind:value={fi.score}
									class="w-24 rounded border border-[#252936] bg-[#13151b] px-2 py-1 text-right text-[13px] text-[#eef0f4] tabular-nums"
								/>
							</div>
						{/each}
					</div>
				</div>
			{/if}

			{#if error}
				<div class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[13px] text-rose-300">
					<AlertCircle size={14} class="mt-0.5 shrink-0" />
					<span>{error}</span>
				</div>
			{/if}
		</form>
	{/if}

	{#snippet footer()}
		<button
			type="button"
			onclick={onclose}
			class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4]"
		>
			Cancel
		</button>
		<button
			type="submit"
			form="qp-form"
			disabled={saving || !draft}
			class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			<Save size={14} />
			<span>{saving ? 'Saving...' : 'Save profile'}</span>
		</button>
	{/snippet}
</ModalDialog>
