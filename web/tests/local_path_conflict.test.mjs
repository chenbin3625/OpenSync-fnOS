import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  findLocalPathConflict,
  formatLocalPathConflictMessage,
  normalizeLocalPath,
} from '../src/lib/cloudsync.ts';

const baseTasks = [
  {
    id: 'task-r1-photos',
    remote_id: 'rem-1',
    local_path: '/vol1/1000/Photos',
    remote_path: '/Photos',
    mode: 'bidirectional',
  },
  {
    id: 'task-r1-docs-work',
    remote_id: 'rem-1',
    local_path: '/vol1/1000/Docs/Work',
    remote_path: '/DocsWork',
    mode: 'upload_only',
  },
  {
    id: 'task-r2-music',
    remote_id: 'rem-2',
    local_path: '/vol1/1000/Music',
    remote_path: '/Music',
    mode: 'bidirectional',
  },
];

test('blocks duplicate and nested local paths within the same remote', () => {
  const dup = findLocalPathConflict('/vol1/1000/Photos/', baseTasks, 'rem-1');
  assert.equal(dup?.kind, 'duplicate');
  assert.equal(dup?.existingTask.id, 'task-r1-photos');
  assert.match(formatLocalPathConflictMessage(dup, '/vol1/1000/Photos/'), /当前网盘/);

  const sub = findLocalPathConflict('/vol1/1000/Photos/2026', baseTasks, 'rem-1');
  assert.equal(sub?.kind, 'subdir_of_synced_parent');
  assert.equal(sub?.existingTask.id, 'task-r1-photos');

  const parent = findLocalPathConflict('/vol1/1000/Docs', baseTasks, 'rem-1');
  assert.equal(parent?.kind, 'parent_of_synced_subdir');
  assert.equal(parent?.existingTask.id, 'task-r1-docs-work');
});

test('allows same and nested local paths on a different remote or unsaved draft remote', () => {
  assert.equal(findLocalPathConflict('/vol1/1000/Photos', baseTasks, 'rem-2'), null);
  assert.equal(findLocalPathConflict('/vol1/1000/Photos/2026', baseTasks, 'rem-2'), null);
  assert.equal(findLocalPathConflict('/vol1/1000/Docs', baseTasks, 'rem-2'), null);
  assert.equal(findLocalPathConflict('/vol1/1000/Music', baseTasks, 'rem-1'), null);
  assert.equal(findLocalPathConflict('/vol1/1000/Photos', baseTasks, undefined), null);
  assert.equal(findLocalPathConflict('/vol1/1000/Photos', baseTasks, ''), null);
});

test('allows prefix-similar siblings and excludes self when editing', () => {
  assert.equal(findLocalPathConflict('/vol1/1000/Photos2', baseTasks, 'rem-1'), null);
  assert.equal(
    findLocalPathConflict('/vol1/1000/Photos', baseTasks, 'rem-1', 'task-r1-photos'),
    null,
  );
  const editConflict = findLocalPathConflict(
    '/vol1/1000/Docs/Work',
    baseTasks,
    'rem-1',
    'task-r1-photos',
  );
  assert.equal(editConflict?.kind, 'duplicate');
  assert.equal(editConflict?.existingTask.id, 'task-r1-docs-work');
});

test('normalizeLocalPath resolves parent segments and trailing slashes', () => {
  assert.equal(normalizeLocalPath('/vol1/a/../b/'), '/vol1/b');
});
