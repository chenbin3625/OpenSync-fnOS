import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  buildAzureBlobConfig,
  buildBoxConfig,
  buildSeafileConfig,
  defaultRcloneStorageAuthState,
  rcloneStorageAuthStateFromRemote,
} from '../src/components/wizard/rcloneStorageConfig.ts';

const boxJWT = JSON.stringify({
  boxAppSettings: {
    clientID: 'client',
    clientSecret: 'secret',
    appAuth: { publicKeyID: 'key', privateKey: 'pem', passphrase: 'pass' },
  },
  enterpriseID: '123',
});

test('box JWT and token config builders', () => {
  const state = defaultRcloneStorageAuthState();
  state.box.configCredentials = boxJWT;
  state.box.rootFolderId = '42';
  let built = buildBoxConfig(state.box, false, {});
  assert.equal(built.config.auth_mode, 'jwt');
  assert.equal(built.config.root_folder_id, '42');
  assert.ok(built.config.config_credentials.includes('boxAppSettings'));

  state.box.authMode = 'token';
  state.box.token = '{"access_token":"a","refresh_token":"r"}';
  state.box.clientId = 'client';
  state.box.clientSecret = 'secret';
  built = buildBoxConfig(state.box, false, {});
  assert.equal(built.config.auth_mode, 'token');
  assert.equal(built.config.token, '{"access_token":"a","refresh_token":"r"}');
  assert.equal(built.config.client_id, 'client');
});

test('box edit preserves masked credentials and requires a new mode credential', () => {
  const state = defaultRcloneStorageAuthState();
  const existing = {
    auth_mode: 'jwt',
    config_credentials: '********',
    root_folder_id: '0',
  };
  const built = buildBoxConfig(state.box, true, existing);
  assert.equal(built.config.auth_mode, 'jwt');
  assert.equal(built.config.config_credentials, undefined);

  state.box.authMode = 'token';
  const switched = buildBoxConfig(state.box, true, existing);
  assert.ok('error' in switched);
});

test('box and azure edit can clear optional fields', () => {
  const box = defaultRcloneStorageAuthState().box;
  box.impersonate = '';
  box.ownedBy = '';
  box.uploadCutoff = '';
  box.commitRetries = '';
  box.listChunk = '';
  const boxBuilt = buildBoxConfig(box, true, {
    auth_mode: 'jwt',
    config_credentials: '********',
  });
  assert.equal(boxBuilt.config.impersonate, '');
  assert.equal(boxBuilt.config.owned_by, '');
  assert.equal(boxBuilt.config.upload_cutoff, '');
  assert.equal(boxBuilt.config.commit_retries, '');
  assert.equal(boxBuilt.config.list_chunk, '');

  const azure = defaultRcloneStorageAuthState().azureBlob;
  azure.authMode = 'msi';
  azure.container = 'photos-01';
  azure.account = 'acct';
  azure.endpoint = '';
  azure.copyCutoff = '';
  azure.copyConcurrency = '';
  const azureBuilt = buildAzureBlobConfig(azure, true, {
    auth_mode: 'msi',
    container: 'photos-01',
    account: 'acct',
    endpoint: 'https://old.example.com',
    msi_client_id: 'old-client',
  });
  assert.equal(azureBuilt.config.endpoint, '');
  assert.equal(azureBuilt.config.copy_cutoff, '');
  assert.equal(azureBuilt.config.copy_concurrency, '');
  assert.equal(azureBuilt.config.msi_client_id, '');
  assert.equal(azureBuilt.config.msi_mi_res_id, '');
});

test('azure blob config builders and validation', () => {
  const state = defaultRcloneStorageAuthState();
  state.azureBlob.container = 'photos-01';
  state.azureBlob.account = 'acct';
  state.azureBlob.key = 'secret';
  let built = buildAzureBlobConfig(state.azureBlob, false, {});
  assert.equal(built.config.auth_mode, 'key');
  assert.equal(built.config.container, 'photos-01');
  assert.equal(built.config.directory_markers, 'true');
  assert.equal(built.config.chunk_size, '4Mi');

  state.azureBlob.container = 'BAD';
  built = buildAzureBlobConfig(state.azureBlob, false, {});
  assert.ok('error' in built);

  const sas = defaultRcloneStorageAuthState().azureBlob;
  sas.authMode = 'sas';
  sas.container = 'photos-01';
  sas.sasUrl = 'https://acct.blob.core.windows.net/photos-01?sv=1&sig=x';
  built = buildAzureBlobConfig(sas, false, {});
  assert.equal(built.config.auth_mode, 'sas');
  assert.equal(built.config.sas_url, sas.sasUrl);

  const msi = defaultRcloneStorageAuthState().azureBlob;
  msi.authMode = 'msi';
  msi.container = 'photos-01';
  msi.account = 'acct';
  msi.msiClientId = 'client';
  msi.msiMiResId = 'resource';
  built = buildAzureBlobConfig(msi, false, {});
  assert.ok('error' in built);
});

test('seafile config builder requires token and rejects account changes without one', () => {
  const state = defaultRcloneStorageAuthState();
  state.seafile.url = 'https://seafile.example.com';
  state.seafile.user = 'user@example.com';
  let built = buildSeafileConfig(state.seafile, false, {});
  assert.ok('error' in built);

  state.seafile.authToken = 'token';
  state.seafile.library = 'My Library';
  built = buildSeafileConfig(state.seafile, false, {});
  assert.equal(built.config.url, 'https://seafile.example.com');
  assert.equal(built.config.auth_token, 'token');
  assert.equal(built.config.library, 'My Library');

  const existing = {
    url: 'https://seafile.example.com/',
    user: 'user@example.com',
    auth_token: '********',
  };
  const editState = defaultRcloneStorageAuthState().seafile;
  editState.url = 'https://other.example.com';
  editState.user = 'user@example.com';
  editState.hasAuthToken = true;
  built = buildSeafileConfig(editState, true, existing);
  assert.ok('error' in built);
});

test('hydrate stored drivers', () => {
  const box = rcloneStorageAuthStateFromRemote({
    id: 'b',
    name: 'Box',
    driver: 'box',
    config: {
      auth_mode: 'jwt',
      config_credentials: '********',
      root_folder_id: '7',
      box_sub_type: 'enterprise',
    },
  });
  assert.equal(box.box.authMode, 'jwt');
  assert.equal(box.box.rootFolderId, '7');
  assert.equal(box.box.boxSubType, 'enterprise');
  assert.equal(box.box.hasConfigCredentials, true);

  const azure = rcloneStorageAuthStateFromRemote({
    id: 'a',
    name: 'Azure',
    driver: 'azureblob',
    config: {
      auth_mode: 'entra',
      container: 'photos-01',
      account: 'acct',
      tenant: 'tenant',
      client_id: 'client',
      client_secret: '********',
    },
  });
  assert.equal(azure.azureBlob.authMode, 'entra');
  assert.equal(azure.azureBlob.container, 'photos-01');
  assert.equal(azure.azureBlob.hasClientSecret, true);
});
