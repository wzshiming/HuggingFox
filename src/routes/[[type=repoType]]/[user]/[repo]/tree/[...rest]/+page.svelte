<script lang="ts">
	import CornerLeftUp from '@lucide/svelte/icons/corner-left-up';
	import Download from '@lucide/svelte/icons/download';
	import FileIcon from '@lucide/svelte/icons/file';
	import FilePlus from '@lucide/svelte/icons/file-plus';
	import Folder from '@lucide/svelte/icons/folder';
	import History from '@lucide/svelte/icons/history';
	import HardDriveDownload from '@lucide/svelte/icons/hard-drive-download';
	import ListPlus from '@lucide/svelte/icons/list-plus';
	import Lock from '@lucide/svelte/icons/lock';
	import Plus from '@lucide/svelte/icons/plus';
	import Upload from '@lucide/svelte/icons/upload';
	import { page } from '$app/state';
	import { ApiError } from '$lib/api/client';
	import type { Page, TreeEntry } from '$lib/api/types';
	import {
		blobPagePath,
		commitsPagePath,
		downloadPath,
		fileActionPath,
		treePagePath
	} from '$lib/api/url';
	import { auth, hub } from '$lib/auth.svelte';
	import CommitLine from '$lib/components/CommitLine.svelte';
	import FileBreadcrumb from '$lib/components/FileBreadcrumb.svelte';
	import LoadError from '$lib/components/LoadError.svelte';
	import WriteError from '$lib/components/WriteError.svelte';
	import RefSelector from '$lib/components/RefSelector.svelte';
	import { parentOf, sortEntries } from '$lib/files/kind';
	import { inFlight, lfsState } from '$lib/files/lfs';
	import { formatBytes, formatDate, formatRelative } from '$lib/format';
	import * as m from '$lib/paraglide/messages.js';
	import { createQuery } from '$lib/query.svelte';
	import { splitTarget, useRepo } from '$lib/repo/context.svelte';

	const repo = useRepo();
	const target = $derived(splitTarget(repo, page.params.rest ?? ''));
	const MAX_PAGES = 40;

	const tree = createQuery(async (signal) =>
		target
			? hub.tree(repo.type, repo.id, target.rev, target.path, { expand: true }, { signal })
			: null
	);
	// One request gives the newest commit for the bar and the total for the history link.
	const latest = createQuery(async (signal) =>
		target ? hub.commits(repo.type, repo.id, target.rev, { limit: 1 }, { signal }) : null
	);

	let extra = $state.raw<Page<TreeEntry>[]>([]);
	let loading = $state(false);
	let moreError = $state<unknown>();
	let controller: AbortController | undefined;
	// A new first page (ref, path or session change) discards everything loaded after the old one.
	$effect(() => {
		void tree.data;
		controller?.abort();
		extra = [];
		loading = false;
		moreError = undefined;
	});
	const pages = $derived(tree.data ? [tree.data, ...extra] : []);
	// Mirror downloads move on while the list is open: newer xetHash/downloaded values by path.
	let updates = $state.raw<Record<string, Pick<TreeEntry, 'xetHash' | 'downloaded'>>>({});
	// Paths whose download was started from this page, polled even before their first bytes land.
	let started = $state.raw<string[]>([]);
	let pollRound = $state(0);
	$effect(() => {
		void tree.data;
		updates = {};
		started = [];
	});
	const items = $derived(
		sortEntries(pages.flatMap((p) => p.items)).map((e) =>
			updates[e.path] ? { ...e, ...updates[e.path] } : e
		)
	);
	const polled = $derived(
		items
			.filter((e) => {
				const state = lfsState(e);
				return inFlight(state) || (state?.kind === 'pending' && started.includes(e.path));
			})
			.map((e) => e.path)
			.slice(0, 100)
	);
	$effect(() => {
		void pollRound;
		if (!target || polled.length === 0) return;
		const { type, id } = repo;
		const { rev } = target;
		const paths = polled;
		const controller = new AbortController();
		const timer = setTimeout(async () => {
			try {
				const infos = await hub.pathsInfo(type, id, rev, paths, {}, { signal: controller.signal });
				const next = { ...updates };
				for (const info of infos as TreeEntry[]) {
					next[info.path] = { xetHash: info.xetHash, downloaded: info.downloaded };
				}
				updates = next;
			} catch {
				if (!controller.signal.aborted) pollRound++;
			}
		}, 2000);
		return () => {
			controller.abort();
			clearTimeout(timer);
		};
	});
	const next = $derived(pages.at(-1)?.next ?? null);
	const capped = $derived(next !== null && pages.length >= MAX_PAGES);

	async function loadMore() {
		if (!next || capped || loading) return;
		const mine = new AbortController();
		controller = mine;
		loading = true;
		moreError = undefined;
		try {
			const more = await hub.page<TreeEntry>(next, { signal: mine.signal });
			if (!mine.signal.aborted) extra = [...extra, more];
		} catch (error) {
			if (!mine.signal.aborted) moreError = error;
		} finally {
			if (!mine.signal.aborted) loading = false;
		}
	}

	// Mirrored files not stored yet can be queued on the hub's download queue.
	const pendingPaths = $derived(
		items.filter((e) => lfsState(e)?.kind === 'pending').map((e) => e.path)
	);
	let queueing = $state(false);
	let queueError = $state.raw<unknown>();
	let queued = $state<string | null>(null);
	async function enqueue(paths: string[]) {
		if (!target || queueing) return;
		queueing = true;
		queueError = undefined;
		queued = null;
		try {
			const { added } = await hub.enqueueDownloads(repo.type, repo.id, {
				revision: target.rev,
				paths
			});
			queued = m.files_queued({ count: String(added.length) });
			started = [...new Set([...started, ...added.map((j) => j.path), ...paths])];
		} catch (error) {
			queueError = error;
		} finally {
			queueing = false;
		}
	}

	const status = $derived(tree.error instanceof ApiError ? tree.error.status : null);
	const history = $derived(latest.data?.total ?? null);
	const name = (path: string) => path.slice(path.lastIndexOf('/') + 1);

	let addOpen = $state(false);
	let addMenu = $state<HTMLElement>();
	$effect(() => {
		void page.url.pathname;
		addOpen = false;
	});
