<script lang="ts">
	import ArrowDown from '@lucide/svelte/icons/arrow-down';
	import ArrowUp from '@lucide/svelte/icons/arrow-up';
	import ArrowUpToLine from '@lucide/svelte/icons/arrow-up-to-line';
	import Pause from '@lucide/svelte/icons/pause';
	import Play from '@lucide/svelte/icons/play';
	import Trash2 from '@lucide/svelte/icons/trash-2';
	import { ApiError } from '$lib/api/client';
	import type { DownloadJob, DownloadsView } from '$lib/api/types';
	import { blobPagePath, repoPagePath } from '$lib/api/url';
	import { hub } from '$lib/auth.svelte';
	import LoadError from '$lib/components/LoadError.svelte';
	import RequireAuth from '$lib/components/RequireAuth.svelte';
	import WriteError from '$lib/components/WriteError.svelte';
	import { formatBytes } from '$lib/format';
	import { fromStorageName, percent, queueActive } from '$lib/manage/names';
	import * as m from '$lib/paraglide/messages.js';

	let view = $state.raw<DownloadsView | null>(null);
	let loadError = $state.raw<unknown>();
	let actionError = $state.raw<unknown>();
	let busy = $state(false);
	let round = $state(0);

	// Refreshes every 1.5s while anything moves, otherwise every 10s.
	$effect(() => {
		void round;
		const controller = new AbortController();
		let timer: ReturnType<typeof setTimeout> | undefined;
		hub.downloads({ signal: controller.signal }).then(
			(next) => {
				view = next;
				loadError = undefined;
				timer = setTimeout(() => round++, queueActive(next.jobs, next.engine) ? 1500 : 10000);
			},
			(error) => {
				if (controller.signal.aborted) return;
				loadError = error;
			}
		);
		return () => {
			controller.abort();
			clearTimeout(timer);
		};
	});

	const unavailable = $derived(loadError instanceof ApiError && loadError.status === 404);
	const active = $derived(view?.jobs.filter((j) => j.state !== 'done') ?? []);
	const finished = $derived(view?.jobs.filter((j) => j.state === 'done') ?? []);
	const remaining = $derived(
		active.reduce((sum, j) => sum + Math.max(j.size - j.downloaded, 0), 0)
	);

	async function act(run: () => Promise<DownloadsView | unknown>) {
		busy = true;
		actionError = undefined;
		try {
			const next = await run();
			if (next && typeof next === 'object' && 'jobs' in next) view = next as DownloadsView;
			else round++;
		} catch (error) {
			actionError = error;
		} finally {
			busy = false;
		}
	}

	const stateLabel: Record<DownloadJob['state'], () => string> = {
		queued: m.downloads_state_queued,
		running: m.downloads_state_running,
		paused: m.downloads_state_paused,
		waiting: m.downloads_state_waiting,
		done: m.downloads_state_done,
		failed: m.downloads_state_failed
	};
	const stateClass: Record<DownloadJob['state'], string> = {
		queued: 'bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-300',
		running: 'bg-blue-50 text-blue-700 dark:bg-blue-950 dark:text-blue-300',
		paused: 'bg-amber-50 text-amber-700 dark:bg-amber-950 dark:text-amber-300',
		waiting: 'bg-blue-50 text-blue-700 dark:bg-blue-950 dark:text-blue-300',
		done: 'bg-green-50 text-green-700 dark:bg-green-950 dark:text-green-300',
		failed: 'bg-red-50 text-red-700 dark:bg-red-950 dark:text-red-300'
	};
	const iconButton =
		'inline-flex h-7 w-7 items-center justify-center rounded-md text-gray-500 hover:bg-gray-100 hover:text-gray-900 disabled:opacity-40 dark:hover:bg-gray-800 dark:hover:text-gray-100';
	const button =
		'rounded-lg border border-gray-200 px-3 py-1 text-sm font-semibold hover:bg-gray-50 disabled:opacity-50 dark:border-gray-700 dark:hover:bg-gray-800';
</script>

<svelte:head>
	<title>{m.downloads_title()} &ndash; HuggingFox</title>
</svelte:head>

