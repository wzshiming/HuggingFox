import { expect, test, type Page, type Route } from '@playwright/test';
import type { DownloadJob } from '../src/lib/api/types.ts';

test.use({ timezoneId: 'UTC', locale: 'en-US' });

const json = (route: Route, body: unknown, status = 200) =>
	route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });

const MB = 1_000_000;
const job = (id: string, path: string, extra: Partial<DownloadJob> = {}): DownloadJob => ({
	id,
	repo: 'org/model',
	commit: 'c'.repeat(40),
	path,
	oid: id.repeat(64).slice(0, 64),
	size: 200 * MB,
	downloaded: 0,
	state: 'queued',
	addedAt: '2026-12-01T10:00:00Z',
	...extra
});

// A stateful fake of the hub's management API, recording every call.
async function mockAdmin(page: Page) {
	const calls: string[] = [];
	let concurrency = 2;
	let jobs = [
		job('a', 'weights-1.bin', { state: 'running', downloaded: 50 * MB }),
		job('b', 'weights-2.bin'),
		job('c', 'weights-3.bin', { state: 'failed', error: 'source answered 404 Not Found' }),
		job('d', 'config.bin', {
			state: 'done',
			downloaded: 200 * MB,
			finishedAt: '2026-12-01T10:05:00Z'
		})
	];
	const view = () => ({
		concurrency,
		jobs,
		engine: [
			{
				oid: 'e'.repeat(64),
				downloaded: 30 * MB,
				repo: 'datasets/org/data',
				path: 'train.parquet',
				size: 60 * MB
			}
		]
	});
	let evicted = false;
	await page.addInitScript(() => localStorage.setItem('hfx.token', 'hf_good'));
	await page.route('**/api/**', async (route) => {
		const req = route.request();
		const url = new URL(req.url());
		const path = url.pathname;
		calls.push(`${req.method()} ${path}${url.search}`);
		if (path === '/api/whoami-v2') return json(route, { type: 'user', name: 'alice', orgs: [] });
		if (path === '/api/hub/downloads' && req.method() === 'GET') return json(route, view());
		if (path === '/api/hub/downloads/concurrency') {
			concurrency = (req.postDataJSON() as { concurrency: number }).concurrency;
			return json(route, { concurrency });
		}
		const action = path.match(/^\/api\/hub\/downloads\/(\w+)\/(\w+)$/);
		if (action) {
			const [, id, verb] = action;
			const i = jobs.findIndex((j) => j.id === id);
			if (verb === 'pause') jobs[i] = { ...jobs[i], state: 'paused' };
			if (verb === 'resume') jobs[i] = { ...jobs[i], state: 'queued', error: undefined };
			if (verb === 'remove') jobs = jobs.filter((j) => j.id !== id);
			if (verb === 'move') {
				const [moved] = jobs.splice(i, 1);
				jobs.unshift(moved);
			}
			return json(route, view());
		}
		if (path === '/api/hub/downloads/clear') {
			jobs = jobs.filter((j) => j.state !== 'done');
			return json(route, view());
		}
		if (path === '/api/hub/storage')
			return json(route, {
				generatedAt: new Date().toISOString(),
				orgs: [
					{
						name: 'org',
						repos: 2,
						git: 2 * MB,
						lfs: { count: 4, bytes: 900 * MB },
						stored: { count: 3, bytes: evicted ? 100 * MB : 700 * MB },
						exclusive: 600 * MB
					},
					{
						name: 'small',
						repos: 1,
						git: MB,
						lfs: { count: 0, bytes: 0 },
						stored: { count: 0, bytes: 0 },
						exclusive: 0
					}
				],
				repos: [
					{
						type: 'model',
						id: 'org/model',
						mirror: true,
						git: MB,
						lfs: { count: 3, bytes: 800 * MB },
						stored: { count: 2, bytes: evicted ? 0 : 600 * MB },
						exclusive: evicted ? 0 : 600 * MB
					},
					{
						type: 'dataset',
						id: 'org/data',
						mirror: false,
						git: MB,
						lfs: { count: 1, bytes: 100 * MB },
						stored: { count: 1, bytes: 100 * MB },
						exclusive: 0
					},
					{
						type: 'model',
						id: 'small/tiny',
						mirror: false,
						git: MB,
						lfs: { count: 0, bytes: 0 },
						stored: { count: 0, bytes: 0 },
						exclusive: 0
					}
				]
			});
		if (path === '/api/hub/storage/cache')
			return json(route, { count: 3, bytes: 7 * 1000 * MB, limit: 10 * 1000 * MB });
		if (path === '/api/hub/storage/model/org/model/evict') {
			evicted = true;
			return json(route, { unlinked: { count: 2, bytes: 600 * MB } });
		}
		return json(route, { error: 'not mocked' }, 404);
	});
	await page.route('**/internal/**', async (route) => {
		const url = new URL(route.request().url());
		calls.push(`${route.request().method()} ${url.pathname}${url.search}`);
		if (url.pathname === '/internal/usage')
			return json(route, {
				Repository: { Objects: { Count: 10, Bytes: 3 * MB }, Other: { Count: 1, Bytes: 0 } },
				Xet: { Xorbs: { Count: 5, Bytes: 800 * MB }, Shards: { Count: 1, Bytes: MB } },
				Spool: { Count: 0, Bytes: 0 },
				Mirror: { Count: 1, Bytes: 400 }
			});
		const dryRun = url.searchParams.get('dry_run') === 'true';
		return json(route, {
			dry_run: dryRun,
			done: true,
			prune: {
				repositories: 3,
				deleted_git_objects: 0,
				deleted_git_bytes: 5 * MB,
				reclaimed_bytes: 0,
				live_objects: 4,
				unlinked: ['x'.repeat(64)],
				skipped_in_grace: 0
			},
			storage: {
				swept_shards: 1,
				swept_xorbs: 3,
				reclaimed_bytes: dryRun ? 0 : 600 * MB,
				skipped_in_grace: 0,
				dangling: [],
				done: true
			}
		});
	});
	return calls;
}

