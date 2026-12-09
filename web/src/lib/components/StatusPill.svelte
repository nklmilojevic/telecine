<script lang="ts">
	import type { Snippet } from 'svelte';

	export type PillTone = 'emerald' | 'sky' | 'rose' | 'amber' | 'zinc';

	interface Props {
		tone?: PillTone;
		dot?: boolean;
		pulse?: boolean;
		class?: string;
		children: Snippet;
	}

	let { tone = 'zinc', dot = false, pulse = false, class: className = '', children }: Props = $props();

	const toneStyles: Record<PillTone, string> = {
		emerald: 'bg-emerald-500/12 text-emerald-300 border-emerald-500/25',
		sky: 'bg-sky-400/12 text-sky-300 border-sky-400/25',
		rose: 'bg-rose-500/12 text-rose-300 border-rose-500/25',
		amber: 'bg-[#e5a00d]/15 text-[#f5b82e] border-[#e5a00d]/35',
		zinc: 'bg-[#252936]/70 text-[#8e96a6] border-[#32384a]'
	};

	const dotColors: Record<PillTone, string> = {
		emerald: 'bg-emerald-400',
		sky: 'bg-sky-400',
		rose: 'bg-rose-400',
		amber: 'bg-[#e5a00d]',
		zinc: 'bg-[#8e96a6]'
	};
</script>

<span
	class={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[13px] font-medium whitespace-nowrap ${toneStyles[tone]} ${className}`}
>
	{#if dot}
		<span class={`h-1.5 w-1.5 rounded-full ${dotColors[tone]} ${pulse ? 'animate-pulse' : ''}`}></span>
	{/if}
	{@render children()}
</span>
