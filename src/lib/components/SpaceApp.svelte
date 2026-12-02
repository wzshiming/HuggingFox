<script lang="ts">
	import ExternalLink from '@lucide/svelte/icons/external-link';
	import Pause from '@lucide/svelte/icons/pause';
	import Play from '@lucide/svelte/icons/play';
	import RotateCw from '@lucide/svelte/icons/rotate-cw';
	import { createAction } from '$lib/action.svelte';
	import type { RepoInfo, SpaceRuntime } from '$lib/api/types';
	import { repoPagePath } from '$lib/api/url';
	import { auth, hub } from '$lib/auth.svelte';
	import WriteError from '$lib/components/WriteError.svelte';
	import * as m from '$lib/paraglide/messages.js';
	import { isLocalSpace, spaceAppUrl } from '$lib/repo/meta';

	// onruntime reports the live runtime, so the rest of the page can show the same stage.
	let {
		id,
		info,
		onruntime
	}: { id: string; info: RepoInfo; onruntime?: (runtime: SpaceRuntime | undefined) => void } =
		$props();

	// Newer than info.runtime once this page started, polled or stopped the Space.
	let live = $state.raw<SpaceRuntime | null>(null);
	let logs = $state('');
	const runtime = $derived(live ?? info.runtime);
	const local = $derived(isLocalSpace({ runtime }));
	const app = $derived(spaceAppUrl({ host: runtime?.host ?? info.host, runtime }));
	const stage = $derived(runtime?.stage);
	const hardwareLabels: Record<string, () => string> = {
		'local-cpu': m.space_hw_local_cpu,
		'local-mps': m.space_hw_local_mps,
		'local-nvidia': m.space_hw_local_nvidia,
		'local-amd': m.space_hw_local_amd
	};
	const hardware = $derived(hardwareLabels[runtime?.hardware?.current ?? '']?.());
	const busy = $derived(stage === 'BUILDING' || stage === 'APP_STARTING');
	const failed = $derived(stage?.endsWith('_ERROR') ?? false);
	const control = createAction();
	$effect(() => onruntime?.(runtime));

	// Another Space reuses this component: drop the previous one's runtime and logs.
	$effect.pre(() => {
		void id;
		live = null;
		logs = '';
	});

	// Poll while the runner works, and fetch the log that explains the current stage.
	$effect(() => {
		if (!local || !(busy || failed)) return;
		const controller = new AbortController();
		const { signal } = controller;
		let timer: ReturnType<typeof setTimeout> | undefined;
		const kind = stage === 'RUNTIME_ERROR' ? 'run' : 'build';
		const tick = async () => {
			try {
				const [next, text] = await Promise.all([
					busy ? hub.spaceRuntime(id, { signal }) : Promise.resolve(null),
					hub.spaceLogs(id, kind, {}, { signal })
				]);
				if (signal.aborted) return;
				logs = text;
				if (next) live = next;
			} catch {
				if (signal.aborted) return;
			}
			if (busy) timer = setTimeout(tick, 2000);
		};
		tick();
		return () => {
			controller.abort();
			clearTimeout(timer);
		};
	});

	async function act(kind: 'restart' | 'pause') {
		const next = await control.run((session, signal) =>
			kind === 'restart'
				? hub.restartSpace(id, { token: session.accessToken, signal })
				: hub.pauseSpace(id, { token: session.accessToken, signal })
		);
		if (next) {
			live = next;
			logs = '';
		}
	}

	const buttonClass =
		'inline-flex items-center gap-1.5 rounded-lg border border-gray-200 px-3 py-1 text-sm font-semibold hover:bg-gray-50 disabled:opacity-50 dark:border-gray-800 dark:hover:bg-gray-900';
</script>

