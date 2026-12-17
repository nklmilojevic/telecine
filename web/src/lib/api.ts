import type {
	AuthStatusResource,
	BazarrMigrationReport,
	BlocklistResource,
	CommandPostRequest,
	CommandResource,
	CustomFormatResource,
	CustomFormatSpecificationSchema,
	DiskSpaceResource,
	DownloadClientResource,
	HealthResource,
	HistoryResource,
	HostConfigResource,
	IndexerResource,
	LanguageResource,
	ManualImportReprocessResource,
	ManualImportResource,
	MediaManagementConfigResource,
	MovieResource,
	NamingConfigResource,
	NamingExampleResource,
	NotificationResource,
	PagingResource,
	ProwlarrMigrationReport,
	QualityProfileResource,
	QueueResource,
	QueueStatusResource,
	RadarrMigrationReport,
	ReleaseResource,
	RemotePathMappingResource,
	RootFolderResource,
	SonarrMigrationReport,
	SystemResource,
	TagResource,
	TaskResource
} from './types';
import { apiFetch, qs, type DeleteResult } from './api/client';

export {
	ApiError,
	type DeleteResult,
	apiFetch,
	clearStoredApiKey,
	getStoredApiKey,
	initApiKeyFromLocation,
	onUnauthorized,
	setStoredApiKey
} from './api/client';

export const authApi = {
	status: (apiKeyOverride?: string) =>
		apiFetch<AuthStatusResource>('/api/v3/auth/status', {
			apiKeyOverride,
			skipUnauthorizedHook: true
		}),
	setup: (body: { username: string; password: string; rememberMe?: boolean }) =>
		apiFetch<AuthStatusResource>('/api/v3/auth/setup', {
			method: 'POST',
			body: JSON.stringify(body),
			skipUnauthorizedHook: true
		}),
	login: (body: { username: string; password: string; rememberMe?: boolean }) =>
		apiFetch<AuthStatusResource>('/api/v3/auth/login', {
			method: 'POST',
			body: JSON.stringify(body),
			skipUnauthorizedHook: true
		}),
	logout: () =>
		apiFetch<{ authenticated: boolean }>('/api/v3/auth/logout', {
			method: 'POST',
			skipUnauthorizedHook: true
		}),
	updateCredentials: (body: { username?: string; password?: string; authMethod?: string }) =>
		apiFetch<AuthStatusResource>('/api/v3/auth/credentials', {
			method: 'PUT',
			body: JSON.stringify(body)
		})
};

