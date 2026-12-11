<script lang="ts">
	import { KeyRound, ArrowRight, ShieldAlert, User, Lock } from '@lucide/svelte';
	import BrandMark from './BrandMark.svelte';

	type GateMode = 'login' | 'setup' | 'apikey';

	interface Props {
		hasCredentials?: boolean;
		authMethod?: string;
		errorMessage?: string;
		submitting?: boolean;
		onlogin: (payload: { username: string; password: string; rememberMe: boolean }) => void;
		onsetup: (payload: { username: string; password: string; rememberMe: boolean }) => void;
		onapikey: (apiKey: string) => void;
	}

	let {
		hasCredentials = true,
		authMethod = 'forms',
		errorMessage = '',
		submitting = false,
		onlogin,
		onsetup,
		onapikey
	}: Props = $props();

	let useApiKey = $state(false);
	const formsEnabled = $derived(authMethod.trim().toLowerCase() === 'forms');
	const activeMode = $derived<GateMode>(
		useApiKey || !formsEnabled ? 'apikey' : hasCredentials ? 'login' : 'setup'
	);

	let username = $state('');
	let password = $state('');
	let confirmPassword = $state('');
	let rememberMe = $state(true);
	let apiKeyInput = $state('');
	let localError = $state('');

	const visibleError = $derived(localError || errorMessage);

	function setUseApiKey(next: boolean) {
		useApiKey = next;
		localError = '';
	}

	function handleLoginSubmit(e: SubmitEvent) {
		e.preventDefault();
		localError = '';
		const trimmedUser = username.trim();
		if (!trimmedUser || !password) {
			localError = 'Enter both your username and password.';
			return;
		}
		onlogin({ username: trimmedUser, password, rememberMe });
	}

	function handleSetupSubmit(e: SubmitEvent) {
		e.preventDefault();
		localError = '';
		const trimmedUser = username.trim();
		if (!trimmedUser) {
			localError = 'Enter a username.';
			return;
		}
		if (password.length < 4) {
			localError = 'Password must be at least 4 characters.';
			return;
		}
		if (password !== confirmPassword) {
			localError = 'Passwords do not match.';
			return;
		}
		onsetup({ username: trimmedUser, password, rememberMe });
	}

	function handleApiKeySubmit(e: SubmitEvent) {
		e.preventDefault();
		localError = '';
		if (!apiKeyInput.trim()) return;
		onapikey(apiKeyInput.trim());
	}
</script>