{#if local}
	<div class="mb-3 flex flex-wrap items-center gap-2 text-sm" data-testid="space-controls">
		<span
			class="rounded-full px-2 py-0.5 text-xs font-semibold {stage === 'RUNNING'
				? 'bg-green-50 text-green-700 dark:bg-green-950 dark:text-green-300'
				: failed
					? 'bg-red-50 text-red-700 dark:bg-red-950 dark:text-red-300'
					: 'bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-300'}"
			data-testid="space-stage">{stage ?? m.stat_unavailable()}</span
		>
		{#if hardware}
			<span
				class="rounded-full bg-gray-100 px-2 py-0.5 text-xs text-gray-600 dark:bg-gray-800 dark:text-gray-300"
				data-testid="space-hardware">{hardware}</span
			>
		{/if}
		{#if auth.user}
			<button
				type="button"
				class={buttonClass}
				disabled={control.pending}
				onclick={() => act('restart')}
			>
				{#if stage === 'RUNNING' || busy || failed}
					<RotateCw size={14} aria-hidden="true" />{m.space_restart()}
				{:else}
					<Play size={14} aria-hidden="true" />{m.space_start()}
				{/if}
			</button>
			{#if stage === 'RUNNING' || busy}
				<button
					type="button"
					class={buttonClass}
					disabled={control.pending}
					onclick={() => act('pause')}
				>
					<Pause size={14} aria-hidden="true" />{m.space_pause()}
				</button>
			{/if}
		{:else}
			<span class="text-gray-500">{m.space_sign_in_to_start()}</span>
		{/if}
		{#if app}
			<a
				href={app}
				target="_blank"
				rel="noopener noreferrer"
				class="ml-auto inline-flex items-center gap-1 text-gray-500 hover:underline"
				><ExternalLink size={14} aria-hidden="true" />{m.space_open_app()}</a
			>
		{/if}
	</div>
	{#if control.error}
		<div class="mb-3"><WriteError error={control.error} /></div>
	{/if}
{/if}

{#if app}
	<iframe
		src={app}
		title={m.space_app_title({ id })}
		class="h-[70vh] w-full rounded-lg border border-gray-200 bg-white dark:border-gray-800"
		sandbox="allow-scripts allow-same-origin allow-forms allow-popups allow-downloads allow-modals"
		allow="accelerometer; camera; microphone; clipboard-write; fullscreen"
		referrerpolicy="no-referrer"
	></iframe>
{:else}
	<div
		class="flex min-h-64 flex-col items-center justify-center rounded-lg border border-dashed border-gray-300 p-4 text-center text-gray-500 dark:border-gray-700"
		data-testid="space-app-empty"
	>
		<p class="font-semibold">{busy ? m.space_starting() : m.space_not_running()}</p>
		<p class="mt-1 text-sm">
			{m.space_runtime()}: {stage ?? m.stat_unavailable()}
		</p>
		{#if runtime?.errorMessage}
			<pre
				class="mt-3 max-w-full overflow-x-auto text-left font-mono text-xs whitespace-pre-wrap text-red-700 dark:text-red-300">{runtime.errorMessage}</pre>
		{/if}
	</div>
{/if}

{#if local && runtime?.mounts?.length}
	<div class="mt-3 text-sm">
		<p class="font-semibold">{m.space_mounted()}</p>
		<ul class="mt-1 space-y-0.5">
			{#each runtime.mounts as mount (mount.type + mount.id)}
				<li class="flex min-w-0 items-center gap-2">
					<a
						href={repoPagePath(mount.type === 'datasets' ? 'dataset' : 'model', mount.id)}
						class="truncate hover:underline">{mount.id}</a
					>
					<code class="text-xs text-gray-500">/mnt/hf/{mount.type}/{mount.id}</code>
				</li>
			{/each}
		</ul>
	</div>
{/if}

{#if local && logs && (busy || failed)}
	<details class="mt-3" open>
		<summary class="cursor-pointer text-sm font-semibold">
			{stage === 'RUNTIME_ERROR' ? m.space_run_logs() : m.space_build_logs()}
		</summary>
		<pre
			class="mt-2 max-h-96 overflow-auto rounded-lg bg-gray-50 p-3 font-mono text-xs whitespace-pre-wrap dark:bg-gray-925"
			data-testid="space-logs">{logs}</pre>
	</details>
{/if}
