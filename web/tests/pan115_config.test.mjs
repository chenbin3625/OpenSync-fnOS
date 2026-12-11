import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildPan115Config } from '../src/components/wizard/pan115Config.ts';

const state = {
  p115Tab: 'cookie',
  p115Cookie: '',
  p115HasCookie: false,
  p115ClientId: '',
  p115ClientSecret: '',
  p115AccessToken: '',
  p115HasAccessToken: false,
  p115RefreshToken: '',
  p115HasRefreshToken: false,
  p115TokenExpiresAt: '',
  p115RootFolderId: '',
  p115UploadConcurrency: 2,
};

test('115 Cookie creation submits only the personal credential', () => {
  assert.ok('error' in buildPan115Config({ ...state, p115AccessToken: 'open-token' }, 'create'));
  const { config } = buildPan115Config({
    ...state,
    p115Cookie: '  UID=10; CID=cid; SEID=seid ',
    p115ClientId: 'app-id',
    p115AccessToken: 'open-token',
    p115RefreshToken: 'open-refresh',
  }, 'create');
  assert.deepEqual(config, {
    login_mode: 'cookie', cookie: 'UID=10; CID=cid; SEID=seid', upload_concurrency: '2',
  });
});

test('115 Open manual entry accepts an access token alone and excludes Cookie', () => {
  const { config } = buildPan115Config({
    ...state,
    p115Tab: 'token',
    p115Cookie: 'UID=10; CID=cid; SEID=seid',
    p115AccessToken: ' access-only ',
  }, 'create');
  assert.deepEqual(config, { login_mode: 'open', access_token: 'access-only', upload_concurrency: '2' });
});

test('editing 115 connections retains saved credentials for the selected mode', () => {
  const cookieConfig = { login_mode: 'cookie', cookie: '********' };
  const cookieState = { ...state, p115HasCookie: true };
  assert.deepEqual(buildPan115Config(cookieState, 'edit', cookieConfig), { config: { login_mode: 'cookie' } });
  assert.ok('error' in buildPan115Config({ ...cookieState, p115Tab: 'token' }, 'edit', cookieConfig));

  const openConfig = { access_token: '********' };
  const openState = { ...state, p115HasAccessToken: true };
  assert.deepEqual(buildPan115Config({ ...openState, p115Tab: 'token' }, 'edit', openConfig), { config: { login_mode: 'open' } });
  assert.ok('error' in buildPan115Config(openState, 'edit', openConfig));
});
