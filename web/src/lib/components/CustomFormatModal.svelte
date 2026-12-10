<script lang="ts">
	import { Plus, Trash2, Save, Code2, AlertCircle } from '@lucide/svelte';
	import { ApiError } from '$lib/api';
	import type {
		CustomFormatResource,
		CustomFormatSpecificationSchema
	} from '$lib/types';
	import { normalizeCustomFormatDraft } from '$lib/utils';
	import ModalDialog from './ModalDialog.svelte';

	interface Props {
		open: boolean;
		schemas: CustomFormatSpecificationSchema[];
		schemaError?: string;
		editing: CustomFormatResource | null;
		onclose: () => void;
		onsave: (cf: CustomFormatResource, isNew: boolean) => Promise<void>;
	}

	let { open, schemas, schemaError = '', editing, onclose, onsave }: Props = $props();

	let draft = $state<CustomFormatResource>({
		id: 0,
		name: '',
		includeCustomFormatWhenRenaming: false,
		specifications: []
	});
	let jsonMode = $state(false);
	let rawJson = $state('');
	let selectedSpecImpl = $state('');
	let saving = $state(false);
	let error = $state('');

	$effect(() => {
		if (!open) return;
		error = '';
		jsonMode = false;
		const baseDraft: CustomFormatResource = editing
			? (JSON.parse(JSON.stringify(editing)) as CustomFormatResource)
			: {
					id: 0,
					name: '',
					includeCustomFormatWhenRenaming: false,
					specifications: []
				};
		let nextDraft = baseDraft;
		try {
			nextDraft = normalizeCustomFormatDraft(baseDraft, schemas);
		} catch (err) {
			error = err instanceof Error ? err.message : 'Invalid custom format specification';
		}
		draft = nextDraft;
		rawJson = JSON.stringify(nextDraft, null, 2);
		selectedSpecImpl = schemas[0]?.implementation ?? '';
	});

	function addSpecFromSchema() {
		if (schemaError || schemas.length === 0) return;
		const tmpl = schemas.find((s) => s.implementation === selectedSpecImpl);
		if (!tmpl) return;
		const copy = JSON.parse(JSON.stringify(tmpl)) as CustomFormatSpecificationSchema;
		copy.name = copy.name || copy.implementationName;
		draft.specifications = [...draft.specifications, copy];
	}

	function removeSpec(index: number) {
		draft.specifications = draft.specifications.filter((_, i) => i !== index);
	}

	function toggleJsonMode() {
		error = '';
		if (!jsonMode) {
			rawJson = JSON.stringify(draft, null, 2);
			jsonMode = true;
		} else {
			try {
				const parsed: unknown = JSON.parse(rawJson);
				draft = normalizeCustomFormatDraft(parsed, schemas);
				jsonMode = false;
			} catch (err) {
				error = err instanceof Error ? err.message : 'Invalid JSON';
			}
		}
	}

	async function handleSubmit(e: SubmitEvent) {
		e.preventDefault();
		saving = true;
		error = '';
		try {
			let payload = draft;
			if (jsonMode) {
				const parsed: unknown = JSON.parse(rawJson);
				payload = normalizeCustomFormatDraft(parsed, schemas);
				if (editing) payload.id = editing.id;
			}
			await onsave(payload, !editing);
			onclose();
		} catch (err) {
			error = err instanceof ApiError || err instanceof Error ? err.message : 'Failed to save Custom Format';
		} finally {
			saving = false;
		}
	}
</script>

<ModalDialog
	{open}
	size="lg"
	title={editing ? `Edit custom format: ${editing.name}` : 'New custom format'}
	subtitle="Compose TRaSH-compatible specifications or paste/inspect Custom Format JSON."
	{onclose}
