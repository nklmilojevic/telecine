import type {
	CommandResource,
	CustomFormatResource,
	CustomFormatSpecificationSchema,
	EpisodeResource,
	PagingResource,
	QualityProfileResource,
	RootFolderResource,
	SeriesResource,
	SonarrCommandRequest,
	SonarrHistoryResource,
	SonarrQueueResource,
	SonarrReleaseResource,
	TVNamingConfigResource
} from '../types';
import { apiFetch, qs, type DeleteResult } from './client';

function normalizePaged<T>(data: PagingResource<T> | T[]): PagingResource<T> {
	if (Array.isArray(data)) {
		return {
			page: 1,
			pageSize: data.length || 50,
			sortKey: 'date',
			sortDirection: 'descending',
			totalRecords: data.length,
			records: data
		};
	}
	return data;
}

export const sonarrApi = {
	// Series
	listSeries: () => apiFetch<SeriesResource[]>('/sonarr/api/v3/series'),
	getSeries: (id: number) => apiFetch<SeriesResource>(`/sonarr/api/v3/series/${id}`),
	lookupSeries: (term: string) =>
		apiFetch<SeriesResource[]>(`/sonarr/api/v3/series/lookup${qs({ term })}`),
	addSeries: (series: Partial<SeriesResource>) =>
		apiFetch<SeriesResource>('/sonarr/api/v3/series', {
			method: 'POST',
			body: JSON.stringify(series)
		}),
	updateSeries: (series: SeriesResource) =>
		apiFetch<SeriesResource>(`/sonarr/api/v3/series/${series.id}`, {
			method: 'PUT',
			body: JSON.stringify(series)
		}),
	deleteSeries: (id: number, deleteFiles = false) =>
		apiFetch<DeleteResult | undefined>(`/sonarr/api/v3/series/${id}${qs({ deleteFiles })}`, {
			method: 'DELETE'
		}),

	// Episodes & Files
	listEpisodes: (seriesId: number, includeEpisodeFile = true) =>
		apiFetch<EpisodeResource[]>(
			`/sonarr/api/v3/episode${qs({ seriesId, includeEpisodeFile })}`
		),
	setEpisodesMonitored: (episodeIds: number[], monitored: boolean) =>
		apiFetch<EpisodeResource[]>('/sonarr/api/v3/episode/monitor', {
			method: 'PUT',
			body: JSON.stringify({ episodeIds, monitored })
		}),
	deleteEpisodeFile: (id: number) =>
		apiFetch<DeleteResult | undefined>(`/sonarr/api/v3/episodefile/${id}`, {
			method: 'DELETE'
		}),

	// Calendar
	getCalendar: (params: {
		start: string;
		end: string;
		unmonitored?: boolean;
		includeSeries?: boolean;
	}) =>
		apiFetch<EpisodeResource[]>(
			`/sonarr/api/v3/calendar${qs({
				start: params.start,
				end: params.end,
				unmonitored: params.unmonitored ?? false,
				includeSeries: params.includeSeries ?? true
			})}`
		),

	// Releases (Interactive Search)
	searchEpisodeReleases: (episodeId: number) =>
		apiFetch<SonarrReleaseResource[]>(`/sonarr/api/v3/release${qs({ episodeId })}`),
	searchSeasonReleases: (seriesId: number, seasonNumber: number) =>
		apiFetch<SonarrReleaseResource[]>(`/sonarr/api/v3/release${qs({ seriesId, seasonNumber })}`),
	grabRelease: (guid: string, indexerId: number) =>
		apiFetch<SonarrReleaseResource>('/sonarr/api/v3/release', {
			method: 'POST',
			body: JSON.stringify({ guid, indexerId })
		}),

	// Commands
	postCommand: (body: SonarrCommandRequest) =>
		apiFetch<CommandResource>('/sonarr/api/v3/command', {
			method: 'POST',
			body: JSON.stringify(body)
		}),

	// Root Folders, Quality Profiles, Naming
	listRootFolders: () => apiFetch<RootFolderResource[]>('/sonarr/api/v3/rootfolder'),
	createRootFolder: (path: string) =>
		apiFetch<RootFolderResource>('/sonarr/api/v3/rootfolder', {
			method: 'POST',
			body: JSON.stringify({ path })
		}),
	deleteRootFolder: (id: number) =>
		apiFetch<Record<string, never>>(`/sonarr/api/v3/rootfolder/${id}`, {
			method: 'DELETE'
		}),
	listQualityProfiles: () => apiFetch<QualityProfileResource[]>('/sonarr/api/v3/qualityprofile'),
	getQualityProfileSchema: () =>
		apiFetch<QualityProfileResource>('/sonarr/api/v3/qualityprofile/schema'),
	createQualityProfile: (profile: QualityProfileResource) =>
		apiFetch<QualityProfileResource>('/sonarr/api/v3/qualityprofile', {
			method: 'POST',
			body: JSON.stringify(profile)
		}),
	updateQualityProfile: (profile: QualityProfileResource) =>
		apiFetch<QualityProfileResource>(`/sonarr/api/v3/qualityprofile/${profile.id}`, {
			method: 'PUT',
			body: JSON.stringify(profile)
		}),
	deleteQualityProfile: (id: number) =>
		apiFetch<Record<string, never>>(`/sonarr/api/v3/qualityprofile/${id}`, {
			method: 'DELETE'
		}),
	listCustomFormats: () => apiFetch<CustomFormatResource[]>('/sonarr/api/v3/customformat'),
	getCustomFormatSchema: () =>
		apiFetch<CustomFormatSpecificationSchema[]>('/sonarr/api/v3/customformat/schema'),
	createCustomFormat: (cf: CustomFormatResource) =>
		apiFetch<CustomFormatResource>('/sonarr/api/v3/customformat', {
			method: 'POST',
			body: JSON.stringify(cf)
		}),
	updateCustomFormat: (cf: CustomFormatResource) =>
		apiFetch<CustomFormatResource>(`/sonarr/api/v3/customformat/${cf.id}`, {
			method: 'PUT',
			body: JSON.stringify(cf)
		}),
	deleteCustomFormat: (id: number) =>
		apiFetch<Record<string, never>>(`/sonarr/api/v3/customformat/${id}`, {
			method: 'DELETE'
		}),
	getNamingConfig: () => apiFetch<TVNamingConfigResource>('/sonarr/api/v3/config/naming'),
	updateNamingConfig: (cfg: TVNamingConfigResource) =>
		apiFetch<TVNamingConfigResource>('/sonarr/api/v3/config/naming', {
			method: 'PUT',
			body: JSON.stringify(cfg)
		}),

	// Queue & History
	getQueue: async (
		params: {
			page?: number;
			pageSize?: number;
			includeSeries?: boolean;
			includeEpisode?: boolean;
			includeUnknownSeriesItems?: boolean;
		} = {}
	) => {
		const res = await apiFetch<PagingResource<SonarrQueueResource> | SonarrQueueResource[]>(
			`/sonarr/api/v3/queue${qs({
				page: params.page ?? 1,
				pageSize: params.pageSize ?? 100,
				includeSeries: params.includeSeries ?? true,
				includeEpisode: params.includeEpisode ?? true,
				includeUnknownSeriesItems: params.includeUnknownSeriesItems ?? true
			})}`
		);
		return normalizePaged(res);
	},
	deleteQueueItem: (
		id: number,
		opts: { removeFromClient?: boolean; blocklist?: boolean; skipRedownload?: boolean } = {}
	) =>
		apiFetch<Record<string, never>>(
			`/sonarr/api/v3/queue/${id}${qs({
				removeFromClient: opts.removeFromClient ?? true,
				blocklist: opts.blocklist ?? false,
				skipRedownload: opts.skipRedownload ?? false
			})}`,
			{ method: 'DELETE' }
		),
	getHistory: async (
		params: {
			page?: number;
			pageSize?: number;
			eventType?: string;
			includeSeries?: boolean;
			includeEpisode?: boolean;
		} = {}
	) => {
		const res = await apiFetch<PagingResource<SonarrHistoryResource> | SonarrHistoryResource[]>(
			`/sonarr/api/v3/history${qs({
				page: params.page ?? 1,
				pageSize: params.pageSize ?? 50,
				eventType: params.eventType,
				includeSeries: params.includeSeries ?? true,
				includeEpisode: params.includeEpisode ?? true
			})}`
		);
		return normalizePaged(res);
	}
};
