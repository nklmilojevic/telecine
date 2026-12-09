<script lang="ts">
	interface Props {
		size?: number;
		class?: string;
	}

	let { size = 28, class: className = '' }: Props = $props();
</script>

<svg
	width={size}
	height={size}
	viewBox="0 0 36 36"
	fill="none"
	xmlns="http://www.w3.org/2000/svg"
	aria-hidden="true"
	class={className}
>
	<rect x="2" y="2" width="32" height="32" rx="7" fill="#13151b" stroke="#2a3040" stroke-width="1.5" />
	<circle cx="18" cy="18" r="10.5" stroke="#e5a00d" stroke-width="1.75" />
	<circle cx="18" cy="18" r="3.2" fill="#e5a00d" />
	<circle cx="18" cy="11.2" r="1.4" fill="#eef0f4" />
	<circle cx="24.5" cy="15.9" r="1.4" fill="#eef0f4" />
	<circle cx="22" cy="23.5" r="1.4" fill="#eef0f4" />
	<circle cx="14" cy="23.5" r="1.4" fill="#eef0f4" />
	<circle cx="11.5" cy="15.9" r="1.4" fill="#eef0f4" />
</svg>
