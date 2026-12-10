<script lang="ts">
	import 'allo-font';
	import '../app.css';
	import type { Snippet } from 'svelte';
	import { onMount } from 'svelte';
	import { resolve } from '$app/paths';
	import { page } from '$app/state';
	import {
		Film,
		Tv,
		Captions,
		CalendarDays,
		Search,
		PlusCircle,
		Download,
		History,
		FolderInput,
		Settings,
		ArrowRightLeft,
		PanelLeftClose,
		PanelLeftOpen,
		Menu,
		X,
		LogOut,
		User
	} from '@lucide/svelte';
	import {
		api,
		authApi,
		ApiError,
		clearStoredApiKey,
		getStoredApiKey,
		initApiKeyFromLocation,
		onUnauthorized,
		setStoredApiKey
	} from '$lib/api';
	import { eventStore } from '$lib/events.svelte';
	import type { AuthStatusResource, SystemResource } from '$lib/types';
	import BrandMark from '$lib/components/BrandMark.svelte';
	import ToastContainer from '$lib/components/ToastContainer.svelte';
	import AuthGate from '$lib/components/AuthGate.svelte';

	interface Props {
		children: Snippet;
	}

	let { children }: Props = $props();

	let authState = $state<'checking' | 'locked' | 'ready'>('checking');
	let authStatus = $state<AuthStatusResource | null>(null);
	let authError = $state('');
	let authSubmitting = $state(false);
	let systemStatus = $state<SystemResource | null>(null);

	let sidebarCollapsed = $state(false);
	let mobileDrawerOpen = $state(false);
	let mobileDialogEl: HTMLDialogElement | undefined = $state();

	const navItems = [
		{ href: '/' as const, label: 'Movies', icon: Film, matchExact: true },
		{ href: '/series' as const, label: 'Series', icon: Tv, matchExact: false },
		{ href: '/subtitles' as const, label: 'Subtitles', icon: Captions, matchExact: false },
		{ href: '/calendar' as const, label: 'Calendar', icon: CalendarDays, matchExact: false },
		{ href: '/search' as const, label: 'Search', icon: Search, matchExact: false },
		{ href: '/add' as const, label: 'Add media', icon: PlusCircle, matchExact: false },
		{ href: '/queue' as const, label: 'Queue', icon: Download, matchExact: false, hasBadge: true },
		{ href: '/activity' as const, label: 'Activity', icon: History, matchExact: false },
		{ href: '/manual-import' as const, label: 'Manual import', icon: FolderInput, matchExact: false },
		{ href: '/migration' as const, label: 'Migration', icon: ArrowRightLeft, matchExact: false },
		{ href: '/settings' as const, label: 'Settings', icon: Settings, matchExact: false }
	];

	function isNavActive(href: string, exact: boolean): boolean {
		const path = page.url.pathname;
		if (exact) return path === '/' || path.startsWith('/movies');
		return path === href || path.startsWith(`${href}/`);
	}

	async function bootReady(status: AuthStatusResource) {
		authStatus = status;
		authState = 'ready';
		authError = '';
		eventStore.connect(getStoredApiKey());
		try {
			systemStatus = await api.getSystemStatus();
		} catch {
			// Non-fatal: shell remains functional if system status fails transiently
		}
	}

	async function checkAuthAndBoot(initialKey: string) {
		try {
			const status = await authApi.status(initialKey || undefined);
			if (status.authenticated) {
				await bootReady(status);
				return;
			}
			if (initialKey) {
				clearStoredApiKey();
			}
			authStatus = status;
			authState = 'locked';
			eventStore.disconnect();
		} catch {
			// Non-401 network error still unlocks shell
			authState = 'ready';
		}
	}

	async function handleLogin(payload: { username: string; password: string; rememberMe: boolean }) {
		authSubmitting = true;
		authError = '';
		try {
			const status = await authApi.login(payload);
			clearStoredApiKey();
			await bootReady(status);
		} catch (err) {
			if (err instanceof ApiError && err.status === 429) {
				authError = 'Too many sign-in attempts. Wait a minute and try again.';
			} else {
				authError = err instanceof ApiError ? err.message : 'Invalid username or password.';
			}
		} finally {
			authSubmitting = false;
		}
	}

	async function handleSetup(payload: { username: string; password: string; rememberMe: boolean }) {
		authSubmitting = true;
		authError = '';
		try {
			const status = await authApi.setup(payload);
			clearStoredApiKey();
			await bootReady(status);
		} catch (err) {
			authError = err instanceof ApiError ? err.message : 'Could not create account.';
		} finally {
			authSubmitting = false;
		}
	}

	async function handleApiKeyUnlock(enteredKey: string) {
		authSubmitting = true;
		authError = '';
		try {
			const status = await authApi.status(enteredKey);
			if (status.authenticated) {
				setStoredApiKey(enteredKey);
				await bootReady(status);
				return;
			}
			authStatus = status;
			authState = 'locked';
			authError = 'Invalid API key. Check config.yaml or TELECINE_API_KEY.';
		} catch (err) {
			authError = err instanceof ApiError ? err.message : 'Could not verify API key.';
		} finally {
			authSubmitting = false;
		}
	}

	async function handleSignOut() {
		try {
			await authApi.logout();
		} catch {
			// Ignore offline errors so UI still locks locally
		}
		clearStoredApiKey();
		eventStore.disconnect();
		try {
			authStatus = await authApi.status();
		} catch {
			authStatus = authStatus
				? { ...authStatus, authenticated: false }
				: { authenticated: false, hasCredentials: true, authMethod: 'forms', username: '' };
		}
		authState = authStatus.authenticated ? 'ready' : 'locked';
		authError = '';
	}

	onMount(() => {
		onUnauthorized(() => {
			clearStoredApiKey();
			eventStore.disconnect();
			authState = 'locked';
			authError = 'Your session expired. Sign in again.';
			void authApi
				.status()
				.then((st) => {
					authStatus = st;
				})
				.catch(() => {});
		});

		const initialKey = initApiKeyFromLocation();
		void checkAuthAndBoot(initialKey);

		const handleKeydown = (e: KeyboardEvent) => {
			if (
				e.key === '/' &&
				!e.metaKey &&
				!e.ctrlKey &&
				!e.altKey &&
				document.activeElement?.tagName !== 'INPUT' &&
				document.activeElement?.tagName !== 'TEXTAREA' &&
				document.activeElement?.tagName !== 'SELECT'
			) {
				const searchEl = document.querySelector<HTMLInputElement>('[data-global-search="true"]');
				if (searchEl) {
					e.preventDefault();
					searchEl.focus();
				}
			}
		};
		window.addEventListener('keydown', handleKeydown);

		return () => {
			window.removeEventListener('keydown', handleKeydown);
			eventStore.disconnect();
		};
	});

	$effect(() => {
		const el = mobileDialogEl;
		if (!el) return;
		if (mobileDrawerOpen && !el.open) {
			el.showModal();
		} else if (!mobileDrawerOpen && el.open) {
			el.close();
		}
	});

	const sseDataState = $derived(eventStore.status === 'live' ? 'connected' : eventStore.status);
	const sseAlertLabel = $derived(
		eventStore.status === 'reconnecting'
			? 'Reconnecting'
			: eventStore.status === 'disconnected'
				? 'Offline'
				: ''
	);
