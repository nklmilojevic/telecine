<script lang="ts">
	import { onMount } from 'svelte';
	import {
		Captions,
		CheckCircle2,
		AlertTriangle,
		Plus,
		Pencil,
		Trash2,
		Save,
		FlaskConical
	} from '@lucide/svelte';
	import { subtitlesApi } from '$lib/api/subtitles';
	import { ApiError } from '$lib/api';
	import { toastStore } from '$lib/toast.svelte';
	import ModalDialog from './ModalDialog.svelte';
	import type {
		SubtitleLanguageInfo,
		SubtitleLanguageItem,
		SubtitleProfileResource,
		SubtitleProviderKind,
		SubtitleProviderResource,
		SubtitleSettingsResource
	} from '$lib/types';

	let loading = $state(true);
	let savingSettings = $state(false);
	let savingProvider = $state<SubtitleProviderKind | ''>('');
	let testingProvider = $state<SubtitleProviderKind | ''>('');

	let config = $state<SubtitleSettingsResource>({
		autoSearchOnImport: true,
		defaultMovieProfileId: 0,
		defaultSeriesProfileId: 0,
		minScoreMovie: 50,
		minScoreEpisode: 50,
		utf8Encode: true,
		stripHearingImpaired: false,
		useEmbeddedSubtitles: true,
		ignoreEmbeddedForced: false,
		singleLanguageNoSuffix: false
	});
	let profiles = $state<SubtitleProfileResource[]>([]);
	let providers = $state<SubtitleProviderResource[]>([]);
	let languages = $state<SubtitleLanguageInfo[]>([]);

	// Editable OpenSubtitles fields
	let osEnabled = $state(false);
	let osPriority = $state(1);
	let osApiKey = $state('');
	let osUsername = $state('');
	let osPassword = $state('');
	let osUseHash = $state(true);
	let osIncludeAi = $state(false);
	let osIncludeMachine = $state(false);

	// Editable Gestdown & TVSubtitles fields
	let gdEnabled = $state(true);
	let gdPriority = $state(2);
	let tvEnabled = $state(true);
	let tvPriority = $state(3);

	let testStatus = $state<Record<string, { ok: boolean; msg: string }>>({});

	// Profile modal state
	let profileModalOpen = $state(false);
	let editingProfileId = $state<number | null>(null);
	let profName = $state('');
	let profItems = $state<SubtitleLanguageItem[]>([]);
	let profCutoff = $state('');
	let profMustContain = $state('');
	let profMustNotContain = $state('');
	let newLangCode = $state('en');
	let savingProfile = $state(false);

	onMount(() => {
		void loadAll();
	});

	async function loadAll() {
		loading = true;
		try {
			const [cfg, profs, provs, langs] = await Promise.all([
				subtitlesApi.getConfig(),
				subtitlesApi.listProfiles(),
				subtitlesApi.listProviders(),
				subtitlesApi.listLanguages()
			]);
			config = cfg;
			profiles = profs;
			providers = provs;
			languages = langs;
			hydrateProviderFields(provs);
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to load subtitle settings');
		} finally {
			loading = false;
		}
	}

	function hydrateProviderFields(list: SubtitleProviderResource[]) {
		for (const p of list) {
			const s = p.settings || {};
			if (p.kind === 'opensubtitlescom') {
				osEnabled = p.enabled;
				osPriority = p.priority || 1;
				osApiKey = String(s.apiKey ?? '');
				osUsername = String(s.username ?? '');
				osPassword = String(s.password ?? '');
				osUseHash = Boolean(s.useHash ?? true);
				osIncludeAi = Boolean(s.includeAiTranslated ?? false);
				osIncludeMachine = Boolean(s.includeMachineTranslated ?? false);
			} else if (p.kind === 'gestdown') {
				gdEnabled = p.enabled;
				gdPriority = p.priority || 2;
			} else if (p.kind === 'tvsubtitles') {
				tvEnabled = p.enabled;
				tvPriority = p.priority || 3;
			}
		}
	}

	function buildProviderPayload(kind: SubtitleProviderKind) {
		if (kind === 'opensubtitlescom') {
			return {
				enabled: osEnabled,
				priority: osPriority,
				settings: {
					apiKey: osApiKey.trim(),
					username: osUsername.trim(),
					password: osPassword,
					useHash: osUseHash,
					includeAiTranslated: osIncludeAi,
					includeMachineTranslated: osIncludeMachine
				}
			};
		}
		if (kind === 'gestdown') {
			return { enabled: gdEnabled, priority: gdPriority, settings: {} };
		}
		return { enabled: tvEnabled, priority: tvPriority, settings: {} };
	}

	async function saveProvider(kind: SubtitleProviderKind) {
		savingProvider = kind;
		try {
			const payload = buildProviderPayload(kind);
			const updated = await subtitlesApi.updateProvider(kind, payload);
			providers = providers.map((p) => (p.kind === kind ? updated : p));
			hydrateProviderFields(providers);
			toastStore.success(`Saved ${updated.name}`);
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to save provider');
		} finally {
			savingProvider = '';
		}
	}

	async function testProvider(kind: SubtitleProviderKind) {
		testingProvider = kind;
		try {
			const payload = buildProviderPayload(kind);
			const res = await subtitlesApi.testProvider(kind, payload.settings);
			testStatus = { ...testStatus, [kind]: { ok: res.isValid, msg: res.message } };
			if (res.isValid) {
				toastStore.success(`${kind}: ${res.message}`);
			} else {
				toastStore.error(`${kind}: ${res.message}`);
			}
		} catch (err) {
			const msg = err instanceof ApiError ? err.message : 'Provider test failed';
			testStatus = { ...testStatus, [kind]: { ok: false, msg } };
			toastStore.error(msg);
		} finally {
			testingProvider = '';
		}
	}

	async function saveGeneralSettings() {
		savingSettings = true;
		try {
			config = await subtitlesApi.saveConfig(config);
			toastStore.success('Subtitle settings saved');
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to save subtitle settings');
		} finally {
			savingSettings = false;
		}
	}

	function openCreateProfile() {
		editingProfileId = null;
		profName = '';
		profItems = [{ code2: 'en', name: 'English', forced: false, hi: false }];
		profCutoff = '';
		profMustContain = '';
		profMustNotContain = '';
		profileModalOpen = true;
	}

	function openEditProfile(prof: SubtitleProfileResource) {
		editingProfileId = prof.id;
		profName = prof.name;
		profItems = prof.items.map((i) => ({ ...i }));
		profCutoff = prof.cutoffCode2 || '';
		profMustContain = (prof.mustContain || []).join(', ');
		profMustNotContain = (prof.mustNotContain || []).join(', ');
		profileModalOpen = true;
	}

	const cutoffOptions = $derived.by(() => {
		const unique: SubtitleLanguageItem[] = [];
		for (const item of profItems) {
			if (!unique.some((existing) => existing.code2 === item.code2)) {
				unique.push(item);
			}
		}
		return unique;
	});

	function deduplicateLanguageItems(items: SubtitleLanguageItem[]): SubtitleLanguageItem[] {
		const unique: SubtitleLanguageItem[] = [];
		for (const item of items) {
			if (
				!unique.some(
					(existing) =>
						existing.code2 === item.code2 &&
						existing.forced === item.forced &&
						existing.hi === item.hi
				)
			) {
				unique.push(item);
			}
		}
		return unique;
	}

	function addLanguageItem() {
		const info = languages.find((l) => l.code2 === newLangCode);
		const label = info?.name ?? newLangCode.toUpperCase();
		profItems = [
			...profItems,
			{
				code2: newLangCode,
				name: label,
				forced: false,
				hi: false
			}
		];
	}

	function removeLanguageItem(idx: number) {
		profItems = profItems.filter((_, i) => i !== idx);
	}

	async function saveProfile() {
		const uniqueItems = deduplicateLanguageItems(profItems);
		if (!profName.trim() || uniqueItems.length === 0) {
			toastStore.error('Profile name and at least one language are required');
			return;
		}
		savingProfile = true;
		try {
			const payload = {
				name: profName.trim(),
				items: uniqueItems,
				cutoffCode2: profCutoff,
				mustContain: profMustContain
					.split(',')
					.map((s) => s.trim())
					.filter(Boolean),
				mustNotContain: profMustNotContain
					.split(',')
					.map((s) => s.trim())
					.filter(Boolean)
			};
			if (editingProfileId !== null) {
				const updated = await subtitlesApi.updateProfile(editingProfileId, payload);
				profiles = profiles.map((p) => (p.id === updated.id ? updated : p));
				toastStore.success(`Updated "${updated.name}"`);
			} else {
				const created = await subtitlesApi.createProfile(payload);
				profiles = [...profiles, created];
				toastStore.success(`Created "${created.name}"`);
			}
			profileModalOpen = false;
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to save profile');
		} finally {
			savingProfile = false;
		}
	}

	async function deleteProfile(prof: SubtitleProfileResource) {
		try {
			await subtitlesApi.deleteProfile(prof.id);
			profiles = profiles.filter((p) => p.id !== prof.id);
			toastStore.success(`Deleted "${prof.name}"`);
		} catch (err) {
			toastStore.error(err instanceof ApiError ? err.message : 'Failed to delete profile');
		}
	}