test.describe('downloads page', () => {
	test('lists the queue and pauses, resumes, reorders, removes and clears downloads', async ({
		page
	}) => {
		const calls = await mockAdmin(page);
		await page.goto('/settings/downloads');
		const rows = page.getByTestId('download-row');
		await expect(rows).toHaveCount(3);
		await expect(page.getByTestId('downloads-summary')).toHaveText('3 pending · 550 MB left');
		const first = rows.filter({ hasText: 'weights-1.bin' });
		await expect(first.getByRole('progressbar')).toHaveAttribute('aria-valuenow', '25');
		await expect(first.getByTestId('download-state')).toHaveText('Downloading');
		await expect(rows.filter({ hasText: 'weights-3.bin' })).toContainText('source answered 404');
		await expect(page.getByTestId('engine-row')).toContainText('train.parquet');
		await expect(page.getByRole('heading', { name: 'Stored (1)' })).toBeVisible();

		await first.getByRole('button', { name: 'Pause weights-1.bin' }).click();
		await expect(first.getByTestId('download-state')).toHaveText('Paused');
		await first.getByRole('button', { name: 'Resume weights-1.bin' }).click();
		await expect(first.getByTestId('download-state')).toHaveText('Queued');

		await rows
			.filter({ hasText: 'weights-3.bin' })
			.getByRole('button', { name: 'Move to top weights-3.bin' })
			.click();
		await expect(rows.first()).toContainText('weights-3.bin');
		await rows
			.filter({ hasText: 'weights-2.bin' })
			.getByRole('button', { name: 'Remove weights-2.bin' })
			.click();
		await expect(rows).toHaveCount(2);

		await page.getByLabel('At once').selectOption('4');
		await page.getByRole('button', { name: 'Clear' }).click();
		await expect(page.getByRole('heading', { name: /Stored/ })).toHaveCount(0);

		expect(calls).toEqual(
			expect.arrayContaining([
				'POST /api/hub/downloads/a/pause',
				'POST /api/hub/downloads/a/resume',
				'POST /api/hub/downloads/c/move',
				'POST /api/hub/downloads/b/remove',
				'PUT /api/hub/downloads/concurrency',
				'POST /api/hub/downloads/clear'
			])
		);

		await page.setViewportSize({ width: 390, height: 800 });
		expect(
			await page.evaluate(
				() => document.documentElement.scrollWidth - document.documentElement.clientWidth
			)
		).toBe(0);
	});
});

