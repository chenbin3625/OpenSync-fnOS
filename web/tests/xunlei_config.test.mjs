import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  DEFAULT_XUNLEI_AUTH_VALUES,
  validateXunleiAuthValues,
} from '../src/components/wizard/providers/extraDriverConfigs.ts';

test('validateXunleiAuthValues requires a token in create mode', () => {
  const empty = validateXunleiAuthValues(DEFAULT_XUNLEI_AUTH_VALUES, { isEdit: false });
  assert.ok(empty.general);

  const masked = validateXunleiAuthValues(
    { ...DEFAULT_XUNLEI_AUTH_VALUES, accessToken: '********', refreshToken: '[REDACTED]' },
    { isEdit: false },
  );
  assert.ok(masked.general);

  assert.deepEqual(
    validateXunleiAuthValues({ ...DEFAULT_XUNLEI_AUTH_VALUES, accessToken: 'access-1' }, { isEdit: false }),
    {},
  );
  assert.deepEqual(
    validateXunleiAuthValues({ ...DEFAULT_XUNLEI_AUTH_VALUES, refreshToken: 'refresh-1' }, { isEdit: false }),
    {},
  );
});

test('validateXunleiAuthValues allows keeping empty stored tokens only in edit mode', () => {
  assert.deepEqual(
    validateXunleiAuthValues(DEFAULT_XUNLEI_AUTH_VALUES, { isEdit: true, hasStoredToken: true }),
    {},
  );
  assert.deepEqual(
    validateXunleiAuthValues(
      { ...DEFAULT_XUNLEI_AUTH_VALUES, refreshToken: '********' },
      { isEdit: true, hasStoredToken: true },
    ),
    {},
  );
  const missingStored = validateXunleiAuthValues(
    DEFAULT_XUNLEI_AUTH_VALUES,
    { isEdit: true, hasStoredToken: false },
  );
  assert.ok(missingStored.general);
});
