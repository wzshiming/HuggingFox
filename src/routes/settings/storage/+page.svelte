<script lang="ts">
	import ChevronRight from '@lucide/svelte/icons/chevron-right';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';
	import { ApiError } from '$lib/api/client';
	import type { GcStep, RepoStorage, StorageReport } from '$lib/api/types';
	import { repoPagePath } from '$lib/api/url';
	import { hub } from '$lib/auth.svelte';
	import ConfirmDialog from '$lib/components/ConfirmDialog.svelte';
	import LoadError from '$lib/components/LoadError.svelte';
	import RequireAuth from '$lib/components/RequireAuth.svelte';
	import WriteError from '$lib/components/WriteError.svelte';
	import { formatBytes, formatRelative } from '$lib/format';
	import * as m from '$lib/paraglide/messages.js';
	import { createQuery } from '$lib/query.svelte';

	let refresh = $state(0);
	const report = createQuery<StorageReport>(async (signal) => {
		const force = refresh > 0;
		return hub.storageReport({ refresh: force }, { signal });
	});
	const usage = createQuery(async (signal) => {
		void refresh;
		return hub.hubUsage({ signal });
	});
	const cache = createQuery(async (signal) => {
		void refresh;
		return hub.mirrorCache({ signal });
	});
	function reload() {
		refresh++;
		report.retry();
		usage.retry();
		cache.retry();
	}

	const unavailable = $derived(report.error instanceof ApiError && report.error.status === 404);
	let open = $state.raw<string[]>([]);
	const toggle = (org: string) =>
		(open = open.includes(org) ? open.filter((o) => o !== org) : [...open, org]);
	const reposOf = (org: string) =>
		(report.data?.repos ?? []).filter((r) => r.id.split('/')[0] === org);
	const footprint = (x: { git: number; stored: { bytes: number } }) => x.git + x.stored.bytes;
	const total = $derived((report.data?.orgs ?? []).reduce((sum, o) => sum + footprint(o), 0));
	const xetBytes = $derived.by(() => {
		const xet = usage.data?.Xet as Record<string, { Bytes?: number }> | undefined;
		if (!xet) return null;
		return Object.values(xet).reduce(
			(sum, v) => sum + (typeof v === 'object' && v?.Bytes ? v.Bytes : 0),
			0
		);
	});
	const cards = $derived([
		{ label: m.storage_total(), value: report.data ? formatBytes(total) : null },
		{
			label: m.storage_git(),
			value: usage.data
				? formatBytes(usage.data.Repository.Objects.Bytes + usage.data.Repository.Other.Bytes)
				: null
		},
		{ label: m.storage_xet(), value: xetBytes === null ? null : formatBytes(xetBytes) },
		{
			label: m.storage_spool(),
			value: usage.data ? formatBytes(usage.data.Spool.Bytes + usage.data.Mirror.Bytes) : null
		},
		{
			label: m.storage_cache(),
			value: cache.data
				? cache.data.limit > 0
					? `${formatBytes(cache.data.bytes)} / ${formatBytes(cache.data.limit)}`
					: formatBytes(cache.data.bytes)
				: null
		}
	]);

	// Evict: drop a mirror's stored copies; the next GC sweep reclaims them.
	let evicting = $state.raw<RepoStorage | null>(null);
	let evictOpen = $state(false);
	let evictError = $state.raw<unknown>();
	let evictResult = $state<string | null>(null);
	async function confirmEvict() {
		const repo = evicting;
		if (!repo) return;
		evictError = undefined;
		try {
			const out = await hub.evictRepo(repo.type, repo.id);
			evictResult = m.storage_evicted({
				id: repo.id,
				count: String(out.unlinked.count),
				bytes: formatBytes(out.unlinked.bytes)
			});
			reload();
		} catch (error) {
			evictError = error;
		} finally {
			evictOpen = false;
		}
	}

	// GC: a dry-run preview, then steps until done.
	let ignoreGrace = $state(false);
	let preview = $state.raw<GcStep | null>(null);
	let gcSteps = $state.raw<GcStep[]>([]);
	let gcRunning = $state(false);
	let gcError = $state.raw<unknown>();
	let gcConfirm = $state(false);
	async function runPreview() {
		gcError = undefined;
		gcSteps = [];
		gcRunning = true;
		try {
			preview = await hub.gcStep({ dryRun: true, ignoreGrace });
		} catch (error) {
			gcError = error;
		} finally {
			gcRunning = false;
		}
	}
	async function runGc() {
		gcConfirm = false;
		gcError = undefined;
		gcRunning = true;
		gcSteps = [];
		try {
			for (let i = 0; i < 50; i++) {
				const step = await hub.gcStep({ dryRun: false, ignoreGrace });
				gcSteps = [...gcSteps, step];
				if (step.done) break;
			}
			preview = null;
			reload();
		} catch (error) {
			gcError = error;
		} finally {
			gcRunning = false;
		}
	}
	const reclaimed = $derived(
		gcSteps.reduce(
			(sum, s) => sum + (s.prune?.reclaimed_bytes ?? 0) + (s.storage?.reclaimed_bytes ?? 0),
			0
		)
	);
	const button =
		'rounded-lg border border-gray-200 px-3 py-1 text-sm font-semibold hover:bg-gray-50 disabled:opacity-50 dark:border-gray-700 dark:hover:bg-gray-800';
