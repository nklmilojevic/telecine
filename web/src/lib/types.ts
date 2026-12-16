export interface LanguageDTO {
	id: number;
	name: string;
}

export interface LanguageResource extends LanguageDTO {
	nameLower: string;
}

export interface QualityResource {
	id: number;
	name: string;
	source: string;
	resolution: number;
	modifier: string;
}

export interface RevisionResource {
	version: number;
	real: number;
	isRepack: boolean;
}

export interface QualityModelResource {
	quality: QualityResource;
	revision: RevisionResource;
}

export interface MediaInfoAudioStreamResource {
	language?: string;
	codec?: string;
	profile?: string;
	bitrate: number;
	channels: number;
	channelPositions?: string;
	title?: string;
}

export interface MediaInfoSubtitleStreamResource {
	language?: string;
	format?: string;
	title?: string;
	forced?: boolean;
	hearingImpaired?: boolean;
}

export interface MediaInfoResource {
	id: number;
	audioBitrate: number;
	audioChannels: number;
	audioCodec?: string;
	audioLanguages?: string;
	audioStreamCount: number;
	videoBitDepth: number;
	videoBitrate: number;
	videoCodec?: string;
	videoFps: number;
	videoDynamicRange?: string;
	videoDynamicRangeType?: string;
	resolution?: string;
	runTime?: string;
	scanType?: string;
	subtitles?: string;
	audioStreams: MediaInfoAudioStreamResource[];
	subtitleStreams: MediaInfoSubtitleStreamResource[];
}

export interface SelectOptionResource {
	value: number | string;
	name: string;
	order: number;
	hint?: string;
	dividerAfter: boolean;
}

export type FieldValue = string | number | boolean | number[] | string[] | null | undefined;

export interface FieldResource {
	order: number;
	name: string;
	label?: string;
	unit?: string;
	helpText?: string;
	helpTextWarning?: string;
	helpLink?: string;
	value?: FieldValue;
	type: string;
	advanced: boolean;
	selectOptions?: SelectOptionResource[];
	selectOptionsProviderAction?: string;
	section?: string;
	hidden?: string;
	privacy: string;
	placeholder?: string;
	isFloat: boolean;
}

export interface ProviderMessageResource {
	message: string;
	type: string;
}

export interface CustomFormatSpecificationSchema {
	id: number;
	name?: string;
	implementation: string;
	implementationName: string;
	infoLink?: string;
	negate: boolean;
	required: boolean;
	fields: FieldResource[];
	presets?: CustomFormatSpecificationSchema[];
}

export interface CustomFormatResource {
	id: number;
	name: string;
	includeCustomFormatWhenRenaming: boolean;
	specifications: CustomFormatSpecificationSchema[];
}

export interface MovieFileResource {
	id: number;
	movieId: number;
	relativePath: string;
	path: string;
	size: number;
	dateAdded: string;
	sceneName?: string;
	releaseGroup?: string;
	edition?: string;
	languages: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats: CustomFormatResource[];
	customFormatScore: number;
	indexerFlags: number;
	mediaInfo?: MediaInfoResource;
	originalFilePath?: string;
	qualityCutoffNotMet: boolean;
}

export interface MediaCoverResource {
	coverType: string;
	url: string;
	remoteUrl: string;
}

export interface RatingChildResource {
	votes: number;
	value: number;
	type: string;
}

export interface RatingsResource {
	imdb?: RatingChildResource;
	tmdb?: RatingChildResource;
	metacritic?: RatingChildResource;
	rottenTomatoes?: RatingChildResource;
	trakt?: RatingChildResource;
}

export interface AddMovieOptions {
	ignoreEpisodesWithFiles?: boolean;
	ignoreEpisodesWithoutFiles?: boolean;
	monitor?: string;
	searchForMovie: boolean;
	addMethod?: string;
}

export interface MovieCollectionResource {
	title: string;
	tmdbId: number;
}

export interface MovieStatisticsResource {
	movieFileCount: number;
	sizeOnDisk: number;
	releaseGroups: string[];
	movieFileQualities: QualityResource[];
}

