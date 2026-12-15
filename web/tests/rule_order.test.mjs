import assert from 'node:assert/strict';
import { test } from 'node:test';
import { composeIgnoreRules, taskRuleFields } from '../src/lib/cloudsync.ts';

test('task editor keeps ordered exceptions, folder rules and repeated patterns together', () => {
  for (const rules of [
    ['!important.log', '*.log'],
    ['*.log', '!important.log', '*.log'],
    ['/private/', '!/private/keep.txt', '*.txt'],
    ['*.mp4', '*.mkv', '*.mov', '*.avi', '*.rmvb', '!movie.mp4'],
  ]) {
    const fields = taskRuleFields(rules);
    assert.deepEqual(fields.customExts, []);
    assert.deepEqual(composeIgnoreRules({
      ...fields, customIgnores: fields.advancedPatternsText.split('\n'),
    }), rules);
  }
});

test('plain file extensions remain editable without migrating to a category', () => {
  const rules = ['*.mp4', '*.mkv', '*.mov', '*.avi', '*.rmvb'];
  assert.deepEqual(taskRuleFields(rules).customExts, rules);
});
