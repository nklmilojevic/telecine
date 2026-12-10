import type {
	CustomFormatResource,
	CustomFormatSpecificationSchema,
	EpisodeResource,
	FieldResource,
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

const ALLOWED_LINK_PROTOCOLS = new Set(['http:', 'https:', 'magnet:']);

export function safeExternalHref(raw?: string | null): string | null {
	if (!raw) return null;
	const trimmed = raw.trim();
	if (!trimmed) return null;
	try {
		const parsed = new URL(trimmed);
		return ALLOWED_LINK_PROTOCOLS.has(parsed.protocol) ? parsed.href : null;
	} catch {
		return null;
	}
}

export function resolveDirectReleaseHref(
	magnetUrl?: string | null,
	downloadUrl?: string | null
): string | null {
	return safeExternalHref(magnetUrl) ?? safeExternalHref(downloadUrl);
}

export function parsePositiveSafeIntegerId(raw: string | null | undefined): number | null {
	if (typeof raw !== 'string' || !/^[1-9]\d*$/.test(raw)) {
		return null;
	}
	const n = Number(raw);
	if (!Number.isSafeInteger(n) || String(n) !== raw) {
		return null;
	}
	return n;
}

export function parseBackendBool(value: unknown, defaultValue = false): boolean {
	if (value === undefined || value === null) return defaultValue;
	if (typeof value === 'boolean') return value;
	if (typeof value === 'number') {
		if (!Number.isFinite(value)) {
			throw new Error(`Invalid boolean value: ${String(value)}`);
		}
		return value !== 0;
	}
	if (typeof value === 'string') {
		switch (value.trim()) {
			case '1':
			case 't':
			case 'T':
			case 'true':
			case 'TRUE':
			case 'True':
				return true;
			case '0':
			case 'f':
			case 'F':
			case 'false':
			case 'FALSE':
			case 'False':
				return false;
			default:
				throw new Error(`Invalid boolean value "${value}"`);
		}
	}
	throw new Error(`Invalid boolean value: ${JSON.stringify(value)}`);
}

function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function normalizeCustomFormatDraft(
	raw: unknown,
	schemas: CustomFormatSpecificationSchema[] = []
): CustomFormatResource {
	if (!isRecord(raw)) {
		throw new Error('Custom format JSON must be an object');
	}
	const cloned = structuredClone(raw) as Record<string, unknown>;
	if (cloned.specifications === undefined) {
		cloned.specifications = [];
	}
	if (!Array.isArray(cloned.specifications)) {
		throw new Error('Custom format "specifications" must be an array');
	}

	const schemasByImplementation = new Map<
		string,
		{ implementation: string; fields: Map<string, FieldResource> }
	>();
	for (const sc of schemas) {
		const implKey = sc.implementation.trim().toLowerCase();
		const fieldMap = new Map<string, FieldResource>();
		for (const f of sc.fields ?? []) {
			fieldMap.set(f.name.trim().toLowerCase(), f);
		}
		schemasByImplementation.set(implKey, { implementation: sc.implementation, fields: fieldMap });
	}

	for (const spec of cloned.specifications) {
		if (!isRecord(spec)) {
			throw new Error('Each specification must be an object');
		}
		const implName =
			typeof spec.implementation === 'string' ? spec.implementation.trim().toLowerCase() : '';
		const schema = schemasByImplementation.get(implName);
		if (schema) spec.implementation = schema.implementation;

		if (spec.fields === undefined) spec.fields = [];
		if (!Array.isArray(spec.fields)) {
			throw new Error('Specification "fields" must be an array');
		}

		for (const field of spec.fields) {
			if (!isRecord(field)) {
				throw new Error('Each specification field must be an object');
			}
			const fieldName = typeof field.name === 'string' ? field.name : '';
			const trimmedFieldName = fieldName.trim();
			const schemaField = trimmedFieldName
				? schema?.fields.get(trimmedFieldName.toLowerCase())
				: undefined;
			const effectiveType =
				schemaField?.type ?? (typeof field.type === 'string' ? field.type : undefined);
			if (schemaField) {
				field.type = schemaField.type;
				if (schemaField.selectOptions && schemaField.selectOptions.length > 0) {
					field.selectOptions = schemaField.selectOptions.map((opt) => ({ ...opt }));
				} else {
					delete field.selectOptions;
				}
				if (schemaField.type === 'number') {
					field.isFloat = Boolean(schemaField.isFloat);
				}
			}
			if (effectiveType !== 'checkbox') continue;
			try {
				field.value = parseBackendBool(field.value, false);
			} catch (err) {
				const reason = err instanceof Error ? err.message : 'Invalid boolean value';
				throw new Error(
					trimmedFieldName ? `Field "${trimmedFieldName}": ${reason}` : reason
				);
			}
		}
	}

	return cloned as unknown as CustomFormatResource;
}

function hasUncPrefix(p: string): boolean {
	return p.startsWith('\\\\') || /^\/\/[^/\\]+[/\\]+[^/\\]/.test(p);
}

function isWindowsPath(p: string): boolean {
	return /^[A-Za-z]:(?:[\\/]|$)/.test(p) || hasUncPrefix(p);
}

function trimTrailingSeparators(p: string, windows: boolean): string {
	if (!windows) {
		if (/^\/+$/.test(p)) return '/';
		return p.replace(/\/+$/, '');
	}
	if (/^[A-Za-z]:[\\/]+$/.test(p)) return p.slice(0, 3);
	if (/^\\+$/.test(p)) return p.length >= 2 ? '\\\\' : '\\';
	if (p === '/') return p;
	return p.replace(/[\\/]+$/, '');
}

interface ParsedPath {
	kind: string;
	segments: string[];
	caseInsensitive: boolean;
}

function parsePath(p: string, windows: boolean): ParsedPath {
	if (windows) {
		if (/^[A-Za-z]:/.test(p)) {
			return {
				kind: `drive:${p[0].toLowerCase()}`,
				segments: p.slice(2).split(/[\\/]+/).filter(Boolean),
				caseInsensitive: true
			};
		}
		if (hasUncPrefix(p)) {
			return {
				kind: 'unc',
				segments: p.slice(2).split(/[\\/]+/).filter(Boolean),
				caseInsensitive: true
			};
		}
		return {
			kind: p.startsWith('/') || p.startsWith('\\') ? 'win-root-rel' : 'win-rel',
			segments: p.split(/[\\/]+/).filter(Boolean),
			caseInsensitive: true
		};
	}
	return {
		kind: p.startsWith('/') ? 'posix-abs' : 'posix-rel',
		segments: p.split('/').filter(Boolean),
		caseInsensitive: false
	};
}

function segmentMatches(a: string, b: string, caseInsensitive: boolean): boolean {
	return caseInsensitive ? a.toLowerCase() === b.toLowerCase() : a === b;
}

function parsedPathsEqual(a: ParsedPath, b: ParsedPath): boolean {
	if (a.kind !== b.kind || a.segments.length !== b.segments.length) return false;
	const ci = a.caseInsensitive && b.caseInsensitive;
	return a.segments.every((seg, i) => segmentMatches(seg, b.segments[i], ci));
}

function relativeSegmentsUnderRoot(path: ParsedPath, root: ParsedPath): string[] | null {
	if (path.kind !== root.kind || path.segments.length <= root.segments.length) {
		return null;
	}
	const ci = path.caseInsensitive && root.caseInsensitive;
	for (let i = 0; i < root.segments.length; i += 1) {
		if (!segmentMatches(path.segments[i], root.segments[i], ci)) {
			return null;
		}
	}
	return path.segments.slice(root.segments.length);
}

export function findContainingRootFolder(
	targetPath: string | undefined,
	rootPaths: string[]
): string | undefined {
	if (!targetPath || !targetPath.trim()) return undefined;
	let bestRoot: string | undefined;
	let bestLen = -1;
	for (const candidate of rootPaths) {
		const trimmedCandidate = candidate.trim();
		if (!trimmedCandidate) continue;
		const win = isWindowsPath(trimmedCandidate) || isWindowsPath(targetPath);
		const parsedTarget = parsePath(trimTrailingSeparators(targetPath, win), win);
		const parsedCandidate = parsePath(trimTrailingSeparators(trimmedCandidate, win), win);
		if (relativeSegmentsUnderRoot(parsedTarget, parsedCandidate) !== null) {
			if (parsedCandidate.segments.length > bestLen) {
				bestLen = parsedCandidate.segments.length;
				bestRoot = trimmedCandidate;
			}
		}
	}
	return bestRoot;
}

export function rebasePathForRoot(
	currentPath: string | undefined,
	oldRoot: string | undefined,
	newRoot: string
): string | undefined {
	if (!currentPath || !currentPath.trim()) return currentPath;
	const trimmedNewRoot = newRoot.trim();
	if (!trimmedNewRoot) return currentPath;

	const trimmedOldRoot = oldRoot?.trim() ?? '';
	const sourcePath = currentPath;

	const targetIsWindows = isWindowsPath(trimmedNewRoot);
	const sourceIsWindows = isWindowsPath(trimmedOldRoot) || isWindowsPath(sourcePath);

	const cleanNewRoot = trimTrailingSeparators(trimmedNewRoot, targetIsWindows);
	const cleanOldRoot = trimmedOldRoot ? trimTrailingSeparators(trimmedOldRoot, sourceIsWindows) : '';
	const cleanPath = trimTrailingSeparators(sourcePath, sourceIsWindows);
	if (!cleanPath) return currentPath;

	const parsedNew = parsePath(cleanNewRoot, targetIsWindows);
	const parsedOld = cleanOldRoot ? parsePath(cleanOldRoot, sourceIsWindows) : null;
	const parsedPath = parsePath(cleanPath, sourceIsWindows);

	if (parsedOld && parsedPathsEqual(parsedOld, parsedNew)) {
		return currentPath;
	}

	const sep = targetIsWindows
		? trimmedNewRoot.includes('\\')
			? '\\'
			: trimmedNewRoot.includes('/')
				? '/'
				: '\\'
		: '/';

	let relSegments = parsedOld ? relativeSegmentsUnderRoot(parsedPath, parsedOld) : null;
	if (!relSegments || relSegments.length === 0) {
		const lastSegment = parsedPath.segments[parsedPath.segments.length - 1];
		relSegments = lastSegment ? [lastSegment] : [];
	}
	const relJoined = relSegments.join(sep);
	if (!relJoined) return currentPath;

	if (cleanNewRoot === '/' || (targetIsWindows && /^[A-Za-z]:[\\/]$/.test(cleanNewRoot))) {
		return `${cleanNewRoot}${relJoined}`;
	}
	return `${cleanNewRoot}${sep}${relJoined}`;
}