export const api = {
	// System & health
	getSystemStatus: (apiKeyOverride?: string) =>
		apiFetch<SystemResource>('/api/v3/system/status', {
			apiKeyOverride,
			skipUnauthorizedHook: Boolean(apiKeyOverride)
		}),
	getHealth: () => apiFetch<HealthResource[]>('/api/v3/health'),
	getDiskSpace: () => apiFetch<DiskSpaceResource[]>('/api/v3/diskspace'),
	getTasks: () => apiFetch<TaskResource[]>('/api/v3/system/task'),
	getLanguages: () => apiFetch<LanguageResource[]>('/api/v3/language'),

	// Commands
	listCommands: () => apiFetch<CommandResource[]>('/api/v3/command'),
	postCommand: (body: CommandPostRequest) =>
		apiFetch<CommandResource>('/api/v3/command', {
			method: 'POST',
			body: JSON.stringify(body)
		}),

	// Movies
	listMovies: () => apiFetch<MovieResource[]>('/api/v3/movie'),
	getMovie: (id: number) => apiFetch<MovieResource>(`/api/v3/movie/${id}`),
	lookupMovies: (term: string) =>
		apiFetch<MovieResource[]>(`/api/v3/movie/lookup${qs({ term })}`),
	addMovie: (movie: Partial<MovieResource>) =>
		apiFetch<MovieResource>('/api/v3/movie', {
			method: 'POST',
			body: JSON.stringify(movie)
		}),
	updateMovie: (movie: MovieResource, moveFiles = false) =>
		apiFetch<MovieResource>(`/api/v3/movie/${movie.id}${qs({ moveFiles })}`, {
			method: 'PUT',
			body: JSON.stringify(movie)
		}),
	deleteMovie: (id: number, deleteFiles = false, addImportExclusion = false) =>
		apiFetch<DeleteResult | undefined>(
			`/api/v3/movie/${id}${qs({ deleteFiles, addImportExclusion })}`,
			{ method: 'DELETE' }
		),

	// Releases (Interactive Search)
	searchReleases: (movieId: number) =>
		apiFetch<ReleaseResource[]>(`/api/v3/release${qs({ movieId })}`),
	grabRelease: (release: ReleaseResource) =>
		apiFetch<ReleaseResource>('/api/v3/release', {
			method: 'POST',
			body: JSON.stringify(release)
		}),

	// Queue
	getQueue: (params: {
		page?: number;
		pageSize?: number;
		includeMovie?: boolean;
		includeUnknownMovieItems?: boolean;
	} = {}) =>
		apiFetch<PagingResource<QueueResource>>(
			`/api/v3/queue${qs({
				page: params.page ?? 1,
				pageSize: params.pageSize ?? 50,
				includeMovie: params.includeMovie ?? true,
				includeUnknownMovieItems: params.includeUnknownMovieItems ?? true
			})}`
		),
	getQueueStatus: () => apiFetch<QueueStatusResource>('/api/v3/queue/status'),
	deleteQueueItem: (
		id: number,
		opts: { removeFromClient?: boolean; blocklist?: boolean; skipRedownload?: boolean } = {}
	) =>
		apiFetch<Record<string, never>>(
			`/api/v3/queue/${id}${qs({
				removeFromClient: opts.removeFromClient ?? true,
				blocklist: opts.blocklist ?? false,
				skipRedownload: opts.skipRedownload ?? false
			})}`,
			{ method: 'DELETE' }
		),

	// History & Blocklist
	getHistory: (params: {
		page?: number;
		pageSize?: number;
		eventType?: string;
		includeMovie?: boolean;
	} = {}) =>
		apiFetch<PagingResource<HistoryResource>>(
			`/api/v3/history${qs({
				page: params.page ?? 1,
				pageSize: params.pageSize ?? 25,
				eventType: params.eventType,
				includeMovie: params.includeMovie ?? true
			})}`
		),
	getMovieHistory: (movieId: number) =>
		apiFetch<HistoryResource[]>(`/api/v3/history/movie${qs({ movieId })}`),
	markHistoryFailed: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/history/failed/${id}`, { method: 'POST' }),
	getBlocklist: (params: { page?: number; pageSize?: number } = {}) =>
		apiFetch<PagingResource<BlocklistResource>>(
			`/api/v3/blocklist${qs({
				page: params.page ?? 1,
				pageSize: params.pageSize ?? 25
			})}`
		),
	deleteBlocklistItem: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/blocklist/${id}`, { method: 'DELETE' }),

	// Manual Import
	scanManualImport: (folder: string, filterExistingFiles = true) =>
		apiFetch<ManualImportResource[]>(
			`/api/v3/manualimport${qs({ folder, filterExistingFiles })}`
		),
	executeManualImport: (items: ManualImportReprocessResource[]) =>
		apiFetch<ManualImportReprocessResource[]>('/api/v3/manualimport', {
			method: 'POST',
			body: JSON.stringify(items)
		}),

	// Root Folders & Tags
	listRootFolders: () => apiFetch<RootFolderResource[]>('/api/v3/rootfolder'),
	createRootFolder: (path: string) =>
		apiFetch<RootFolderResource>('/api/v3/rootfolder', {
			method: 'POST',
			body: JSON.stringify({ path })
		}),
	deleteRootFolder: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/rootfolder/${id}`, { method: 'DELETE' }),
	listTags: () => apiFetch<TagResource[]>('/api/v3/tag'),

	// Quality Profiles
	listQualityProfiles: () => apiFetch<QualityProfileResource[]>('/api/v3/qualityprofile'),
	getQualityProfileSchema: () =>
		apiFetch<QualityProfileResource>('/api/v3/qualityprofile/schema'),
	createQualityProfile: (profile: QualityProfileResource) =>
		apiFetch<QualityProfileResource>('/api/v3/qualityprofile', {
			method: 'POST',
			body: JSON.stringify(profile)
		}),
	updateQualityProfile: (profile: QualityProfileResource) =>
		apiFetch<QualityProfileResource>(`/api/v3/qualityprofile/${profile.id}`, {
			method: 'PUT',
			body: JSON.stringify(profile)
		}),
	deleteQualityProfile: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/qualityprofile/${id}`, { method: 'DELETE' }),

	// Custom Formats
	listCustomFormats: () => apiFetch<CustomFormatResource[]>('/api/v3/customformat'),
	getCustomFormatSchema: () =>
		apiFetch<CustomFormatSpecificationSchema[]>('/api/v3/customformat/schema'),
	createCustomFormat: (cf: CustomFormatResource) =>
		apiFetch<CustomFormatResource>('/api/v3/customformat', {
			method: 'POST',
			body: JSON.stringify(cf)
		}),
	updateCustomFormat: (cf: CustomFormatResource) =>
		apiFetch<CustomFormatResource>(`/api/v3/customformat/${cf.id}`, {
			method: 'PUT',
			body: JSON.stringify(cf)
		}),
	deleteCustomFormat: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/customformat/${id}`, { method: 'DELETE' }),

	// Indexers
	listIndexers: () => apiFetch<IndexerResource[]>('/api/v3/indexer'),
	getIndexerSchemas: () => apiFetch<IndexerResource[]>('/api/v3/indexer/schema'),
	createIndexer: (item: IndexerResource) =>
		apiFetch<IndexerResource>('/api/v3/indexer', {
			method: 'POST',
			body: JSON.stringify(item)
		}),
	updateIndexer: (item: IndexerResource) =>
		apiFetch<IndexerResource>(`/api/v3/indexer/${item.id}`, {
			method: 'PUT',
			body: JSON.stringify(item)
		}),
	deleteIndexer: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/indexer/${id}`, { method: 'DELETE' }),
	testIndexer: (item: IndexerResource) =>
		apiFetch<void>('/api/v3/indexer/test', {
			method: 'POST',
			body: JSON.stringify(item)
		}),

	// Download Clients & Remote Path Mappings
	listDownloadClients: () => apiFetch<DownloadClientResource[]>('/api/v3/downloadclient'),
	getDownloadClientSchemas: () =>
		apiFetch<DownloadClientResource[]>('/api/v3/downloadclient/schema'),
	createDownloadClient: (item: DownloadClientResource) =>
		apiFetch<DownloadClientResource>('/api/v3/downloadclient', {
			method: 'POST',
			body: JSON.stringify(item)
		}),
	updateDownloadClient: (item: DownloadClientResource) =>
		apiFetch<DownloadClientResource>(`/api/v3/downloadclient/${item.id}`, {
			method: 'PUT',
			body: JSON.stringify(item)
		}),
	deleteDownloadClient: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/downloadclient/${id}`, { method: 'DELETE' }),
	testDownloadClient: (item: DownloadClientResource) =>
		apiFetch<void>('/api/v3/downloadclient/test', {
			method: 'POST',
			body: JSON.stringify(item)
		}),
	listRemotePathMappings: () =>
		apiFetch<RemotePathMappingResource[]>('/api/v3/remotepathmapping'),
	createRemotePathMapping: (item: Omit<RemotePathMappingResource, 'id'>) =>
		apiFetch<RemotePathMappingResource>('/api/v3/remotepathmapping', {
			method: 'POST',
			body: JSON.stringify(item)
		}),
	deleteRemotePathMapping: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/remotepathmapping/${id}`, { method: 'DELETE' }),

	// Notifications
	listNotifications: () => apiFetch<NotificationResource[]>('/api/v3/notification'),
	getNotificationSchemas: () =>
		apiFetch<NotificationResource[]>('/api/v3/notification/schema'),
	createNotification: (item: NotificationResource) =>
		apiFetch<NotificationResource>('/api/v3/notification', {
			method: 'POST',
			body: JSON.stringify(item)
		}),
	updateNotification: (item: NotificationResource) =>
		apiFetch<NotificationResource>(`/api/v3/notification/${item.id}`, {
			method: 'PUT',
			body: JSON.stringify(item)
		}),
	deleteNotification: (id: number) =>
		apiFetch<Record<string, never>>(`/api/v3/notification/${id}`, { method: 'DELETE' }),
	testNotification: (item: NotificationResource) =>
		apiFetch<void>('/api/v3/notification/test', {
			method: 'POST',
			body: JSON.stringify(item)
		}),

	// Config
	getNamingConfig: () => apiFetch<NamingConfigResource>('/api/v3/config/naming'),
	updateNamingConfig: (cfg: NamingConfigResource) =>
		apiFetch<NamingConfigResource>('/api/v3/config/naming', {
			method: 'PUT',
			body: JSON.stringify(cfg)
		}),
	getNamingExamples: (cfg: Partial<NamingConfigResource>) =>
		apiFetch<NamingExampleResource>(
			`/api/v3/config/naming/examples${qs({
				renameMovies: cfg.renameMovies,
				replaceIllegalCharacters: cfg.replaceIllegalCharacters,
				colonReplacementFormat: cfg.colonReplacementFormat,
				standardMovieFormat: cfg.standardMovieFormat,
				movieFolderFormat: cfg.movieFolderFormat
			})}`
		),
	getMediaManagementConfig: () =>
		apiFetch<MediaManagementConfigResource>('/api/v3/config/mediamanagement'),
	updateMediaManagementConfig: (cfg: MediaManagementConfigResource) =>
		apiFetch<MediaManagementConfigResource>('/api/v3/config/mediamanagement', {
			method: 'PUT',
			body: JSON.stringify(cfg)
		}),
	getHostConfig: () => apiFetch<HostConfigResource>('/api/v3/config/host'),
	updateHostConfig: (cfg: Omit<HostConfigResource, 'apiKey'> & { apiKey?: never }) =>
		apiFetch<HostConfigResource>('/api/v3/config/host', {
			method: 'PUT',
			body: JSON.stringify(cfg)
		}),

	// Migration
	importRadarrBackup: (
		file: File,
		opts: {
			dryRun: boolean;
			includeHistory: boolean;
			preserveApiKey: boolean;
			skipMissingFiles?: boolean;
			reviewedMissingFiles?: string;
		}
	) => {
		const formData = new FormData();
		formData.append('backup', file);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('includeHistory', String(opts.includeHistory));
		formData.append('preserveApiKey', String(opts.preserveApiKey));
		formData.append('skipMissingFiles', String(Boolean(opts.skipMissingFiles)));
		formData.append('reviewedMissingFiles', opts.reviewedMissingFiles ?? '');
		return apiFetch<RadarrMigrationReport>('/api/v3/migration/radarr', {
			method: 'POST',
			body: formData
		});
	},
	importRadarrLive: (opts: {
		url: string;
		apiKey: string;
		dryRun: boolean;
		includeHistory: boolean;
		skipMissingFiles?: boolean;
		reviewedMissingFiles?: string;
	}) =>
		apiFetch<RadarrMigrationReport>('/api/v3/migration/radarr', {
			method: 'POST',
			body: JSON.stringify({
				url: opts.url,
				apiKey: opts.apiKey,
				dryRun: opts.dryRun,
				includeHistory: opts.includeHistory,
				skipMissingFiles: Boolean(opts.skipMissingFiles),
				reviewedMissingFiles: opts.reviewedMissingFiles ?? ''
			})
		}),
	importSonarrBackup: (
		file: File,
		opts: {
			dryRun: boolean;
			preserveApiKey: boolean;
			skipMissingFiles?: boolean;
			reviewedMissingFiles?: string;
		}
	) => {
		const formData = new FormData();
		formData.append('file', file);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('preserveApiKey', String(opts.preserveApiKey));
		formData.append('skipMissingFiles', String(Boolean(opts.skipMissingFiles)));
		formData.append('reviewedMissingFiles', opts.reviewedMissingFiles ?? '');
		return apiFetch<SonarrMigrationReport>('/api/v3/migration/sonarr', {
			method: 'POST',
			body: formData
		});
	},
	importSonarrLive: (opts: {
		fromUrl: string;
		fromApiKey: string;
		dryRun: boolean;
		preserveApiKey?: boolean;
		skipMissingFiles?: boolean;
		reviewedMissingFiles?: string;
	}) => {
		const formData = new FormData();
		formData.append('fromUrl', opts.fromUrl);
		formData.append('fromApiKey', opts.fromApiKey);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('preserveApiKey', String(Boolean(opts.preserveApiKey)));
		formData.append('skipMissingFiles', String(Boolean(opts.skipMissingFiles)));
		formData.append('reviewedMissingFiles', opts.reviewedMissingFiles ?? '');
		return apiFetch<SonarrMigrationReport>('/api/v3/migration/sonarr', {
			method: 'POST',
			body: formData
		});
	},
	importProwlarrBackup: (
		file: File,
		opts: { dryRun: boolean; preserveApiKey: boolean }
	) => {
		const formData = new FormData();
		formData.append('file', file);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('preserveApiKey', String(opts.preserveApiKey));
		return apiFetch<ProwlarrMigrationReport>('/api/v3/migration/prowlarr', {
			method: 'POST',
			body: formData
		});
	},
	importProwlarrLive: (opts: {
		fromUrl: string;
		fromApiKey: string;
		dryRun: boolean;
		preserveApiKey?: boolean;
	}) => {
		const formData = new FormData();
		formData.append('fromUrl', opts.fromUrl);
		formData.append('fromApiKey', opts.fromApiKey);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('preserveApiKey', String(Boolean(opts.preserveApiKey)));
		return apiFetch<ProwlarrMigrationReport>('/api/v3/migration/prowlarr', {
			method: 'POST',
			body: formData
		});
	},
	importBazarrBackup: (
		file: File,
		opts: { dryRun: boolean; includeHistory: boolean; sourceTimezone?: string }
	) => {
		const formData = new FormData();
		formData.append('file', file);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('includeHistory', String(opts.includeHistory));
		if (opts.sourceTimezone?.trim()) {
			formData.append('sourceTimezone', opts.sourceTimezone.trim());
		}
		return apiFetch<BazarrMigrationReport>('/api/v3/migration/bazarr', {
			method: 'POST',
			body: formData
		});
	},
	importBazarrLive: (opts: {
		fromUrl: string;
		fromApiKey: string;
		dryRun: boolean;
		includeHistory: boolean;
	}) => {
		const formData = new FormData();
		formData.append('fromUrl', opts.fromUrl);
		formData.append('fromApiKey', opts.fromApiKey);
		formData.append('dryRun', String(opts.dryRun));
		formData.append('includeHistory', String(opts.includeHistory));
		return apiFetch<BazarrMigrationReport>('/api/v3/migration/bazarr', {
			method: 'POST',
			body: formData
		});
	}
};
