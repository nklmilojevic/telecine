<script lang="ts">
	import { FlaskConical, CheckCircle2, AlertCircle, Save } from '@lucide/svelte';
	import type {
		DownloadClientResource,
		FieldValue,
		IndexerResource,
		NotificationResource
	} from '$lib/types';
	import { ApiError } from '$lib/api';
	import ModalDialog from './ModalDialog.svelte';

	export type ProviderKind = 'indexer' | 'downloadclient' | 'notification';
	export type AnyProvider = IndexerResource | DownloadClientResource | NotificationResource;

	interface Props {
		open: boolean;
		kind: ProviderKind;
		schemas: AnyProvider[];
		editing: AnyProvider | null;
		onclose: () => void;
		onsave: (item: AnyProvider, isNew: boolean) => Promise<void>;
		ontest: (item: AnyProvider) => Promise<void>;
	}

	let { open, kind, schemas, editing, onclose, onsave, ontest }: Props = $props();

	let selectedImpl = $state('');
	let draft = $state<AnyProvider | null>(null);
	let showAdvanced = $state(false);
	let testing = $state(false);
	let testSuccess = $state('');
	let testError = $state('');
	let saving = $state(false);
	let saveError = $state('');

	function cloneProvider<T extends AnyProvider>(p: T): T {
		return JSON.parse(JSON.stringify(p)) as T;
	}

	$effect(() => {
		if (!open) return;
		testSuccess = '';
		testError = '';
		saveError = '';
		if (editing) {
			draft = cloneProvider(editing);
			selectedImpl = editing.implementation;
		} else if (schemas.length > 0) {
			const base = cloneProvider(schemas[0]);
			base.name = base.implementationName;
			draft = base;
			selectedImpl = base.implementation;
		} else {
			draft = null;
			selectedImpl = '';
		}
	});

	function handleImplementationChange(impl: string) {
		selectedImpl = impl;
		const schema = schemas.find((s) => s.implementation === impl);
		if (!schema) return;
		const next = cloneProvider(schema);
		if (!next.name) {
			next.name = next.implementationName;
		}
		draft = next;
		testSuccess = '';
		testError = '';
	}

	function setFieldValue(idx: number, val: FieldValue) {
		if (!draft) return;
		draft.fields[idx].value = val;
	}

	function parseNumberArrayText(raw: string): number[] {
		return raw
			.split(',')
			.map((s) => Number(s.trim()))
			.filter((n) => Number.isFinite(n) && n > 0);
	}

	function formatArrayValue(val: FieldValue): string {
		if (Array.isArray(val)) return val.join(', ');
		if (typeof val === 'string') return val;
		return '';
	}

	function isIndexer(p: AnyProvider): p is IndexerResource {
		return kind === 'indexer';
	}
	function isDownloadClient(p: AnyProvider): p is DownloadClientResource {
		return kind === 'downloadclient';
	}
	function isNotification(p: AnyProvider): p is NotificationResource {
		return kind === 'notification';
	}

	async function runTest() {
		if (!draft) return;
		testing = true;
		testSuccess = '';
		testError = '';
		try {
			await ontest(draft);
			testSuccess = 'Connection test succeeded.';
		} catch (err) {
			testError = err instanceof ApiError ? err.message : 'Connection test failed';
		} finally {
			testing = false;
		}
	}

	async function runSave(e: SubmitEvent) {
		e.preventDefault();
		if (!draft) return;
		saving = true;
		saveError = '';
		try {
			await onsave(draft, !editing);
			onclose();
		} catch (err) {
			saveError = err instanceof ApiError ? err.message : 'Failed to save provider';
		} finally {
			saving = false;
		}
	}

	const kindTitle = $derived(
		kind === 'indexer' ? 'Indexer' : kind === 'downloadclient' ? 'Download Client' : 'Notification'
	);

	const visibleFields = $derived.by(() => {
		if (!draft) return [];
		return draft.fields
			.map((field, index) => ({ field, index }))
			.filter(({ field }) => showAdvanced || !field.advanced);
	});
</script>

<ModalDialog
	{open}
	size="lg"
	title={editing ? `Edit ${kindTitle}: ${editing.name}` : `Add ${kindTitle}`}
	subtitle="Configure provider credentials and options via Telecine's ThingiProvider schema."
	{onclose}
