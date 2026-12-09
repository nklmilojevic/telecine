import { api } from './api';
import type { QueueStatusResource, SSEEventType, TelecineSSEEvent } from './types';

export type ConnectionState = 'connecting' | 'live' | 'reconnecting' | 'disconnected';

const EMPTY_QUEUE_STATUS: QueueStatusResource = {
	id: 1,
	totalCount: 0,
	count: 0,
	unknownCount: 0,
	errors: false,
	warnings: false,
	unknownErrors: false,
	unknownWarnings: false
};

const EVENT_TYPES: SSEEventType[] = [
	'command',
	'queue',
	'movie',
	'movieFile',
	'series',
	'episode',
	'episodeFile',
	'health'
];

class EventStore {
	status = $state<ConnectionState>('disconnected');
	queueStatus = $state<QueueStatusResource>({ ...EMPTY_QUEUE_STATUS });
	lastEvent = $state<TelecineSSEEvent | null>(null);
	moviesRevision = $state(0);
	seriesRevision = $state(0);
	queueRevision = $state(0);
	commandsRevision = $state(0);
	healthRevision = $state(0);

	private source: EventSource | null = null;
	private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
	private activeApiKey = '';
	private attempt = 0;
	private disposed = false;

	connect(apiKey = ''): void {
		this.disconnect();
		this.disposed = false;
		this.activeApiKey = apiKey.trim();
		if (typeof window === 'undefined') {
			return;
		}
		this.openSource();
		void this.refreshQueueStatus();
	}

	disconnect(): void {
		this.disposed = true;
		if (this.reconnectTimer) {
			clearTimeout(this.reconnectTimer);
			this.reconnectTimer = null;
		}
		if (this.source) {
			this.source.close();
			this.source = null;
		}
		this.status = 'disconnected';
	}

	async refreshQueueStatus(): Promise<void> {
		if (this.disposed) return;
		try {
			this.queueStatus = await api.getQueueStatus();
		} catch {
			// Ignore transient failures; SSE/next load will recover
		}
	}

	private openSource(): void {
		if (this.disposed) return;
		if (this.source) {
			this.source.close();
			this.source = null;
		}

		this.status = this.attempt > 0 ? 'reconnecting' : 'connecting';
		const url = this.activeApiKey
			? `/api/v3/events?apikey=${encodeURIComponent(this.activeApiKey)}`
			: '/api/v3/events';
		const es = new EventSource(url);
		this.source = es;

		es.onopen = () => {
			this.attempt = 0;
			this.status = 'live';
		};

		es.onerror = () => {
			this.status = 'reconnecting';
			if (es.readyState === EventSource.CLOSED) {
				es.close();
				this.source = null;
				this.scheduleReconnect();
			}
		};

		for (const eventType of EVENT_TYPES) {
			es.addEventListener(eventType, (evt) => {
				this.handleIncoming(eventType, evt);
			});
		}
	}

	private handleIncoming(type: SSEEventType, evt: MessageEvent<string>): void {
		let parsed: TelecineSSEEvent;
		try {
			parsed = JSON.parse(evt.data) as TelecineSSEEvent;
		} catch {
			parsed = {
				id: Date.now(),
				type,
				timestamp: new Date().toISOString()
			};
		}
		this.lastEvent = parsed;

		switch (type) {
			case 'movie':
			case 'movieFile':
				this.moviesRevision += 1;
				break;
			case 'series':
			case 'episode':
			case 'episodeFile':
				this.seriesRevision += 1;
				break;
			case 'queue':
				this.queueRevision += 1;
				void this.refreshQueueStatus();
				break;
			case 'command':
				this.commandsRevision += 1;
				this.moviesRevision += 1;
				this.seriesRevision += 1;
				break;
			case 'health':
				this.healthRevision += 1;
				break;
		}
	}

	private scheduleReconnect(): void {
		if (this.disposed || this.reconnectTimer) return;
		this.attempt += 1;
		const delay = Math.min(15000, 1000 * 2 ** Math.min(this.attempt - 1, 4));
		this.reconnectTimer = setTimeout(() => {
			this.reconnectTimer = null;
			this.openSource();
		}, delay);
	}
}

export const eventStore = new EventStore();