<div class="relative flex min-h-screen items-center justify-center bg-[#0b0c0f] px-4 py-12">
	<div class="w-full max-w-md rounded-2xl border border-[#252936] bg-[#13151b] p-8 shadow-2xl shadow-black/70">
		<div class="flex items-center gap-3.5">
			<BrandMark size={40} />
			<h1 class="text-2xl font-bold tracking-[-0.025em] text-[#eef0f4]">
				{#if activeMode === 'setup'}
					Create your Telecine account
				{:else if activeMode === 'login'}
					Sign in to Telecine
				{:else}
					Connect to Telecine
				{/if}
			</h1>
		</div>

		{#if activeMode === 'setup'}
			<p class="mt-4 text-sm leading-relaxed text-[#8e96a6]">
				Set a username and password for browser access. Your API key continues to work for external apps.
			</p>

			<form onsubmit={handleSetupSubmit} class="mt-6 space-y-4">
				<div>
					<label for="telecine-setup-username" class="block text-[13px] font-medium text-[#eef0f4]">
						Username
					</label>
					<div class="relative mt-1.5">
						<User
							size={15}
							class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
						/>
						<input
							id="telecine-setup-username"
							type="text"
							bind:value={username}
							placeholder="admin"
							autocomplete="username"
							required
							class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-2.5 pr-3 pl-9 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				<div>
					<label for="telecine-setup-password" class="block text-[13px] font-medium text-[#eef0f4]">
						Password
					</label>
					<div class="relative mt-1.5">
						<Lock
							size={15}
							class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
						/>
						<input
							id="telecine-setup-password"
							type="password"
							bind:value={password}
							placeholder="Minimum 4 characters"
							autocomplete="new-password"
							minlength={4}
							required
							class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-2.5 pr-3 pl-9 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				<div>
					<label for="telecine-setup-confirm" class="block text-[13px] font-medium text-[#eef0f4]">
						Confirm password
					</label>
					<div class="relative mt-1.5">
						<Lock
							size={15}
							class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
						/>
						<input
							id="telecine-setup-confirm"
							type="password"
							bind:value={confirmPassword}
							placeholder="Re-enter password"
							autocomplete="new-password"
							minlength={4}
							required
							class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-2.5 pr-3 pl-9 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				<label class="flex items-center gap-2.5 text-[13px] text-[#8e96a6]">
					<input
						type="checkbox"
						bind:checked={rememberMe}
						class="h-4 w-4 rounded border-[#252936] bg-[#0b0c0f] accent-[#e5a00d]"
					/>
					<span>Remember me for 30 days</span>
				</label>

				{#if visibleError}
					<div class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2.5 text-[13px] text-rose-300">
						<ShieldAlert size={15} class="mt-0.5 shrink-0" />
						<span>{visibleError}</span>
					</div>
				{/if}

				<button
					type="submit"
					disabled={submitting || !username.trim() || !password || !confirmPassword}
					class="inline-flex w-full items-center justify-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:cursor-not-allowed disabled:opacity-50"
				>
					<span>{submitting ? 'Creating account...' : 'Create account'}</span>
					<ArrowRight size={16} />
				</button>
			</form>

			<div class="mt-5 border-t border-[#252936] pt-4 text-center">
				<button
					type="button"
					onclick={() => setUseApiKey(true)}
					class="text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
				>
					Or connect with API key
				</button>
			</div>
		{:else if activeMode === 'login'}
			<p class="mt-4 text-sm leading-relaxed text-[#8e96a6]">
				Enter your username and password to unlock your library, download queue, and live events.
			</p>

			<form onsubmit={handleLoginSubmit} class="mt-6 space-y-4">
				<div>
					<label for="telecine-username" class="block text-[13px] font-medium text-[#eef0f4]">
						Username
					</label>
					<div class="relative mt-1.5">
						<User
							size={15}
							class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
						/>
						<input
							id="telecine-username"
							type="text"
							bind:value={username}
							placeholder="Username"
							autocomplete="username"
							required
							class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-2.5 pr-3 pl-9 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				<div>
					<label for="telecine-password" class="block text-[13px] font-medium text-[#eef0f4]">
						Password
					</label>
					<div class="relative mt-1.5">
						<Lock
							size={15}
							class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
						/>
						<input
							id="telecine-password"
							type="password"
							bind:value={password}
							placeholder="Password"
							autocomplete="current-password"
							required
							class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-2.5 pr-3 pl-9 text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				<label class="flex items-center gap-2.5 text-[13px] text-[#8e96a6]">
					<input
						type="checkbox"
						bind:checked={rememberMe}
						class="h-4 w-4 rounded border-[#252936] bg-[#0b0c0f] accent-[#e5a00d]"
					/>
					<span>Remember me for 30 days</span>
				</label>

				{#if visibleError}
					<div class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2.5 text-[13px] text-rose-300">
						<ShieldAlert size={15} class="mt-0.5 shrink-0" />
						<span>{visibleError}</span>
					</div>
				{/if}

				<button
					type="submit"
					disabled={submitting || !username.trim() || !password}
					class="inline-flex w-full items-center justify-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:cursor-not-allowed disabled:opacity-50"
				>
					<span>{submitting ? 'Signing in...' : 'Sign in'}</span>
					<ArrowRight size={16} />
				</button>
			</form>

			<div class="mt-5 border-t border-[#252936] pt-4 text-center">
				<button
					type="button"
					onclick={() => setUseApiKey(true)}
					class="text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
				>
					Sign in with API key
				</button>
			</div>
		{:else}
			<p class="mt-4 text-sm leading-relaxed text-[#8e96a6]">
				Enter your Telecine API key to unlock the library, download queue, and library events.
			</p>

			<form onsubmit={handleApiKeySubmit} class="mt-6 space-y-4">
				<div>
					<label for="telecine-api-key" class="block text-[13px] font-medium text-[#eef0f4]">
						API key
					</label>
					<div class="relative mt-1.5">
						<KeyRound
							size={15}
							class="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-[#61697a]"
						/>
						<input
							id="telecine-api-key"
							type="password"
							bind:value={apiKeyInput}
							placeholder="Paste X-Api-Key..."
							autocomplete="off"
							required
							class="w-full rounded-lg border border-[#252936] bg-[#0b0c0f] py-2.5 pr-3 pl-9 font-mono text-sm text-[#eef0f4] placeholder:text-[#61697a] focus:border-[#e5a00d] focus:outline-none"
						/>
					</div>
				</div>

				{#if visibleError}
					<div class="flex items-start gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2.5 text-[13px] text-rose-300">
						<ShieldAlert size={15} class="mt-0.5 shrink-0" />
						<span>{visibleError}</span>
					</div>
				{/if}

				<button
					type="submit"
					disabled={submitting || !apiKeyInput.trim()}
					class="inline-flex w-full items-center justify-center gap-2 rounded-lg bg-[#e5a00d] px-4 py-2.5 text-sm font-semibold text-[#0b0c0f] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:bg-[#f5b82e] disabled:cursor-not-allowed disabled:opacity-50"
				>
					<span>{submitting ? 'Verifying key...' : 'Connect'}</span>
					<ArrowRight size={16} />
				</button>
			</form>

			<div class="mt-6 rounded-lg border border-[#252936] bg-[#0b0c0f]/70 p-3.5 text-[13px] text-[#8e96a6]">
				<p class="font-medium text-[#eef0f4]">Where to find your key</p>
				<p class="mt-1 leading-relaxed">
					Check <code class="rounded bg-[#1a1d26] px-1.5 py-0.5 font-mono text-[13px] text-[#f5b82e]">config.yaml</code> in your config directory or the <code class="rounded bg-[#1a1d26] px-1.5 py-0.5 font-mono text-[13px] text-[#f5b82e]">TELECINE_API_KEY</code> environment variable. You can also open <code class="font-mono text-[13px]">?apikey=...</code> once to save it automatically.
				</p>
			</div>

			{#if formsEnabled}
				<div class="mt-5 border-t border-[#252936] pt-4 text-center">
					<button
						type="button"
						onclick={() => setUseApiKey(false)}
						class="text-[13px] font-medium text-[#8e96a6] transition-colors duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] hover:text-[#f5b82e]"
					>
						{hasCredentials ? 'Sign in with username and password' : 'Create an account instead'}
					</button>
				</div>
			{/if}
		{/if}
	</div>
</div>
