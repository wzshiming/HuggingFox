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
	const running = $derived(stage === 'RUNNING');
	// The app writes the log from the moment it starts.
	const logKind = $derived(
		stage === 'APP_STARTING' || stage === 'RUNTIME_ERROR' || running ? 'run' : 'build'
	);
	const memory = $derived(runtime?.memory);
	const gigabytes = (bytes: number) => `${(bytes / 2 ** 30).toFixed(1)} GB`;
	const memoryNote = $derived(
		memory && (memory.blocked || memory.modelBytes > memory.memoryBytes * 0.6)
			? (memory.blocked ? m.space_memory_blocked : m.space_memory_tight)({
					model: memory.model,
					need: gigabytes(memory.modelBytes),
					memory: gigabytes(memory.memoryBytes)
				})
			: null
	);
	// Open while there is something to wait for or to explain; the user may open it later.
	let logsOpen = $derived(busy || failed);
	const control = createAction();
	$effect(() => onruntime?.(runtime));

	// Another Space reuses this component: drop the previous one's runtime and logs.
	$effect.pre(() => {
		void id;
		live = null;
		logs = '';
	});

	// Poll while the runner works, slowly otherwise: a Space without visitors goes to sleep, and a visit
	// wakes it. Fetch the log that explains the current stage.
	$effect(() => {
		if (!local || !(busy || failed || running || stage === 'SLEEPING')) return;
		const controller = new AbortController();
		const { signal } = controller;
		let timer: ReturnType<typeof setTimeout> | undefined;
		const kind = logKind;
		const wantLogs = logsOpen;
		const interval = running ? 15000 : 2000;
		const tick = async () => {
			try {
				const [next, text] = await Promise.all([
					failed ? Promise.resolve(null) : hub.spaceRuntime(id, { signal }),
					wantLogs ? hub.spaceLogs(id, kind, {}, { signal }) : Promise.resolve(null)
				]);
				if (signal.aborted) return;
				if (text !== null) logs = text;
				if (next) live = next;
			} catch {
				if (signal.aborted) return;
			}
			if (!failed) timer = setTimeout(tick, interval);
		};
		tick();
		return () => {
			controller.abort();
			clearTimeout(timer);
		};
	});

	async function act(kind: 'restart' | 'pause', force = false) {
		const next = await control.run((session, signal) =>
			kind === 'restart'
				? hub.restartSpace(id, { token: session.accessToken, signal }, { force })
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
				{#if running || busy || failed}
					<RotateCw size={14} aria-hidden="true" />{m.space_restart()}
				{:else}
					<Play size={14} aria-hidden="true" />{m.space_start()}
				{/if}
			</button>
			{#if running || busy || stage === 'SLEEPING'}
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
	{#if memoryNote || runtime?.warnings?.length}
		<div
			class="mb-3 space-y-1 rounded-lg border border-yellow-200 bg-yellow-50 px-3 py-2 text-sm text-yellow-800 dark:border-yellow-900 dark:bg-yellow-950 dark:text-yellow-200"
			data-testid="space-notes"
		>
			{#if memoryNote}
				<p class="flex flex-wrap items-center gap-2">
					{memoryNote}
					{#if memory?.blocked && auth.user}
						<button
							type="button"
							class="font-semibold underline disabled:opacity-50"
							disabled={control.pending}
							onclick={() => act('restart', true)}>{m.space_start_anyway()}</button
						>
					{/if}
				</p>
			{/if}
			{#each runtime?.warnings ?? [] as warning (warning)}
				<p>{warning}</p>
			{/each}
		</div>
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
		<p class="font-semibold">
			{busy
				? m.space_starting()
				: stage === 'SLEEPING' && local
					? m.space_sleeping()
					: m.space_not_running()}
		</p>
		<p class="mt-1 text-sm">
			{m.space_runtime()}: {stage ?? m.stat_unavailable()}
		</p>
		{#if runtime?.errorMessage && !memory?.blocked}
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

{#if local && (logs ? busy || failed || running : running)}
	<details class="mt-3" bind:open={logsOpen}>
		<summary class="cursor-pointer text-sm font-semibold">
			{logKind === 'run' ? m.space_run_logs() : m.space_build_logs()}
		</summary>
		<pre
			class="mt-2 max-h-96 overflow-auto rounded-lg bg-gray-50 p-3 font-mono text-xs whitespace-pre-wrap dark:bg-gray-925"
			data-testid="space-logs">{logs}</pre>
	</details>
{/if}
