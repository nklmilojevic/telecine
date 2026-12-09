import type {
	IndexerProxyResource,
	IndexerStatSummary,
	ProwlarrGrabRequest,
	ProwlarrSearchResult,
	ProwlarrSearchType
} from '../types';
import { apiFetch, qs } from './client';

export const prowlarrApi = {
	search: (params: {
		query: string;
		type?: ProwlarrSearchType;
		categories?: number[];
		indexerIds?: number[];
	}) =>
		apiFetch<ProwlarrSearchResult[]>(
			`/prowlarr/api/v1/search${qs({
				query: params.query,
				type: params.type ?? 'search',
				categories: params.categories?.length ? params.categories.join(',') : undefined,
				indexerIds: params.indexerIds?.length ? params.indexerIds.join(',') : undefined
			})}`
		),

	grab: (body: ProwlarrGrabRequest) =>
		apiFetch<Record<string, unknown>>('/prowlarr/api/v1/search', {
			method: 'POST',
			body: JSON.stringify(body)
		}),

	getIndexerStats: async (params: { startDate?: string; endDate?: string } = {}) => {
		const res = await apiFetch<{ indexers?: IndexerStatSummary[] } | IndexerStatSummary[]>(
			`/prowlarr/api/v1/indexerstats${qs({
				startDate: params.startDate,
				endDate: params.endDate
			})}`
		);
		if (Array.isArray(res)) {
			return { indexers: res };
		}
		return { indexers: res.indexers ?? [] };
	},

	listIndexerProxies: () => apiFetch<IndexerProxyResource[]>('/prowlarr/api/v1/indexerproxy'),
	createIndexerProxy: (proxy: Omit<IndexerProxyResource, 'id'>) =>
		apiFetch<IndexerProxyResource>('/prowlarr/api/v1/indexerproxy', {
			method: 'POST',
			body: JSON.stringify(proxy)
		}),
	updateIndexerProxy: (proxy: IndexerProxyResource) =>
		apiFetch<IndexerProxyResource>(`/prowlarr/api/v1/indexerproxy/${proxy.id}`, {
			method: 'PUT',
			body: JSON.stringify(proxy)
		}),
	deleteIndexerProxy: (id: number) =>
		apiFetch<Record<string, never>>(`/prowlarr/api/v1/indexerproxy/${id}`, {
			method: 'DELETE'
		})
};
