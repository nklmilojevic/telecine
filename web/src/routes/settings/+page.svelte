<script lang="ts">
	import { onMount } from 'svelte';
	import {
		Folder,
		Tv,
		Sliders,
		Sparkles,
		Globe,
		Shield,
		Activity,
		Download,
		Bell,
		Captions,
		FileCog,
		Server,
		Plus,
		Trash2,
		Pencil,
		Copy,
		Check,
		Play,
		AlertTriangle,
		CheckCircle2,
		Save
	} from '@lucide/svelte';
	import { api, authApi, ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import { prowlarrApi } from '$lib/api/prowlarr';
	import { toastStore } from '$lib/toast.svelte';
	import type {
		AuthStatusResource,
		CustomFormatResource,
		CustomFormatSpecificationSchema,
		DiskSpaceResource,
		DownloadClientResource,
		HealthResource,
		HostConfigResource,
		IndexerProxyKind,
		IndexerProxyResource,
		IndexerResource,
		IndexerStatSummary,
		LanguageResource,
		MediaManagementConfigResource,
		NamingConfigResource,
		NamingExampleResource,
		NotificationResource,
		QualityProfileResource,
		RemotePathMappingResource,
		RootFolderResource,
		SystemResource,
		TVNamingConfigResource,
		TagResource,
		TaskResource
	} from '$lib/types';
	import { formatBytes, formatDateTime } from '$lib/utils';
	import StatusPill from '$lib/components/StatusPill.svelte';
	import ModalDialog from '$lib/components/ModalDialog.svelte';
	import ProviderEditorModal, {
		type AnyProvider,
		type ProviderKind
	} from '$lib/components/ProviderEditorModal.svelte';
	import QualityProfileModal from '$lib/components/QualityProfileModal.svelte';
	import CustomFormatModal from '$lib/components/CustomFormatModal.svelte';
	import SubtitleSettingsTab from '$lib/components/SubtitleSettingsTab.svelte';

	type SettingsTab =
		| 'rootfolders'
		| 'tvrootfolders'
		| 'profiles'
		| 'customformats'
		| 'indexers'
		| 'indexerproxies'
		| 'indexerstats'
		| 'downloadclients'
		| 'notifications'
		| 'subtitles'
		| 'mediamanagement'
		| 'tvnaming'
		| 'general';

	let activeTab = $state<SettingsTab>('rootfolders');
	let loading = $state(true);
	let error = $state('');

	// Data stores
	let rootFolders = $state<RootFolderResource[]>([]);
	let diskSpace = $state<DiskSpaceResource[]>([]);
	let newRootPath = $state('');
	let addingRoot = $state(false);

	let tvRootFolders = $state<RootFolderResource[]>([]);
	let newTvRootPath = $state('');
	let addingTvRoot = $state(false);

	let profiles = $state<QualityProfileResource[]>([]);
	let tvProfiles = $state<QualityProfileResource[]>([]);
	let profileSchema = $state<QualityProfileResource | null>(null);
	let tvProfileSchema = $state<QualityProfileResource | null>(null);
	let profileScope = $state<'movie' | 'series'>('movie');
	let languages = $state<LanguageResource[]>([]);

	let customFormats = $state<CustomFormatResource[]>([]);
	let tvCustomFormats = $state<CustomFormatResource[]>([]);
	let cfSchemas = $state<CustomFormatSpecificationSchema[]>([]);
	let tvCfSchemas = $state<CustomFormatSpecificationSchema[]>([]);
	let tvCfSchemaError = $state('');
	let cfScope = $state<'movie' | 'series'>('movie');

	let indexers = $state<IndexerResource[]>([]);
	let indexerSchemas = $state<IndexerResource[]>([]);
	let tags = $state<TagResource[]>([]);

	let indexerProxies = $state<IndexerProxyResource[]>([]);
	let proxyModalOpen = $state(false);
	let proxyEditing = $state<IndexerProxyResource | null>(null);
	let proxyKind = $state<IndexerProxyKind>('http');
	let proxyName = $state('');
	let proxyHost = $state('');
	let proxyPort = $state(8080);
	let proxyUsername = $state('');
	let proxyPassword = $state('');
	let proxyTimeout = $state(30);
	let proxyTags = $state<number[]>([]);
	let savingProxy = $state(false);

	let indexerStats = $state<IndexerStatSummary[]>([]);
	let copiedTorznab = $state(false);

	let downloadClients = $state<DownloadClientResource[]>([]);
	let downloadClientSchemas = $state<DownloadClientResource[]>([]);
	let remoteMappings = $state<RemotePathMappingResource[]>([]);
	let newMapping = $state({ host: '', remotePath: '', localPath: '' });

	let notifications = $state<NotificationResource[]>([]);
	let notificationSchemas = $state<NotificationResource[]>([]);

	let namingCfg = $state<NamingConfigResource | null>(null);
	let namingExamples = $state<NamingExampleResource | null>(null);
	let mediaMgmtCfg = $state<MediaManagementConfigResource | null>(null);
	let savingMedia = $state(false);

	let tvNamingCfg = $state<TVNamingConfigResource | null>(null);
	let savingTvNaming = $state(false);

	let hostCfg = $state<HostConfigResource | null>(null);
	let systemStatus = $state<SystemResource | null>(null);
	let healthChecks = $state<HealthResource[]>([]);
	let tasks = $state<TaskResource[]>([]);
	let savingHost = $state(false);
	let copiedApiKey = $state(false);
	let authConfig = $state<AuthStatusResource | null>(null);
	let authMethodInput = $state('forms');
	let authUsernameInput = $state('');
	let authPasswordInput = $state('');
	let authConfirmInput = $state('');
	let savingAuth = $state(false);

	// Modals
	let providerModalOpen = $state(false);
	let providerModalKind = $state<ProviderKind>('indexer');
	let providerEditing = $state<AnyProvider | null>(null);

	let profileModalOpen = $state(false);
	let profileEditing = $state<QualityProfileResource | null>(null);

	let cfModalOpen = $state(false);
	let cfEditing = $state<CustomFormatResource | null>(null);

	const torznabUrl = $derived(
		typeof window !== 'undefined'
			? `${window.location.origin}/prowlarr/all/api`
			: '/prowlarr/all/api'
	);

	const tagNames = $derived.by(() => {
		const m: Record<number, string> = {};
		for (const t of tags) m[t.id] = t.label;
		return m;
	});

	async function loadAll() {
		loading = true;
		error = '';
		try {
			const [
				rf,
				ds,
				qp,
				qps,
				langs,
				cfs,
				cfSch,
				idxs,
				idxSch,
				dls,
				dlSch,
				rpms,
				notifs,
				notifSch,
				naming,
				mm,
				host,
				sys,
				hlth,
				taskList
			] = await Promise.all([
				api.listRootFolders(),
				api.getDiskSpace(),
				api.listQualityProfiles(),
				api.getQualityProfileSchema(),
				api.getLanguages(),
				api.listCustomFormats(),
				api.getCustomFormatSchema(),
				api.listIndexers(),
				api.getIndexerSchemas(),
				api.listDownloadClients(),
				api.getDownloadClientSchemas(),
				api.listRemotePathMappings(),
				api.listNotifications(),
				api.getNotificationSchemas(),
				api.getNamingConfig(),
				api.getMediaManagementConfig(),
				api.getHostConfig(),
				api.getSystemStatus(),
				api.getHealth(),
				api.getTasks()
			]);
			rootFolders = rf;
			diskSpace = ds;
			profiles = qp;
			profileSchema = qps;
			languages = langs;
			customFormats = cfs;
			cfSchemas = cfSch;
			indexers = idxs;
			indexerSchemas = idxSch;
			downloadClients = dls;
			downloadClientSchemas = dlSch;
			remoteMappings = rpms;
			notifications = notifs;
			notificationSchemas = notifSch;
			namingCfg = naming;
			mediaMgmtCfg = mm;
			hostCfg = host;
			systemStatus = sys;
			healthChecks = hlth;
			tasks = taskList;
			namingExamples = await api.getNamingExamples(naming);

			const [
				tvRfRes,
				tvNamRes,
				tvQpRes,
				tvQpsRes,
				tvCfRes,
				tvCfSchRes,
				proxiesRes,
				statsRes,
				tagsRes,
				authRes
			] = await Promise.allSettled([
				sonarrApi.listRootFolders(),
				sonarrApi.getNamingConfig(),
				sonarrApi.listQualityProfiles(),
				sonarrApi.getQualityProfileSchema(),
				sonarrApi.listCustomFormats(),
				sonarrApi.getCustomFormatSchema(),
				prowlarrApi.listIndexerProxies(),
				prowlarrApi.getIndexerStats(),
				api.listTags(),
				authApi.status()
			]);
			if (tvRfRes.status === 'fulfilled') tvRootFolders = tvRfRes.value;
			if (tvNamRes.status === 'fulfilled') tvNamingCfg = tvNamRes.value;
			if (tvQpRes.status === 'fulfilled') tvProfiles = tvQpRes.value;
			if (tvQpsRes.status === 'fulfilled') tvProfileSchema = tvQpsRes.value;
			if (tvCfRes.status === 'fulfilled') tvCustomFormats = tvCfRes.value;
			if (tvCfSchRes.status === 'fulfilled') {
				tvCfSchemas = tvCfSchRes.value;
				tvCfSchemaError = '';
			} else {
				tvCfSchemas = [];
				tvCfSchemaError =
					tvCfSchRes.reason instanceof Error
						? `TV custom format schemas failed to load: ${tvCfSchRes.reason.message}`
						: 'TV custom format schemas failed to load.';
			}
			if (proxiesRes.status === 'fulfilled') indexerProxies = proxiesRes.value;
			if (statsRes.status === 'fulfilled') indexerStats = statsRes.value.indexers;
			if (tagsRes.status === 'fulfilled') tags = tagsRes.value;
			if (authRes.status === 'fulfilled') {
				authConfig = authRes.value;
				authMethodInput = authRes.value.authMethod || 'forms';
				authUsernameInput = authRes.value.username || '';
			}
		} catch (err) {
			error = err instanceof ApiError ? err.message : 'Failed to load settings';
		} finally {
			loading = false;
		}
	}

	onMount(() => {
		void loadAll();
	});

	// Movie Root Folders
	async function handleAddRootFolder(e: SubmitEvent) {
		e.preventDefault();
		if (!newRootPath.trim()) return;
		addingRoot = true;
		try {
			await api.createRootFolder(newRootPath.trim());
			toastStore.success('Root folder added', newRootPath.trim());
			newRootPath = '';
			[rootFolders, diskSpace, healthChecks] = await Promise.all([
				api.listRootFolders(),
				api.getDiskSpace(),
				api.getHealth()
			]);
		} catch (err) {
			toastStore.error('Could not add root folder', err instanceof ApiError ? err.message : 'Error');
		} finally {
			addingRoot = false;
		}
	}

	async function handleDeleteRootFolder(rf: RootFolderResource) {
		try {
			await api.deleteRootFolder(rf.id);
			toastStore.success('Removed root folder', rf.path);
			[rootFolders, diskSpace, healthChecks] = await Promise.all([
				api.listRootFolders(),
				api.getDiskSpace(),
				api.getHealth()
			]);
		} catch (err) {
			toastStore.error('Remove failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	// TV Root Folders
	async function handleAddTvRootFolder(e: SubmitEvent) {
		e.preventDefault();
		if (!newTvRootPath.trim()) return;
		addingTvRoot = true;
		try {
			await sonarrApi.createRootFolder(newTvRootPath.trim());
			toastStore.success('TV root folder added', newTvRootPath.trim());
			newTvRootPath = '';
			tvRootFolders = await sonarrApi.listRootFolders();
		} catch (err) {
			toastStore.error('Could not add TV root folder', err instanceof ApiError ? err.message : 'Error');
		} finally {
			addingTvRoot = false;
		}
	}

	async function handleDeleteTvRootFolder(rf: RootFolderResource) {
		try {
			await sonarrApi.deleteRootFolder(rf.id);
			toastStore.success('Removed TV root folder', rf.path);
			tvRootFolders = await sonarrApi.listRootFolders();
		} catch (err) {
			toastStore.error('Remove failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	// Indexer Proxies
	function defaultPortForKind(kind: IndexerProxyKind): number {
		if (kind === 'socks5') return 1080;
		if (kind === 'flaresolverr') return 8191;
		return 8080;
	}

	function openProxyModal(editing: IndexerProxyResource | null) {
		proxyEditing = editing;
		if (editing) {
			proxyKind = editing.kind;
			proxyName = editing.name;
			proxyHost = editing.host;
			proxyPort = editing.port;
			proxyUsername = editing.username ?? '';
			proxyPassword = '';
			proxyTimeout = editing.requestTimeout || 30;
			proxyTags = [...(editing.tags ?? [])];
		} else {
			proxyKind = 'http';
			proxyName = '';
			proxyHost = '';
			proxyPort = 8080;
			proxyUsername = '';
			proxyPassword = '';
			proxyTimeout = 30;
			proxyTags = [];
		}
		proxyModalOpen = true;
	}

	function handleProxyKindChange(nextKind: IndexerProxyKind) {
		const prevDefault = defaultPortForKind(proxyKind);
		proxyKind = nextKind;
		if (!proxyEditing && proxyPort === prevDefault) {
			proxyPort = defaultPortForKind(nextKind);
		}
	}

	function toggleProxyTag(tagId: number) {
		if (proxyTags.includes(tagId)) {
			proxyTags = proxyTags.filter((id) => id !== tagId);
		} else {
			proxyTags = [...proxyTags, tagId];
		}
	}

	async function saveProxy(e: SubmitEvent) {
		e.preventDefault();
		if (!proxyName.trim() || !proxyHost.trim()) return;
		savingProxy = true;
		try {
			const payload: Omit<IndexerProxyResource, 'id'> = {
				kind: proxyKind,
				name: proxyName.trim(),
				host: proxyHost.trim(),
				port: Number(proxyPort) || defaultPortForKind(proxyKind),
				username: proxyUsername.trim() || undefined,
				password: proxyPassword ? proxyPassword : proxyEditing?.password,
				requestTimeout: Number(proxyTimeout) || 0,
				tags: proxyTags
			};
			if (proxyEditing) {
				await prowlarrApi.updateIndexerProxy({ id: proxyEditing.id, ...payload });
				toastStore.success('Updated indexer proxy', payload.name);
			} else {
				await prowlarrApi.createIndexerProxy(payload);
				toastStore.success('Added indexer proxy', payload.name);
			}
			indexerProxies = await prowlarrApi.listIndexerProxies();
			proxyModalOpen = false;
		} catch (err) {
			toastStore.error('Save proxy failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			savingProxy = false;
		}
	}

	async function deleteProxy(proxy: IndexerProxyResource) {
		try {
			await prowlarrApi.deleteIndexerProxy(proxy.id);
			toastStore.success('Deleted indexer proxy', proxy.name);
			indexerProxies = await prowlarrApi.listIndexerProxies();
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function copyTorznabUrl() {
		await navigator.clipboard.writeText(torznabUrl);
		copiedTorznab = true;
		toastStore.info('Copied Torznab proxy URL');
		setTimeout(() => {
			copiedTorznab = false;
		}, 2000);
	}

	// Quality Profiles
	async function saveQualityProfile(prof: QualityProfileResource, isNew: boolean) {
		if (profileScope === 'series') {
			if (isNew) {
				await sonarrApi.createQualityProfile(prof);
				toastStore.success('Created TV quality profile', prof.name);
			} else {
				await sonarrApi.updateQualityProfile(prof);
				toastStore.success('Saved TV quality profile', prof.name);
			}
			tvProfiles = await sonarrApi.listQualityProfiles();
			return;
		}
		if (isNew) {
			await api.createQualityProfile(prof);
			toastStore.success('Created quality profile', prof.name);
		} else {
			await api.updateQualityProfile(prof);
			toastStore.success('Saved quality profile', prof.name);
		}
		profiles = await api.listQualityProfiles();
	}

	async function deleteQualityProfile(prof: QualityProfileResource) {
		try {
			if (profileScope === 'series') {
				await sonarrApi.deleteQualityProfile(prof.id);
				toastStore.success('Deleted TV quality profile', prof.name);
				tvProfiles = await sonarrApi.listQualityProfiles();
				return;
			}
			await api.deleteQualityProfile(prof.id);
			toastStore.success('Deleted quality profile', prof.name);
			profiles = await api.listQualityProfiles();
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	// Custom Formats
	async function saveCustomFormat(cf: CustomFormatResource, isNew: boolean) {
		if (cfScope === 'series') {
			if (isNew) {
				await sonarrApi.createCustomFormat(cf);
				toastStore.success('Created TV Custom Format', cf.name);
			} else {
				await sonarrApi.updateCustomFormat(cf);
				toastStore.success('Saved TV Custom Format', cf.name);
			}
			[tvCustomFormats, tvProfiles] = await Promise.all([
				sonarrApi.listCustomFormats(),
				sonarrApi.listQualityProfiles()
			]);
			return;
		}
		if (isNew) {
			await api.createCustomFormat(cf);
			toastStore.success('Created Custom Format', cf.name);
		} else {
			await api.updateCustomFormat(cf);
			toastStore.success('Saved Custom Format', cf.name);
		}
		[customFormats, profiles] = await Promise.all([
			api.listCustomFormats(),
			api.listQualityProfiles()
		]);
	}

	async function deleteCustomFormat(cf: CustomFormatResource) {
		try {
			if (cfScope === 'series') {
				await sonarrApi.deleteCustomFormat(cf.id);
				toastStore.success('Deleted TV Custom Format', cf.name);
				[tvCustomFormats, tvProfiles] = await Promise.all([
					sonarrApi.listCustomFormats(),
					sonarrApi.listQualityProfiles()
				]);
				return;
			}
			await api.deleteCustomFormat(cf.id);
			toastStore.success('Deleted Custom Format', cf.name);
			[customFormats, profiles] = await Promise.all([
				api.listCustomFormats(),
				api.listQualityProfiles()
			]);
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	// Shared Provider Modal Handlers
	function openProviderModal(kind: ProviderKind, editing: AnyProvider | null) {
		providerModalKind = kind;
		providerEditing = editing;
		providerModalOpen = true;
	}

	async function saveProvider(item: AnyProvider, isNew: boolean) {
		if (providerModalKind === 'indexer') {
			const idx = item as IndexerResource;
			if (isNew) await api.createIndexer(idx);
			else await api.updateIndexer(idx);
			indexers = await api.listIndexers();
		} else if (providerModalKind === 'downloadclient') {
			const dc = item as DownloadClientResource;
			if (isNew) await api.createDownloadClient(dc);
			else await api.updateDownloadClient(dc);
			downloadClients = await api.listDownloadClients();
		} else {
			const notif = item as NotificationResource;
			if (isNew) await api.createNotification(notif);
			else await api.updateNotification(notif);
			notifications = await api.listNotifications();
		}
		toastStore.success('Saved', item.name);
	}

	async function testProvider(item: AnyProvider) {
		if (providerModalKind === 'indexer') {
			await api.testIndexer(item as IndexerResource);
		} else if (providerModalKind === 'downloadclient') {
			await api.testDownloadClient(item as DownloadClientResource);
		} else {
			await api.testNotification(item as NotificationResource);
		}
		toastStore.success('Test Succeeded', item.name);
	}

	async function deleteIndexer(item: IndexerResource) {
		try {
			await api.deleteIndexer(item.id);
			toastStore.success('Deleted indexer', item.name);
			indexers = await api.listIndexers();
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function deleteDownloadClient(item: DownloadClientResource) {
		try {
			await api.deleteDownloadClient(item.id);
			toastStore.success('Deleted download client', item.name);
			downloadClients = await api.listDownloadClients();
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function deleteNotification(item: NotificationResource) {
		try {
			await api.deleteNotification(item.id);
			toastStore.success('Deleted notification', item.name);
			notifications = await api.listNotifications();
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	function notificationScopeLabel(n: NotificationResource): string {
		const scopeField = n.fields.find((f) => f.name === 'mediaScope');
		if (scopeField?.value === 'movie') return 'Movies only';
		if (scopeField?.value === 'series') return 'TV series only';
		return '';
	}

	async function addRemotePathMapping(e: SubmitEvent) {
		e.preventDefault();
		if (!newMapping.host || !newMapping.remotePath || !newMapping.localPath) return;
		try {
			await api.createRemotePathMapping(newMapping);
			toastStore.success('Added remote path mapping');
			newMapping = { host: '', remotePath: '', localPath: '' };
			remoteMappings = await api.listRemotePathMappings();
		} catch (err) {
			toastStore.error('Failed to add mapping', err instanceof ApiError ? err.message : 'Error');
		}
	}

	async function deleteRemotePathMapping(id: number) {
		try {
			await api.deleteRemotePathMapping(id);
			remoteMappings = await api.listRemotePathMappings();
			toastStore.success('Removed mapping');
		} catch (err) {
			toastStore.error('Delete failed', err instanceof ApiError ? err.message : 'Error');
		}
	}

	// Media Management & Naming
	async function previewNaming() {
		if (!namingCfg) return;
		try {
			namingExamples = await api.getNamingExamples(namingCfg);
		} catch {
			// ignore live preview error
		}
	}

	async function saveMediaAndNaming(e: SubmitEvent) {
		e.preventDefault();
		if (!namingCfg || !mediaMgmtCfg) return;
		savingMedia = true;
		try {
			const [savedNaming, savedMM] = await Promise.all([
				api.updateNamingConfig(namingCfg),
				api.updateMediaManagementConfig(mediaMgmtCfg)
			]);
			namingCfg = savedNaming;
			mediaMgmtCfg = savedMM;
			namingExamples = await api.getNamingExamples(savedNaming);
			toastStore.success('Saved Media Management & Naming');
		} catch (err) {
			toastStore.error('Save failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			savingMedia = false;
		}
	}

	// TV Naming
	async function saveTvNaming(e: SubmitEvent) {
		e.preventDefault();
		if (!tvNamingCfg) return;
		savingTvNaming = true;
		try {
			tvNamingCfg = await sonarrApi.updateNamingConfig(tvNamingCfg);
			toastStore.success('Saved TV naming config');
		} catch (err) {
			toastStore.error('Save failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			savingTvNaming = false;
		}
	}

	// General / Host
	async function saveHostConfig(e: SubmitEvent) {
		e.preventDefault();
		if (!hostCfg) return;
		savingHost = true;
		try {
			const { apiKey: _apiKey, ...payload } = hostCfg;
			void _apiKey;
			hostCfg = await api.updateHostConfig(payload);
			toastStore.success('Saved General / Host config');
		} catch (err) {
			toastStore.error('Save failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			savingHost = false;
		}
	}

	async function copyApiKey() {
		if (!hostCfg?.apiKey) return;
		await navigator.clipboard.writeText(hostCfg.apiKey);
		copiedApiKey = true;
		toastStore.info('Copied API key to clipboard');
		setTimeout(() => {
			copiedApiKey = false;
		}, 2000);
	}

	async function saveAuthSettings(e: SubmitEvent) {
		e.preventDefault();
		const trimmedUser = authUsernameInput.trim();
		if (authMethodInput === 'forms' && !trimmedUser) {
			toastStore.error('Username required', 'Forms authentication requires a username.');
			return;
		}
		if (authMethodInput === 'forms' && !authConfig?.hasCredentials && authPasswordInput.length < 4) {
			toastStore.error('Password required', 'Enter a password with at least 4 characters.');
			return;
		}
		if (authPasswordInput && authPasswordInput.length < 4) {
			toastStore.error('Password too short', 'Password must be at least 4 characters.');
			return;
		}
		if (authPasswordInput !== authConfirmInput) {
			toastStore.error('Passwords do not match', 'Re-enter the same password in both fields.');
			return;
		}

		savingAuth = true;
		try {
			const updated = await authApi.updateCredentials({
				authMethod: authMethodInput,
				username: trimmedUser,
				password: authPasswordInput || undefined
			});
			authConfig = updated;
			authMethodInput = updated.authMethod;
			authUsernameInput = updated.username;
			authPasswordInput = '';
			authConfirmInput = '';
			toastStore.success('Authentication settings saved');
		} catch (err) {
			toastStore.error('Save authentication failed', err instanceof ApiError ? err.message : 'Error');
		} finally {
			savingAuth = false;
		}
	}

	async function runCommand(name: string, label: string) {
		try {
			await api.postCommand({ name });
			toastStore.info(`${label} started`);
			tasks = await api.getTasks();
		} catch (err) {
			toastStore.error(`${label} failed`, err instanceof ApiError ? err.message : 'Error');
		}
	}

	const tabs: { id: SettingsTab; label: string; icon: typeof Folder }[] = [
		{ id: 'rootfolders', label: 'Root folders', icon: Folder },
		{ id: 'tvrootfolders', label: 'TV root folders', icon: Tv },
		{ id: 'profiles', label: 'Quality profiles', icon: Sliders },
		{ id: 'customformats', label: 'Custom formats', icon: Sparkles },
		{ id: 'indexers', label: 'Indexers', icon: Globe },
		{ id: 'indexerproxies', label: 'Indexer proxies', icon: Shield },
		{ id: 'indexerstats', label: 'Indexer stats', icon: Activity },
		{ id: 'downloadclients', label: 'Download clients', icon: Download },
		{ id: 'notifications', label: 'Notifications', icon: Bell },
		{ id: 'subtitles', label: 'Subtitles', icon: Captions },
		{ id: 'mediamanagement', label: 'Media & naming', icon: FileCog },
		{ id: 'tvnaming', label: 'TV naming', icon: Tv },
		{ id: 'general', label: 'General & system', icon: Server }
	];

	const activeProviderSchemas = $derived(
		providerModalKind === 'indexer'
			? indexerSchemas
			: providerModalKind === 'downloadclient'
				? downloadClientSchemas
				: notificationSchemas
	);

	function proxyKindLabel(kind: IndexerProxyKind): string {
		if (kind === 'flaresolverr') return 'FlareSolverr';
		return kind.toUpperCase();
	}
</script>

<div class="min-w-0 space-y-6">
	<div>
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Settings</h1>
	</div>

	<!-- Horizontal Tab Strip -->
	<div class="flex gap-1 overflow-x-auto rounded-xl border border-[#252936] bg-[#13151b] p-1.5 md:flex-wrap" role="tablist">
		{#each tabs as t (t.id)}
			{@const active = activeTab === t.id}
			<button
				type="button"
				role="tab"
				aria-selected={active}
				onclick={() => (activeTab = t.id)}
				class={`inline-flex shrink-0 items-center gap-1.5 rounded-lg px-3 py-2 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					active
						? 'bg-[#e5a00d] text-[#0b0c0f]'
						: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
				}`}
			>
				<t.icon size={14} />
				<span>{t.label}</span>
			</button>
		{/each}
	</div>

	{#if error}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{error}
		</div>
	{:else if loading}
		<div class="h-72 animate-pulse rounded-2xl border border-[#252936] bg-[#13151b]"></div>
	{:else if activeTab === 'rootfolders'}
		<div class="min-w-0 space-y-6">
			<form onsubmit={handleAddRootFolder} class="flex flex-col gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-5 sm:flex-row">
				<input
					type="text"
					bind:value={newRootPath}
					required
					placeholder="/movies"
					class="flex-1 rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] placeholder:text-[#61697a]"
				/>
				<button
					type="submit"
					disabled={addingRoot}
					class="inline-flex items-center justify-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add root folder</span>
				</button>
			</form>

			<div class="grid gap-4 md:grid-cols-2">
				{#each rootFolders as rf (rf.id)}
					<div class="flex min-w-0 items-center justify-between gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-4">
						<div class="min-w-0">
							<p class="truncate font-mono text-sm font-medium text-[#eef0f4]">{rf.path}</p>
							<div class="mt-1.5 flex items-center gap-2.5">
								<StatusPill tone={rf.accessible ? 'emerald' : 'rose'}>
									{rf.accessible ? 'Accessible' : 'Inaccessible'}
								</StatusPill>
								{#if rf.freeSpace !== null}
									<span class="text-[13px] text-[#8e96a6] tabular-nums">
										{formatBytes(rf.freeSpace)} free
									</span>
								{/if}
							</div>
						</div>
						<button
							type="button"
							onclick={() => void handleDeleteRootFolder(rf)}
							aria-label={`Delete root folder ${rf.path}`}
							class="rounded-lg border border-[#252936] p-2 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-rose-500/40 hover:text-rose-300"
						>
							<Trash2 size={15} />
						</button>
					</div>
				{/each}
			</div>

			{#if diskSpace.length > 0}
				<div class="space-y-3 rounded-xl border border-[#252936] bg-[#13151b] p-5">
					<h2 class="text-lg font-semibold text-[#eef0f4]">Disk space</h2>
					<div class="space-y-3">
						{#each diskSpace as ds (ds.id)}
							{@const used = Math.max(0, ds.totalSpace - ds.freeSpace)}
							{@const pct = ds.totalSpace > 0 ? Math.round((used / ds.totalSpace) * 100) : 0}
							<div>
								<div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 text-[13px]">
									<span class="min-w-0 break-all font-mono text-[#eef0f4]">{ds.path}</span>
									<span class="shrink-0 text-[#8e96a6] tabular-nums">
										{formatBytes(ds.freeSpace)} free / {formatBytes(ds.totalSpace)} ({pct}% used)
									</span>
								</div>
								<div class="mt-1.5 h-2 w-full overflow-hidden rounded-full bg-[#0b0c0f]">
									<div
										class={`h-full rounded-full ${pct > 90 ? 'bg-rose-500' : 'bg-[#e5a00d]'}`}
										style={`width: ${pct}%`}
									></div>
								</div>
							</div>
						{/each}
					</div>
				</div>
			{/if}
		</div>
	{:else if activeTab === 'tvrootfolders'}
		<div class="min-w-0 space-y-6">
			<form onsubmit={handleAddTvRootFolder} class="flex flex-col gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-5 sm:flex-row">
				<input
					type="text"
					bind:value={newTvRootPath}
					required
					placeholder="/tv"
					class="flex-1 rounded-lg border border-[#252936] bg-[#0b0c0f] px-3.5 py-2 font-mono text-sm text-[#eef0f4] placeholder:text-[#61697a]"
				/>
				<button
					type="submit"
					disabled={addingTvRoot}
					class="inline-flex items-center justify-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add TV root folder</span>
				</button>
			</form>

			{#if tvRootFolders.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No TV root folders configured yet.
				</div>
			{:else}
				<div class="grid gap-4 md:grid-cols-2">
					{#each tvRootFolders as rf (rf.id)}
						<div class="flex min-w-0 items-center justify-between gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-4">
							<div class="min-w-0">
								<p class="truncate font-mono text-sm font-medium text-[#eef0f4]">{rf.path}</p>
								<div class="mt-1.5 flex items-center gap-2.5">
									<StatusPill tone={rf.accessible ? 'emerald' : 'rose'}>
										{rf.accessible ? 'Accessible' : 'Inaccessible'}
									</StatusPill>
									{#if rf.freeSpace !== null}
										<span class="text-[13px] text-[#8e96a6] tabular-nums">
											{formatBytes(rf.freeSpace)} free
										</span>
									{/if}
								</div>
							</div>
							<button
								type="button"
								onclick={() => void handleDeleteTvRootFolder(rf)}
								aria-label={`Delete TV root folder ${rf.path}`}
								class="rounded-lg border border-[#252936] p-2 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-rose-500/40 hover:text-rose-300"
							>
								<Trash2 size={15} />
							</button>
						</div>
					{/each}
				</div>
			{/if}
		</div>
	{:else if activeTab === 'profiles'}
		{@const visibleProfiles = profileScope === 'series' ? tvProfiles : profiles}
		<div class="space-y-4">
			<div class="flex flex-wrap items-center justify-between gap-3">
				<div class="inline-flex rounded-lg border border-[#252936] bg-[#0b0c0f] p-1" role="tablist" aria-label="Profile media scope">
					<button
						type="button"
						role="tab"
						aria-selected={profileScope === 'movie'}
						onclick={() => (profileScope = 'movie')}
						class={`rounded-md px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							profileScope === 'movie'
								? 'bg-[#e5a00d] text-[#0b0c0f]'
								: 'text-[#8e96a6] hover:text-[#eef0f4]'
						}`}
					>
						Movies ({profiles.length})
					</button>
					<button
						type="button"
						role="tab"
						aria-selected={profileScope === 'series'}
						onclick={() => (profileScope = 'series')}
						class={`rounded-md px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							profileScope === 'series'
								? 'bg-[#e5a00d] text-[#0b0c0f]'
								: 'text-[#8e96a6] hover:text-[#eef0f4]'
						}`}
					>
						TV Series ({tvProfiles.length})
					</button>
				</div>
				<button
					type="button"
					onclick={() => {
						profileEditing = null;
						profileModalOpen = true;
					}}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add quality profile</span>
				</button>
			</div>

			<div class="grid gap-4 md:grid-cols-2 lg:grid-cols-3">
				{#each visibleProfiles as prof (prof.id)}
					{@const allowedCount = prof.items.filter((i) => i.allowed).length}
					<div class="flex flex-col justify-between rounded-xl border border-[#252936] bg-[#13151b] p-5">
						<div>
							<div class="flex items-baseline justify-between gap-2">
								<h2 class="text-lg font-semibold text-[#eef0f4]">{prof.name}</h2>
								<span class={`text-[13px] font-medium ${prof.upgradeAllowed ? 'text-emerald-400' : 'text-[#8e96a6]'}`}>
									{prof.upgradeAllowed ? 'Upgrades on' : 'No upgrades'}
								</span>
							</div>
							<p class="mt-2 text-[13px] text-[#8e96a6] tabular-nums">
								{allowedCount} allowed qualities{#if prof.language?.name} · Language: {prof.language.name}{/if}
							</p>
							<p class="mt-1 text-[13px] text-[#8e96a6] tabular-nums">
								Min CF score: {prof.minFormatScore} · Cutoff CF score: {prof.cutoffFormatScore}
							</p>
						</div>
						<div class="mt-4 flex justify-end gap-2 border-t border-[#252936] pt-3">
							<button
								type="button"
								onclick={() => {
									profileEditing = prof;
									profileModalOpen = true;
								}}
								class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
							>
								<Pencil size={12} />
								<span>Edit</span>
							</button>
							<button
								type="button"
								onclick={() => void deleteQualityProfile(prof)}
								class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-1.5 text-[13px] text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
							>
								<Trash2 size={12} />
								<span>Delete</span>
							</button>
						</div>
					</div>
				{/each}
			</div>
		</div>
	{:else if activeTab === 'customformats'}
		{@const visibleCustomFormats = cfScope === 'series' ? tvCustomFormats : customFormats}
		<div class="space-y-4">
			<div class="flex flex-wrap items-center justify-between gap-3">
				<div class="flex flex-wrap items-center gap-3">
					<div class="inline-flex rounded-lg border border-[#252936] bg-[#0b0c0f] p-1" role="tablist" aria-label="Custom format media scope">
						<button
							type="button"
							role="tab"
							aria-selected={cfScope === 'movie'}
							onclick={() => (cfScope = 'movie')}
							class={`rounded-md px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
								cfScope === 'movie'
									? 'bg-[#e5a00d] text-[#0b0c0f]'
									: 'text-[#8e96a6] hover:text-[#eef0f4]'
							}`}
						>
							Movies ({customFormats.length})
						</button>
						<button
							type="button"
							role="tab"
							aria-selected={cfScope === 'series'}
							onclick={() => (cfScope = 'series')}
							class={`rounded-md px-3 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
								cfScope === 'series'
									? 'bg-[#e5a00d] text-[#0b0c0f]'
									: 'text-[#8e96a6] hover:text-[#eef0f4]'
							}`}
						>
							TV Series ({tvCustomFormats.length})
						</button>
					</div>
					<p class="text-[13px] text-[#8e96a6] tabular-nums">
						{visibleCustomFormats.length} custom format(s) (Recyclarr / TRaSH compatible)
					</p>
				</div>
				<button
					type="button"
					onclick={() => {
						cfEditing = null;
						cfModalOpen = true;
					}}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add custom format</span>
				</button>
			</div>

			{#if cfScope === 'series' && tvCfSchemaError}
				<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 px-4 py-3 text-[13px] text-rose-300">
					{tvCfSchemaError} Adding visual conditions is disabled until the TV schema is available.
				</div>
			{/if}

			{#if visibleCustomFormats.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No custom formats yet. Add one or sync via Recyclarr.
				</div>
			{:else}
				<div class="grid gap-4 md:grid-cols-2 lg:grid-cols-3">
					{#each visibleCustomFormats as cf (cf.id)}
						<div class="flex flex-col justify-between rounded-xl border border-[#252936] bg-[#13151b] p-5">
							<div>
								<h2 class="text-lg font-semibold text-[#eef0f4]">{cf.name}</h2>
								<p class="mt-2 text-[13px] text-[#8e96a6]">
									{cf.specifications.map((sp) => `${sp.negate ? '!' : ''}${sp.name || sp.implementationName}`).join(' · ') || 'No specifications'}
								</p>
							</div>
							<div class="mt-4 flex justify-end gap-2 border-t border-[#252936] pt-3">
								<button
									type="button"
									onclick={() => {
										cfEditing = cf;
										cfModalOpen = true;
									}}
									class="inline-flex items-center gap-1 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
								>
									<Pencil size={12} />
									<span>Edit / JSON</span>
								</button>
								<button
									type="button"
									onclick={() => void deleteCustomFormat(cf)}
									class="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-1.5 text-[13px] text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
								>
									<Trash2 size={12} />
									<span>Delete</span>
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}
		</div>
	{:else if activeTab === 'indexers'}
		<div class="space-y-4">
			<div class="flex justify-end">
				<button
					type="button"
					onclick={() => openProviderModal('indexer', null)}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add indexer</span>
				</button>
			</div>

			{#if indexers.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No Torznab or Newznab indexers configured.
				</div>
			{:else}
				<div class="grid gap-4 md:grid-cols-2">
					{#each indexers as idx (idx.id)}
						<div class="flex items-center justify-between rounded-xl border border-[#252936] bg-[#13151b] p-5">
							<div>
								<div class="flex items-baseline gap-2.5">
									<h2 class="text-lg font-semibold text-[#eef0f4]">{idx.name}</h2>
									<span class="text-[13px] text-sky-400">{idx.implementationName}</span>
								</div>
								<p class="mt-1 text-[13px] text-[#8e96a6] tabular-nums">
									RSS: {idx.enableRss ? 'On' : 'Off'} · Auto: {idx.enableAutomaticSearch ? 'On' : 'Off'} · Priority {idx.priority}
								</p>
							</div>
							<div class="flex gap-2">
								<button
									type="button"
									onclick={() => openProviderModal('indexer', idx)}
									class="rounded-lg border border-[#252936] bg-[#1a1d26] p-2 text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
									aria-label={`Edit ${idx.name}`}
								>
									<Pencil size={14} />
								</button>
								<button
									type="button"
									onclick={() => void deleteIndexer(idx)}
									class="rounded-lg border border-rose-500/30 bg-rose-500/10 p-2 text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
									aria-label={`Delete ${idx.name}`}
								>
									<Trash2 size={14} />
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}
		</div>
	{:else if activeTab === 'indexerproxies'}
		<div class="space-y-4">
			<div class="flex items-center justify-between gap-4">
				<p class="text-[13px] text-[#8e96a6]">
					Route matching indexers through HTTP, SOCKS5, or FlareSolverr proxies via tags.
				</p>
				<button
					type="button"
					onclick={() => openProxyModal(null)}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add proxy</span>
				</button>
			</div>

			{#if indexerProxies.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No indexer proxies configured.
				</div>
			{:else}
				<div class="grid gap-4 md:grid-cols-2">
					{#each indexerProxies as proxy (proxy.id)}
						<div class="flex items-center justify-between rounded-xl border border-[#252936] bg-[#13151b] p-5">
							<div class="min-w-0">
								<div class="flex items-baseline gap-2.5">
									<h2 class="truncate text-lg font-semibold text-[#eef0f4]">{proxy.name}</h2>
									<span class="text-[13px] font-medium text-sky-400">{proxyKindLabel(proxy.kind)}</span>
								</div>
								<p class="mt-1 font-mono text-[13px] text-[#8e96a6] tabular-nums">
									{proxy.host}:{proxy.port}
									{#if proxy.requestTimeout > 0}
										· {proxy.requestTimeout}s timeout
									{/if}
								</p>
								{#if proxy.tags && proxy.tags.length > 0}
									<p class="mt-1 text-[13px] text-[#61697a]">
										Tags: {proxy.tags.map((id) => tagNames[id] ?? `#${id}`).join(', ')}
									</p>
								{/if}
							</div>
							<div class="flex shrink-0 gap-2">
								<button
									type="button"
									onclick={() => openProxyModal(proxy)}
									class="rounded-lg border border-[#252936] bg-[#1a1d26] p-2 text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
									aria-label={`Edit ${proxy.name}`}
								>
									<Pencil size={14} />
								</button>
								<button
									type="button"
									onclick={() => void deleteProxy(proxy)}
									class="rounded-lg border border-rose-500/30 bg-rose-500/10 p-2 text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
									aria-label={`Delete ${proxy.name}`}
								>
									<Trash2 size={14} />
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}
		</div>
	{:else if activeTab === 'indexerstats'}
		<div class="min-w-0 space-y-6">
			<section class="flex flex-wrap items-center justify-between gap-4 rounded-xl border border-[#252936] bg-[#13151b] p-5">
				<div>
					<h2 class="text-lg font-semibold text-[#eef0f4]">Built-in Torznab proxy</h2>
					<p class="mt-0.5 text-[13px] text-[#8e96a6]">
						Connect external apps to Telecine's aggregated Torznab endpoint using your Telecine API key.
					</p>
				</div>
				<div class="flex min-w-0 flex-wrap items-center gap-2">
					<code class="max-w-full break-all rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 font-mono text-[13px] text-[#f5b82e]">
						{torznabUrl}
					</code>
					<button
						type="button"
						onclick={() => void copyTorznabUrl()}
						class="inline-flex items-center gap-1.5 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
					>
						{#if copiedTorznab}
							<Check size={13} class="text-emerald-400" />
							<span>Copied</span>
						{:else}
							<Copy size={13} />
							<span>Copy URL</span>
						{/if}
					</button>
				</div>
			</section>

			<section class="rounded-xl border border-[#252936] bg-[#13151b] p-5">
				<h2 class="text-lg font-semibold text-[#eef0f4]">Per-indexer telemetry</h2>
				{#if indexerStats.length === 0}
					<p class="mt-3 text-sm text-[#8e96a6]">No indexer stats recorded yet.</p>
				{:else}
					<div class="mt-4 overflow-x-auto">
						<table class="w-full min-w-[680px] border-collapse text-left text-[13px]">
							<thead class="border-b border-[#252936] text-[#8e96a6]">
								<tr>
									<th scope="col" class="py-2.5 pr-4 font-semibold">Indexer</th>
									<th scope="col" class="px-3 py-2.5 text-right font-semibold">Queries</th>
									<th scope="col" class="px-3 py-2.5 text-right font-semibold">RSS</th>
									<th scope="col" class="px-3 py-2.5 text-right font-semibold">Grabs</th>
									<th scope="col" class="px-3 py-2.5 text-right font-semibold">Failed queries</th>
									<th scope="col" class="px-3 py-2.5 text-right font-semibold">Failed grabs</th>
									<th scope="col" class="py-2.5 pl-3 text-right font-semibold">Avg latency</th>
								</tr>
							</thead>
							<tbody class="divide-y divide-[#252936]/70">
								{#each indexerStats as row (row.indexerId)}
									<tr>
										<td class="py-2.5 pr-4 font-medium text-[#eef0f4]">{row.indexerName}</td>
										<td class="px-3 py-2.5 text-right text-[#eef0f4] tabular-nums">{row.numberOfQueries}</td>
										<td class="px-3 py-2.5 text-right text-[#8e96a6] tabular-nums">{row.numberOfRssQueries}</td>
										<td class="px-3 py-2.5 text-right text-emerald-400 tabular-nums">{row.numberOfGrabs}</td>
										<td class={`px-3 py-2.5 text-right tabular-nums ${row.numberOfFailedQueries > 0 ? 'text-rose-400' : 'text-[#8e96a6]'}`}>
											{row.numberOfFailedQueries}
										</td>
										<td class={`px-3 py-2.5 text-right tabular-nums ${row.numberOfFailedGrabs > 0 ? 'text-rose-400' : 'text-[#8e96a6]'}`}>
											{row.numberOfFailedGrabs}
										</td>
										<td class="py-2.5 pl-3 text-right text-[#8e96a6] tabular-nums">
											{Math.round(row.averageResponseTime)} ms
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</section>
		</div>
	{:else if activeTab === 'downloadclients'}
		<div class="min-w-0 space-y-6">
			<div class="flex justify-end">
				<button
					type="button"
					onclick={() => openProviderModal('downloadclient', null)}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add download client</span>
				</button>
			</div>

			{#if downloadClients.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No download clients configured.
				</div>
			{:else}
				<div class="grid gap-4 md:grid-cols-2">
					{#each downloadClients as dc (dc.id)}
						<div class="flex items-center justify-between rounded-xl border border-[#252936] bg-[#13151b] p-5">
							<div>
								<div class="flex items-baseline gap-2.5">
									<h2 class="text-lg font-semibold text-[#eef0f4]">{dc.name}</h2>
									<span class={`text-[13px] font-medium ${dc.enable ? 'text-emerald-400' : 'text-[#8e96a6]'}`}>
										{dc.enable ? 'Enabled' : 'Disabled'}
									</span>
								</div>
								<p class="mt-1 text-[13px] text-[#8e96a6] tabular-nums">
									{dc.implementationName} ({dc.protocol}) · Priority {dc.priority}
								</p>
							</div>
							<div class="flex gap-2">
								<button
									type="button"
									onclick={() => openProviderModal('downloadclient', dc)}
									class="rounded-lg border border-[#252936] bg-[#1a1d26] p-2 text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
									aria-label={`Edit ${dc.name}`}
								>
									<Pencil size={14} />
								</button>
								<button
									type="button"
									onclick={() => void deleteDownloadClient(dc)}
									class="rounded-lg border border-rose-500/30 bg-rose-500/10 p-2 text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
									aria-label={`Delete ${dc.name}`}
								>
									<Trash2 size={14} />
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}

			<!-- Remote Path Mappings -->
			<div class="space-y-4 rounded-xl border border-[#252936] bg-[#13151b] p-5">
				<div>
					<h2 class="text-lg font-semibold text-[#eef0f4]">Remote path mappings</h2>
					<p class="text-[13px] text-[#8e96a6]">Translate download client container paths to local host paths.</p>
				</div>
				<form onsubmit={addRemotePathMapping} class="grid gap-2.5 sm:grid-cols-4">
					<input
						type="text"
						bind:value={newMapping.host}
						placeholder="Host (e.g. qbittorrent)"
						required
						class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 text-[13px] text-[#eef0f4]"
					/>
					<input
						type="text"
						bind:value={newMapping.remotePath}
						placeholder="Remote path (/downloads/)"
						required
						class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 font-mono text-[13px] text-[#eef0f4]"
					/>
					<input
						type="text"
						bind:value={newMapping.localPath}
						placeholder="Local path (/mnt/downloads/)"
						required
						class="rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-1.5 font-mono text-[13px] text-[#eef0f4]"
					/>
					<button
						type="submit"
						class="inline-flex items-center justify-center gap-1 rounded-lg border border-[#252936] bg-[#1a1d26] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#e5a00d]/50"
					>
						<Plus size={13} />
						<span>Add mapping</span>
					</button>
				</form>
				{#if remoteMappings.length > 0}
					<div class="divide-y divide-[#252936] rounded-lg border border-[#252936] bg-[#0b0c0f]/60">
						{#each remoteMappings as rm (rm.id)}
							<div class="flex items-center justify-between px-3.5 py-2 font-mono text-[13px]">
								<span>{rm.host}: {rm.remotePath} -> {rm.localPath}</span>
								<button
									type="button"
									onclick={() => void deleteRemotePathMapping(rm.id)}
									class="text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-rose-300"
									aria-label="Remove mapping"
								>
									<Trash2 size={13} />
								</button>
							</div>
						{/each}
					</div>
				{/if}
			</div>
		</div>
	{:else if activeTab === 'notifications'}
		<div class="space-y-4">
			<div class="flex justify-end">
				<button
					type="button"
					onclick={() => openProviderModal('notification', null)}
					class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
				>
					<Plus size={14} />
					<span>Add notification</span>
				</button>
			</div>

			{#if notifications.length === 0}
				<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
					No notification connections configured.
				</div>
			{:else}
				<div class="grid gap-4 md:grid-cols-2">
					{#each notifications as n (n.id)}
						<div class="flex items-center justify-between rounded-xl border border-[#252936] bg-[#13151b] p-5">
							<div>
								<div class="flex items-baseline gap-2.5">
									<h2 class="text-lg font-semibold text-[#eef0f4]">{n.name}</h2>
									<span class="text-[13px] text-[#f5b82e]">{n.implementationName}</span>
								</div>
								<p class="mt-1 text-[13px] text-[#8e96a6]">
									{[
										notificationScopeLabel(n),
										n.onGrab && 'Grab',
										n.onDownload && 'Import',
										n.onUpgrade && 'Upgrade',
										n.onHealthIssue && 'Health'
									]
										.filter(Boolean)
										.join(' · ') || 'No triggers'}
								</p>
							</div>
							<div class="flex gap-2">
								<button
									type="button"
									onclick={() => openProviderModal('notification', n)}
									class="rounded-lg border border-[#252936] bg-[#1a1d26] p-2 text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
									aria-label={`Edit ${n.name}`}
								>
									<Pencil size={14} />
								</button>
								<button
									type="button"
									onclick={() => void deleteNotification(n)}
									class="rounded-lg border border-rose-500/30 bg-rose-500/10 p-2 text-rose-300 transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-rose-500/20"
									aria-label={`Delete ${n.name}`}
								>
									<Trash2 size={14} />
								</button>
							</div>
						</div>
					{/each}
				</div>
			{/if}
		</div>
	{:else if activeTab === 'subtitles'}
		<SubtitleSettingsTab />
	{:else if activeTab === 'mediamanagement'}
		{#if namingCfg && mediaMgmtCfg}
			<form onsubmit={saveMediaAndNaming} class="space-y-6">
				<section class="space-y-4 rounded-xl border border-[#252936] bg-[#13151b] p-6">
					<h2 class="text-lg font-semibold text-[#eef0f4]">Movie naming</h2>
					<div class="grid gap-4 sm:grid-cols-2">
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={namingCfg.renameMovies} class="accent-[#e5a00d]" />
							<span>Rename movies</span>
						</label>
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={namingCfg.replaceIllegalCharacters} class="accent-[#e5a00d]" />
							<span>Replace illegal characters</span>
						</label>
					</div>

					<div class="grid gap-4 sm:grid-cols-2">
						<div>
							<label for="naming-colon" class="block text-[13px] font-medium text-[#8e96a6]">Colon replacement</label>
							<select
								id="naming-colon"
								bind:value={namingCfg.colonReplacementFormat}
								onchange={() => void previewNaming()}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
							>
								<option value="smart">Smart replace</option>
								<option value="delete">Delete</option>
								<option value="dash">Dash (-)</option>
								<option value="spaceDash">Space dash ( -)</option>
								<option value="spaceDashSpace">Space dash space ( - )</option>
							</select>
						</div>
						<div>
							<label for="naming-folder" class="block text-[13px] font-medium text-[#8e96a6]">Movie folder format</label>
							<input
								id="naming-folder"
								type="text"
								bind:value={namingCfg.movieFolderFormat}
								oninput={() => void previewNaming()}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
					</div>

					<div>
						<label for="naming-file" class="block text-[13px] font-medium text-[#8e96a6]">Standard movie format</label>
						<input
							id="naming-file"
							type="text"
							bind:value={namingCfg.standardMovieFormat}
							oninput={() => void previewNaming()}
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
						/>
					</div>

					{#if namingExamples}
						<div class="space-y-1 rounded-lg border border-[#252936] bg-[#0b0c0f] p-3.5 font-mono text-[13px] text-[#8e96a6]">
							<p>Folder preview: <span class="text-[#f5b82e]">{namingExamples.movieFolderExample}</span></p>
							<p>File preview: <span class="text-[#eef0f4]">{namingExamples.movieExample}</span></p>
						</div>
					{/if}
				</section>

				<section class="space-y-4 rounded-xl border border-[#252936] bg-[#13151b] p-6">
					<h2 class="text-lg font-semibold text-[#eef0f4]">Importing &amp; file management</h2>
					<div class="grid gap-4 sm:grid-cols-2">
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={mediaMgmtCfg.copyUsingHardlinks} class="accent-[#e5a00d]" />
							<span>Use hardlinks instead of copy</span>
						</label>
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={mediaMgmtCfg.enableMediaInfo} class="accent-[#e5a00d]" />
							<span>Analyze video files (ffprobe MediaInfo)</span>
						</label>
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={mediaMgmtCfg.deleteEmptyFolders} class="accent-[#e5a00d]" />
							<span>Delete empty folders</span>
						</label>
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={mediaMgmtCfg.importExtraFiles} class="accent-[#e5a00d]" />
							<span>Import extra files (subtitles)</span>
						</label>
					</div>

					<div class="grid gap-4 sm:grid-cols-3">
						<div>
							<label for="mm-propers" class="block text-[13px] font-medium text-[#8e96a6]">Propers &amp; repacks</label>
							<select
								id="mm-propers"
								bind:value={mediaMgmtCfg.downloadPropersAndRepacks}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
							>
								<option value="preferAndUpgrade">Prefer and upgrade</option>
								<option value="doNotUpgrade">Do not upgrade</option>
								<option value="doNotPrefer">Do not prefer</option>
							</select>
						</div>
						<div>
							<label for="mm-recycle" class="block text-[13px] font-medium text-[#8e96a6]">Recycle bin path</label>
							<input
								id="mm-recycle"
								type="text"
								bind:value={mediaMgmtCfg.recycleBin}
								placeholder="Optional path"
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="mm-space" class="block text-[13px] font-medium text-[#8e96a6]">Min free space (MB)</label>
							<input
								id="mm-space"
								type="number"
								min="0"
								bind:value={mediaMgmtCfg.minimumFreeSpaceWhenImporting}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] tabular-nums"
							/>
						</div>
					</div>
				</section>

				<div class="flex justify-end">
					<button
						type="submit"
						disabled={savingMedia}
						class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-5 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
					>
						<Save size={15} />
						<span>{savingMedia ? 'Saving...' : 'Save media & naming'}</span>
					</button>
				</div>
			</form>
		{/if}
	{:else if activeTab === 'tvnaming'}
		{#if !tvNamingCfg}
			<div class="rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center text-sm text-[#8e96a6]">
				TV naming config endpoint is unavailable.
			</div>
		{:else}
			<form onsubmit={saveTvNaming} class="space-y-6">
				<section class="space-y-4 rounded-xl border border-[#252936] bg-[#13151b] p-6">
					<h2 class="text-lg font-semibold text-[#eef0f4]">TV episode &amp; folder naming</h2>

					<div class="grid gap-4 sm:grid-cols-2">
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={tvNamingCfg.renameEpisodes} class="accent-[#e5a00d]" />
							<span>Rename episodes</span>
						</label>
						<label class="flex items-center gap-2.5 text-sm text-[#eef0f4]">
							<input type="checkbox" bind:checked={tvNamingCfg.replaceIllegalCharacters} class="accent-[#e5a00d]" />
							<span>Replace illegal characters</span>
						</label>
					</div>

					<div class="grid gap-4 sm:grid-cols-2">
						<div>
							<label for="tv-colon" class="block text-[13px] font-medium text-[#8e96a6]">Colon replacement</label>
							<select
								id="tv-colon"
								bind:value={tvNamingCfg.colonReplacementFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
							>
								<option value="smart">Smart replace</option>
								<option value="delete">Delete</option>
								<option value="dash">Dash (-)</option>
								<option value="spaceDash">Space dash ( -)</option>
								<option value="spaceDashSpace">Space dash space ( - )</option>
								<option value="custom">Custom</option>
							</select>
						</div>

						<div>
							<label for="tv-multi" class="block text-[13px] font-medium text-[#8e96a6]">Multi-episode style</label>
							<select
								id="tv-multi"
								bind:value={tvNamingCfg.multiEpisodeStyle}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
							>
								<option value="extend">Extend (S01E01-02-03)</option>
								<option value="duplicate">Duplicate (S01E01-S01E02)</option>
								<option value="repeat">Repeat (S01E01E02)</option>
								<option value="scene">Scene (S01E01-E02)</option>
								<option value="range">Range (S01E01-03)</option>
								<option value="prefixedRange">Prefixed range (S01E01-E03)</option>
							</select>
						</div>
					</div>

					{#if tvNamingCfg.colonReplacementFormat === 'custom'}
						<div>
							<label for="tv-colon-custom" class="block text-[13px] font-medium text-[#8e96a6]">Custom colon replacement</label>
							<input
								id="tv-colon-custom"
								type="text"
								bind:value={tvNamingCfg.customColonReplacementFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
					{/if}

					<div class="space-y-4">
						<div>
							<label for="tv-fmt-std" class="block text-[13px] font-medium text-[#8e96a6]">Standard episode format</label>
							<input
								id="tv-fmt-std"
								type="text"
								bind:value={tvNamingCfg.standardEpisodeFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="tv-fmt-daily" class="block text-[13px] font-medium text-[#8e96a6]">Daily episode format</label>
							<input
								id="tv-fmt-daily"
								type="text"
								bind:value={tvNamingCfg.dailyEpisodeFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="tv-fmt-anime" class="block text-[13px] font-medium text-[#8e96a6]">Anime episode format</label>
							<input
								id="tv-fmt-anime"
								type="text"
								bind:value={tvNamingCfg.animeEpisodeFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
					</div>

					<div class="grid gap-4 sm:grid-cols-3">
						<div>
							<label for="tv-series-folder" class="block text-[13px] font-medium text-[#8e96a6]">Series folder format</label>
							<input
								id="tv-series-folder"
								type="text"
								bind:value={tvNamingCfg.seriesFolderFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="tv-season-folder" class="block text-[13px] font-medium text-[#8e96a6]">Season folder format</label>
							<input
								id="tv-season-folder"
								type="text"
								bind:value={tvNamingCfg.seasonFolderFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="tv-specials-folder" class="block text-[13px] font-medium text-[#8e96a6]">Specials folder format</label>
							<input
								id="tv-specials-folder"
								type="text"
								bind:value={tvNamingCfg.specialsFolderFormat}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-[13px] text-[#eef0f4]"
							/>
						</div>
					</div>
				</section>

				<div class="flex justify-end">
					<button
						type="submit"
						disabled={savingTvNaming}
						class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-5 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
					>
						<Save size={15} />
						<span>{savingTvNaming ? 'Saving...' : 'Save TV naming'}</span>
					</button>
				</div>
			</form>
		{/if}
	{:else if activeTab === 'general'}
		<div class="min-w-0 space-y-6">
			{#if hostCfg}
				<form onsubmit={saveHostConfig} class="space-y-4 rounded-xl border border-[#252936] bg-[#13151b] p-6">
					<div class="flex flex-wrap items-center justify-between gap-3">
						<h2 class="text-lg font-semibold text-[#eef0f4]">Host &amp; security</h2>
						<div class="flex min-w-0 max-w-full flex-wrap items-center gap-2">
							<span class="shrink-0 text-[13px] text-[#8e96a6]">API key:</span>
							<code class="min-w-0 max-w-full break-all rounded border border-[#252936] bg-[#0b0c0f] px-2.5 py-1 font-mono text-[13px] text-[#f5b82e]">
								{hostCfg.apiKey}
							</code>
							<button
								type="button"
								onclick={() => void copyApiKey()}
								class="inline-flex shrink-0 items-center gap-1 rounded-lg border border-[#252936] bg-[#1a1d26] px-2.5 py-1 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
							>
								{#if copiedApiKey}
									<Check size={13} class="text-emerald-400" />
								{:else}
									<Copy size={13} />
								{/if}
								<span>Copy</span>
							</button>
						</div>
					</div>

					<div class="grid gap-4 sm:grid-cols-3">
						<div>
							<label for="host-name" class="block text-[13px] font-medium text-[#8e96a6]">Instance name</label>
							<input
								id="host-name"
								type="text"
								bind:value={hostCfg.instanceName}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="host-urlbase" class="block text-[13px] font-medium text-[#8e96a6]">URL base</label>
							<input
								id="host-urlbase"
								type="text"
								bind:value={hostCfg.urlBase}
								placeholder="/radarr"
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-sm text-[#eef0f4]"
							/>
						</div>
						<div>
							<label for="host-log" class="block text-[13px] font-medium text-[#8e96a6]">Log level</label>
							<select
								id="host-log"
								bind:value={hostCfg.logLevel}
								class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
							>
								<option value="info">Info</option>
								<option value="debug">Debug</option>
								<option value="trace">Trace</option>
								<option value="warn">Warn</option>
							</select>
						</div>
					</div>

					<div class="flex justify-end">
						<button
							type="submit"
							disabled={savingHost}
							class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e]"
						>
							<Save size={14} />
							<span>{savingHost ? 'Saving...' : 'Save host settings'}</span>
						</button>
					</div>
				</form>
			{/if}

			<form onsubmit={saveAuthSettings} class="space-y-4 rounded-xl border border-[#252936] bg-[#13151b] p-6">
				<div class="flex flex-wrap items-center justify-between gap-3">
					<h2 class="text-lg font-semibold text-[#eef0f4]">Authentication</h2>
					<span class="text-[13px] text-[#8e96a6]">
						{authConfig?.hasCredentials ? 'Account configured' : 'No browser password set'}
					</span>
				</div>

				<div class="grid gap-4 sm:grid-cols-2">
					<div>
						<label for="auth-method" class="block text-[13px] font-medium text-[#8e96a6]">Auth method</label>
						<select
							id="auth-method"
							bind:value={authMethodInput}
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
						>
							<option value="forms">Forms (username &amp; password)</option>
							<option value="none">None (disabled)</option>
							<option value="external">External proxy</option>
						</select>
					</div>

					<div>
						<label for="auth-username" class="block text-[13px] font-medium text-[#8e96a6]">Username</label>
						<input
							id="auth-username"
							type="text"
							bind:value={authUsernameInput}
							placeholder="admin"
							autocomplete="username"
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
						/>
					</div>

					<div>
						<label for="auth-password" class="block text-[13px] font-medium text-[#8e96a6]">New password</label>
						<input
							id="auth-password"
							type="password"
							bind:value={authPasswordInput}
							placeholder={authConfig?.hasCredentials ? 'Leave blank to keep current password' : 'Minimum 4 characters'}
							autocomplete="new-password"
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
						/>
					</div>

					<div>
						<label for="auth-password-confirm" class="block text-[13px] font-medium text-[#8e96a6]">Confirm password</label>
						<input
							id="auth-password-confirm"
							type="password"
							bind:value={authConfirmInput}
							placeholder="Re-enter new password"
							autocomplete="new-password"
							class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
						/>
					</div>
				</div>

				<div class="flex justify-end">
					<button
						type="submit"
						disabled={savingAuth}
						class="inline-flex items-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
					>
						<Save size={14} />
						<span>{savingAuth ? 'Saving...' : 'Save authentication'}</span>
					</button>
				</div>
			</form>

			<div class="grid gap-6 lg:grid-cols-2">
				<!-- Health -->
				<section class="space-y-3 rounded-xl border border-[#252936] bg-[#13151b] p-5">
					<h2 class="text-lg font-semibold text-[#eef0f4]">System health</h2>
					{#if healthChecks.length === 0}
						<div class="flex items-center gap-2 rounded-lg border border-emerald-500/30 bg-emerald-500/10 p-3 text-[13px] text-emerald-300">
							<CheckCircle2 size={15} />
							<span>All health checks passing.</span>
						</div>
					{:else}
						<div class="space-y-2">
							{#each healthChecks as hc (hc.id)}
								<div class="flex items-start gap-2.5 rounded-lg border border-[#252936] bg-[#0b0c0f] p-3 text-[13px]">
									<AlertTriangle
										size={15}
										class={hc.type === 'error' ? 'mt-0.5 shrink-0 text-rose-400' : 'mt-0.5 shrink-0 text-[#e5a00d]'}
									/>
									<div>
										<p class="font-medium text-[#eef0f4]">{hc.source}</p>
										<p class="text-[#8e96a6]">{hc.message}</p>
									</div>
								</div>
							{/each}
						</div>
					{/if}

					{#if systemStatus}
						<div class="grid grid-cols-2 gap-2 pt-2 text-[13px] text-[#8e96a6] tabular-nums">
							<div>Version: <span class="text-[#eef0f4]">{systemStatus.version}</span></div>
							<div>Runtime: <span class="text-[#eef0f4]">{systemStatus.runtimeVersion}</span></div>
							<div>OS: <span class="text-[#eef0f4]">{systemStatus.osName}/{systemStatus.osVersion}</span></div>
							<div>DB: <span class="text-[#eef0f4]">{systemStatus.databaseType} {systemStatus.databaseVersion}</span></div>
						</div>
					{/if}
				</section>

				<!-- Scheduled Tasks -->
				<section class="space-y-3 rounded-xl border border-[#252936] bg-[#13151b] p-5">
					<div class="flex items-center justify-between">
						<h2 class="text-lg font-semibold text-[#eef0f4]">Scheduled tasks</h2>
						<div class="flex gap-2">
							<button
								type="button"
								onclick={() => void runCommand('RssSync', 'RSS Sync')}
								class="inline-flex items-center gap-1 rounded border border-[#252936] bg-[#1a1d26] px-2.5 py-1 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
							>
								<Play size={12} /> RSS sync
							</button>
							<button
								type="button"
								onclick={() => void runCommand('Housekeeping', 'Housekeeping')}
								class="inline-flex items-center gap-1 rounded border border-[#252936] bg-[#1a1d26] px-2.5 py-1 text-[13px] text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#32384a]"
							>
								<Play size={12} /> Housekeeping
							</button>
						</div>
					</div>
					{#if tasks.length === 0}
						<p class="text-[13px] text-[#8e96a6]">No background tasks registered.</p>
					{:else}
						<div class="divide-y divide-[#252936] rounded-lg border border-[#252936] bg-[#0b0c0f]/60">
							{#each tasks as task (task.id)}
								<div class="flex items-center justify-between px-3 py-2.5 text-[13px]">
									<div>
										<p class="font-medium text-[#eef0f4]">{task.name}</p>
										<p class="text-[13px] text-[#8e96a6] tabular-nums">Every {task.interval}m</p>
									</div>
									<span class="text-[13px] text-[#8e96a6] tabular-nums">
										Next: {formatDateTime(task.nextExecution)}
									</span>
								</div>
							{/each}
						</div>
					{/if}
				</section>
			</div>
		</div>
	{/if}
</div>

<ProviderEditorModal
	open={providerModalOpen}
	kind={providerModalKind}
	schemas={activeProviderSchemas}
	editing={providerEditing}
	onclose={() => (providerModalOpen = false)}
	onsave={saveProvider}
	ontest={testProvider}
/>

<QualityProfileModal
	open={profileModalOpen}
	schema={profileScope === 'series' ? (tvProfileSchema ?? profileSchema) : profileSchema}
	editing={profileEditing}
	{languages}
	onclose={() => (profileModalOpen = false)}
	onsave={saveQualityProfile}
/>

<CustomFormatModal
	open={cfModalOpen}
	schemas={cfScope === 'series' ? tvCfSchemas : cfSchemas}
	schemaError={cfScope === 'series' ? tvCfSchemaError : ''}
	editing={cfEditing}
	onclose={() => (cfModalOpen = false)}
	onsave={saveCustomFormat}
/>

<!-- Indexer Proxy Modal -->
<ModalDialog
	open={proxyModalOpen}
	size="md"
	title={proxyEditing ? `Edit proxy: ${proxyEditing.name}` : 'Add indexer proxy'}
	subtitle="Configure HTTP, SOCKS5, or FlareSolverr proxy routing for tagged indexers."
	onclose={() => (proxyModalOpen = false)}
>
	<form id="proxy-editor-form" onsubmit={saveProxy} class="space-y-4">
		<div class="grid gap-4 sm:grid-cols-2">
			<div>
				<label for="proxy-kind" class="block text-[13px] font-medium text-[#eef0f4]">Proxy type</label>
				<select
					id="proxy-kind"
					value={proxyKind}
					onchange={(e) => handleProxyKindChange(e.currentTarget.value as IndexerProxyKind)}
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
				>
					<option value="http">HTTP</option>
					<option value="socks5">SOCKS5</option>
					<option value="flaresolverr">FlareSolverr</option>
				</select>
			</div>

			<div>
				<label for="proxy-name" class="block text-[13px] font-medium text-[#eef0f4]">Name</label>
				<input
					id="proxy-name"
					type="text"
					bind:value={proxyName}
					required
					placeholder="FlareSolverr"
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
				/>
			</div>
		</div>

		<div class="grid gap-4 sm:grid-cols-3">
			<div class="sm:col-span-2">
				<label for="proxy-host" class="block text-[13px] font-medium text-[#eef0f4]">Host</label>
				<input
					id="proxy-host"
					type="text"
					bind:value={proxyHost}
					required
					placeholder="http://flaresolverr"
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-sm text-[#eef0f4]"
				/>
			</div>

			<div>
				<label for="proxy-port" class="block text-[13px] font-medium text-[#eef0f4]">Port</label>
				<input
					id="proxy-port"
					type="number"
					min="1"
					max="65535"
					bind:value={proxyPort}
					required
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] tabular-nums"
				/>
			</div>
		</div>

		<div class="grid gap-4 sm:grid-cols-3">
			<div>
				<label for="proxy-user" class="block text-[13px] font-medium text-[#8e96a6]">Username</label>
				<input
					id="proxy-user"
					type="text"
					bind:value={proxyUsername}
					placeholder="Optional"
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4]"
				/>
			</div>

			<div>
				<label for="proxy-pass" class="block text-[13px] font-medium text-[#8e96a6]">Password</label>
				<input
					id="proxy-pass"
					type="password"
					autocomplete="off"
					bind:value={proxyPassword}
					placeholder={proxyEditing?.password ? '********' : 'Optional'}
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 font-mono text-sm text-[#eef0f4]"
				/>
			</div>

			<div>
				<label for="proxy-timeout" class="block text-[13px] font-medium text-[#8e96a6]">Timeout (s)</label>
				<input
					id="proxy-timeout"
					type="number"
					min="0"
					bind:value={proxyTimeout}
					class="mt-1.5 w-full rounded-lg border border-[#252936] bg-[#0b0c0f] px-3 py-2 text-sm text-[#eef0f4] tabular-nums"
				/>
			</div>
		</div>

		{#if tags.length > 0}
			<div>
				<span class="block text-[13px] font-medium text-[#8e96a6]">Tags</span>
				<div class="mt-1.5 flex flex-wrap gap-1.5">
					{#each tags as tag (tag.id)}
						{@const active = proxyTags.includes(tag.id)}
						<button
							type="button"
							aria-pressed={active}
							onclick={() => toggleProxyTag(tag.id)}
							class={`rounded-lg border px-2.5 py-1 text-[13px] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
								active
									? 'border-[#e5a00d]/50 bg-[#e5a00d]/15 text-[#f5b82e]'
									: 'border-[#252936] bg-[#0b0c0f] text-[#8e96a6] hover:text-[#eef0f4]'
							}`}
						>
							{tag.label}
						</button>
					{/each}
				</div>
			</div>
		{/if}
	</form>

	{#snippet footer()}
		<button
			type="button"
			onclick={() => (proxyModalOpen = false)}
			class="rounded-lg border border-[#252936] px-3.5 py-2 text-[13px] font-medium text-[#8e96a6]"
		>
			Cancel
		</button>
		<button
			type="submit"
			form="proxy-editor-form"
			disabled={savingProxy}
			class="inline-flex items-center gap-1.5 rounded-lg bg-[#e5a00d] px-4 py-2 text-[13px] font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:opacity-50"
		>
			<Save size={14} />
			<span>{savingProxy ? 'Saving...' : 'Save proxy'}</span>
		</button>
	{/snippet}
</ModalDialog>
