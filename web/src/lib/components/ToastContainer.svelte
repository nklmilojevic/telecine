<script lang="ts">
	import { CheckCircle2, Info, AlertTriangle, XCircle, X } from '@lucide/svelte';
	import { toastStore, type ToastTone } from '$lib/toast.svelte';

	const toneClasses: Record<ToastTone, string> = {
		success: 'border-emerald-500/35 bg-[#131a18]',
		info: 'border-sky-400/35 bg-[#13181f]',
		warning: 'border-[#e5a00d]/40 bg-[#1c1810]',
		error: 'border-rose-500/40 bg-[#1c1317]'
	};
</script>

<div
	aria-live="polite"
	aria-atomic="false"
	class="pointer-events-none fixed right-4 bottom-4 z-50 flex w-full max-w-sm flex-col gap-2.5"
>
	{#each toastStore.items as item (item.id)}
		<div
			class={`pointer-events-auto flex items-start gap-3 rounded-xl border px-4 py-3 shadow-xl shadow-black/50 transition-opacity duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${toneClasses[item.tone]}`}
		>
			<div class="mt-0.5 shrink-0">
				{#if item.tone === 'success'}
					<CheckCircle2 size={16} class="text-emerald-400" />
				{:else if item.tone === 'info'}
					<Info size={16} class="text-sky-400" />
				{:else if item.tone === 'warning'}
					<AlertTriangle size={16} class="text-[#e5a00d]" />
				{:else}
					<XCircle size={16} class="text-rose-400" />
				{/if}
			</div>
			<div class="min-w-0 flex-1">
				<p class="text-sm font-medium text-[#eef0f4]">{item.title}</p>
				{#if item.detail}
					<p class="mt-0.5 text-[13px] text-[#8e96a6] break-words">{item.detail}</p>
				{/if}
			</div>
			<button
				type="button"
				onclick={() => toastStore.dismiss(item.id)}
				aria-label="Dismiss notification"
				class="shrink-0 rounded p-1 text-[#8e96a6] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-white/5 hover:text-[#eef0f4]"
			>
				<X size={14} />
			</button>
		</div>
	{/each}
</div>
