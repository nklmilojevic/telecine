import tailwindcss from '@tailwindcss/vite';
import { sveltekit } from '@sveltejs/kit/vite';
import { defineConfig, loadEnv } from 'vite';

export default defineConfig(({ mode }) => {
	const env = loadEnv(mode, '.', 'TELECINE_');
	const backendTarget = env.TELECINE_DEV_BACKEND || 'http://127.0.0.1:8080';

	return {
		plugins: [tailwindcss(), sveltekit()],
		server: {
			proxy: {
				'/api': backendTarget,
				'/sonarr': backendTarget,
				'/prowlarr': backendTarget,
				'/ping': backendTarget
			}
		}
	};
});
