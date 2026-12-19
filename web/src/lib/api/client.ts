import type { ValidationFailure } from '../types';

const API_KEY_STORAGE_KEY = 'telecine_api_key';

export class ApiError extends Error {
	readonly status: number;
	readonly failures: ValidationFailure[];

	constructor(status: number, message: string, failures: ValidationFailure[] = []) {
		super(message);
		this.name = 'ApiError';
		this.status = status;
		this.failures = failures;
	}
}

/**
 * The body of a delete that removed the record but did not finish on disk
 * (HTTP 202): message says which file was kept or is still being removed.
 */
export interface DeleteResult {
	message?: string;
}

export function initApiKeyFromLocation(): string {
	if (typeof window === 'undefined') return '';
	const url = new URL(window.location.href);
	const fromQuery = url.searchParams.get('apikey')?.trim();
	if (fromQuery) {
		window.localStorage.setItem(API_KEY_STORAGE_KEY, fromQuery);
		url.searchParams.delete('apikey');
		const cleaned = `${url.pathname}${url.search}${url.hash}`;
		window.history.replaceState({}, '', cleaned || '/');
		return fromQuery;
	}
	return window.localStorage.getItem(API_KEY_STORAGE_KEY)?.trim() ?? '';
}

export function getStoredApiKey(): string {
	if (typeof window === 'undefined') return '';
	return window.localStorage.getItem(API_KEY_STORAGE_KEY)?.trim() ?? '';
}

export function setStoredApiKey(key: string): void {
	if (typeof window === 'undefined') return;
	const trimmed = key.trim();
	if (trimmed) {
		window.localStorage.setItem(API_KEY_STORAGE_KEY, trimmed);
	} else {
		window.localStorage.removeItem(API_KEY_STORAGE_KEY);
	}
}

export function clearStoredApiKey(): void {
	if (typeof window === 'undefined') return;
	window.localStorage.removeItem(API_KEY_STORAGE_KEY);
}

function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function isValidationFailureArray(value: unknown): value is ValidationFailure[] {
	return (
		Array.isArray(value) &&
		value.length > 0 &&
		isRecord(value[0]) &&
		typeof value[0].errorMessage === 'string'
	);
}

async function parseErrorResponse(res: Response): Promise<ApiError> {
	const text = await res.text();
	if (!text.trim()) {
		return new ApiError(res.status, res.statusText || `HTTP ${res.status}`);
	}
	try {
		const parsed: unknown = JSON.parse(text);
		if (isValidationFailureArray(parsed)) {
			const summary = parsed.map((f) => f.errorMessage).join('; ');
			return new ApiError(res.status, summary, parsed);
		}
		if (isRecord(parsed) && typeof parsed.message === 'string') {
			return new ApiError(res.status, parsed.message);
		}
	} catch {
		// fall back to raw text
	}
	return new ApiError(res.status, text);
}

let unauthorizedHandler: (() => void) | null = null;

export function onUnauthorized(handler: () => void): void {
	unauthorizedHandler = handler;
}

export async function apiFetch<T>(
	path: string,
	options: RequestInit & { apiKeyOverride?: string; skipUnauthorizedHook?: boolean } = {}
): Promise<T> {
	const { apiKeyOverride, skipUnauthorizedHook, headers: initHeaders, ...rest } = options;
	const apiKey = apiKeyOverride ?? getStoredApiKey();
	const headers = new Headers(initHeaders);
	if (apiKey) {
		headers.set('X-Api-Key', apiKey);
	}
	if (rest.body && !(rest.body instanceof FormData) && !headers.has('Content-Type')) {
		headers.set('Content-Type', 'application/json');
	}

	const res = await fetch(path, { credentials: 'same-origin', ...rest, headers });
	if (res.status === 401 && !skipUnauthorizedHook && unauthorizedHandler) {
		unauthorizedHandler();
	}
	if (!res.ok) {
		throw await parseErrorResponse(res);
	}
	if (res.status === 204) {
		return undefined as T;
	}
	const text = await res.text();
	if (!text.trim()) {
		return undefined as T;
	}
	return JSON.parse(text) as T;
}

export function qs(params: Record<string, string | number | boolean | undefined>): string {
	const search = new URLSearchParams();
	for (const [k, v] of Object.entries(params)) {
		if (v !== undefined && v !== '') {
			search.set(k, String(v));
		}
	}
	const encoded = search.toString();
	return encoded ? `?${encoded}` : '';
}
