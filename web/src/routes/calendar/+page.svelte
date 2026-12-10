<script lang="ts">
	import { resolve } from '$app/paths';
	import { ChevronLeft, ChevronRight, CalendarDays } from '@lucide/svelte';
	import { ApiError } from '$lib/api';
	import { sonarrApi } from '$lib/api/sonarr';
	import type { EpisodeResource } from '$lib/types';
	import {
		episodeCode,
		episodeHasFile,
		formatShortTime,
		isEpisodeAired
	} from '$lib/utils';

	type CalendarMode = 'week' | 'month';

	let viewMode = $state<CalendarMode>('week');
	let anchorDate = $state<Date>(startOfDay(new Date()));
	let showUnmonitored = $state(false);

	let episodes = $state<EpisodeResource[]>([]);
	let loading = $state(true);
	let error = $state('');

	function startOfDay(d: Date): Date {
		return new Date(d.getFullYear(), d.getMonth(), d.getDate());
	}

	function addDays(d: Date, days: number): Date {
		const next = new Date(d);
		next.setDate(next.getDate() + days);
		return startOfDay(next);
	}

	function startOfWeek(d: Date): Date {
		const day = d.getDay();
		const diff = day === 0 ? -6 : 1 - day; // Monday start
		return addDays(d, diff);
	}

	function dateKey(d: Date): string {
		const y = d.getFullYear();
		const m = String(d.getMonth() + 1).padStart(2, '0');
		const day = String(d.getDate()).padStart(2, '0');
		return `${y}-${m}-${day}`;
	}

	function episodeDateKey(ep: EpisodeResource): string {
		if (ep.airDateUtc) {
			const d = new Date(ep.airDateUtc);
			if (!Number.isNaN(d.getTime())) return dateKey(d);
		}
		if (ep.airDate) {
			return ep.airDate.slice(0, 10);
		}
		return '';
	}

	const range = $derived.by(() => {
		if (viewMode === 'week') {
			const start = startOfWeek(anchorDate);
			const end = addDays(start, 7);
			return { start, end };
		}
		const monthStart = new Date(anchorDate.getFullYear(), anchorDate.getMonth(), 1);
		const monthEnd = new Date(anchorDate.getFullYear(), anchorDate.getMonth() + 1, 1);
		const gridStart = startOfWeek(monthStart);
		const lastDay = addDays(monthEnd, -1);
		const gridEnd = addDays(startOfWeek(lastDay), 7);
		return { start: gridStart, end: gridEnd, monthStart, monthEnd };
	});

	const daysInView = $derived.by(() => {
		const list: Date[] = [];
		let cur = range.start;
		while (cur < range.end) {
			list.push(cur);
			cur = addDays(cur, 1);
		}
		return list;
	});

	const headingLabel = $derived.by(() => {
		if (viewMode === 'month') {
			return anchorDate.toLocaleDateString(undefined, { month: 'long', year: 'numeric' });
		}
		const endDisplay = addDays(range.end, -1);
		const startStr = range.start.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
		const endStr = endDisplay.toLocaleDateString(undefined, {
			month: 'short',
			day: 'numeric',
			year: 'numeric'
		});
		return `${startStr} to ${endStr}`;
	});

	let calendarSeq = 0;

	async function loadCalendar() {
		const seq = ++calendarSeq;
		loading = true;
		error = '';
		try {
			const res = await sonarrApi.getCalendar({
				start: range.start.toISOString(),
				end: range.end.toISOString(),
				unmonitored: showUnmonitored,
				includeSeries: true
			});
			if (seq !== calendarSeq) return;
			episodes = res;
		} catch (err) {
			if (seq !== calendarSeq) return;
			error = err instanceof ApiError ? err.message : 'Failed to load calendar';
			episodes = [];
		} finally {
			if (seq === calendarSeq) {
				loading = false;
			}
		}
	}

	$effect(() => {
		const _start = range.start.getTime();
		const _end = range.end.getTime();
		const _unmon = showUnmonitored;
		void _start;
		void _end;
		void _unmon;
		void loadCalendar();
	});

	function stepPeriod(delta: number) {
		if (viewMode === 'week') {
			anchorDate = addDays(anchorDate, delta * 7);
		} else {
			anchorDate = new Date(anchorDate.getFullYear(), anchorDate.getMonth() + delta, 1);
		}
	}

	const episodesByDay = $derived.by(() => {
		const grouped: Record<string, EpisodeResource[]> = {};
		for (const ep of episodes) {
			const k = episodeDateKey(ep);
			if (!k) continue;
			if (!grouped[k]) grouped[k] = [];
			grouped[k].push(ep);
		}
		for (const k of Object.keys(grouped)) {
			grouped[k].sort((a, b) => {
				const at = a.airDateUtc ? Date.parse(a.airDateUtc) : 0;
				const bt = b.airDateUtc ? Date.parse(b.airDateUtc) : 0;
				return at - bt || a.episodeNumber - b.episodeNumber;
			});
		}
		return grouped;
	});

	const todayKey = dateKey(new Date());

	function episodeStateInfo(ep: EpisodeResource): {
		label: string;
		accentClass: string;
		textClass: string;
	} {
		if (episodeHasFile(ep)) {
			return {
				label: 'Downloaded',
				accentClass: 'border-l-emerald-400',
				textClass: 'text-emerald-400'
			};
		}
		if (!ep.monitored) {
			return {
				label: 'Unmonitored',
				accentClass: 'border-l-[#61697a]',
				textClass: 'text-[#8e96a6]'
			};
		}
		if (isEpisodeAired(ep)) {
			return {
				label: 'Missing',
				accentClass: 'border-l-rose-400',
				textClass: 'text-rose-400'
			};
		}
		return {
			label: 'Unaired',
			accentClass: 'border-l-sky-400',
			textClass: 'text-sky-400'
		};
	}

	const weekdayNames = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];