</script>

<svelte:head>
	<title
		>{repo.id}{target?.path ? ` / ${target.path}` : ''}{target ? ` at ${target.rev}` : ''} &ndash; HuggingFox</title
	>
</svelte:head>

{#if !target}
	<div class="h-8 w-40 animate-pulse rounded bg-gray-100 dark:bg-gray-800" aria-busy="true"></div>
{:else}
	<div class="mb-4 flex flex-wrap items-center gap-x-3 gap-y-2">
		<RefSelector
			refs={repo.refs.data}
			current={target.rev}
			href={(ref) => treePagePath(repo.type, repo.id, ref, target.path)}
		/>
		<FileBreadcrumb type={repo.type} id={repo.id} rev={target.rev} path={target.path} />
		<a
			href={commitsPagePath(repo.type, repo.id, target.rev)}
			class="flex items-center gap-1 rounded-lg border border-gray-200 px-2.5 py-1 text-sm hover:bg-gray-50 sm:ml-auto dark:border-gray-700 dark:hover:bg-gray-800"
		>
			<History size={14} aria-hidden="true" />
			{history === null
				? m.files_history()
				: m.files_history_count({ count: history.toLocaleString() })}
		</a>
		{#if auth.user && pendingPaths.length}
			<button
				type="button"
				class="flex items-center gap-1 rounded-lg border border-gray-200 px-2.5 py-1 text-sm hover:bg-gray-50 disabled:opacity-50 dark:border-gray-700 dark:hover:bg-gray-800"
				disabled={queueing}
				title={m.files_queue_all_title()}
				onclick={() => enqueue(target.path ? [target.path] : [])}
			>
				<HardDriveDownload size={14} aria-hidden="true" />{m.files_queue_all()}
			</button>
		{/if}
		{#if auth.user}
			<div
				class="relative"
				bind:this={addMenu}
				onfocusout={(e) => {
					if (!addMenu?.contains(e.relatedTarget as Node | null)) addOpen = false;
				}}
			>
				<button
					type="button"
					class="flex items-center gap-1 rounded-lg bg-gray-900 px-2.5 py-1 text-sm font-semibold text-white hover:bg-black dark:bg-gray-200 dark:text-gray-900 dark:hover:bg-white"
					aria-haspopup="menu"
					aria-expanded={addOpen}
					onclick={() => (addOpen = !addOpen)}
					onkeydown={(e) => e.key === 'Escape' && (addOpen = false)}
				>
					<Plus size={14} aria-hidden="true" />
					{m.files_add()}
				</button>
				{#if addOpen}
					<div
						role="menu"
						class="absolute right-0 z-40 mt-1 w-52 rounded-lg border border-gray-200 bg-white py-1 text-sm shadow-lg dark:border-gray-700 dark:bg-gray-925"
					>
						<a
							role="menuitem"
							href={fileActionPath('upload', repo.type, repo.id, target.rev, target.path)}
							class="flex items-center gap-2 px-3 py-1.5 hover:bg-gray-50 dark:hover:bg-gray-800"
						>
							<Upload size={14} class="text-gray-400" aria-hidden="true" />
							{m.files_upload()}
						</a>
						<a
							role="menuitem"
							href={fileActionPath('new', repo.type, repo.id, target.rev, target.path)}
							class="flex items-center gap-2 px-3 py-1.5 hover:bg-gray-50 dark:hover:bg-gray-800"
						>
							<FilePlus size={14} class="text-gray-400" aria-hidden="true" />
							{m.files_new()}
						</a>
					</div>
				{/if}
			</div>
		{/if}
	</div>
	{#if queued}
		<p role="status" class="mb-3 text-sm text-gray-600 dark:text-gray-300">
			{queued} <a href="/settings/downloads" class="underline">{m.files_queue_open()}</a>
		</p>
	{/if}
	{#if queueError}<div class="mb-3"><WriteError error={queueError} /></div>{/if}

	{#if tree.pending}
		<div class="space-y-2" aria-busy="true" aria-label={m.list_loading()}>
			{#each { length: 6 }, i (i)}
				<div class="h-9 animate-pulse rounded bg-gray-50 dark:bg-gray-900"></div>
			{/each}
		</div>
	{:else if status === 404}
		<div
			class="rounded-lg border border-dashed border-gray-300 p-8 text-center text-gray-500 dark:border-gray-700"
		>
			<p>{m.files_not_found()}</p>
			<a href={treePagePath(repo.type, repo.id, target.rev)} class="mt-2 inline-block underline">
				{repo.id.slice(repo.id.indexOf('/') + 1)}
			</a>
		</div>
	{:else if status === 401 || status === 403}
		<div class="py-12 text-center text-gray-500">
			<Lock size={32} class="mx-auto text-gray-300 dark:text-gray-700" aria-hidden="true" />
			<p class="mt-3">{m.files_restricted()}</p>
			{#if !auth.user}<a href="/login" class="mt-3 inline-block underline">{m.auth_login()}</a>{/if}
		</div>
	{:else if tree.error}
		<LoadError error={tree.error} what={target.path || repo.id} onretry={() => tree.retry()} />
	{:else}
		<div class="rounded-lg border border-gray-200 dark:border-gray-700">
			{#if latest.data?.items[0]}
				<CommitLine commit={latest.data.items[0]} type={repo.type} id={repo.id} />
			{/if}
			<table class="w-full text-sm" aria-label={m.files_table()}>
				<thead class="sr-only">
					<tr>
						<th>{m.files_col_name()}</th>
						<th>{m.files_col_size()}</th>
						<th>{m.files_col_commit()}</th>
						<th>{m.files_col_date()}</th>
					</tr>
				</thead>
				<tbody class="divide-y divide-gray-100 dark:divide-gray-800">
					{#if target.path}
						<tr>
							<td colspan="4" class="px-3 py-1.5">
								<a
									href={treePagePath(repo.type, repo.id, target.rev, parentOf(target.path) ?? '')}
									class="flex items-center gap-2 text-gray-500 hover:underline"
									aria-label={m.files_parent()}
								>
									<CornerLeftUp size={14} aria-hidden="true" /><span class="font-mono">..</span>
								</a>
							</td>
						</tr>
					{/if}
					{#each items as entry (entry.path)}
						{@const dir = entry.type === 'directory'}
						{@const lfs = lfsState(entry)}
						{@const href = dir
							? treePagePath(repo.type, repo.id, target.rev, entry.path)
							: blobPagePath(repo.type, repo.id, target.rev, entry.path)}
						<tr class="hover:bg-gray-50 dark:hover:bg-gray-900">
							<td class="w-full max-w-0 px-3 py-1.5 md:w-1/2">
								<div class="flex min-w-0 items-center gap-2">
									{#if dir}
										<Folder
											size={16}
											class="flex-none fill-blue-200 text-blue-400 dark:fill-blue-900"
											aria-hidden="true"
										/>
									{:else}
										<FileIcon size={16} class="flex-none text-gray-400" aria-hidden="true" />
									{/if}
									<a {href} class="truncate hover:underline" class:font-semibold={dir}
										>{name(entry.path)}</a
									>
									{#if lfs?.kind === 'xet'}
										<span
											class="flex-none rounded border border-indigo-200 px-1 text-[10px] font-semibold text-indigo-600 dark:border-indigo-800 dark:text-indigo-300"
											title={m.files_xet()}
											data-testid="xet-badge">Xet</span
										>
									{:else if lfs}
										<span
											class="flex-none rounded border border-gray-200 px-1 text-[10px] font-semibold text-gray-500 dark:border-gray-700"
											>LFS</span
										>
									{/if}
								</div>
							</td>
							<td class="px-2 py-1.5 text-right text-gray-500 whitespace-nowrap">
								{#if !dir}
									{#if lfs?.kind === 'pending'}
										{@const label =
											lfs.downloaded === 0
												? m.files_lfs_not_downloaded({ file: name(entry.path) })
												: lfs.downloaded >= lfs.size
													? m.files_lfs_storing({ file: name(entry.path) })
													: m.files_lfs_progress({
															file: name(entry.path),
															done: formatBytes(lfs.downloaded),
															total: formatBytes(lfs.size)
														})}
										<span
											class="mr-1 inline-flex items-center gap-1 align-middle"
											title={label}
											data-testid="lfs-progress"
										>
											<span
												class="block h-1.5 w-10 overflow-hidden rounded-full bg-gray-200 sm:w-16 dark:bg-gray-700"
												role="progressbar"
												aria-label={label}
												aria-valuemin={0}
												aria-valuemax={100}
												aria-valuenow={lfs.percent}
											>
												<span
													class="block h-full rounded-full bg-blue-500 transition-[width]"
													style:width="{lfs.percent}%"
												></span>
											</span>
											<span class="text-xs tabular-nums">{lfs.percent}%</span>
										</span>
									{/if}
									{#if typeof entry.size === 'number'}{formatBytes(entry.size)}{/if}
									<a
										onclick={() => {
											if (lfs?.kind === 'pending' && !started.includes(entry.path))
												started = [...started, entry.path];
										}}
										href={downloadPath(repo.type, repo.id, target.rev, entry.path)}
										class="ml-1 inline-flex align-middle text-gray-400 hover:text-gray-700 dark:hover:text-gray-200"
										aria-label="{m.files_download()} {name(entry.path)}"
									>
										<Download size={14} aria-hidden="true" />
									</a>
									{#if auth.user && lfs?.kind === 'pending' && lfs.downloaded === 0 && !started.includes(entry.path)}
										<button
											type="button"
											class="ml-0.5 inline-flex align-middle text-gray-400 hover:text-gray-700 disabled:opacity-50 dark:hover:text-gray-200"
											disabled={queueing}
											aria-label="{m.files_queue_one()} {name(entry.path)}"
											title={m.files_queue_one()}
											onclick={() => enqueue([entry.path])}
										>
											<ListPlus size={14} aria-hidden="true" />
										</button>
									{/if}
								{/if}
							</td>
							<td
								class="hidden max-w-0 truncate px-2 py-1.5 text-gray-500 md:table-cell md:w-1/2"
								title={entry.lastCommit?.title}
							>
								{entry.lastCommit?.title ?? ''}
							</td>
							<td
								class="hidden px-3 py-1.5 text-right text-gray-500 whitespace-nowrap sm:table-cell"
							>
								{#if entry.lastCommit?.date}
									<time datetime={entry.lastCommit.date} title={formatDate(entry.lastCommit.date)}>
										{formatRelative(entry.lastCommit.date)}
									</time>
								{/if}
							</td>
						</tr>
					{:else}
						<tr>
							<td colspan="4" class="px-3 py-8 text-center text-gray-500">{m.files_empty()}</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
		{#if moreError}
			<div class="mt-3">
				<LoadError error={moreError} what={target.path || repo.id} onretry={loadMore} />
			</div>
		{:else if capped}
			<p class="mt-3 text-center text-sm text-gray-500">
				{m.files_load_limit({ count: items.length.toLocaleString() })}
			</p>
		{:else if next}
			<div class="mt-3 text-center">
				<button
					type="button"
					class="rounded-full border border-gray-200 px-4 py-1 text-sm hover:bg-gray-50 disabled:opacity-50 dark:border-gray-700 dark:hover:bg-gray-800"
					disabled={loading}
					onclick={loadMore}
				>
					{loading ? m.list_loading() : m.files_load_more()}
				</button>
			</div>
		{/if}
	{/if}
{/if}
