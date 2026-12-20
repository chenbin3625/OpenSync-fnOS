import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  extractOAuthCode,
  extractTokenJson,
  isMaskedSecret,
} from '../src/components/wizard/shared/credentialUtils.ts';

test('isMaskedSecret identifies redacted placeholders and respects treatEmptyAsMasked', () => {
  assert.equal(isMaskedSecret('********'), true);
  assert.equal(isMaskedSecret('  ***  '), true);
  assert.equal(isMaskedSecret('[REDACTED]'), true);
  assert.equal(isMaskedSecret('[redacted]'), true);
  assert.equal(isMaskedSecret(''), false);
  assert.equal(isMaskedSecret('   '), false);
  assert.equal(isMaskedSecret(undefined), false);
  assert.equal(isMaskedSecret('', { treatEmptyAsMasked: true }), true);
  assert.equal(isMaskedSecret('   ', { treatEmptyAsMasked: true }), true);
  assert.equal(isMaskedSecret(undefined, { treatEmptyAsMasked: true }), true);
  assert.equal(isMaskedSecret('real-secret'), false);
  assert.equal(isMaskedSecret('real*secret'), false);
});

test('extractTokenJson extracts normalized token objects containing access or refresh tokens', () => {
  const accessOnly = extractTokenJson('prefix {"access_token":"abc","expires_in":3600} suffix');
  assert.equal(accessOnly?.json, '{"access_token":"abc","expires_in":3600}');
  assert.equal(accessOnly?.data.access_token, 'abc');

  const refreshOnly = extractTokenJson('{"refresh_token":"ref-1"}');
  assert.equal(refreshOnly?.json, '{"refresh_token":"ref-1"}');
  assert.equal(refreshOnly?.data.refresh_token, 'ref-1');

  assert.equal(extractTokenJson(''), null);
  assert.equal(extractTokenJson('not json'), null);
  assert.equal(extractTokenJson('["access_token"]'), null);
  assert.equal(extractTokenJson('{"token_type":"Bearer"}'), null);
  assert.equal(extractTokenJson('{"access_token":"   ","refresh_token":""}'), null);
});

test('extractOAuthCode extracts code query param from callback URLs only', () => {
  assert.equal(extractOAuthCode('https://example.invalid/callback?code=oauth-123&state=ok'), 'oauth-123');
  assert.equal(extractOAuthCode('  http://localhost:53682/?code=xyz  '), 'xyz');
  assert.equal(extractOAuthCode('https://example.invalid/callback?state=ok'), null);
  assert.equal(extractOAuthCode('raw-auth-code'), null);
  assert.equal(extractOAuthCode('   '), null);
});