test.describe('storage page', () => {
	test('ranks owners, evicts a mirror and runs a previewed cleanup', async ({ page }) => {
		const calls = await mockAdmin(page);
		await page.goto('/settings/storage');
		const totals = page.getByTestId('storage-totals');
		await expect(totals).toContainText('Xet storage');
		await expect(totals).toContainText('801 MB');
		await expect(totals).toContainText('7 GB / 10 GB');
		const orgs = page.getByTestId('org-row');
		await expect(orgs.first()).toContainText('org');
		await expect(orgs.first()).toContainText('702 MB');

		await page.getByRole('button', { name: /^org/ }).click();
		const repoRows = page.getByTestId('repo-row');
		await expect(repoRows).toHaveCount(2);
		const mirrored = repoRows.filter({ hasText: 'org/model' });
		await expect(mirrored).toContainText('mirror');
		await expect(
			repoRows.filter({ hasText: 'org/data' }).getByRole('button', { name: 'Evict' })
		).toHaveCount(0);

		await mirrored.getByRole('button', { name: 'Evict' }).click();
		const dialog = page.getByRole('dialog');
		await expect(dialog).toContainText('600 MB');
		await dialog.getByRole('button', { name: 'Evict' }).click();
		await expect(page.getByRole('status').first()).toContainText(
			'Evicted 2 files (600 MB) of org/model'
		);

		await page.getByLabel(/Also reclaim data written/).check();
		await page.getByRole('button', { name: 'Preview' }).click();
		await expect(page.getByTestId('gc-preview')).toContainText(
			'Would drop 1 unreferenced LFS objects and 5 MB'
		);
		await page.getByRole('button', { name: 'Clean up' }).click();
		await page.getByRole('dialog').getByRole('button', { name: 'Clean up' }).click();
		await expect(page.getByTestId('gc-result')).toHaveText('Reclaimed 600 MB in 1 steps.');
		expect(calls).toEqual(
			expect.arrayContaining([
				'POST /api/hub/storage/model/org/model/evict',
				'POST /internal/gc?dry_run=true&grace=0s',
				'POST /internal/gc?dry_run=false&grace=0s'
			])
		);

		await page.setViewportSize({ width: 390, height: 800 });
		expect(
			await page.evaluate(
				() => document.documentElement.scrollWidth - document.documentElement.clientWidth
			)
		).toBe(0);
	});

	test('says so when the hub has no management API', async ({ page }) => {
		await page.addInitScript(() => localStorage.setItem('hfx.token', 'hf_good'));
		await page.route('**/api/**', (route) =>
			new URL(route.request().url()).pathname === '/api/whoami-v2'
				? json(route, { type: 'user', name: 'alice', orgs: [] })
				: json(route, { error: 'not found' }, 404)
		);
		await page.route('**/internal/**', (route) => json(route, { error: 'not found' }, 404));
		await page.goto('/settings/downloads');
		await expect(page.getByText('This hub has no pull mirror')).toBeVisible();
		await page.goto('/settings/storage');
		await expect(page.getByText('This hub does not report its storage.')).toBeVisible();
	});
});