{#snippet progress(done: number, total: number, label: string)}
	<div class="flex min-w-0 items-center gap-2">
		<span
			class="block h-1.5 w-full min-w-16 overflow-hidden rounded-full bg-gray-200 dark:bg-gray-700"
			role="progressbar"
			aria-label={label}
			aria-valuemin={0}
			aria-valuemax={100}
			aria-valuenow={percent(done, total)}
		>
			<span
				class="block h-full rounded-full bg-blue-500 transition-[width]"
				style:width="{percent(done, total)}%"
			></span>
		</span>
		<span class="text-xs whitespace-nowrap text-gray-500 tabular-nums">
			{percent(done, total)}% · {formatBytes(done)} / {formatBytes(total)}
		</span>
	</div>
{/snippet}

{#snippet fileLink(repo: string, commit: string, path: string)}
	{@const target = fromStorageName(repo)}
	<a
		href={blobPagePath(target.type, target.id, commit, path)}
		class="block truncate font-medium hover:underline">{path}</a
	>
	<a
		href={repoPagePath(target.type, target.id)}
		class="block truncate text-xs text-gray-500 hover:underline">{target.id}</a
	>
{/snippet}

<RequireAuth>
	<div class="container space-y-6 py-8">
		<div class="flex flex-wrap items-center gap-3">
			<h1 class="text-2xl font-bold">{m.downloads_title()}</h1>
			{#if view}
				<span class="text-sm text-gray-500" data-testid="downloads-summary">
					{m.downloads_summary({ count: String(active.length), bytes: formatBytes(remaining) })}
				</span>
				<div class="flex flex-wrap items-center gap-2 sm:ml-auto">
					<label class="flex items-center gap-2 text-sm">
						<span class="font-semibold">{m.downloads_concurrency()}</span>
						<select
							class="form-input-alt h-8 px-2"
							value={view.concurrency}
							disabled={busy}
							onchange={(e) => act(() => hub.setDownloadConcurrency(Number(e.currentTarget.value)))}
						>
							{#each [1, 2, 3, 4, 6, 8, 12, 16] as n (n)}
								<option value={n}>{n}</option>
							{/each}
						</select>
					</label>
					<button
						type="button"
						class={button}
						disabled={busy}
						onclick={() => act(() => hub.downloadsAll('pause-all'))}
						>{m.downloads_pause_all()}</button
					>
					<button
						type="button"
						class={button}
						disabled={busy}
						onclick={() => act(() => hub.downloadsAll('resume-all'))}
						>{m.downloads_resume_all()}</button
					>
				</div>
			{/if}
		</div>
		<p class="text-sm text-gray-500">{m.downloads_intro()}</p>

		{#if actionError}<WriteError error={actionError} />{/if}

		{#if unavailable}
			<p
				class="rounded-lg border border-dashed border-gray-300 p-6 text-center text-gray-500 dark:border-gray-700"
			>
				{m.downloads_unavailable()}
			</p>
		{:else if loadError && !view}
			<LoadError error={loadError} what={m.downloads_title()} onretry={() => round++} />
		{:else if !view}
			<div
				class="h-24 animate-pulse rounded-lg bg-gray-100 dark:bg-gray-800"
				aria-busy="true"
			></div>
		{:else}
			<section aria-labelledby="queue-title" class="space-y-2">
				<h2 id="queue-title" class="font-semibold">{m.downloads_queue()}</h2>
				{#if active.length === 0}
					<p
						class="rounded-lg border border-dashed border-gray-300 p-6 text-center text-sm text-gray-500 dark:border-gray-700"
					>
						{m.downloads_empty()}
					</p>
				{:else}
					<ol
						class="divide-y divide-gray-100 rounded-lg border border-gray-200 dark:divide-gray-800 dark:border-gray-700"
						aria-label={m.downloads_queue()}
					>
						{#each active as job, i (job.id)}
							<li
								class="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 px-3 py-2 sm:grid-cols-[minmax(0,2fr)_minmax(0,2fr)_auto_auto]"
								data-testid="download-row"
							>
								<div class="min-w-0">{@render fileLink(job.repo, job.commit, job.path)}</div>
								<div class="col-span-2 min-w-0 sm:col-span-1 sm:row-start-1 sm:col-start-2">
									{@render progress(job.downloaded, job.size, job.path)}
									{#if job.error}<p class="mt-0.5 truncate text-xs text-red-600" title={job.error}>
											{job.error}
										</p>{/if}
								</div>
								<span
									class="row-start-1 col-start-2 justify-self-end rounded-full px-2 py-0.5 text-xs font-semibold sm:col-start-3 {stateClass[
										job.state
									]}"
									data-testid="download-state">{stateLabel[job.state]()}</span
								>
								<div
									class="col-span-2 flex justify-end gap-0.5 sm:col-span-1 sm:col-start-4 sm:row-start-1"
								>
									{#if job.state === 'paused' || job.state === 'failed'}
										<button
											type="button"
											class={iconButton}
											disabled={busy}
											aria-label="{m.downloads_resume()} {job.path}"
											title={m.downloads_resume()}
											onclick={() => act(() => hub.downloadAction(job.id, 'resume'))}
											><Play size={14} /></button
										>
									{:else}
										<button
											type="button"
											class={iconButton}
											disabled={busy}
											aria-label="{m.downloads_pause()} {job.path}"
											title={m.downloads_pause()}
											onclick={() => act(() => hub.downloadAction(job.id, 'pause'))}
											><Pause size={14} /></button
										>
									{/if}
									<button
										type="button"
										class={iconButton}
										disabled={busy || i === 0}
										aria-label="{m.downloads_move_top()} {job.path}"
										title={m.downloads_move_top()}
										onclick={() => act(() => hub.downloadAction(job.id, 'move', 'top'))}
										><ArrowUpToLine size={14} /></button
									>
									<button
										type="button"
										class={iconButton}
										disabled={busy || i === 0}
										aria-label="{m.downloads_move_up()} {job.path}"
										title={m.downloads_move_up()}
										onclick={() => act(() => hub.downloadAction(job.id, 'move', 'up'))}
										><ArrowUp size={14} /></button
									>
									<button
										type="button"
										class={iconButton}
										disabled={busy || i === active.length - 1}
										aria-label="{m.downloads_move_down()} {job.path}"
										title={m.downloads_move_down()}
										onclick={() => act(() => hub.downloadAction(job.id, 'move', 'down'))}
										><ArrowDown size={14} /></button
									>
									<button
										type="button"
										class={iconButton}
										disabled={busy}
										aria-label="{m.downloads_remove()} {job.path}"
										title={m.downloads_remove()}
										onclick={() => act(() => hub.downloadAction(job.id, 'remove'))}
										><Trash2 size={14} /></button
									>
								</div>
							</li>
						{/each}
					</ol>
				{/if}
			</section>

			<section aria-labelledby="engine-title" class="space-y-2">
				<h2 id="engine-title" class="font-semibold">{m.downloads_engine()}</h2>
				<p class="text-sm text-gray-500">{m.downloads_engine_intro()}</p>
				{#if view.engine.length === 0}
					<p class="text-sm text-gray-500">{m.downloads_engine_empty()}</p>
				{:else}
					<ul
						class="divide-y divide-gray-100 rounded-lg border border-gray-200 dark:divide-gray-800 dark:border-gray-700"
						aria-label={m.downloads_engine()}
					>
						{#each view.engine as item (item.oid)}
							<li
								class="grid grid-cols-1 gap-1 px-3 py-2 sm:grid-cols-2 sm:gap-3"
								data-testid="engine-row"
							>
								<div class="min-w-0">
									{#if item.repo && item.path}
										{@render fileLink(item.repo, 'main', item.path)}
									{:else}
										<code class="block truncate text-xs text-gray-500">{item.oid}</code>
									{/if}
								</div>
								{#if item.size}
									{@render progress(item.downloaded, item.size, item.path ?? item.oid)}
								{:else}
									<span class="text-xs text-gray-500 tabular-nums"
										>{formatBytes(item.downloaded)}</span
									>
								{/if}
							</li>
						{/each}
					</ul>
				{/if}
			</section>

			{#if finished.length}
				<section aria-labelledby="done-title" class="space-y-2">
					<div class="flex items-center gap-3">
						<h2 id="done-title" class="font-semibold">
							{m.downloads_finished({ count: String(finished.length) })}
						</h2>
						<button
							type="button"
							class="text-sm text-gray-500 underline"
							disabled={busy}
							onclick={() => act(() => hub.downloadsAll('clear'))}>{m.downloads_clear()}</button
						>
					</div>
					<ul
						class="divide-y divide-gray-100 rounded-lg border border-gray-200 text-sm dark:divide-gray-800 dark:border-gray-700"
					>
						{#each finished as job (job.id)}
							<li class="flex items-center gap-3 px-3 py-2">
								<div class="min-w-0 flex-1">{@render fileLink(job.repo, job.commit, job.path)}</div>
								<span class="text-xs text-gray-500 tabular-nums">{formatBytes(job.size)}</span>
								<span
									class="rounded border border-indigo-200 px-1 text-[10px] font-semibold text-indigo-600 dark:border-indigo-800 dark:text-indigo-300"
									>Xet</span
								>
							</li>
						{/each}
					</ul>
				</section>
			{/if}
		{/if}
	</div>
</RequireAuth>