>
	<form id="cf-form" onsubmit={handleSubmit} class="space-y-4">
		<div class="flex items-center justify-between">
			<span class="text-[13px] text-[#8e96a6] tabular-nums">
				{draft.specifications.length} specification(s)
			</span>
			<button
				type="button"
				onclick={toggleJsonMode}
				class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-2.5 py-1 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
			>
				<Code2 size={13} />
				<span>{jsonMode ? 'Visual editor' : 'Inspect / edit JSON'}</span>
			</button>
		</div>

		{#if jsonMode}
			<textarea
				bind:value={rawJson}
				rows={16}
				spellcheck="false"
				class="w-full rounded-xl border border-[#252936] bg-[#0b0c0f] p-3 font-mono text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
			></textarea>
		{:else}
			<div class="grid gap-4 sm:grid-cols-2">
				<div>
					<label for="cf-name" class="block text-[13px] font-medium text-[#eef0f4]">Name</label>
					<input
						id="cf-name"
						type="text"
						bind:value={draft.name}
						required
						placeholder="DV HDR10"
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					/>
				</div>
				<div class="flex items-end pb-2">
					<label class="flex items-center gap-2 text-sm text-[#eef0f4]">
						<input
							type="checkbox"
							bind:checked={draft.includeCustomFormatWhenRenaming}
							class="accent-[#e5a00d]"
						/>
						<span>Include custom format when renaming</span>
					</label>
				</div>
			</div>

			{#if schemaError || schemas.length === 0}
				<div class="flex items-start gap-2 rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2.5 text-[13px] text-rose-300">
					<AlertCircle size={14} class="mt-0.5 shrink-0" />
					<span>
						{schemaError || 'Specification schemas are unavailable. Reload Settings before adding conditions.'}
					</span>
				</div>
			{/if}

			<div class="flex flex-wrap items-center gap-2 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-3">
				<select
					bind:value={selectedSpecImpl}
					disabled={Boolean(schemaError) || schemas.length === 0}
					class="flex-1 rounded-lg border border-[#252936] bg-[#13151b] px-3 py-1.5 text-[13px] text-[#eef0f4] disabled:opacity-50"
				>
					{#if schemas.length === 0}
						<option value="">Schema unavailable</option>
					{:else}
						{#each schemas as sc (sc.implementation)}
							<option value={sc.implementation}>{sc.implementationName}</option>
						{/each}
					{/if}
				</select>
				<button
					type="button"
					onclick={addSpecFromSchema}
					disabled={Boolean(schemaError) || schemas.length === 0 || !selectedSpecImpl}
					class="inline-flex items-center gap-1 rounded-lg border border-[#e5a00d]/40 bg-[#e5a00d]/15 px-3 py-1.5 text-[13px] font-medium text-[#f5b82e] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#e5a00d]/25 disabled:cursor-not-allowed disabled:opacity-50"
				>
					<Plus size={13} />
					<span>Add condition</span>
				</button>
			</div>

			<div class="space-y-3">
				{#each draft.specifications as spec, sIdx (sIdx)}
					<div class="rounded-xl border border-[#252936] bg-[#0b0c0f]/70 p-4">
						<div class="flex flex-wrap items-center justify-between gap-2">
							<div class="flex items-center gap-2">
								<span class="text-[13px] font-medium text-[#e5a00d]">
									{spec.implementationName}
								</span>
								<input
									type="text"
									bind:value={spec.name}
									placeholder="Condition name"
									required
									class="rounded border border-[#252936] bg-[#13151b] px-2.5 py-1 text-[13px] text-[#eef0f4]"
								/>
							</div>
							<div class="flex items-center gap-3">
								<label class="flex items-center gap-1.5 text-[13px] text-[#8e96a6]">
									<input type="checkbox" bind:checked={spec.negate} class="accent-[#e5a00d]" />
									<span>Negate</span>
								</label>
								<label class="flex items-center gap-1.5 text-[13px] text-[#8e96a6]">
									<input type="checkbox" bind:checked={spec.required} class="accent-[#e5a00d]" />
									<span>Required</span>
								</label>
								<button
									type="button"
									onclick={() => removeSpec(sIdx)}
									aria-label="Remove condition"
									class="rounded p-1 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/15 hover:text-rose-300"
								>
									<Trash2 size={14} />
								</button>
							</div>
						</div>

						<div class="mt-3 grid gap-3 sm:grid-cols-2">
							{#each spec.fields as field (field.name)}
								{@const fieldId = `cf-spec-${sIdx}-${field.name}`}
								<div>
									{#if field.type === 'checkbox'}
										<label for={fieldId} class="mt-5 flex items-center gap-2 text-[13px] text-[#eef0f4]">
											<input
												id={fieldId}
												type="checkbox"
												checked={field.value === true}
												onchange={(e) => {
													field.value = e.currentTarget.checked;
												}}
												class="accent-[#e5a00d]"
											/>
											<span>{field.label || field.name}</span>
										</label>
									{:else}
										<label for={fieldId} class="block text-[13px] text-[#8e96a6]">
											{field.label || field.name}
										</label>
										{#if field.selectOptions && field.selectOptions.length > 0}
											<select
												id={fieldId}
												value={String(field.value ?? '')}
												onchange={(e) => {
													const num = Number(e.currentTarget.value);
													field.value = Number.isNaN(num) ? e.currentTarget.value : num;
												}}
												class="mt-1 w-full rounded border border-[#252936] bg-[#13151b] px-2.5 py-1.5 text-[13px] text-[#eef0f4]"
											>
												{#each field.selectOptions as opt (opt.value)}
													<option value={String(opt.value)}>{opt.name}</option>
												{/each}
											</select>
										{:else if field.type === 'number'}
											<input
												id={fieldId}
												type="number"
												step={field.isFloat ? 'any' : '1'}
												value={field.value ?? ''}
												oninput={(e) => {
													const raw = e.currentTarget.value;
													field.value = raw === '' ? null : Number(raw);
												}}
												class="mt-1 w-full rounded border border-[#252936] bg-[#13151b] px-2.5 py-1.5 text-[13px] text-[#eef0f4]"
											/>
										{:else}
											<input
												id={fieldId}
												type="text"
												value={field.value ?? ''}
												oninput={(e) => {
													field.value = e.currentTarget.value;
												}}
												class="mt-1 w-full rounded border border-[#252936] bg-[#13151b] px-2.5 py-1.5 text-[13px] text-[#eef0f4]"
											/>
										{/if}
									{/if}
								</div>
							{/each}
						</div>
					</div>
				{/each}
			</div>
		{/if}

		{#if error}
			<div class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[13px] text-rose-300">
				<AlertCircle size={14} class="mt-0.5 shrink-0" />
				<span>{error}</span>
			</div>
		{/if}
	</form>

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
			form="cf-form"
			disabled={saving}
			class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			<Save size={14} />
			<span>{saving ? 'Saving...' : 'Save custom format'}</span>
		</button>
	{/snippet}
</ModalDialog>