export interface MovieResource {
	id: number;
	title: string;
	originalTitle?: string;
	originalLanguage: LanguageDTO;
	sortTitle: string;
	sizeOnDisk: number;
	status: string;
	overview?: string;
	inCinemas?: string;
	physicalRelease?: string;
	digitalRelease?: string;
	releaseDate?: string;
	images: MediaCoverResource[];
	website?: string;
	remotePoster?: string;
	year: number;
	youTubeTrailerId?: string;
	studio?: string;
	path?: string;
	qualityProfileId: number;
	hasFile: boolean;
	movieFileId: number;
	monitored: boolean;
	minimumAvailability: string;
	isAvailable: boolean;
	folderName?: string;
	runtime: number;
	cleanTitle?: string;
	imdbId?: string;
	tmdbId: number;
	titleSlug?: string;
	rootFolderPath?: string;
	folder?: string;
	certification?: string;
	genres: string[];
	keywords: string[];
	tags: number[];
	added: string;
	addOptions?: AddMovieOptions;
	ratings?: RatingsResource;
	movieFile?: MovieFileResource;
	collection?: MovieCollectionResource;
	popularity: number;
	lastSearchTime?: string;
	statistics?: MovieStatisticsResource;
}

export interface ReleaseHistoryResource {
	grabbed?: string;
	failed?: string;
}

export interface ReleaseResource {
	id: number;
	guid: string;
	quality?: QualityModelResource;
	customFormats: CustomFormatResource[];
	customFormatScore: number;
	history?: ReleaseHistoryResource;
	qualityWeight: number;
	age: number;
	ageHours: number;
	ageMinutes: number;
	size: number;
	indexerId: number;
	indexer: string;
	releaseGroup?: string;
	title: string;
	languages: LanguageDTO[];
	mappedMovieId?: number;
	approved: boolean;
	temporarilyRejected: boolean;
	rejected: boolean;
	tmdbId: number;
	imdbId: number;
	rejections: string[];
	publishDate: string;
	commentUrl?: string;
	downloadUrl?: string;
	infoUrl?: string;
	movieRequested: boolean;
	downloadAllowed: boolean;
	releaseWeight: number;
	edition?: string;
	magnetUrl?: string;
	infoHash?: string;
	seeders?: number;
	leechers?: number;
	protocol: string;
	indexerFlags: number;
	movieId?: number;
	downloadClientId?: number;
	downloadClient?: string;
}

export interface TrackedDownloadStatusMessageResource {
	title: string;
	messages: string[];
}

export interface QueueResource {
	id: number;
	movieId?: number;
	movie?: MovieResource;
	languages: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats: CustomFormatResource[];
	customFormatScore: number;
	size: number;
	title: string;
	estimatedCompletionTime?: string;
	added?: string;
	status: string;
	clientStatus?: string;
	clientStatusDetail?: string;
	trackedDownloadStatus: string;
	trackedDownloadState: string;
	statusMessages: TrackedDownloadStatusMessageResource[];
	errorMessage?: string;
	downloadId: string;
	protocol: string;
	downloadClient?: string;
	downloadClientHasPostImportCategory: boolean;
	indexer?: string;
	outputPath?: string;
	sizeleft: number;
	timeleft?: string;
}

export interface QueueStatusResource {
	id: number;
	totalCount: number;
	count: number;
	unknownCount: number;
	errors: boolean;
	warnings: boolean;
	unknownErrors: boolean;
	unknownWarnings: boolean;
}

export interface PagingResource<T> {
	page: number;
	pageSize: number;
	sortKey: string;
	sortDirection: string;
	totalRecords: number;
	records: T[];
}

export interface HistoryResource {
	id: number;
	movieId: number;
	sourceTitle: string;
	languages: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats: CustomFormatResource[];
	customFormatScore: number;
	qualityCutoffNotMet: boolean;
	date: string;
	downloadId?: string;
	eventType: string;
	data: Record<string, string>;
	movie?: MovieResource;
}

export interface BlocklistResource {
	id: number;
	movieId: number;
	sourceTitle: string;
	languages: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats: CustomFormatResource[];
	date: string;
	protocol: string;
	indexer?: string;
	message?: string;
	movie?: MovieResource;
}

export interface ImportRejectionResource {
	reason: string;
	type: string;
}

