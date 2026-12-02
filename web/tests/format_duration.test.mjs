import assert from 'node:assert/strict';
import { test } from 'node:test';
import { durationMsToSeconds, formatDurationMs } from '../src/lib/format.ts';

test('formatDurationMs formats millisecond durations in seconds', () => {
  assert.equal(formatDurationMs(-1), '—');
  assert.equal(formatDurationMs(Number.NaN), '—');
  assert.equal(formatDurationMs(0), '0s');
  assert.equal(formatDurationMs(1), '<0.01s');
  assert.equal(formatDurationMs(9), '<0.01s');
  assert.equal(formatDurationMs(10), '0.01s');
  assert.equal(formatDurationMs(88), '0.09s');
  assert.equal(formatDurationMs(1234), '1.23s');
  assert.equal(formatDurationMs(9994), '9.99s');
  assert.equal(formatDurationMs(9995), '10.0s');
  assert.equal(formatDurationMs(45231), '45.2s');
  assert.equal(formatDurationMs(99949), '99.9s');
  assert.equal(formatDurationMs(99950), '100s');
  assert.equal(formatDurationMs(125400), '125s');
});

test('durationMsToSeconds converts milliseconds to numeric seconds for CSV', () => {
  assert.equal(durationMsToSeconds(-5), '');
  assert.equal(durationMsToSeconds(Number.NaN), '');
  assert.equal(durationMsToSeconds(0), 0);
  assert.equal(durationMsToSeconds(88), 0.088);
  assert.equal(durationMsToSeconds(1200), 1.2);
  assert.equal(durationMsToSeconds(45231), 45.231);
});
