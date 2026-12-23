import { describe, expect, it } from 'vitest';
import { fromStorageName, percent, queueActive } from './names.ts';

describe('manage helpers', () => {
	it('maps storage names to repository types', () => {
		expect(fromStorageName('org/model')).toEqual({ type: 'model', id: 'org/model' });
		expect(fromStorageName('datasets/org/d')).toEqual({ type: 'dataset', id: 'org/d' });
		expect(fromStorageName('spaces/org/s')).toEqual({ type: 'space', id: 'org/s' });
	});

	it('bounds percentages', () => {
		expect(percent(50, 200)).toBe(25);
		expect(percent(199, 200)).toBe(99);
		expect(percent(300, 200)).toBe(100);
		expect(percent(0, 0)).toBe(100);
	});

	it('keeps refreshing while anything moves', () => {
		expect(queueActive([], [])).toBe(false);
		expect(queueActive([{ state: 'done' }, { state: 'paused' }, { state: 'failed' }], [])).toBe(
			false
		);
		expect(queueActive([{ state: 'queued' }], [])).toBe(true);
		expect(queueActive([{ state: 'waiting' }], [])).toBe(true);
		expect(queueActive([], [{}])).toBe(true);
	});
});