export interface ManualImportResource {
	id: number;
	path: string;
	relativePath: string;
	folderName: string;
	name: string;
	size: number;
	movie?: MovieResource;
	movieFileId?: number;
	releaseGroup?: string;
	quality?: QualityModelResource;
	languages: LanguageDTO[];
	qualityWeight: number;
	downloadId?: string;
	customFormats: CustomFormatResource[];
	customFormatScore: number;
	indexerFlags: number;
	rejections: ImportRejectionResource[];
}

export interface ManualImportReprocessResource {
	id: number;
	path: string;
	movieId: number;
	movie?: MovieResource;
	quality?: QualityModelResource;
	languages: LanguageDTO[];
	releaseGroup?: string;
	downloadId?: string;
	customFormats: CustomFormatResource[];
	customFormatScore: number;
	indexerFlags: number;
	rejections: ImportRejectionResource[];
}

export interface UnmappedFolderResource {
	name: string;
	path: string;
	relativePath: string;
}

export interface RootFolderResource {
	id: number;
	path: string;
	accessible: boolean;
	freeSpace: number | null;
	unmappedFolders: UnmappedFolderResource[];
}

export interface DiskSpaceResource {
	id: number;
	path: string;
	label: string;
	freeSpace: number;
	totalSpace: number;
}

export interface QualityProfileQualityItemResource {
	id?: number;
	name?: string;
	quality?: QualityResource;
	items: QualityProfileQualityItemResource[];
	allowed: boolean;
}

export interface ProfileFormatItemResource {
	id: number;
	format: number;
	name: string;
	score: number;
}

export interface QualityProfileResource {
	id: number;
	name: string;
	upgradeAllowed: boolean;
	cutoff: number;
	items: QualityProfileQualityItemResource[];
	minFormatScore: number;
	cutoffFormatScore: number;
	minUpgradeFormatScore: number;
	formatItems: ProfileFormatItemResource[];
	language: LanguageDTO;
}

export interface IndexerResource {
	id: number;
	name: string;
	fields: FieldResource[];
	implementationName: string;
	implementation: string;
	configContract: string;
	infoLink?: string;
	message?: ProviderMessageResource;
	tags: number[];
	presets?: IndexerResource[];
	enableRss: boolean;
	enableAutomaticSearch: boolean;
	enableInteractiveSearch: boolean;
	supportsRss: boolean;
	supportsSearch: boolean;
	protocol: string;
	priority: number;
	downloadClientId: number;
}

export interface DownloadClientResource {
	id: number;
	name: string;
	fields: FieldResource[];
	implementationName: string;
	implementation: string;
	configContract: string;
	infoLink?: string;
	message?: ProviderMessageResource;
	tags: number[];
	presets?: DownloadClientResource[];
	enable: boolean;
	protocol: string;
	priority: number;
	removeCompletedDownloads: boolean;
	removeFailedDownloads: boolean;
}

export interface RemotePathMappingResource {
	id: number;
	host: string;
	remotePath: string;
	localPath: string;
}

export interface NotificationResource {
	id: number;
	name: string;
	fields: FieldResource[];
	implementationName: string;
	implementation: string;
	configContract: string;
	infoLink?: string;
	message?: ProviderMessageResource;
	tags: number[];
	presets?: NotificationResource[];
	link?: string;
	onGrab: boolean;
	onDownload: boolean;
	onUpgrade: boolean;
	onRename: boolean;
	onMovieAdded: boolean;
	onMovieDelete: boolean;
	onMovieFileDelete: boolean;
	onMovieFileDeleteForUpgrade: boolean;
	onHealthIssue: boolean;
	includeHealthWarnings: boolean;
	onHealthRestored: boolean;
	onApplicationUpdate: boolean;
	onManualInteractionRequired: boolean;
	supportsOnGrab: boolean;
	supportsOnDownload: boolean;
	supportsOnUpgrade: boolean;
	supportsOnRename: boolean;
	supportsOnMovieAdded: boolean;
	supportsOnMovieDelete: boolean;
	supportsOnMovieFileDelete: boolean;
	supportsOnMovieFileDeleteForUpgrade: boolean;
	supportsOnHealthIssue: boolean;
	supportsOnHealthRestored: boolean;
	supportsOnApplicationUpdate: boolean;
	supportsOnManualInteractionRequired: boolean;
}

