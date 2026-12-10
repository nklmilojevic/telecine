import { ApiError } from './api/client';

interface DetailVisit {
	readonly id: number | null;
	load: { inFlight: boolean } | null;
	refreshQueued: boolean;
}

interface DetailRouteOptions<T> {
	label: 'Movie' | 'Series';
	load: (id: number, primary: <R>(request: Promise<R>) => Promise<R>) => Promise<T>;
	hasDetail: () => boolean;
	apply: (detail: T) => void;
	clear: () => void;
	setStatus: (loading: boolean, error: string) => void;
}

export function createDetailRoute<T>({
	label,
	load,
	hasDetail,
	apply,
	clear,
	setStatus
}: DetailRouteOptions<T>) {
	let activeVisit: DetailVisit | null = null;
	const notFound = `${label} not found`;

	async function run(visit: DetailVisit, id: number, silent: boolean) {
		const loadState = { inFlight: true };
		visit.load = loadState;
		if (!silent) setStatus(true, '');

		const isLatest = () => activeVisit === visit && visit.load === loadState;
		let primaryMissing = false;
		function primary<R>(request: Promise<R>): Promise<R> {
			return request.catch((err: unknown) => {
				if (err instanceof ApiError && err.status === 404 && isLatest()) {
					// The primary 404 still matters if a sibling already failed this load.
					primaryMissing = true;
					clear();
					setStatus(false, notFound);
				}
				throw err;
			});
		}

		try {
			const detail = await load(id, primary);
			if (!isLatest()) return;
			apply(detail);
			setStatus(false, '');
		} catch (err) {
			if (isLatest() && !primaryMissing && (!silent || !hasDetail())) {
				setStatus(
					false,
					err instanceof ApiError ? err.message : `Failed to load ${label.toLowerCase()}`
				);
			}
		} finally {
			if (isLatest()) {
				loadState.inFlight = false;
				if (visit.refreshQueued) {
					visit.refreshQueued = false;
					void run(visit, id, true);
				}
			}
		}
	}

	return {
		get visit(): Pick<DetailVisit, 'id'> | null {
			return activeVisit;
		},
		begin(id: number | null) {
			const visit: DetailVisit = { id, load: null, refreshQueued: false };
			activeVisit = visit;
			clear();
			if (id === null) {
				setStatus(false, `Invalid ${label.toLowerCase()} ID`);
			} else {
				void run(visit, id, false);
			}
			return () => {
				if (activeVisit === visit) activeVisit = null;
			};
		},
		refresh() {
			const visit = activeVisit;
			if (!visit || visit.id === null) return;
			if (visit.load?.inFlight) {
				visit.refreshQueued = true;
			} else {
				void run(visit, visit.id, true);
			}
		}
	};
}
