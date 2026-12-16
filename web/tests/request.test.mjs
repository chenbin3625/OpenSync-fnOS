import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readDownloadResponse, request } from '../src/lib/api.ts';

function withWindow(t) {
  globalThis.window = { location: { pathname: '/' } };
  t.after(() => { delete globalThis.window; });
}

function mockFetch(t, response) {
  return t.mock.method(globalThis, 'fetch', async () => response);
}

test('request unwraps the data envelope', async (t) => {
  withWindow(t);
  mockFetch(t, Response.json({ data: { deleted: true } }));
  assert.deepEqual(await request('api/v1/remotes/x', { method: 'DELETE' }), { deleted: true });
});

test('request accepts an explicit null data payload', async (t) => {
  withWindow(t);
  mockFetch(t, Response.json({ data: null }));
  assert.equal(await request('api/v1/x'), null);
});

test('request treats 204 No Content as success', async (t) => {
  withWindow(t);
  mockFetch(t, new Response(null, { status: 204 }));
  assert.equal(await request('api/v1/x', { method: 'DELETE' }), undefined);
});

test('request rejects an HTML page served with HTTP 200', async (t) => {
  withWindow(t);
  mockFetch(t, new Response('<!doctype html><html><body>请登录</body></html>', {
    status: 200,
    headers: { 'Content-Type': 'text/html; charset=utf-8' },
  }));
  await assert.rejects(request('api/v1/remotes/x', { method: 'DELETE' }), (err) => {
    assert.equal(err.code, 'INVALID_RESPONSE');
    assert.match(err.message, /网页/);
    return true;
  });
});

test('request rejects an empty 200 body', async (t) => {
  withWindow(t);
  mockFetch(t, new Response('', { status: 200 }));
  await assert.rejects(request('api/v1/x'), { code: 'INVALID_RESPONSE' });
});

test('request rejects malformed JSON with HTTP 200', async (t) => {
  withWindow(t);
  mockFetch(t, new Response('{"data":', { status: 200, headers: { 'Content-Type': 'application/json' } }));
  await assert.rejects(request('api/v1/x'), { code: 'INVALID_RESPONSE' });
});

test('request rejects JSON that is not an API envelope', async (t) => {
  withWindow(t);
  for (const body of [[1, 2], 'ok', { ok: true }]) {
    mockFetch(t, Response.json(body));
    await assert.rejects(request('api/v1/x'), { code: 'INVALID_RESPONSE' });
    globalThis.fetch.mock.restore();
  }
});

test('request surfaces the API error message and code', async (t) => {
  withWindow(t);
  mockFetch(t, Response.json({ error: { code: 'REMOTE_IN_USE', message: '连接仍被任务使用' } }, { status: 409 }));
  await assert.rejects(request('api/v1/x'), { code: 'REMOTE_IN_USE', message: '连接仍被任务使用' });
});

test('request passes error data to onErrorData', async (t) => {
  withWindow(t);
  mockFetch(t, Response.json({ data: { token: 'rotated' }, error: { code: 'PROBE_FAILED', message: 'boom' } }, { status: 502 }));
  let seen;
  await assert.rejects(request('api/v1/x', undefined, (data) => { seen = data; }), { code: 'PROBE_FAILED' });
  assert.deepEqual(seen, { token: 'rotated' });
});

test('request falls back to the HTTP status for non-JSON error bodies', async (t) => {
  withWindow(t);
  mockFetch(t, new Response('Bad Gateway', { status: 502, headers: { 'Content-Type': 'text/plain' } }));
  await assert.rejects(request('api/v1/x'), { message: 'HTTP 502' });
});

test('readDownloadResponse returns the blob for the expected content type', async () => {
  const blob = await readDownloadResponse(
    new Response('PK', { headers: { 'Content-Type': 'application/zip' } }),
    ['application/zip'],
  );
  assert.equal(await blob.text(), 'PK');
});

test('readDownloadResponse rejects an HTML page served with HTTP 200', async () => {
  await assert.rejects(
    readDownloadResponse(
      new Response('<html>login</html>', { headers: { 'Content-Type': 'text/html' } }),
      ['application/zip'],
    ),
    { code: 'INVALID_RESPONSE' },
  );
});

test('readDownloadResponse uses the API error message on failure', async () => {
  await assert.rejects(
    readDownloadResponse(Response.json({ error: { code: 'BAD_PASSWORD', message: '管理员密码错误' } }, { status: 403 }), [
      'application/json',
    ]),
    { code: 'BAD_PASSWORD', message: '管理员密码错误' },
  );
});