</script>

<svelte:head>
	<title>{m.storage_title()} &ndash; HuggingFox</title>
</svelte:head>

{#snippet sizes(x: {
	git: number;
	lfs: { count: number; bytes: number };
	stored: { count: number; bytes: number };
	exclusive: number;
})}
	<td class="px-3 py-2 text-right font-semibold whitespace-nowrap tabular-nums"
		>{formatBytes(footprint(x))}</td
	>
	<td class="hidden px-3 py-2 text-right whitespace-nowrap text-gray-500 tabular-nums sm:table-cell"
		>{formatBytes(x.git)}</td
	>
	<td
		class="hidden px-3 py-2 text-right whitespace-nowrap text-gray-500 tabular-nums md:table-cell"
	>
		{formatBytes(x.stored.bytes)} / {formatBytes(x.lfs.bytes)}
	</td>
	<td class="hidden px-3 py-2 text-right whitespace-nowrap text-gray-500 tabular-nums md:table-cell"
		>{formatBytes(x.exclusive)}</td
	>
{/snippet}

<RequireAuth>
	<div class="container space-y-6 py-8">
		<div class="flex flex-wrap items-center gap-3">
			<h1 class="text-2xl font-bold">{m.storage_title()}</h1>
			{#if report.data}
				<span class="text-sm text-gray-500"
					>{m.storage_generated({ when: formatRelative(report.data.generatedAt) })}</span
				>
			{/if}
			<button
				type="button"
				class="{button} inline-flex items-center gap-1.5 sm:ml-auto"
				onclick={reload}
				disabled={report.pending}
			>
				<RefreshCw size={14} aria-hidden="true" />{m.storage_refresh()}
			</button>
		</div>

		{#if unavailable}
			<p
				class="rounded-lg border border-dashed border-gray-300 p-6 text-center text-gray-500 dark:border-gray-700"
			>
				{m.storage_unavailable()}
			</p>
		{:else}
			<dl class="grid grid-cols-2 gap-3 md:grid-cols-5" data-testid="storage-totals">
				{#each cards as card (card.label)}
					<div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
						<dt class="text-xs text-gray-500">{card.label}</dt>
						<dd class="mt-1 text-lg font-semibold tabular-nums">{card.value ?? '–'}</dd>
					</div>
				{/each}
			</dl>

			<p class="text-xs text-gray-500">{m.storage_cache_help()}</p>

			{#if evictResult}<p
					role="status"
					class="rounded-lg bg-green-50 p-3 text-sm text-green-800 dark:bg-green-950 dark:text-green-200"
				>
					{evictResult}
				</p>{/if}
			{#if evictError}<WriteError error={evictError} />{/if}

			<section aria-labelledby="usage-title" class="space-y-2">
				<h2 id="usage-title" class="font-semibold">{m.storage_by_owner()}</h2>
				<p class="text-sm text-gray-500">{m.storage_columns_help()}</p>
				{#if report.error}
					<LoadError error={report.error} what={m.storage_title()} onretry={reload} />
				{:else if !report.data}
					<div
						class="h-32 animate-pulse rounded-lg bg-gray-100 dark:bg-gray-800"
						aria-busy="true"
					></div>
				{:else if report.data.orgs.length === 0}
					<p class="text-sm text-gray-500">{m.storage_empty()}</p>
				{:else}
					<div class="overflow-hidden rounded-lg border border-gray-200 dark:border-gray-700">
						<table class="w-full text-sm" aria-label={m.storage_by_owner()}>
							<thead class="bg-gray-50 text-xs text-gray-500 dark:bg-gray-900">
								<tr>
									<th class="px-3 py-2 text-left font-semibold">{m.storage_col_name()}</th>
									<th class="px-3 py-2 text-right font-semibold">{m.storage_col_total()}</th>
									<th class="hidden px-3 py-2 text-right font-semibold sm:table-cell"
										>{m.storage_col_git()}</th
									>
									<th class="hidden px-3 py-2 text-right font-semibold md:table-cell"
										>{m.storage_col_lfs()}</th
									>
									<th class="hidden px-3 py-2 text-right font-semibold md:table-cell"
										>{m.storage_col_exclusive()}</th
									>
									<th class="px-3 py-2"><span class="sr-only">{m.storage_col_actions()}</span></th>
								</tr>
							</thead>
							<tbody class="divide-y divide-gray-100 dark:divide-gray-800">
								{#each report.data.orgs as org (org.name)}
									{@const expanded = open.includes(org.name)}
									<tr class="hover:bg-gray-50 dark:hover:bg-gray-900" data-testid="org-row">
										<td class="max-w-0 px-3 py-2">
											<button
												type="button"
												class="flex min-w-0 items-center gap-1 font-semibold"
												aria-expanded={expanded}
												onclick={() => toggle(org.name)}
											>
												<ChevronRight
													size={14}
													class="flex-none transition {expanded ? 'rotate-90' : ''}"
													aria-hidden="true"
												/>
												<span class="truncate">{org.name}</span>
												<span class="flex-none text-xs font-normal text-gray-500"
													>({org.repos})</span
												>
											</button>
										</td>
										{@render sizes(org)}
										<td></td>
									</tr>
									{#if expanded}
										{#each reposOf(org.name) as repo (repo.type + repo.id)}
											<tr class="bg-gray-50/50 dark:bg-gray-925" data-testid="repo-row">
												<td class="max-w-0 py-2 pr-3 pl-8">
													<a
														href={repoPagePath(repo.type, repo.id)}
														class="block truncate hover:underline">{repo.id}</a
													>
													<span class="text-xs text-gray-500"
														>{repo.type}{repo.mirror ? ` · ${m.storage_mirror()}` : ''}</span
													>
												</td>
												{@render sizes(repo)}
												<td class="px-3 py-2 text-right whitespace-nowrap">
													{#if repo.mirror && repo.exclusive > 0}
														<button
															type="button"
															class="text-xs text-red-600 underline"
															onclick={() => {
																evicting = repo;
																evictOpen = true;
															}}>{m.storage_evict()}</button
														>
													{:else if !repo.mirror}
														<a
															href="{repoPagePath(repo.type, repo.id)}/settings"
															class="text-xs text-gray-500 underline">{m.storage_manage()}</a
														>
													{/if}
												</td>
											</tr>
										{/each}
									{/if}
								{/each}
							</tbody>
						</table>
					</div>
				{/if}
			</section>

			<section
				aria-labelledby="gc-title"
				class="space-y-3 rounded-lg border border-gray-200 p-4 dark:border-gray-700"
			>
				<h2 id="gc-title" class="font-semibold">{m.storage_gc_title()}</h2>
				<p class="text-sm text-gray-500">{m.storage_gc_intro()}</p>
				<label class="flex items-center gap-2 text-sm">
					<input type="checkbox" bind:checked={ignoreGrace} />
					{m.storage_gc_ignore_grace()}
				</label>
				<div class="flex flex-wrap gap-2">
					<button type="button" class={button} disabled={gcRunning} onclick={runPreview}
						>{m.storage_gc_preview()}</button
					>
					<button
						type="button"
						class="{button} border-red-200 text-red-700 dark:border-red-900 dark:text-red-300"
						disabled={gcRunning}
						onclick={() => (gcConfirm = true)}>{m.storage_gc_run()}</button
					>
				</div>
				{#if gcRunning}<p role="status" aria-busy="true" class="text-sm text-gray-500">
						{m.storage_gc_running()}
					</p>{/if}
				{#if gcError}<WriteError error={gcError} />{/if}
				{#if preview}
					<p class="text-sm" data-testid="gc-preview">
						{m.storage_gc_preview_result({
							objects: String(preview.prune?.unlinked.length ?? 0),
							git: formatBytes(preview.prune?.deleted_git_bytes ?? 0),
							grace: String(
								(preview.prune?.skipped_in_grace ?? 0) + (preview.storage?.skipped_in_grace ?? 0)
							)
						})}
					</p>
				{/if}
				{#if gcSteps.length && !gcRunning}
					<p
						class="text-sm text-green-700 dark:text-green-300"
						role="status"
						data-testid="gc-result"
					>
						{m.storage_gc_done({ bytes: formatBytes(reclaimed), steps: String(gcSteps.length) })}
					</p>
					{#each gcSteps.flatMap((s) => s.errors ?? []) as err (err)}
						<p class="text-sm text-red-600">{err}</p>
					{/each}
				{/if}
			</section>
		{/if}
	</div>
</RequireAuth>

<ConfirmDialog
	bind:open={evictOpen}
	danger
	title={m.storage_evict_title({ id: evicting?.id ?? '' })}
	confirmLabel={m.storage_evict()}
	onconfirm={confirmEvict}
>
	<p>{m.storage_evict_body({ bytes: formatBytes(evicting?.exclusive ?? 0) })}</p>
</ConfirmDialog>

<ConfirmDialog
	bind:open={gcConfirm}
	danger
	title={m.storage_gc_title()}
	confirmLabel={m.storage_gc_run()}
	onconfirm={runGc}
>
	<p>{m.storage_gc_confirm()}</p>
</ConfirmDialog>