>
	{#if draft}
		<form id="provider-editor-form" onsubmit={runSave} class="space-y-5">
			<div class="grid gap-4 sm:grid-cols-2">
				{#if !editing}
					<div>
						<label for="provider-impl" class="block text-[13px] font-medium text-[#eef0f4]">
							Implementation
						</label>
						<select
							id="provider-impl"
							value={selectedImpl}
							onchange={(e) => handleImplementationChange(e.currentTarget.value)}
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
						>
							{#each schemas as s (s.implementation)}
								<option value={s.implementation}>{s.implementationName || s.implementation}</option>
							{/each}
						</select>
					</div>
				{/if}

				<div class={editing ? 'sm:col-span-2' : ''}>
					<label for="provider-name" class="block text-[13px] font-medium text-[#eef0f4]">
						Name
					</label>
					<input
						id="provider-name"
						type="text"
						bind:value={draft.name}
						required
						placeholder={`My ${kindTitle}`}
						class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					/>
				</div>
			</div>

			{#if isIndexer(draft)}
				<div class="grid gap-3 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-3.5 sm:grid-cols-4">
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={draft.enableRss} class="accent-[#e5a00d]" />
						<span>Enable RSS</span>
					</label>
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={draft.enableAutomaticSearch} class="accent-[#e5a00d]" />
						<span>Auto search</span>
					</label>
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={draft.enableInteractiveSearch} class="accent-[#e5a00d]" />
						<span>Interactive</span>
					</label>
					<div class="flex items-center gap-2">
						<label for="indexer-prio" class="text-[13px] text-[#8e96a6]">Priority</label>
						<input
							id="indexer-prio"
							type="number"
							min="1"
							max="50"
							bind:value={draft.priority}
							class="w-20 rounded border border-[#252936] bg-[#13151b] px-2 py-1 text-[13px] text-[#eef0f4] tabular-nums"
						/>
					</div>
				</div>
			{:else if isDownloadClient(draft)}
				<div class="grid gap-3 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-3.5 sm:grid-cols-4">
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={draft.enable} class="accent-[#e5a00d]" />
						<span>Enabled</span>
					</label>
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={draft.removeCompletedDownloads} class="accent-[#e5a00d]" />
						<span>Remove completed</span>
					</label>
					<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
						<input type="checkbox" bind:checked={draft.removeFailedDownloads} class="accent-[#e5a00d]" />
						<span>Remove failed</span>
					</label>
					<div class="flex items-center gap-2">
						<label for="dl-prio" class="text-[13px] text-[#8e96a6]">Priority</label>
						<input
							id="dl-prio"
							type="number"
							min="1"
							max="50"
							bind:value={draft.priority}
							class="w-20 rounded border border-[#252936] bg-[#13151b] px-2 py-1 text-[13px] text-[#eef0f4] tabular-nums"
						/>
					</div>
				</div>
			{:else if isNotification(draft)}
				<div class="space-y-2 rounded-xl border border-[#252936] bg-[#0b0c0f]/60 p-3.5">
					<p class="text-[13px] font-semibold text-[#8e96a6]">
						Notification triggers
					</p>
					<div class="grid grid-cols-2 gap-2.5 sm:grid-cols-3">
						{#if draft.supportsOnGrab}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={draft.onGrab} class="accent-[#e5a00d]" />
								<span>On grab</span>
							</label>
						{/if}
						{#if draft.supportsOnDownload}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={draft.onDownload} class="accent-[#e5a00d]" />
								<span>On import</span>
							</label>
						{/if}
						{#if draft.supportsOnUpgrade}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={draft.onUpgrade} class="accent-[#e5a00d]" />
								<span>On upgrade</span>
							</label>
						{/if}
						{#if draft.supportsOnRename}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={draft.onRename} class="accent-[#e5a00d]" />
								<span>On rename</span>
							</label>
						{/if}
						{#if draft.supportsOnMovieAdded}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={draft.onMovieAdded} class="accent-[#e5a00d]" />
								<span>On movie added</span>
							</label>
						{/if}
						{#if draft.supportsOnHealthIssue}
							<label class="flex items-center gap-2 text-[13px] text-[#eef0f4]">
								<input type="checkbox" bind:checked={draft.onHealthIssue} class="accent-[#e5a00d]" />
								<span>On health issue</span>
							</label>
						{/if}
					</div>
				</div>
			{/if}

			<div class="flex items-center justify-between border-b border-[#252936] pb-2">
				<span class="text-[13px] font-semibold text-[#8e96a6]">
					Provider settings
				</span>
				<label class="flex cursor-pointer items-center gap-2 text-[13px] text-[#8e96a6]">
					<input type="checkbox" bind:checked={showAdvanced} class="accent-[#e5a00d]" />
					<span>Show advanced</span>
				</label>
			</div>

			<div class="grid gap-4 sm:grid-cols-2">
				{#each visibleFields as { field, index } (field.name)}
					{@const isWide =
						field.type === 'keyValueList' ||
						field.type === 'path' ||
						field.type === 'filePath' ||
						field.type === 'url' ||
						(field.type === 'select' && Array.isArray(field.value))}
					<div class={isWide ? 'sm:col-span-2' : ''}>
						{#if field.type === 'checkbox'}
							<label class="flex items-center gap-2.5 pt-2 text-sm text-[#eef0f4]">
								<input
									type="checkbox"
									checked={Boolean(field.value)}
									onchange={(e) => setFieldValue(index, e.currentTarget.checked)}
									class="accent-[#e5a00d]"
								/>
								<span>{field.label || field.name}</span>
							</label>
						{:else}
							<label for={`field-${field.name}`} class="block text-[13px] font-medium text-[#eef0f4]">
								{field.label || field.name}
								{#if field.unit}
									<span class="ml-1 font-normal text-[#61697a]">({field.unit})</span>
								{/if}
							</label>

							{#if field.type === 'select' && Array.isArray(field.value)}
								{#if field.selectOptions && field.selectOptions.length > 0}
									<div class="mt-1.5 flex max-h-32 flex-wrap gap-1.5 overflow-y-auto rounded-lg border border-[#252936] bg-[#0b0c0f] p-2">
										{#each field.selectOptions as opt (opt.value)}
											{@const arr = Array.isArray(field.value) ? (field.value as number[]) : []}
											{@const optNum = Number(opt.value)}
											{@const active = typeof opt.value === 'number' && arr.includes(opt.value)}
											<button
												type="button"
												onclick={() => {
													const next = active
														? arr.filter((v) => v !== optNum)
														: [...arr, optNum];
													setFieldValue(index, next);
												}}
												class={`rounded border px-2 py-0.5 text-[13px] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
													active
														? 'border-[#e5a00d]/50 bg-[#e5a00d]/15 text-[#f5b82e]'
														: 'border-[#252936] bg-[#13151b] text-[#8e96a6] hover:text-[#eef0f4]'
												}`}
											>
												{opt.name}
											</button>
										{/each}
									</div>
								{:else}
									<input
										id={`field-${field.name}`}
										type="text"
										value={formatArrayValue(field.value)}
										onchange={(e) => setFieldValue(index, parseNumberArrayText(e.currentTarget.value))}
										placeholder="2000, 2030, 2040, 2045"
										class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
									/>
								{/if}
							{:else if field.type === 'select' && field.selectOptions?.length}
								<select
									id={`field-${field.name}`}
									value={String(field.value ?? '')}
									onchange={(e) => {
										const raw = e.currentTarget.value;
										const matched = field.selectOptions?.find((o) => String(o.value) === raw);
										setFieldValue(index, matched ? matched.value : raw);
									}}
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								>
									{#each field.selectOptions as opt (opt.value)}
										<option value={String(opt.value)}>{opt.name}</option>
									{/each}
								</select>
							{:else if field.type === 'number'}
								<input
									id={`field-${field.name}`}
									type="number"
									step={field.isFloat ? 'any' : '1'}
									value={field.value ?? ''}
									oninput={(e) => {
										const v = e.currentTarget.value;
										setFieldValue(index, v === '' ? null : Number(v));
									}}
									placeholder={field.placeholder}
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] tabular-nums focus:border-[#e5a00d] focus:outline-none"
								/>
							{:else if field.type === 'password' || field.privacy === 'password' || field.privacy === 'apiKey'}
								<input
									id={`field-${field.name}`}
									type="password"
									value={typeof field.value === 'string' ? field.value : String(field.value ?? '')}
									oninput={(e) => setFieldValue(index, e.currentTarget.value)}
									placeholder={field.placeholder}
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								/>
							{:else if field.type === 'tag'}
								<input
									id={`field-${field.name}`}
									type="text"
									value={formatArrayValue(field.value)}
									onchange={(e) =>
										setFieldValue(
											index,
											e.currentTarget.value
												.split(',')
												.map((s) => s.trim())
												.filter(Boolean)
										)}
									placeholder="tag1, tag2"
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								/>
							{:else}
								<input
									id={`field-${field.name}`}
									type="text"
									value={field.value === null || field.value === undefined ? '' : String(field.value)}
									oninput={(e) => setFieldValue(index, e.currentTarget.value)}
									placeholder={field.placeholder}
									class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								/>
							{/if}
						{/if}

						{#if field.helpText}
							<p class="mt-1 text-[13px] text-[#61697a]">{field.helpText}</p>
						{/if}
					</div>
				{/each}
			</div>

			{#if testSuccess}
				<div class="flex items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-[13px] text-emerald-300">
					<CheckCircle2 size={14} />
					<span>{testSuccess}</span>
				</div>
			{/if}
			{#if testError || saveError}
				<div class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-[13px] text-rose-300">
					<AlertCircle size={14} class="mt-0.5 shrink-0" />
					<span>{saveError || testError}</span>
				</div>
			{/if}
		</form>
	{/if}

	{#snippet footer()}
		<button
			type="button"
			onclick={() => void runTest()}
			disabled={testing || saving || !draft}
			class="mr-auto inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3.5 py-2 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a] hover:bg-[#212531] disabled:opacity-50"
		>
			<FlaskConical size={14} />
			<span>{testing ? 'Testing...' : 'Test connection'}</span>
		</button>
		<button
			type="button"
			onclick={onclose}
			class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#eef0f4]"
		>
			Cancel
		</button>
		<button
			type="submit"
			form="provider-editor-form"
			disabled={saving || !draft}
			class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			<Save size={14} />
			<span>{saving ? 'Saving...' : 'Save'}</span>
		</button>
	{/snippet}
</ModalDialog>
