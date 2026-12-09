import type {
	EpisodeResource,
	MediaInfoResource,
	MovieFileResource,
	MovieResource,
	SeriesResource
} from './types';

export function formatBytes(bytes: number | null | undefined): string {
	if (bytes === null || bytes === undefined || !Number.isFinite(bytes) || bytes <= 0) {
		return '0 B';
	}
	const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
	let val = bytes;
	let idx = 0;
	while (val >= 1024 && idx < units.length - 1) {
		val /= 1024;
		idx += 1;
	}
	return `${val >= 10 || idx === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`;
}

export function formatRuntime(minutes: number | undefined): string {
	if (!minutes || minutes <= 0) return '-';
	const h = Math.floor(minutes / 60);
	const m = minutes % 60;
	if (h === 0) return `${m}m`;
	if (m === 0) return `${h}h`;
	return `${h}h ${m}m`;
}

export function formatDate(iso: string | undefined | null): string {
	if (!iso) return '-';
	const d = new Date(iso);
	if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1) return '-';
	return d.toLocaleDateString(undefined, {
		year: 'numeric',
		month: 'short',
		day: 'numeric'
	});
}

export function formatDateTime(iso: string | undefined | null): string {
	if (!iso) return '-';
	const d = new Date(iso);
	if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1) return '-';
	return d.toLocaleString(undefined, {
		month: 'short',
		day: 'numeric',
		hour: '2-digit',
		minute: '2-digit'
	});
}

export function formatAge(ageDays: number, ageHours: number, ageMinutes: number): string {
	if (ageDays >= 1) return `${Math.floor(ageDays)}d`;
	if (ageHours >= 1) return `${Math.floor(ageHours)}h`;
	return `${Math.max(1, Math.floor(ageMinutes))}m`;
}

export function formatChannels(ch: number | undefined): string {
	if (!ch || ch <= 0) return '';
	if (ch === 8) return '7.1';
	if (ch === 6) return '5.1';
	if (ch === 2) return '2.0';
	if (ch === 1) return '1.0';
	return ch.toFixed(1);
}

export function formatMediaInfoSpecs(mf: MovieFileResource | undefined): string[] {
	if (!mf) return [];
	const mi: MediaInfoResource | undefined = mf.mediaInfo;
	const parts: string[] = [];
	if (mi?.videoCodec) {
		const depth = mi.videoBitDepth >= 10 ? ` ${mi.videoBitDepth}-bit` : '';
		parts.push(`${mi.videoCodec}${depth}`);
	}
	if (mi?.videoDynamicRangeType) {
		parts.push(mi.videoDynamicRangeType);
	} else if (mi?.videoDynamicRange) {
		parts.push(mi.videoDynamicRange);
	}
	if (mi?.audioCodec) {
		const ch = formatChannels(mi.audioChannels);
		parts.push(ch ? `${mi.audioCodec} ${ch}` : mi.audioCodec);
	}
	return parts;
}

export function moviePosterUrl(movie: Pick<MovieResource, 'remotePoster' | 'images'>): string {
	if (movie.remotePoster?.trim()) return movie.remotePoster.trim();
	const poster = movie.images?.find((img) => img.coverType === 'poster');
	return poster?.remoteUrl?.trim() || poster?.url?.trim() || '';
}

export function movieFanartUrl(movie: Pick<MovieResource, 'images'>): string {
	const fanart = movie.images?.find((img) => img.coverType === 'fanart');
	return fanart?.remoteUrl?.trim() || fanart?.url?.trim() || '';
}

export type MovieLibraryBadge = {
	label: string;
	tone: 'emerald' | 'amber' | 'sky' | 'rose' | 'zinc';
};

export function getMovieStatusBadge(movie: MovieResource): MovieLibraryBadge {
	if (movie.hasFile) {
		if (movie.movieFile?.qualityCutoffNotMet) {
			return { label: 'Cutoff unmet', tone: 'amber' };
		}
		return { label: 'Available', tone: 'emerald' };
	}
	if (!movie.monitored) {
		return { label: 'Unmonitored', tone: 'zinc' };
	}
	if (movie.isAvailable) {
		return { label: 'Missing', tone: 'rose' };
	}
	return { label: 'Unreleased', tone: 'sky' };
}

const POSTER_PALETTES = [
	{ bg: '#181410', accent: '#e5a00d', ring: '#423011' },
	{ bg: '#11161d', accent: '#38bdf8', ring: '#1b354b' },
	{ bg: '#171216', accent: '#f43f5e', ring: '#451a25' },
	{ bg: '#111916', accent: '#22c55e', ring: '#193b2a' },
	{ bg: '#16151c', accent: '#d4a373', ring: '#3a3026' }
];

export function posterFallbackPalette(tmdbId: number, title: string) {
	let hash = tmdbId || 0;
	for (let i = 0; i < title.length; i += 1) {
		hash = (hash * 31 + title.charCodeAt(i)) | 0;
	}
	return POSTER_PALETTES[Math.abs(hash) % POSTER_PALETTES.length];
}

export function seriesPosterUrl(
	series: Pick<SeriesResource, 'remotePoster' | 'images'>
): string {
	if (series.remotePoster?.trim()) return series.remotePoster.trim();
	const poster = series.images?.find((img) => img.coverType === 'poster');
	return poster?.remoteUrl?.trim() || poster?.url?.trim() || '';
}

export function seriesFanartUrl(series: Pick<SeriesResource, 'images'>): string {
	const fanart = series.images?.find((img) => img.coverType === 'fanart' || img.coverType === 'banner');
	return fanart?.remoteUrl?.trim() || fanart?.url?.trim() || '';
}

export function episodeHasFile(ep: Pick<EpisodeResource, 'hasFile' | 'episodeFileId' | 'episodeFile'>): boolean {
	if (typeof ep.hasFile === 'boolean') return ep.hasFile;
	if (ep.episodeFile) return true;
	return Boolean(ep.episodeFileId && ep.episodeFileId > 0);
}

export function episodeCode(seasonNumber: number, episodeNumber: number): string {
	const s = String(seasonNumber).padStart(2, '0');
	const e = String(episodeNumber).padStart(2, '0');
	return `S${s}E${e}`;
}

export function isEpisodeAired(ep: Pick<EpisodeResource, 'airDateUtc' | 'airDate'>): boolean {
	const raw = ep.airDateUtc || ep.airDate;
	if (!raw) return false;
	const ts = Date.parse(raw);
	if (Number.isNaN(ts)) return false;
	return ts <= Date.now();
}

export function seriesProgress(series: Pick<SeriesResource, 'statistics'>): {
	have: number;
	total: number;
	pct: number;
} {
	const have = series.statistics?.episodeFileCount ?? 0;
	const total = series.statistics?.episodeCount ?? series.statistics?.totalEpisodeCount ?? 0;
	const rawPct = series.statistics?.percentOfEpisodes ?? series.statistics?.percentComplete;
	const pct =
		typeof rawPct === 'number'
			? Math.max(0, Math.min(100, Math.round(rawPct)))
			: total > 0
				? Math.min(100, Math.round((have / total) * 100))
				: 0;
	return { have, total, pct };
}

export function formatShortTime(iso: string | undefined | null): string {
	if (!iso) return '';
	const d = new Date(iso);
	if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1) return '';
	return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
}
