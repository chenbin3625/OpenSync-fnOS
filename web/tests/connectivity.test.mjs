import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api } from '../src/lib/api.ts';

test('connectivity requests forward cancellation to fetch', async (t) => {
  globalThis.window = { location: { pathname: '/' } };
  t.after(() => { delete globalThis.window; });
  const fetch = t.mock.method(globalThis, 'fetch', async (_url, options) => {
    options.signal?.throwIfAborted();
    return Response.json({ data: { ok: true, results: [] } });
  });
  const controller = new AbortController();
  controller.abort();
  const results = await Promise.allSettled([
    api.testRemote('remote id', controller.signal),
    api.testProxy('direct', controller.signal),
  ]);
  for (const result of results) {
    assert.equal(result.status, 'rejected');
    assert.equal(result.reason.name, 'AbortError');
  }
  assert.deepEqual(fetch.mock.calls.map(({ arguments: [url, options] }) => [url, options.signal]), [
    ['/api/v1/remotes/remote%20id/test', controller.signal],
    ['/api/v1/system/proxy/test', controller.signal],
  ]);
});
