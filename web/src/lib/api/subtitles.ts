import type {
	DiskSubtitleResource,
	MediaSubtitlesResource,
	SubtitleAutoSearchResult,
	SubtitleBlocklistPageResource,
	SubtitleBlocklistResource,
	SubtitleCandidateResource,
	SubtitleHistoryPageResource,
	SubtitleLanguageInfo,
	SubtitleProfileResource,
	SubtitleProviderKind,
	SubtitleProviderResource,
	SubtitleScanWantedSummary,
	SubtitleSettingsResource,
	SubtitleWantedPageResource
} from '../types';
import { apiFetch, qs } from './client';

export const subtitlesApi = {
	getConfig: () => apiFetch<SubtitleSettingsResource>('/api/v3/subtitles/config'),
	saveConfig: (cfg: SubtitleSettingsResource) =>
		apiFetch<SubtitleSettingsResource>('/api/v3/subtitles/config', {
			method: 'PUT',
			body: JSON.stringify(cfg)
		}),
	listLanguages: () => apiFetch<SubtitleLanguageInfo[]>('/api/v3/subtitles/languages'),

	listProfiles: () => apiFetch<SubtitleProfileResource[]>('/api/v3/subtitles/profile'),
	createProfile: (profile: Omit<SubtitleProfileResource, 'id'>) =>
		apiFetch<SubtitleProfileResource>('/api/v3/subtitles/profile', {
			method: 'POST',
			body: JSON.stringify(profile)
		}),
	updateProfile: (id: number, profile: Omit<SubtitleProfileResource, 'id'>) =>
		apiFetch<SubtitleProfileResource>(`/api/v3/subtitles/profile/${id}`, {
			method: 'PUT',
			body: JSON.stringify(profile)
		}),
	deleteProfile: (id: number) =>
		apiFetch<{ deleted: boolean }>(`/api/v3/subtitles/profile/${id}`, {
			method: 'DELETE'
		}),

	listProviders: () => apiFetch<SubtitleProviderResource[]>('/api/v3/subtitles/provider'),
	updateProvider: (
		kind: SubtitleProviderKind,
		payload: { enabled: boolean; priority: number; settings: Record<string, unknown> }
	) =>
		apiFetch<SubtitleProviderResource>(`/api/v3/subtitles/provider/${kind}`, {
			method: 'PUT',
			body: JSON.stringify(payload)
		}),
	testProvider: (kind: SubtitleProviderKind, settings?: Record<string, unknown>) =>
		apiFetch<{ isValid: boolean; message: string }>(`/api/v3/subtitles/provider/${kind}/test`, {
			method: 'POST',
			body: JSON.stringify(settings ? { settings } : {})
		}),

	listWanted: (
		mediaType: 'all' | 'movie' | 'series' = 'all',
		page = 1,
		pageSize = 25,
		refresh = false
	) =>
		apiFetch<SubtitleWantedPageResource>(
			`/api/v3/subtitles/wanted${qs({
				mediaType,
				page,
				pageSize,
				refresh: refresh ? 'true' : undefined
			})}`
		),
	listHistory: (page = 1, pageSize = 25) =>
		apiFetch<SubtitleHistoryPageResource>(
			`/api/v3/subtitles/history${qs({ page, pageSize })}`
		),
	listBlocklist: (page = 1, pageSize = 25) =>
		apiFetch<SubtitleBlocklistPageResource>(
			`/api/v3/subtitles/blocklist${qs({ page, pageSize })}`
		),
	addBlocklist: (item: {
		mediaType: 'movie' | 'series';
		movieId?: number;
		episodeId?: number;
		provider: string;
		providerSubId: string;
		language: string;
	}) =>
		apiFetch<SubtitleBlocklistResource>('/api/v3/subtitles/blocklist', {
			method: 'POST',
			body: JSON.stringify(item)
		}),
	deleteBlocklist: (id: number) =>
		apiFetch<{ deleted: boolean }>(`/api/v3/subtitles/blocklist/${id}`, {
			method: 'DELETE'
		}),

	getMovieSubtitles: (movieId: number) =>
		apiFetch<MediaSubtitlesResource>(`/api/v3/subtitles/movie/${movieId}`),
	searchMovieSubtitles: (movieId: number, language = '') =>
		apiFetch<SubtitleCandidateResource[]>(
			`/api/v3/subtitles/movie/${movieId}/search${qs({ language: language || undefined })}`
		),
	downloadMovieSubtitle: (movieId: number, candidate: SubtitleCandidateResource) =>
		apiFetch<DiskSubtitleResource>(`/api/v3/subtitles/movie/${movieId}/download`, {
			method: 'POST',
			body: JSON.stringify(candidate)
		}),
	autoSearchMovie: (movieId: number) =>
		apiFetch<SubtitleAutoSearchResult>(`/api/v3/subtitles/movie/${movieId}/auto`, {
			method: 'POST'
		}),
	deleteMovieSubtitle: (movieId: number, path: string) =>
		apiFetch<{ deleted: boolean }>(
			`/api/v3/subtitles/movie/${movieId}${qs({ path })}`,
			{ method: 'DELETE' }
		),
	setMovieProfile: (movieId: number, profileId: number) =>
		apiFetch<{ movieId: number; profileId: number }>(
			`/api/v3/subtitles/movie/${movieId}/profile`,
			{
				method: 'PUT',
				body: JSON.stringify({ profileId })
			}
		),

	getEpisodeSubtitles: (episodeId: number) =>
		apiFetch<MediaSubtitlesResource>(`/api/v3/subtitles/episode/${episodeId}`),
	searchEpisodeSubtitles: (episodeId: number, language = '') =>
		apiFetch<SubtitleCandidateResource[]>(
			`/api/v3/subtitles/episode/${episodeId}/search${qs({ language: language || undefined })}`
		),
	downloadEpisodeSubtitle: (episodeId: number, candidate: SubtitleCandidateResource) =>
		apiFetch<DiskSubtitleResource>(`/api/v3/subtitles/episode/${episodeId}/download`, {
			method: 'POST',
			body: JSON.stringify(candidate)
		}),
	autoSearchEpisode: (episodeId: number) =>
		apiFetch<SubtitleAutoSearchResult>(`/api/v3/subtitles/episode/${episodeId}/auto`, {
			method: 'POST'
		}),
	deleteEpisodeSubtitle: (episodeId: number, path: string) =>
		apiFetch<{ deleted: boolean }>(
			`/api/v3/subtitles/episode/${episodeId}${qs({ path })}`,
			{ method: 'DELETE' }
		),

	setSeriesProfile: (seriesId: number, profileId: number) =>
		apiFetch<{ seriesId: number; profileId: number }>(
			`/api/v3/subtitles/series/${seriesId}/profile`,
			{
				method: 'PUT',
				body: JSON.stringify({ profileId })
			}
		),

	searchAllWanted: () =>
		apiFetch<SubtitleScanWantedSummary>('/api/v3/subtitles/search-wanted', {
			method: 'POST'
		})
};