</script>

{#if authState === 'checking'}
	<div class="flex min-h-screen items-center justify-center bg-[#0b0c0f] text-sm text-[#8e96a6]">
		<div class="flex items-center gap-3">
			<BrandMark size={28} />
			<span class="text-sm text-[#8e96a6]">Loading Telecine...</span>
		</div>
	</div>
{:else if authState === 'locked'}
	<AuthGate
		hasCredentials={authStatus?.hasCredentials ?? true}
		authMethod={authStatus?.authMethod ?? 'forms'}
		errorMessage={authError}
		submitting={authSubmitting}
		onlogin={handleLogin}
		onsetup={handleSetup}
		onapikey={handleApiKeyUnlock}
	/>
{:else}
	<div class="flex min-h-screen bg-[#0b0c0f] text-[#eef0f4]" data-sse-state={sseDataState}>
		<!-- Desktop Collapsible Sidebar -->
		<aside
			aria-label="Primary navigation"
			class={`hidden md:sticky md:top-0 md:flex md:h-screen md:shrink-0 md:flex-col border-r border-[#252936] bg-[#13151b] transition-[width] duration-[200ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
				sidebarCollapsed ? 'w-[70px]' : 'w-[240px]'
			}`}
		>
			<div class="flex h-16 shrink-0 items-center justify-between border-b border-[#252936] px-4">
				<a href={resolve('/')} class="flex min-w-0 items-center gap-2.5">
					<BrandMark size={30} class="shrink-0" />
					{#if !sidebarCollapsed}
						<span class="block truncate text-lg font-bold tracking-[-0.02em] text-[#eef0f4]">
							{systemStatus?.instanceName || 'Telecine'}
						</span>
					{/if}
				</a>
				<button
					type="button"
					onclick={() => (sidebarCollapsed = !sidebarCollapsed)}
					aria-label={sidebarCollapsed ? 'Expand sidebar' : 'Collapse sidebar'}
					class="rounded-md p-1.5 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
				>
					{#if sidebarCollapsed}
						<PanelLeftOpen size={16} />
					{:else}
						<PanelLeftClose size={16} />
					{/if}
				</button>
			</div>

			<nav class="min-h-0 flex-1 space-y-1 overflow-y-auto p-3">
				{#each navItems as item (item.href)}
					{@const active = isNavActive(item.href, item.matchExact)}
					<a
						href={resolve(item.href)}
						title={sidebarCollapsed ? item.label : undefined}
						class={`flex items-center justify-between rounded-lg px-3 py-2 text-sm font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
							active
								? 'bg-[#e5a00d]/14 text-[#f5b82e] ring-1 ring-[#e5a00d]/30'
								: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
						}`}
					>
						<span class="flex min-w-0 items-center gap-3">
							<item.icon size={17} class="shrink-0" />
							{#if !sidebarCollapsed}
								<span class="truncate">{item.label}</span>
							{/if}
						</span>
						{#if item.hasBadge && eventStore.queueStatus.totalCount > 0}
							<span class="ml-2 rounded-full bg-sky-400/20 px-2 py-0.5 text-[13px] font-semibold text-sky-300 tabular-nums">
								{eventStore.queueStatus.totalCount}
							</span>
						{/if}
					</a>
				{/each}
			</nav>

			<div class="shrink-0 space-y-2 border-t border-[#252936] p-3">
				{#if !sidebarCollapsed && (sseAlertLabel || systemStatus)}
					<div class="flex items-center justify-between px-3 text-[13px] text-[#61697a]">
						{#if sseAlertLabel}
							<span class={eventStore.status === 'reconnecting' ? 'text-[#f5b82e]' : 'text-[#8e96a6]'}>
								{sseAlertLabel}
							</span>
						{:else}
							<span></span>
						{/if}
						{#if systemStatus}
							<span class="tabular-nums">
								{systemStatus.version.startsWith('v') ? systemStatus.version : `v${systemStatus.version}`}
							</span>
						{/if}
					</div>
				{/if}
				{#if authStatus?.username && !sidebarCollapsed}
					<div class="flex items-center gap-2.5 px-3 py-1 text-[13px] text-[#eef0f4]">
						<User size={14} class="shrink-0 text-[#8e96a6]" />
						<span class="truncate font-medium">{authStatus.username}</span>
					</div>
				{/if}
				<button
					type="button"
					onclick={() => void handleSignOut()}
					title="Sign out"
					class="flex w-full items-center gap-2.5 rounded-lg px-3 py-1.5 text-[13px] text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
				>
					<LogOut size={14} class="shrink-0" />
					{#if !sidebarCollapsed}
						<span>Sign out</span>
					{/if}
				</button>
			</div>
		</aside>

		<!-- Mobile Navigation Drawer (<dialog>) -->
		<dialog
			bind:this={mobileDialogEl}
			aria-label="Navigation drawer"
			onclose={() => (mobileDrawerOpen = false)}
			onclick={(e) => {
				if (e.target === mobileDialogEl) mobileDrawerOpen = false;
			}}
			class="m-0 h-full max-h-none w-72 max-w-[80vw] border-r border-[#252936] bg-[#13151b] p-0 text-[#eef0f4]"
		>
			<div class="flex h-full flex-col">
				<div class="flex h-14 items-center justify-between border-b border-[#252936] px-4">
					<div class="flex items-center gap-2.5">
						<BrandMark size={26} />
						<span class="text-lg font-bold tracking-[-0.02em] text-[#eef0f4]">Telecine</span>
					</div>
					<button
						type="button"
						onclick={() => (mobileDrawerOpen = false)}
						aria-label="Close navigation menu"
						class="rounded-lg p-1.5 text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
					>
						<X size={18} />
					</button>
				</div>
				<nav class="min-h-0 flex-1 space-y-1 overflow-y-auto p-3">
					{#each navItems as item (item.href)}
						{@const active = isNavActive(item.href, item.matchExact)}
						<a
							href={resolve(item.href)}
							onclick={() => (mobileDrawerOpen = false)}
							class={`flex items-center justify-between rounded-lg px-3 py-2.5 text-sm font-medium transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] ${
								active
									? 'bg-[#e5a00d]/15 text-[#f5b82e]'
									: 'text-[#8e96a6] hover:bg-[#1a1d26] hover:text-[#eef0f4]'
							}`}
						>
							<span class="flex items-center gap-3">
								<item.icon size={17} />
								<span>{item.label}</span>
							</span>
							{#if item.hasBadge && eventStore.queueStatus.totalCount > 0}
								<span class="rounded-full bg-sky-400/20 px-2 py-0.5 text-[13px] text-sky-300 tabular-nums">
									{eventStore.queueStatus.totalCount}
								</span>
							{/if}
						</a>
					{/each}
				</nav>
				<div class="shrink-0 space-y-2 border-t border-[#252936] p-3">
					{#if authStatus?.username}
						<div class="flex items-center gap-2.5 px-3 py-1 text-[13px] text-[#eef0f4]">
							<User size={14} class="shrink-0 text-[#8e96a6]" />
							<span class="truncate font-medium">{authStatus.username}</span>
						</div>
					{/if}
					<button
						type="button"
						onclick={() => {
							mobileDrawerOpen = false;
							void handleSignOut();
						}}
						class="flex w-full items-center gap-2.5 rounded-lg px-3 py-2 text-[13px] text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#1a1d26] hover:text-[#eef0f4]"
					>
						<LogOut size={14} class="shrink-0" />
						<span>Sign out</span>
					</button>
				</div>
			</div>
		</dialog>

		<!-- Main Content Column -->
		<div class="flex min-w-0 flex-1 flex-col">
			<!-- Mobile Top Bar -->
			<header class="flex h-14 items-center justify-between border-b border-[#252936] bg-[#13151b] px-4 md:hidden">
				<div class="flex items-center gap-3">
					<button
						type="button"
						onclick={() => (mobileDrawerOpen = true)}
						aria-label="Open navigation menu"
						aria-expanded={mobileDrawerOpen}
						class="rounded-lg border border-[#252936] bg-[#1a1d26] p-1.5 text-[#eef0f4]"
					>
						<Menu size={18} />
					</button>
					<a href={resolve('/')} class="flex items-center gap-2">
						<BrandMark size={26} />
						<span class="text-lg font-bold tracking-[-0.02em] text-[#eef0f4]">{systemStatus?.instanceName || 'Telecine'}</span>
					</a>
				</div>
				<div class="flex items-center gap-2.5">
					{#if eventStore.queueStatus.totalCount > 0}
						<a
							href={resolve('/queue')}
							class="rounded-full bg-sky-400/15 px-2.5 py-0.5 text-[13px] text-sky-300 tabular-nums"
						>
							{eventStore.queueStatus.totalCount} queued
						</a>
					{/if}
					{#if sseAlertLabel}
						<span class={`text-[13px] ${eventStore.status === 'reconnecting' ? 'text-[#f5b82e]' : 'text-[#8e96a6]'}`}>
							{sseAlertLabel}
						</span>
					{/if}
				</div>
			</header>

			<main class="min-w-0 flex-1 px-4 py-6 sm:px-6 lg:px-8">
				<div class="mx-auto max-w-[1440px]">
					{@render children()}
				</div>
			</main>

			<footer class="border-t border-[#252936]/70 px-6 py-4 text-center text-[13px] text-[#61697a]">
				<div class="mx-auto flex max-w-[1440px] flex-wrap items-center justify-between gap-2">
					<span>Telecine</span>
					<span>Movies, TV series, and indexer orchestration.</span>
				</div>
			</footer>
		</div>
	</div>
	<ToastContainer />
{/if}
