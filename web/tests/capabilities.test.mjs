import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api } from '../src/lib/api.ts';

test('capability report is fetched per connection and returned as-is', async (t) => {
  globalThis.window = { location: { pathname: '/' } };
  t.after(() => { delete globalThis.window; });
  const report = {
    remote_id: 'remote id',
    driver: 'future-drive',
    source: 'backend',
    items: [{ key: 'new_capability', label: '新能力', supported: true, value: '支持', impact: '说明' }],
    recommendations: [],
  };
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ data: report }));
  const got = await api.getRemoteCapabilities('remote id');
  assert.deepEqual(got, report);
  assert.equal(fetch.mock.calls[0].arguments[0], '/api/v1/remotes/remote%20id/capabilities');
});

test('driver defaults are fetched before a connection exists', async (t) => {
  globalThis.window = { location: { pathname: '/' } };
  t.after(() => { delete globalThis.window; });
  const report = {
    driver: 'future drive',
    source: 'driver_default',
    polling_interval_sec: 1800,
    full_rescan_interval_sec: 259200,
    items: [{ key: 'new_capability', label: '新能力', supported: true, value: '支持', impact: '说明' }],
  };
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ data: report }));
  const got = await api.getDriverCapabilities('future drive');
  assert.deepEqual(got, report);
  assert.equal(fetch.mock.calls[0].arguments[0], '/api/v1/drivers/future%20drive/capabilities');
});
