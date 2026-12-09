import assert from 'node:assert/strict';
import { test } from 'node:test';
import { personalVaultFilterScope, composeIgnoreRules, PERSONAL_VAULT_FOLDERS } from '../src/lib/cloudsync.ts';

const personal = { driver: 'onedrive', config: { drive_type: 'personal' }, crypt_enabled: false };

test('offers the filter only on a personal drive root and discovers unknown drive types', () => {
  assert.equal(personalVaultFilterScope(personal, '/'), 'available');
  assert.equal(personalVaultFilterScope({ ...personal, config: {} }, '/'), 'discover');
  for (const drive_type of ['business', 'documentLibrary']) {
    assert.equal(personalVaultFilterScope({ ...personal, config: { drive_type } }, '/'), 'off');
  }
  assert.equal(personalVaultFilterScope({ ...personal, config: { ...personal.config, root_folder_id: 'subdir' } }, '/'), 'off');
  for (const path of ['', '/Documents', '/Documents/Personal Vault']) {
    assert.equal(personalVaultFilterScope(personal, path), 'off');
  }
  assert.equal(personalVaultFilterScope({ ...personal, driver: 'gdrive' }, '/'), 'off');
  assert.equal(personalVaultFilterScope({ ...personal, crypt_enabled: true }, '/'), 'off');
});

test('vault defaults are anchored directory rules and preserve explicit filters', () => {
  assert.deepEqual(composeIgnoreRules({
    excludedFolders: ['Private', ...PERSONAL_VAULT_FOLDERS],
    excludedTypes: [],
    customIgnores: ['*.tmp'],
  }), ['/Private/', '/个人保管库/', '/Personal Vault/', '*.tmp']);
});
