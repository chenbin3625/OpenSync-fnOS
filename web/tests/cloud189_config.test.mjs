import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildCloud189Config } from '../src/components/wizard/cloud189Config.ts';

const state = {
  c189Type: 'personal',
  c189Username: '',
  c189Password: '',
  c189SmsCode: '',
  c189AccessToken: '',
  c189RefreshToken: 'refresh-token',
  c189SessionKey: '',
  c189SessionSecret: '',
  c189DeviceId: '',
  c189UserFinger: '',
  c189FamilyId: '',
  c189RootFolderId: '',
  c189RapidUpload: true,
  c189UploadConcurrency: 3,
};

test('clearing an existing Cloud189 custom root submits the space default', () => {
  const personal = buildCloud189Config({ ...state, c189RootFolderId: '  ' }, 'edit', 'custom-root');
  assert.equal(personal.config.root_folder_id, '-11');

  const family = buildCloud189Config(
    { ...state, c189Type: 'family', c189RootFolderId: '' },
    'edit',
    'custom-family-root',
  );
  assert.equal(family.config.root_folder_id, '');
});

test('creating a Cloud189 connection omits the default root and keeps credentials', () => {
  const created = buildCloud189Config({ ...state }, 'create');
  assert.equal(Object.hasOwn(created.config, 'root_folder_id'), false);
  assert.equal(created.config.refresh_token, 'refresh-token');
  assert.equal(created.config.type, 'personal');
});

test('a custom Cloud189 root is preserved', () => {
  const edited = buildCloud189Config({ ...state, c189RootFolderId: ' dir-9 ' }, 'edit', 'custom-root');
  assert.equal(edited.config.root_folder_id, 'dir-9');
});