export interface NamingConfigResource {
	id: number;
	renameMovies: boolean;
	replaceIllegalCharacters: boolean;
	colonReplacementFormat: string;
	standardMovieFormat: string;
	movieFolderFormat: string;
}

export interface NamingExampleResource {
	movieExample: string;
	movieFolderExample: string;
}

export interface MediaManagementConfigResource {
	id: number;
	autoUnmonitorPreviouslyDownloadedMovies: boolean;
	recycleBin: string;
	recycleBinCleanupDays: number;
	downloadPropersAndRepacks: string;
	createEmptyMovieFolders: boolean;
	deleteEmptyFolders: boolean;
	fileDate: string;
	rescanAfterRefresh: string;
	autoRenameFolders: boolean;
	pathsDefaultStatic: boolean;
	setPermissionsLinux: boolean;
	chmodFolder: string;
	chownGroup: string;
	skipFreeSpaceCheckWhenImporting: boolean;
	minimumFreeSpaceWhenImporting: number;
	copyUsingHardlinks: boolean;
	useScriptImport: boolean;
	scriptImportPath: string;
	importExtraFiles: boolean;
	extraFileExtensions: string;
	enableMediaInfo: boolean;
}

export interface AuthStatusResource {
	authenticated: boolean;
	hasCredentials: boolean;
	authMethod: 'forms' | 'none' | 'external' | string;
	username: string;
}

export interface HostConfigResource {
	id: number;
	bindAddress: string;
	port: number;
	sslPort: number;
	enableSsl: boolean;
	launchBrowser: boolean;
	authenticationMethod: string;
	authenticationRequired: string;
	allowedHosts: string;
	analyticsEnabled: boolean;
	username?: string;
	password?: string;
	passwordConfirmation?: string;
	logLevel: string;
	logSizeLimit: number;
	consoleLogLevel: string;
	branch: string;
	apiKey: string;
	urlBase: string;
	instanceName: string;
	applicationUrl?: string;
	updateAutomatically: boolean;
	updateMechanism: string;
	proxyEnabled: boolean;
	proxyType: string;
	proxyHostname?: string;
	proxyPort: number;
	proxyBypassLocalAddresses: boolean;
	certificateValidation: string;
	backupFolder: string;
	backupInterval: number;
	backupRetention: number;
	trustCgnatIpAddresses: boolean;
}

export interface SystemResource {
	appName: string;
	instanceName: string;
	version: string;
	buildTime: string;
	isDebug: boolean;
	isProduction: boolean;
	startupPath: string;
	appData: string;
	osName: string;
	osVersion: string;
	isLinux: boolean;
	isOsx: boolean;
	isWindows: boolean;
	isDocker: boolean;
	isContainerized: boolean;
	branch: string;
	databaseType: string;
	databaseVersion: string;
	authentication: string;
	urlBase: string;
	runtimeVersion: string;
	runtimeName: string;
	startTime: string;
	packageAuthor: string;
}

export interface HealthResource {
	id: number;
	source: string;
	type: string;
	message: string;
	wikiUrl: string;
}

export interface TaskResource {
	id: number;
	name: string;
	taskName: string;
	interval: number;
	lastExecution?: string;
	lastStartTime?: string;
	nextExecution: string;
	lastDuration: string;
}

export interface TagResource {
	id: number;
	label: string;
}

export interface CommandResource {
	id: number;
	name: string;
	commandName: string;
	message?: string;
	priority: string;
	status: string;
	result: string;
	queued: string;
	started?: string;
	ended?: string;
	duration?: string;
	exception?: string;
	trigger: string;
}

export interface CommandPostRequest {
	name: string;
	movieId?: number;
	movieIds?: number[];
	files?: number[];
	path?: string;
	downloadClientId?: number;
	importMode?: string;
}

export interface ValidationFailure {
	propertyName: string;
	errorMessage: string;
	attemptedValue?: unknown;
	severity: string;
	isWarning?: boolean;
}

