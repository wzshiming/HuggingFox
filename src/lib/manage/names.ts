import type { DownloadJob } from '$lib/api/types';
import type { RepoType } from '$lib/api/url';

// The hub names repositories on disk owner/name, datasets/owner/name or spaces/owner/name.
export function fromStorageName(name: string): { type: RepoType; id: string } {
	if (name.startsWith('datasets/')) return { type: 'dataset', id: name.slice('datasets/'.length) };
	if (name.startsWith('spaces/')) return { type: 'space', id: name.slice('spaces/'.length) };
	return { type: 'model', id: name };
}

export function percent(done: number, total: number): number {
	if (total <= 0) return 100;
	return Math.min(100, Math.max(0, Math.floor((done / total) * 100)));
}

// Whether the queue is moving, so the page keeps refreshing.
export function queueActive(jobs: Pick<DownloadJob, 'state'>[], engine: unknown[]): boolean {
	return (
		engine.length > 0 ||
		jobs.some((j) => j.state === 'running' || j.state === 'waiting' || j.state === 'queued')
	);
}
