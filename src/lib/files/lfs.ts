import type { TreeEntry } from '$lib/api/types';

// Where an LFS file's content stands on this hub: stored in Xet storage, still being fetched by a pull
// mirror (downloaded bytes, 0 before the first read), or plain LFS with nothing more known.
export type LfsState =
	| { kind: 'xet' }
	| { kind: 'pending'; downloaded: number; size: number; percent: number }
	| { kind: 'lfs' };

export function lfsState(
	entry: Pick<TreeEntry, 'lfs' | 'xetHash' | 'downloaded'>
): LfsState | null {
	if (!entry.lfs) return null;
	if (entry.xetHash) return { kind: 'xet' };
	if (typeof entry.downloaded !== 'number') return { kind: 'lfs' };
	const size = entry.lfs.size;
	const downloaded = Math.min(Math.max(entry.downloaded, 0), size);
	const percent = size > 0 ? Math.floor((downloaded / size) * 100) : 100;
	return { kind: 'pending', downloaded, size, percent };
}

// A pending file worth polling: bytes are arriving, or all arrived and it is being stored in Xet.
export function inFlight(state: LfsState | null): boolean {
	return state?.kind === 'pending' && state.downloaded > 0;
}