export type SSEEventType =
	| 'command'
	| 'queue'
	| 'movie'
	| 'movieFile'
	| 'series'
	| 'episode'
	| 'episodeFile'
	| 'health';

export interface TelecineSSEEvent {
	id: number;
	type: SSEEventType;
	action?: string;
	resource?: unknown;
	timestamp: string;
}

export interface MigrationEntityCounts {
	total: number;
	created: number;
	updated: number;
	unchanged: number;
	skipped: number;
}

export interface SkippedProvider {
	kind: string;
	name: string;
	implementation: string;
	configContract?: string;
	reason: string;
}

export interface MaskedSecretProvider {
	kind: string;
	name: string;
	implementation: string;
	maskedFields: string[];
}

export interface MigrationMissingFile {
	title: string;
	path: string;
	cause: string;
}

export interface RadarrMigrationReport {
	source: string;
	dryRun: boolean;
	includeHistory: boolean;
	preservedApiKey: boolean;
	newApiKey?: string;
	rootFolders: MigrationEntityCounts;
	tags: MigrationEntityCounts;
	qualityDefinitions: MigrationEntityCounts;
	customFormats: MigrationEntityCounts;
	qualityProfiles: MigrationEntityCounts;
	remotePathMappings: MigrationEntityCounts;
	importExclusions: MigrationEntityCounts;
	movies: MigrationEntityCounts;
	movieAltTitles: MigrationEntityCounts;
	movieFiles: MigrationEntityCounts;
	indexers: MigrationEntityCounts;
	downloadClients: MigrationEntityCounts;
	notifications: MigrationEntityCounts;
	blocklist: MigrationEntityCounts;
	history: MigrationEntityCounts;
	namingUpdated: boolean;
	mediaManagementUpdated: boolean;
	skippedProviders: SkippedProvider[];
	maskedSecretProviders: MaskedSecretProvider[];
	unresolvedSecretProviders: MaskedSecretProvider[];
	missingFiles?: MigrationMissingFile[];
	missingFilesFingerprint?: string;
	warnings?: string[];
}

export interface SonarrMigrationReport {
	source: string;
	dryRun: boolean;
	apiKeyPreserved: boolean;
	newApiKey?: string;
	counts: {
		series: MigrationEntityCounts;
		seasons: MigrationEntityCounts;
		episodes: MigrationEntityCounts;
		episodeFiles: MigrationEntityCounts;
		qualityProfiles: MigrationEntityCounts;
		customFormats: MigrationEntityCounts;
		rootFolders: MigrationEntityCounts;
		indexers: MigrationEntityCounts;
		downloadClients: MigrationEntityCounts;
		notifications: MigrationEntityCounts;
		tags: MigrationEntityCounts;
		importExclusions: MigrationEntityCounts;
		blocklist: MigrationEntityCounts;
		history: MigrationEntityCounts;
		namingConfig: MigrationEntityCounts;
	};
	skippedProviders: SkippedProvider[];
	maskedSecretFields: MaskedSecretProvider[];
	missingFiles?: MigrationMissingFile[];
	missingFilesFingerprint?: string;
	warnings?: string[];
}

export interface ProwlarrMigrationReport {
	source: string;
	dryRun: boolean;
	apiKeyPreserved: boolean;
	newApiKey?: string;
	counts: {
		indexers: MigrationEntityCounts;
		indexerProxies: MigrationEntityCounts;
		downloadClients: MigrationEntityCounts;
		notifications: MigrationEntityCounts;
		tags: MigrationEntityCounts;
	};
	skippedProviders: SkippedProvider[];
	maskedSecretFields: MaskedSecretProvider[];
	warnings?: string[];
}

export interface BazarrMigrationReport {
	source: string;
	dryRun: boolean;
	counts: {
		languageProfiles: MigrationEntityCounts;
		providers: MigrationEntityCounts;
		settings: MigrationEntityCounts;
		movieAssignments: MigrationEntityCounts;
		seriesAssignments: MigrationEntityCounts;
		blocklist: MigrationEntityCounts;
		history: MigrationEntityCounts;
	};
	skippedProviders: SkippedProvider[] | null;
	maskedSecretFields: MaskedSecretProvider[] | null;
	warnings?: string[];
}