</script>

{#if loading}
	<div class="space-y-4 animate-pulse">
		<div class="h-44 rounded-2xl border border-[#252936] bg-[#13151b]"></div>
		<div class="h-44 rounded-2xl border border-[#252936] bg-[#13151b]"></div>
	</div>
{:else}
	<div class="space-y-6">
		<!-- Subtitle Providers -->
		<section class="rounded-2xl border border-[#252936] bg-[#13151b] p-6">
			<div class="mb-5">
				<h2 class="text-base font-semibold text-[#eef0f4]">Subtitle Providers</h2>
				<p class="mt-0.5 text-[13px] text-[#8e96a6]">
					Configure OpenSubtitles.com, Gestdown (Addic7ed proxy), and TVSubtitles.
				</p>
			</div>

			<div class="grid gap-4 lg:grid-cols-3">
				<!-- OpenSubtitles.com -->
				<div class="flex flex-col justify-between gap-4 rounded-xl border border-[#252936] bg-[#0f1116] p-4">
					<div class="space-y-3">
						<div class="flex items-start justify-between gap-2">
							<div>
								<h3 class="text-[14px] font-semibold text-[#eef0f4]">OpenSubtitles.com</h3>
								<p class="mt-0.5 text-[12px] text-[#8e96a6]">Movies & TV · REST API v1 + Hash matching</p>
							</div>
							<label class="inline-flex cursor-pointer items-center gap-1.5 text-[12px] text-[#c3c8d4]">
								<input type="checkbox" bind:checked={osEnabled} class="accent-[#e5a00d]" />
								<span>Enabled</span>
							</label>
						</div>

						<div class="space-y-2.5">
							<label class="block">
								<span class="mb-1 block text-[11px] font-medium text-[#8e96a6]">API Key</span>
								<input
									type="password"
									bind:value={osApiKey}
									placeholder="Paste OpenSubtitles.com API key"
									class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
								/>
							</label>
							<div class="grid grid-cols-2 gap-2">
								<label class="block">
									<span class="mb-1 block text-[11px] font-medium text-[#8e96a6]">Username</span>
									<input
										type="text"
										bind:value={osUsername}
										placeholder="Username"
										class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
									/>
								</label>
								<label class="block">
									<span class="mb-1 block text-[11px] font-medium text-[#8e96a6]">Password</span>
									<input
										type="password"
										bind:value={osPassword}
										placeholder="Password"
										class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
									/>
								</label>
							</div>
							<div class="flex flex-wrap gap-x-4 gap-y-1.5 pt-1 text-[12px] text-[#c3c8d4]">
								<label class="inline-flex items-center gap-1.5">
									<input type="checkbox" bind:checked={osUseHash} class="accent-[#e5a00d]" />
									<span>Use hash</span>
								</label>
								<label class="inline-flex items-center gap-1.5">
									<input type="checkbox" bind:checked={osIncludeAi} class="accent-[#e5a00d]" />
									<span>AI translated</span>
								</label>
								<label class="inline-flex items-center gap-1.5">
									<input type="checkbox" bind:checked={osIncludeMachine} class="accent-[#e5a00d]" />
									<span>Machine</span>
								</label>
							</div>
						</div>

						{#if testStatus['opensubtitlescom']}
							<div
								class={`flex items-center gap-1.5 rounded-lg px-2.5 py-1.5 text-[12px] ${
									testStatus['opensubtitlescom'].ok
										? 'bg-emerald-500/10 text-emerald-300'
										: 'bg-rose-500/10 text-rose-300'
								}`}
							>
								{#if testStatus['opensubtitlescom'].ok}
									<CheckCircle2 size={13} />
								{:else}
									<AlertTriangle size={13} />
								{/if}
								<span class="truncate">{testStatus['opensubtitlescom'].msg}</span>
							</div>
						{/if}
					</div>

					<div class="flex items-center justify-end gap-2 pt-2">
						<button
							type="button"
							disabled={testingProvider === 'opensubtitlescom'}
							onclick={() => void testProvider('opensubtitlescom')}
							class="inline-flex items-center gap-1 rounded-lg border border-[#2c3140] px-2.5 py-1.5 text-[12px] font-medium text-[#c3c8d4] hover:border-[#e5a00d]/50 hover:text-[#eef0f4] disabled:opacity-50"
						>
							<FlaskConical size={12} />
							<span>{testingProvider === 'opensubtitlescom' ? 'Testing…' : 'Test'}</span>
						</button>
						<button
							type="button"
							disabled={savingProvider === 'opensubtitlescom'}
							onclick={() => void saveProvider('opensubtitlescom')}
							class="inline-flex items-center gap-1 rounded-lg bg-[#e5a00d] px-3 py-1.5 text-[12px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e] disabled:opacity-50"
						>
							<Save size={12} />
							<span>Save</span>
						</button>
					</div>
				</div>

				<!-- Gestdown -->
				<div class="flex flex-col justify-between gap-4 rounded-xl border border-[#252936] bg-[#0f1116] p-4">
					<div class="space-y-3">
						<div class="flex items-start justify-between gap-2">
							<div>
								<h3 class="text-[14px] font-semibold text-[#eef0f4]">Gestdown (Addic7ed proxy)</h3>
								<p class="mt-0.5 text-[12px] text-[#8e96a6]">
									TV episodes · Proxy for Addic7ed. No login or cookies required.
								</p>
							</div>
							<label class="inline-flex cursor-pointer items-center gap-1.5 text-[12px] text-[#c3c8d4]">
								<input type="checkbox" bind:checked={gdEnabled} class="accent-[#e5a00d]" />
								<span>Enabled</span>
							</label>
						</div>

						<label class="block">
							<span class="mb-1 block text-[11px] font-medium text-[#8e96a6]">Priority</span>
							<input
								type="number"
								min="1"
								max="10"
								bind:value={gdPriority}
								class="w-24 rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
							/>
						</label>

						{#if testStatus['gestdown']}
							<div
								class={`flex items-center gap-1.5 rounded-lg px-2.5 py-1.5 text-[12px] ${
									testStatus['gestdown'].ok
										? 'bg-emerald-500/10 text-emerald-300'
										: 'bg-rose-500/10 text-rose-300'
								}`}
							>
								{#if testStatus['gestdown'].ok}
									<CheckCircle2 size={13} />
								{:else}
									<AlertTriangle size={13} />
								{/if}
								<span class="truncate">{testStatus['gestdown'].msg}</span>
							</div>
						{/if}
					</div>

					<div class="flex items-center justify-end gap-2 pt-2">
						<button
							type="button"
							disabled={testingProvider === 'gestdown'}
							onclick={() => void testProvider('gestdown')}
							class="inline-flex items-center gap-1 rounded-lg border border-[#2c3140] px-2.5 py-1.5 text-[12px] font-medium text-[#c3c8d4] hover:border-[#e5a00d]/50 hover:text-[#eef0f4] disabled:opacity-50"
						>
							<FlaskConical size={12} />
							<span>{testingProvider === 'gestdown' ? 'Testing…' : 'Test'}</span>
						</button>
						<button
							type="button"
							disabled={savingProvider === 'gestdown'}
							onclick={() => void saveProvider('gestdown')}
							class="inline-flex items-center gap-1 rounded-lg bg-[#e5a00d] px-3 py-1.5 text-[12px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e] disabled:opacity-50"
						>
							<Save size={12} />
							<span>Save</span>
						</button>
					</div>
				</div>

				<!-- TVSubtitles -->
				<div class="flex flex-col justify-between gap-4 rounded-xl border border-[#252936] bg-[#0f1116] p-4">
					<div class="space-y-3">
						<div class="flex items-start justify-between gap-2">
							<div>
								<h3 class="text-[14px] font-semibold text-[#eef0f4]">TVSubtitles</h3>
								<p class="mt-0.5 text-[12px] text-[#8e96a6]">
									TV episodes · Community tvsubtitles.net archive. No login required.
								</p>
							</div>
							<label class="inline-flex cursor-pointer items-center gap-1.5 text-[12px] text-[#c3c8d4]">
								<input type="checkbox" bind:checked={tvEnabled} class="accent-[#e5a00d]" />
								<span>Enabled</span>
							</label>
						</div>

						<label class="block">
							<span class="mb-1 block text-[11px] font-medium text-[#8e96a6]">Priority</span>
							<input
								type="number"
								min="1"
								max="10"
								bind:value={tvPriority}
								class="w-24 rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-1.5 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
							/>
						</label>

						{#if testStatus['tvsubtitles']}
							<div
								class={`flex items-center gap-1.5 rounded-lg px-2.5 py-1.5 text-[12px] ${
									testStatus['tvsubtitles'].ok
										? 'bg-emerald-500/10 text-emerald-300'
										: 'bg-rose-500/10 text-rose-300'
								}`}
							>
								{#if testStatus['tvsubtitles'].ok}
									<CheckCircle2 size={13} />
								{:else}
									<AlertTriangle size={13} />
								{/if}
								<span class="truncate">{testStatus['tvsubtitles'].msg}</span>
							</div>
						{/if}
					</div>

					<div class="flex items-center justify-end gap-2 pt-2">
						<button
							type="button"
							disabled={testingProvider === 'tvsubtitles'}
							onclick={() => void testProvider('tvsubtitles')}
							class="inline-flex items-center gap-1 rounded-lg border border-[#2c3140] px-2.5 py-1.5 text-[12px] font-medium text-[#c3c8d4] hover:border-[#e5a00d]/50 hover:text-[#eef0f4] disabled:opacity-50"
						>
							<FlaskConical size={12} />
							<span>{testingProvider === 'tvsubtitles' ? 'Testing…' : 'Test'}</span>
						</button>
						<button
							type="button"
							disabled={savingProvider === 'tvsubtitles'}
							onclick={() => void saveProvider('tvsubtitles')}
							class="inline-flex items-center gap-1 rounded-lg bg-[#e5a00d] px-3 py-1.5 text-[12px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e] disabled:opacity-50"
						>
							<Save size={12} />
							<span>Save</span>
						</button>
					</div>
				</div>
			</div>
		</section>

		<!-- Language Profiles -->
		<section class="rounded-2xl border border-[#252936] bg-[#13151b] p-6">
			<div class="mb-4 flex items-center justify-between gap-3">
				<div>
					<h2 class="text-base font-semibold text-[#eef0f4]">Subtitle Language Profiles</h2>
					<p class="mt-0.5 text-[13px] text-[#8e96a6]">
						Define desired languages, hearing-impaired / forced variants, and cutoff rules.
					</p>
				</div>
				<button
					type="button"
					onclick={openCreateProfile}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-3.5 py-2 text-[13px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add profile</span>
				</button>
			</div>

			{#if profiles.length === 0}
				<p class="text-[13px] text-[#8e96a6]">No subtitle profiles configured yet.</p>
			{:else}
				<div class="grid gap-3 sm:grid-cols-2">
					{#each profiles as prof (prof.id)}
						<div class="flex items-start justify-between gap-3 rounded-xl border border-[#252936] bg-[#0f1116] p-4">
							<div class="min-w-0 space-y-2">
								<div class="flex items-center gap-2">
									<Captions size={15} class="text-[#e5a00d]" />
									<span class="font-semibold text-[#eef0f4]">{prof.name}</span>
									{#if prof.cutoffCode2}
										<span class="rounded bg-[#252936] px-1.5 py-0.5 text-[11px] text-[#c3c8d4]">
											Cutoff: {prof.cutoffCode2.toUpperCase()}
										</span>
									{/if}
								</div>
								<div class="flex flex-wrap gap-1.5">
									{#each prof.items as item, itemIdx (`${item.code2}:${item.forced}:${item.hi}:${itemIdx}`)}
										<span class="rounded-md border border-[#2c3140] bg-[#161922] px-2 py-0.5 text-[12px] text-[#eef0f4]">
											{item.name || item.code2.toUpperCase()}{item.hi ? ' · HI' : ''}{item.forced ? ' · Forced' : ''}
										</span>
									{/each}
								</div>
							</div>
							<div class="flex shrink-0 items-center gap-1">
								<button
									type="button"
									title="Edit profile"
									onclick={() => openEditProfile(prof)}
									class="rounded-lg p-1.5 text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
								>
									<Pencil size={14} />
								</button>
								<button
									type="button"
									title="Delete profile"
									onclick={() => void deleteProfile(prof)}
									class="rounded-lg p-1.5 text-[#8e96a6] hover:bg-rose-500/10 hover:text-rose-300"
								>
									<Trash2 size={14} />
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}
		</section>

		<!-- General Subtitle Automation & Post-Processing -->
		<section class="rounded-2xl border border-[#252936] bg-[#13151b] p-6">
			<div class="mb-5 flex items-center justify-between gap-3">
				<div>
					<h2 class="text-base font-semibold text-[#eef0f4]">Automation & Post-Processing</h2>
					<p class="mt-0.5 text-[13px] text-[#8e96a6]">
						Default profiles, minimum match score thresholds, embedded track detection, and UTF-8 cleanup.
					</p>
				</div>
				<button
					type="button"
					disabled={savingSettings}
					onclick={() => void saveGeneralSettings()}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-3.5 py-2 text-[13px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e] disabled:opacity-50"
				>
					<Save size={14} />
					<span>{savingSettings ? 'Saving…' : 'Save settings'}</span>
				</button>
			</div>

			<div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
				<label class="block">
					<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Default Movie Profile</span>
					<select
						bind:value={config.defaultMovieProfileId}
						class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					>
						<option value={0}>None (opt-in per movie)</option>
						{#each profiles as prof (prof.id)}
							<option value={prof.id}>{prof.name}</option>
						{/each}
					</select>
				</label>

				<label class="block">
					<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Default Series Profile</span>
					<select
						bind:value={config.defaultSeriesProfileId}
						class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					>
						<option value={0}>None (opt-in per series)</option>
						{#each profiles as prof (prof.id)}
							<option value={prof.id}>{prof.name}</option>
						{/each}
					</select>
				</label>

				<label class="block">
					<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Min Score (Movies %)</span>
					<input
						type="number"
						min="0"
						max="100"
						bind:value={config.minScoreMovie}
						class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					/>
				</label>

				<label class="block">
					<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Min Score (Episodes %)</span>
					<input
						type="number"
						min="0"
						max="100"
						bind:value={config.minScoreEpisode}
						class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
					/>
				</label>
			</div>

			<div class="mt-5 grid gap-3 sm:grid-cols-2 lg:grid-cols-3 text-[13px] text-[#c3c8d4]">
				<label class="flex items-center gap-2 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2.5">
					<input type="checkbox" bind:checked={config.autoSearchOnImport} class="accent-[#e5a00d]" />
					<span>Auto-search subtitles on import</span>
				</label>
				<label class="flex items-center gap-2 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2.5">
					<input type="checkbox" bind:checked={config.useEmbeddedSubtitles} class="accent-[#e5a00d]" />
					<span>Count embedded MKV/MP4 tracks</span>
				</label>
				<label class="flex items-center gap-2 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2.5">
					<input type="checkbox" bind:checked={config.utf8Encode} class="accent-[#e5a00d]" />
					<span>Normalize encoding to UTF-8</span>
				</label>
				<label class="flex items-center gap-2 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2.5">
					<input type="checkbox" bind:checked={config.stripHearingImpaired} class="accent-[#e5a00d]" />
					<span>Strip hearing-impaired tags</span>
				</label>
				<label class="flex items-center gap-2 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2.5">
					<input type="checkbox" bind:checked={config.ignoreEmbeddedForced} class="accent-[#e5a00d]" />
					<span>Ignore embedded forced tracks</span>
				</label>
				<label class="flex items-center gap-2 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2.5">
					<input type="checkbox" bind:checked={config.singleLanguageNoSuffix} class="accent-[#e5a00d]" />
					<span>Omit language suffix if 1 language</span>
				</label>
			</div>
		</section>
	</div>
{/if}

<ModalDialog
	open={profileModalOpen}
	title={editingProfileId !== null ? 'Edit Subtitle Profile' : 'New Subtitle Profile'}
	size="md"
	onclose={() => (profileModalOpen = false)}
>
	<div class="space-y-4">
		<label class="block">
			<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Profile Name</span>
			<input
				type="text"
				bind:value={profName}
				placeholder="e.g. English + Serbian"
				class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
			/>
		</label>

		<div class="space-y-2">
			<span class="block text-[12px] font-medium text-[#c3c8d4]">Languages</span>
			<div class="flex gap-2">
				<select
					bind:value={newLangCode}
					class="flex-1 rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
				>
					{#each languages as l (l.code2)}
						<option value={l.code2}>{l.name} ({l.code2})</option>
					{/each}
				</select>
				<button
					type="button"
					onclick={addLanguageItem}
					class="inline-flex items-center gap-1 rounded-lg border border-[#2c3140] bg-[#1a1d26] px-3 py-2 text-[13px] font-medium text-[#eef0f4] hover:border-[#e5a00d]/50"
				>
					<Plus size={14} />
					<span>Add</span>
				</button>
			</div>

			{#if profItems.length > 0}
				<div class="space-y-1.5 pt-1">
					{#each profItems as item, idx (`${item.code2}-${idx}`)}
						<div class="flex items-center justify-between gap-3 rounded-lg border border-[#252936] bg-[#0f1116] px-3 py-2 text-[13px]">
							<span class="font-medium text-[#eef0f4]">
								{item.name || item.code2.toUpperCase()} ({item.code2})
							</span>
							<div class="flex items-center gap-3 text-[12px] text-[#c3c8d4]">
								<label class="inline-flex items-center gap-1">
									<input type="checkbox" bind:checked={item.hi} class="accent-[#e5a00d]" />
									<span>HI</span>
								</label>
								<label class="inline-flex items-center gap-1">
									<input type="checkbox" bind:checked={item.forced} class="accent-[#e5a00d]" />
									<span>Forced</span>
								</label>
								<button
									type="button"
									onclick={() => removeLanguageItem(idx)}
									class="text-[#8e96a6] hover:text-rose-400"
								>
									<Trash2 size={13} />
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}
		</div>

		<label class="block">
			<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Cutoff Language (optional)</span>
			<select
				bind:value={profCutoff}
				class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
			>
				<option value="">None (download all languages)</option>
				{#each cutoffOptions as item (item.code2)}
					<option value={item.code2}>{item.name || item.code2.toUpperCase()}</option>
				{/each}
			</select>
		</label>

		<div class="grid gap-3 sm:grid-cols-2">
			<label class="block">
				<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Must Contain (comma-separated)</span>
				<input
					type="text"
					bind:value={profMustContain}
					placeholder="e.g. WEB-DL, NTb"
					class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
				/>
			</label>
			<label class="block">
				<span class="mb-1 block text-[12px] font-medium text-[#c3c8d4]">Must Not Contain</span>
				<input
					type="text"
					bind:value={profMustNotContain}
					placeholder="e.g. CAM, TS"
					class="w-full rounded-lg border border-[#2c3140] bg-[#161922] px-3 py-2 text-[13px] text-[#eef0f4] focus:border-[#e5a00d] focus:outline-none"
				/>
			</label>
		</div>
	</div>

	{#snippet footer()}
		<div class="flex items-center justify-end gap-2">
			<button
				type="button"
				onclick={() => (profileModalOpen = false)}
				class="rounded-lg border border-[#2c3140] px-3.5 py-2 text-[13px] font-medium text-[#c3c8d4] hover:text-[#eef0f4]"
			>
				Cancel
			</button>
			<button
				type="button"
				disabled={savingProfile}
				onclick={() => void saveProfile()}
				class="rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] hover:bg-[#f5b82e] disabled:opacity-50"
			>
				{savingProfile ? 'Saving…' : 'Save profile'}
			</button>
		</div>
	{/snippet}
</ModalDialog>
