<script lang="ts">
	import type { Snippet } from 'svelte';
	import { X } from '@lucide/svelte';

	interface Props {
		open: boolean;
		title: string;
		subtitle?: string;
		size?: 'sm' | 'md' | 'lg' | 'xl';
		onclose: () => void;
		children: Snippet;
		footer?: Snippet;
	}

	let {
		open,
		title,
		subtitle = '',
		size = 'md',
		onclose,
		children,
		footer
	}: Props = $props();

	const titleId = $props.id();
	let dialogEl: HTMLDialogElement | undefined = $state();
	let pressedOutside = false;

	const maxWidths: Record<NonNullable<Props['size']>, string> = {
		sm: 'max-w-md',
		md: 'max-w-xl',
		lg: 'max-w-3xl',
		xl: 'max-w-5xl'
	};

	$effect(() => {
		const el = dialogEl;
		if (!el) return;
		if (open && !el.open) {
			el.showModal();
		} else if (!open && el.open) {
			el.close();
		}
	});

	function isOutsideDialog(e: PointerEvent, el: HTMLDialogElement): boolean {
		const rect = el.getBoundingClientRect();
		return (
			e.clientX < rect.left ||
			e.clientX > rect.right ||
			e.clientY < rect.top ||
			e.clientY > rect.bottom
		);
	}

	function handlePointerDown(e: PointerEvent) {
		if (!dialogEl) return;
		pressedOutside = isOutsideDialog(e, dialogEl);
	}

	function handlePointerUp(e: PointerEvent) {
		if (!dialogEl) return;
		if (pressedOutside && isOutsideDialog(e, dialogEl)) {
			onclose();
		}
		pressedOutside = false;
	}

	function handleClose() {
		if (dialogEl) {
			dialogEl.returnValue = '';
		}
		if (open) {
			onclose();
		}
	}
</script>

<!-- Native modal dialog provides inert background, top-layer, focus return, and Esc handling -->
<dialog
	bind:this={dialogEl}
	closedby="any"
	aria-labelledby={titleId}
	onclose={handleClose}
	onpointerdown={handlePointerDown}
	onpointerup={handlePointerUp}
	class={`m-auto w-[calc(100vw-2rem)] ${maxWidths[size]} rounded-xl border border-[#252936] bg-[#13151b] p-0 text-[#eef0f4] shadow-2xl shadow-black/70`}
>
	<div class="flex max-h-[88vh] flex-col">
		<header class="flex items-start justify-between gap-4 border-b border-[#252936] px-6 py-4">
			<div class="min-w-0">
				<h1 id={titleId} class="truncate text-lg font-semibold tracking-[-0.015em] text-[#eef0f4]">
					{title}
				</h1>
				{#if subtitle}
					<p class="mt-0.5 truncate text-[13px] text-[#8e96a6]">{subtitle}</p>
				{/if}
			</div>
			<button
				type="button"
				onclick={onclose}
				aria-label="Close dialog"
				class="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-transparent text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:border-[#252936] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
			>
				<X size={16} />
			</button>
		</header>

		<div class="flex-1 overflow-y-auto px-6 py-5">
			{@render children()}
		</div>

		{#if footer}
			<footer class="flex items-center justify-end gap-2.5 border-t border-[#252936] bg-[#0f1116] px-6 py-3.5">
				{@render footer()}
			</footer>
		{/if}
	</div>
</dialog>