// --- Sonarr TV Series Types ---

export type SeriesStatus = 'continuing' | 'ended' | 'upcoming' | 'deleted';
export type SeriesType = 'standard' | 'daily' | 'anime';
export type SeriesMonitorMode =
	| 'all'
	| 'future'
	| 'missing'
	| 'existing'
	| 'firstSeason'
	| 'latestSeason'
	| 'pilot'
	| 'none';

export interface SeasonStatisticsResource {
	previousAiring?: string;
	nextAiring?: string;
	episodeFileCount: number;
	episodeCount: number;
	totalEpisodeCount: number;
	sizeOnDisk: number;
	percentOfEpisodes?: number;
	percentComplete?: number;
}

export interface SeasonResource {
	id?: number;
	seriesId?: number;
	seasonNumber: number;
	monitored: boolean;
	statistics?: SeasonStatisticsResource;
}

export interface SeriesStatisticsResource {
	seasonCount: number;
	episodeFileCount: number;
	episodeCount: number;
	totalEpisodeCount: number;
	sizeOnDisk: number;
	percentOfEpisodes?: number;
	percentComplete?: number;
}

export interface AddSeriesOptions {
	ignoreEpisodesWithFiles?: boolean;
	ignoreEpisodesWithoutFiles?: boolean;
	monitor?: SeriesMonitorMode;
	searchForMissingEpisodes?: boolean;
	searchForCutoffUnmetEpisodes?: boolean;
}

export interface SeriesResource {
	id: number;
	tvdbId: number;
	tmdbId?: number;
	imdbId?: string;
	tvMazeId?: number;
	title: string;
	originalTitle?: string;
	sortTitle?: string;
	cleanTitle?: string;
	titleSlug?: string;
	year: number;
	overview?: string;
	runtime: number;
	network?: string;
	airTime?: string;
	certification?: string;
	status: SeriesStatus | string;
	seriesType: SeriesType | string;
	monitored: boolean;
	seasonFolder: boolean;
	useSceneNumbering?: boolean;
	path?: string;
	rootFolderPath?: string;
	qualityProfileId: number;
	originalLanguage?: LanguageDTO;
	genres?: string[];
	tags?: number[];
	ratings?: RatingsResource;
	images?: MediaCoverResource[];
	remotePoster?: string;
	firstAired?: string;
	nextAiring?: string;
	previousAiring?: string;
	added?: string;
	addedAt?: string;
	seasons?: SeasonResource[];
	statistics?: SeriesStatisticsResource;
	addOptions?: AddSeriesOptions;
}

export interface EpisodeFileResource {
	id: number;
	seriesId: number;
	seasonNumber: number;
	relativePath: string;
	path?: string;
	size: number;
	dateAdded: string;
	sceneName?: string;
	releaseGroup?: string;
	languages?: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats?: CustomFormatResource[];
	customFormatScore?: number;
	indexerFlags?: number;
	mediaInfo?: MediaInfoResource;
	qualityCutoffNotMet?: boolean;
}

export interface EpisodeResource {
	id: number;
	seriesId: number;
	tvdbId: number;
	episodeFileId?: number | null;
	seasonNumber: number;
	episodeNumber: number;
	absoluteEpisodeNumber?: number | null;
	title: string;
	overview?: string;
	airDate?: string;
	airDateUtc?: string | null;
	runtime?: number;
	hasFile?: boolean;
	monitored: boolean;
	grabbed?: boolean;
	finaleType?: string;
	episodeFile?: EpisodeFileResource;
	series?: Pick<
		SeriesResource,
		'id' | 'tvdbId' | 'title' | 'titleSlug' | 'status' | 'seriesType' | 'network' | 'monitored' | 'images'
	>;
}

export interface SonarrReleaseResource {
	id?: number;
	guid: string;
	quality?: QualityModelResource;
	customFormats?: CustomFormatResource[];
	customFormatScore: number;
	qualityWeight: number;
	age: number;
	ageHours: number;
	ageMinutes: number;
	size: number;
	indexerId: number;
	indexer: string;
	releaseGroup?: string;
	title: string;
	languages?: LanguageDTO[];
	approved: boolean;
	temporarilyRejected?: boolean;
	rejected: boolean;
	rejections?: string[];
	publishDate: string;
	downloadUrl?: string;
	magnetUrl?: string;
	infoUrl?: string;
	commentUrl?: string;
	protocol: string;
	seeders?: number;
	leechers?: number;
	releaseWeight: number;
	fullSeason?: boolean;
	seasonNumber?: number;
	episodeNumbers?: number[];
	seriesId?: number;
	episodeId?: number;
	episodeIds?: number[];
}

