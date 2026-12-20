import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildCloud139Config } from '../src/components/wizard/cloud139Config.ts';
import { defaultTaskConcurrency } from '../src/lib/format.ts';

const state = {
  c139Authorization: '',
  c139TokenExpiresAt: '',
  c139RootFolderId: '',
  c139ClientType: 'pc',
  c139RemoveWay: 'trash',
  c139UploadConcurrency: 2,
};

test('clearing an existing Cloud139 root explicitly resets it in the update payload', () => {
  const { config } = buildCloud139Config({ ...state, c139RootFolderId: '  ' }, 'edit', 'old-root');
  assert.equal(config.root_folder_id, '/');
  assert.equal(Object.hasOwn(config, 'authorization'), false);

  const changed = buildCloud139Config({ ...state, c139RootFolderId: ' new-root ' }, 'edit', 'old-root');
  assert.equal(changed.config.root_folder_id, 'new-root');
});

test('creating a Cloud139 connection can still use the server default root', () => {
  const { config } = buildCloud139Config({ ...state, c139Authorization: 'credential' }, 'create');
  assert.equal(Object.hasOwn(config, 'root_folder_id'), false);
  assert.equal(config.authorization, 'credential');
});

test('cloud139 defaults to task concurrency 3', () => {
  assert.equal(defaultTaskConcurrency('cloud139'), 3);
});
