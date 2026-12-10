import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  extractLegacyCategoryRules,
  mergeCategoryIds,
  normalizeCategoryExtension,
} from '../src/lib/cloudsync.ts';

test('normalizes category extensions like the server', () => {
  assert.equal(normalizeCategoryExtension(' .TS '), 'ts');
  assert.equal(normalizeCategoryExtension('*.Tar.GZ'), 'tar.gz');
  for (const bad of ['', '.', 'a/b', 'a b', '*.m*', 'a..b', 'x.']) {
    assert.equal(normalizeCategoryExtension(bad), '', bad);
  }
});

test('legacy media rule groups become categories and leave other rules alone', () => {
  const rules = ['*.mp4', '*.mkv', '*.mov', '*.avi', '*.rmvb', '*.mp3', '*.log', '/Private/'];
  assert.deepEqual(extractLegacyCategoryRules(rules), {
    categories: ['video'],
    rest: ['*.mp3', '*.log', '/Private/'],
  });
});

test('merges category ids in display order without duplicates', () => {
  assert.deepEqual(mergeCategoryIds(['video', 'bogus'], ['image', 'video'], undefined), ['image', 'video']);
});
