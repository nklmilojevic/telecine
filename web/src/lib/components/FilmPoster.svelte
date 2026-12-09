<script lang="ts">
	import { posterFallbackPalette } from '$lib/utils';

	interface Props {
		src?: string;
		title: string;
		year?: number;
		studio?: string;
		tmdbId?: number;
		class?: string;
		imgClass?: string;
	}

	let {
		src = '',
		title,
		year = 0,
		studio = '',
		tmdbId = 0,
		class: className = '',
		imgClass = ''
	}: Props = $props();

	let failedSrc = $state('');

	const palette = $derived(posterFallbackPalette(tmdbId, title));
	const showImage = $derived(Boolean(src && failedSrc !== src));
</script>

<div
	class={`relative overflow-hidden bg-[#13151b] select-none ${className}`}
	style={!showImage ? `background-color: ${palette.bg};` : undefined}
>
	{#if showImage}
		<img
			{src}
			alt={`${title} poster`}
			loading="lazy"
			onerror={() => {
				failedSrc = src;
			}}
			class={`h-full w-full object-cover ${imgClass}`}
		/>
	{:else}
		<div class="flex h-full w-full flex-col justify-between p-5 text-left">
			<div>
				<div
					class="h-px w-10 opacity-75"
					style={`background-color: ${palette.accent};`}
				></div>
			</div>

			<div class="my-auto py-4">
				<p class="line-clamp-3 text-base font-semibold leading-snug tracking-[-0.015em] text-[#eef0f4]">
					{title}
				</p>
				{#if year > 0}
					<p class="mt-1.5 text-[13px] text-[#8e96a6] tabular-nums">
						{year}
					</p>
				{/if}
			</div>

			<div class="min-h-[1.25rem]">
				{#if studio}
					<p class="truncate text-[13px] text-[#8e96a6]">
						{studio}
					</p>
				{/if}
			</div>
		</div>
	{/if}
</div>