</script>

<div class="space-y-6">
	<div class="flex flex-wrap items-center justify-between gap-4">
		<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4] sm:text-3xl">Calendar</h1>

		<div class="inline-flex rounded-xl border border-[#252936] bg-[#13151b] p-1" role="tablist" aria-label="Calendar view">
			<button
				type="button"
				role="tab"
				aria-selected={viewMode === 'week'}
				onclick={() => (viewMode = 'week')}
				class={`rounded-lg px-3.5 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					viewMode === 'week' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
				}`}
			>
				Week
			</button>
			<button
				type="button"
				role="tab"
				aria-selected={viewMode === 'month'}
				onclick={() => (viewMode = 'month')}
				class={`rounded-lg px-3.5 py-1.5 text-[13px] font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
					viewMode === 'month' ? 'bg-[#e5a00d] text-[#0b0c0f]' : 'text-[#8e96a6] hover:text-[#eef0f4]'
				}`}
			>
				Month
			</button>
		</div>
	</div>

	<!-- Toolbar -->
	<div class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-[#252936] bg-[#13151b] p-3.5">
		<div class="flex items-center gap-2">
			<div class="inline-flex overflow-hidden rounded-lg border border-[#252936] bg-[#0b0c0f]">
				<button
					type="button"
					onclick={() => stepPeriod(-1)}
					aria-label="Previous period"
					class="px-2.5 py-1.5 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
				>
					<ChevronLeft size={16} />
				</button>
				<button
					type="button"
					onclick={() => (anchorDate = startOfDay(new Date()))}
					class="border-x border-[#252936] px-3 py-1.5 text-[13px] font-medium text-[#eef0f4] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26]"
				>
					Today
				</button>
				<button
					type="button"
					onclick={() => stepPeriod(1)}
					aria-label="Next period"
					class="px-2.5 py-1.5 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
				>
					<ChevronRight size={16} />
				</button>
			</div>

			<h2 class="ml-2 text-base font-semibold text-[#eef0f4] tabular-nums">{headingLabel}</h2>
		</div>

		<label class="flex cursor-pointer items-center gap-2 text-[13px] text-[#eef0f4]">
			<input type="checkbox" bind:checked={showUnmonitored} class="accent-[#e5a00d]" />
			<span>Show unmonitored</span>
		</label>
	</div>

	{#if error}
		<div class="rounded-xl border border-rose-500/35 bg-rose-500/10 p-4 text-sm text-rose-300">
			{error}
		</div>
	{:else if loading}
		<div class="grid grid-cols-1 gap-3 lg:grid-cols-7">
			{#each Array(7) as _, i (i)}
				<div class="h-56 animate-pulse rounded-xl border border-[#252936] bg-[#13151b]"></div>
			{/each}
		</div>
	{:else if viewMode === 'week'}
		<div class="grid grid-cols-1 gap-3 lg:grid-cols-7">
			{#each daysInView as day (dateKey(day))}
				{@const key = dateKey(day)}
				{@const isToday = key === todayKey}
				{@const dayEpisodes = episodesByDay[key] ?? []}
				<div
					class={`flex min-h-[160px] flex-col rounded-xl border bg-[#13151b] ${
						isToday ? 'border-[#e5a00d]/60' : 'border-[#252936]'
					}`}
				>
					<div
						class={`flex items-center justify-between border-b px-3.5 py-2.5 text-[13px] ${
							isToday ? 'border-[#e5a00d]/30 bg-[#e5a00d]/10' : 'border-[#252936] bg-[#0f1116]'
						}`}
					>
						<span class={`font-semibold ${isToday ? 'text-[#f5b82e]' : 'text-[#eef0f4]'}`}>
							{day.toLocaleDateString(undefined, { weekday: 'short' })}
						</span>
						<span class={`tabular-nums ${isToday ? 'font-semibold text-[#f5b82e]' : 'text-[#8e96a6]'}`}>
							{day.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })}
						</span>
					</div>

					<div class="flex-1 divide-y divide-[#252936]/70">
						{#if dayEpisodes.length === 0}
							<div class="px-3.5 py-6 text-center text-[13px] text-[#61697a]">No episodes</div>
						{:else}
							{#each dayEpisodes as ep (ep.id)}
								{@const st = episodeStateInfo(ep)}
								<div class={`border-l-2 px-3 py-2.5 ${st.accentClass}`}>
									<a
										href={resolve('/series/[id]', { id: String(ep.seriesId) })}
										class="block truncate text-[13px] font-semibold text-[#eef0f4] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
									>
										{ep.series?.title ?? `Series #${ep.seriesId}`}
									</a>
									<p class="mt-0.5 truncate text-[13px] text-[#8e96a6]">
										<span class="font-mono text-[#eef0f4] tabular-nums">
											{episodeCode(ep.seasonNumber, ep.episodeNumber)}
										</span>
										{#if ep.title}
											<span class="ml-1">{ep.title}</span>
										{/if}
									</p>
									<div class="mt-1 flex items-center justify-between text-[13px] tabular-nums">
										<span class={st.textClass}>{st.label}</span>
										{#if ep.airDateUtc}
											<span class="text-[#61697a]">{formatShortTime(ep.airDateUtc)}</span>
										{/if}
									</div>
								</div>
							{/each}
						{/if}
					</div>
				</div>
			{/each}
		</div>
	{:else}
		<!-- Desktop Month Grid -->
		<div class="hidden overflow-hidden rounded-xl border border-[#252936] bg-[#13151b] lg:block">
			<div class="grid grid-cols-7 border-b border-[#252936] bg-[#0f1116]">
				{#each weekdayNames as name (name)}
					<div class="px-3 py-2.5 text-[13px] font-semibold text-[#8e96a6]">{name}</div>
				{/each}
			</div>
			<div class="grid grid-cols-7 divide-x divide-y divide-[#252936]">
				{#each daysInView as day (dateKey(day))}
					{@const key = dateKey(day)}
					{@const inMonth = day.getMonth() === anchorDate.getMonth()}
					{@const isToday = key === todayKey}
					{@const dayEpisodes = episodesByDay[key] ?? []}
					<div class={`min-h-[120px] p-2.5 ${inMonth ? 'bg-[#13151b]' : 'bg-[#0b0c0f]/60'}`}>
						<div class="flex items-center justify-between text-[13px] tabular-nums">
							<span
								class={`font-semibold ${
									isToday ? 'text-[#f5b82e]' : inMonth ? 'text-[#eef0f4]' : 'text-[#61697a]'
								}`}
							>
								{day.getDate()}
							</span>
							{#if dayEpisodes.length > 0}
								<span class="text-[#61697a]">{dayEpisodes.length}</span>
							{/if}
						</div>

						<div class="mt-1.5 space-y-1">
							{#each dayEpisodes as ep (ep.id)}
								{@const st = episodeStateInfo(ep)}
								<a
									href={resolve('/series/[id]', { id: String(ep.seriesId) })}
									class={`block border-l-2 bg-[#0b0c0f]/80 px-2 py-1 text-[13px] transition-colors duration-[160ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] ${st.accentClass}`}
								>
									<p class="truncate font-medium text-[#eef0f4]">
										{ep.series?.title ?? `Series #${ep.seriesId}`}
									</p>
									<p class="flex items-center justify-between gap-1 text-[#8e96a6] tabular-nums">
										<span class="font-mono">{episodeCode(ep.seasonNumber, ep.episodeNumber)}</span>
										<span class={st.textClass}>{st.label}</span>
									</p>
								</a>
							{/each}
						</div>
					</div>
				{/each}
			</div>
		</div>

		<!-- Mobile Month List -->
		<div class="space-y-3 lg:hidden">
			{#if episodes.length === 0}
				<div class="flex flex-col items-center justify-center rounded-2xl border border-dashed border-[#252936] bg-[#13151b]/60 py-14 text-center">
					<CalendarDays size={24} class="text-[#61697a]" />
					<p class="mt-3 text-sm font-medium text-[#eef0f4]">No episodes scheduled this month</p>
				</div>
			{:else}
				{#each daysInView.filter((d) => (episodesByDay[dateKey(d)]?.length ?? 0) > 0) as day (dateKey(day))}
					{@const key = dateKey(day)}
					{@const dayEpisodes = episodesByDay[key] ?? []}
					<div class="overflow-hidden rounded-xl border border-[#252936] bg-[#13151b]">
						<div class="border-b border-[#252936] bg-[#0f1116] px-4 py-2.5 text-[13px] font-semibold text-[#eef0f4]">
							{day.toLocaleDateString(undefined, { weekday: 'short', month: 'short', day: 'numeric' })}
						</div>
						<div class="divide-y divide-[#252936]/70">
							{#each dayEpisodes as ep (ep.id)}
								{@const st = episodeStateInfo(ep)}
								<div class={`border-l-2 px-4 py-3 ${st.accentClass}`}>
									<a
										href={resolve('/series/[id]', { id: String(ep.seriesId) })}
										class="block text-sm font-semibold text-[#eef0f4] hover:text-[#f5b82e]"
									>
										{ep.series?.title ?? `Series #${ep.seriesId}`}
									</a>
									<p class="mt-0.5 text-[13px] text-[#8e96a6]">
										<span class="font-mono text-[#eef0f4] tabular-nums">
											{episodeCode(ep.seasonNumber, ep.episodeNumber)}
										</span>
										{#if ep.title}
											<span class="ml-1.5">{ep.title}</span>
										{/if}
									</p>
									<p class={`mt-1 text-[13px] ${st.textClass}`}>
										{st.label}
										{#if ep.airDateUtc}
											<span class="ml-2 text-[#61697a] tabular-nums">{formatShortTime(ep.airDateUtc)}</span>
										{/if}
									</p>
								</div>
							{/each}
						</div>
					</div>
				{/each}
			{/if}
		</div>
	{/if}
</div>
