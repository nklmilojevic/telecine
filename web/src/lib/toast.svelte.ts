export type ToastTone = 'success' | 'info' | 'warning' | 'error';

export interface ToastItem {
	id: number;
	tone: ToastTone;
	title: string;
	detail?: string;
}

class ToastStore {
	items = $state<ToastItem[]>([]);
	private nextId = 1;

	push(tone: ToastTone, title: string, detail?: string, durationMs = 4200): number {
		const id = this.nextId++;
		this.items = [...this.items, { id, tone, title, detail }];
		if (durationMs > 0 && typeof window !== 'undefined') {
			setTimeout(() => {
				this.dismiss(id);
			}, durationMs);
		}
		return id;
	}

	success(title: string, detail?: string): number {
		return this.push('success', title, detail);
	}

	info(title: string, detail?: string): number {
		return this.push('info', title, detail);
	}

	warning(title: string, detail?: string): number {
		return this.push('warning', title, detail, 6000);
	}

	error(title: string, detail?: string): number {
		return this.push('error', title, detail, 7000);
	}

	dismiss(id: number): void {
		this.items = this.items.filter((t) => t.id !== id);
	}
}

export const toastStore = new ToastStore();