export interface TVNamingConfigResource {
	id?: number;
	renameEpisodes: boolean;
	replaceIllegalCharacters: boolean;
	colonReplacementFormat: string;
	customColonReplacementFormat?: string;
	multiEpisodeStyle: string;
	standardEpisodeFormat: string;
	dailyEpisodeFormat: string;
	animeEpisodeFormat: string;
	seriesFolderFormat: string;
	seasonFolderFormat: string;
	specialsFolderFormat: string;
}

export interface SonarrQueueResource {
	id: number;
	seriesId?: number;
	episodeId?: number;
	series?: SeriesResource;
	episode?: EpisodeResource;
	languages?: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats?: CustomFormatResource[];
	customFormatScore?: number;
	size: number;
	title: string;
	estimatedCompletionTime?: string;
	added?: string;
	status: string;
	clientStatus?: string;
	clientStatusDetail?: string;
	trackedDownloadStatus: string;
	trackedDownloadState: string;
	statusMessages?: TrackedDownloadStatusMessageResource[];
	errorMessage?: string;
	downloadId: string;
	protocol: string;
	downloadClient?: string;
	indexer?: string;
	outputPath?: string;
	sizeleft: number;
	timeleft?: string;
}

export interface SonarrHistoryResource {
	id: number;
	seriesId: number;
	episodeId?: number;
	sourceTitle: string;
	languages?: LanguageDTO[];
	quality?: QualityModelResource;
	customFormats?: CustomFormatResource[];
	customFormatScore?: number;
	qualityCutoffNotMet?: boolean;
	date: string;
	downloadId?: string;
	eventType: string;
	data?: Record<string, string>;
	series?: SeriesResource;
	episode?: EpisodeResource;
}

export interface SonarrCommandRequest {
	name:
		| 'SeriesSearch'
		| 'SeasonSearch'
		| 'EpisodeSearch'
		| 'RefreshSeries'
		| 'RescanSeries'
		| 'RefreshMonitoredDownloads';
	seriesId?: number;
	seasonNumber?: number;
	episodeIds?: number[];
}

// --- Prowlarr Types ---

export type ProwlarrSearchType = 'search' | 'tvsearch' | 'movie';

export interface ProwlarrCategoryRef {
	id: number;
	name?: string;
}

export interface ProwlarrSearchResult {
	guid: string;
	indexerId: number;
	indexer: string;
	title: string;
	sortTitle?: string;
	size: number;
	publishDate: string;
	age: number;
	ageHours?: number;
	ageMinutes?: number;
	downloadUrl?: string;
	magnetUrl?: string;
	infoUrl?: string;
	commentUrl?: string;
	protocol: string;
	seeders?: number;
	leechers?: number;
	grabs?: number;
	categories?: Array<ProwlarrCategoryRef | number>;
	mediaType?: string;
	imdbId?: number | string;
	tmdbId?: number;
	tvdbId?: number;
}

export interface ProwlarrGrabRequest {
	guid: string;
	indexerId: number;
	title: string;
	downloadUrl?: string;
	magnetUrl?: string;
	protocol: string;
	mediaType?: string;
}

export interface IndexerStatSummary {
	indexerId: number;
	indexerName: string;
	numberOfQueries: number;
	numberOfGrabs: number;
	numberOfRssQueries: number;
	numberOfFailedQueries: number;
	numberOfFailedGrabs: number;
	numberOfFailedRssQueries: number;
	averageResponseTime: number;
}

export type IndexerProxyKind = 'http' | 'socks5' | 'flaresolverr';

export interface IndexerProxyResource {
	id: number;
	kind: IndexerProxyKind;
	name: string;
	host: string;
	port: number;
	username?: string;
	password?: string;
	requestTimeout: number;
	tags?: number[];
}

