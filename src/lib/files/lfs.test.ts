import { describe, expect, it } from 'vitest';
import { inFlight, lfsState } from './lfs.ts';

const lfs = { oid: 'a'.repeat(64), size: 1000, pointerSize: 134 };

describe('lfsState', () => {
	it('tells stored, pending and plain LFS files apart', () => {
		expect(lfsState({})).toBe(null);
		expect(lfsState({ lfs, xetHash: 'f'.repeat(64), downloaded: 10 })).toEqual({ kind: 'xet' });
		expect(lfsState({ lfs })).toEqual({ kind: 'lfs' });
		expect(lfsState({ lfs, downloaded: 0 })).toEqual({
			kind: 'pending',
			downloaded: 0,
			size: 1000,
			percent: 0
		});
		expect(lfsState({ lfs, downloaded: 999 })).toMatchObject({ percent: 99 });
		expect(lfsState({ lfs, downloaded: 5000 })).toMatchObject({ downloaded: 1000, percent: 100 });
		expect(lfsState({ lfs: { ...lfs, size: 0 }, downloaded: 0 })).toMatchObject({ percent: 100 });
	});

	it('polls only downloads that have started', () => {
		expect(inFlight(lfsState({ lfs, downloaded: 0 }))).toBe(false);
		expect(inFlight(lfsState({ lfs, downloaded: 1 }))).toBe(true);
		expect(inFlight(lfsState({ lfs, downloaded: 1000 }))).toBe(true);
		expect(inFlight(lfsState({ lfs, xetHash: 'x' }))).toBe(false);
	});
});