// --- Subtitles (Bazarr) Types ---

export type SubtitleProviderKind = 'opensubtitlescom' | 'gestdown' | 'tvsubtitles';

export interface SubtitleLanguageInfo {
	code2: string;
	code3: string;
	name: string;
}

export interface SubtitleLanguageItem {
	code2: string;
	name?: string;
	forced: boolean;
	hi: boolean;
}

export interface SubtitleProfileResource {
	id: number;
	name: string;
	items: SubtitleLanguageItem[];
	cutoffCode2: string;
	mustContain: string[];
	mustNotContain: string[];
}

export interface SubtitleSettingsResource {
	autoSearchOnImport: boolean;
	defaultMovieProfileId: number;
	defaultSeriesProfileId: number;
	minScoreMovie: number;
	minScoreEpisode: number;
	utf8Encode: boolean;
	stripHearingImpaired: boolean;
	useEmbeddedSubtitles: boolean;
	ignoreEmbeddedForced: boolean;
	singleLanguageNoSuffix: boolean;
}

export interface OpenSubtitlesProviderSettings {
	baseUrl?: string;
	apiKey?: string;
	username?: string;
	password?: string;
	useHash: boolean;
	includeAiTranslated: boolean;
	includeMachineTranslated: boolean;
}

export interface SubtitleProviderResource {
	id: number;
	kind: SubtitleProviderKind;
	name: string;
	description: string;
	supportsMovies: boolean;
	supportsSeries: boolean;
	enabled: boolean;
	priority: number;
	settings: Record<string, unknown>;
}

export interface DiskSubtitleResource {
	language: string;
	languageName: string;
	forced: boolean;
	hi: boolean;
	format?: string;
	path?: string;
	embedded: boolean;
}

export interface MediaSubtitlesResource {
	mediaType: 'movie' | 'series';
	movieId?: number;
	seriesId?: number;
	episodeId?: number;
	title: string;
	videoPath: string;
	profileId: number;
	profileName?: string;
	existing: DiskSubtitleResource[];
	missing: SubtitleLanguageItem[];
}

export interface SubtitleCandidateResource {
	id: string;
	provider: string;
	language: string;
	languageName: string;
	forced: boolean;
	hi: boolean;
	releaseInfo: string;
	uploader?: string;
	pageUrl?: string;
	downloadUrl?: string;
	fileId?: number;
	hashMatched: boolean;
	score: number;
	matches: string[];
}

export interface SubtitleWantedResource {
	mediaType: 'movie' | 'series';
	movieId?: number;
	seriesId?: number;
	episodeId?: number;
	title: string;
	seriesTitle?: string;
	seasonNumber?: number;
	episodeNumber?: number;
	year?: number;
	videoPath: string;
	profileId: number;
	profileName: string;
	missing: SubtitleLanguageItem[];
}

export interface SubtitleHistoryResource {
	id: number;
	mediaType: 'movie' | 'series';
	movieId?: number;
	seriesId?: number;
	episodeId?: number;
	action: string;
	provider: string;
	language: string;
	languageName: string;
	forced: boolean;
	hi: boolean;
	score: number;
	subtitlePath: string;
	description: string;
	createdAt: string;
}

export interface SubtitlePageResource<T> {
	page: number;
	pageSize: number;
	totalRecords: number;
	records: T[];
}

export type SubtitleWantedPageResource = SubtitlePageResource<SubtitleWantedResource>;
export type SubtitleHistoryPageResource = SubtitlePageResource<SubtitleHistoryResource>;
export type SubtitleBlocklistPageResource = SubtitlePageResource<SubtitleBlocklistResource>;

export interface SubtitleBlocklistResource {
	id: number;
	mediaType: 'movie' | 'series';
	movieId?: number;
	episodeId?: number;
	provider: string;
	providerSubId: string;
	language: string;
	languageName: string;
	createdAt: string;
}

export interface SubtitleAutoSearchResult {
	downloaded: DiskSubtitleResource[];
	missing: SubtitleLanguageItem[];
	errors?: string[];
}

export interface SubtitleScanWantedSummary {
	scanned: number;
	downloaded: number;
	errors?: string[];
}
