import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mockWindow } from './test-env.mjs';

class FakeWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  static instances = [];
  static throwNext = false;

  constructor(url) {
    if (FakeWebSocket.throwNext) {
      FakeWebSocket.throwNext = false;
      throw new Error('WebSocket blocked');
    }
    this.url = url;
    this.readyState = FakeWebSocket.CONNECTING;
    this.onopen = null;
    this.onmessage = null;
    this.onclose = null;
    this.onerror = null;
    this.closeCalls = 0;
    FakeWebSocket.instances.push(this);
  }

  close() {
    this.closeCalls += 1;
    this.readyState = FakeWebSocket.CLOSING;
  }
}

async function flushMicrotasks() {
  for (let i = 0; i < 6; i += 1) {
    await Promise.resolve();
  }
}

test('useWSStore fetches tickets, ignores stale events from CLOSING socket, clears pending timers, and recovers from constructor errors', async (t) => {
  const prevWebSocket = globalThis.WebSocket;
  const prevFetch = globalThis.fetch;
  const scheduled = [];
  const fetchCalls = [];
  let nextTimerId = 1;
  let nextTicketId = 1;
  const cleared = new Set();

  mockWindow(t, { protocol: 'http:', host: 'opensync.test', pathname: '/app/opensync/' });
  globalThis.WebSocket = FakeWebSocket;
  globalThis.fetch = async (url, init) => {
    fetchCalls.push({ url: String(url), init });
    const ticket = `tkt-${nextTicketId++}`;
    return new Response(JSON.stringify({ data: { ticket, expires_in: 60 } }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  };
  FakeWebSocket.instances = [];
  FakeWebSocket.throwNext = false;

  t.mock.method(globalThis, 'setTimeout', (fn, ms) => {
    const id = nextTimerId++;
    scheduled.push({ id, fn, ms });
    return id;
  });
  t.mock.method(globalThis, 'clearTimeout', (id) => {
    cleared.add(id);
  });

  t.after(() => {
    if (prevWebSocket === undefined) delete globalThis.WebSocket;
    else globalThis.WebSocket = prevWebSocket;
    if (prevFetch === undefined) delete globalThis.fetch;
    else globalThis.fetch = prevFetch;
  });

  const { useWSStore } = await import(`../src/lib/ws.ts?case=${Date.now()}`);

  // 1. Initial connect fetches ticket under gateway prefix and opens ws1, then transitions to CLOSING
  useWSStore.getState().connect();
  await flushMicrotasks();
  assert.equal(fetchCalls.length, 1);
  assert.equal(fetchCalls[0].url, '/app/opensync/api/v1/ws/ticket');
  assert.equal(fetchCalls[0].init.method, 'POST');
  assert.equal(fetchCalls[0].init.credentials, 'same-origin');
  assert.equal(fetchCalls[0].init.cache, 'no-store');
  assert.equal(FakeWebSocket.instances.length, 1);
  const ws1 = FakeWebSocket.instances[0];
  assert.equal(ws1.url, 'ws://opensync.test/app/opensync/api/v1/ws?ticket=tkt-1');
  ws1.readyState = FakeWebSocket.OPEN;
  ws1.onopen?.();
  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws1);

  // ws1 enters CLOSING (e.g. error/close in flight) before onclose fires
  ws1.readyState = FakeWebSocket.CLOSING;

  // connect() starts a fresh ticket fetch while ws1 is still CLOSING; stale events during fetch are ignored
  useWSStore.getState().connect();
  assert.equal(useWSStore.getState().socket, null);
  assert.equal(useWSStore.getState().status, 'connecting');
  const beforeTaskRevDuringFetch = useWSStore.getState().taskStateRevision;
  const beforeScheduledDuringFetch = scheduled.length;
  ws1.onmessage?.({ data: JSON.stringify({ type: 'task.state', timestamp: Date.now(), payload: {} }) });
  ws1.onerror?.();
  ws1.onclose?.();
  assert.equal(useWSStore.getState().taskStateRevision, beforeTaskRevDuringFetch);
  assert.equal(scheduled.length, beforeScheduledDuringFetch);
  assert.equal(useWSStore.getState().status, 'connecting');

  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 2);
  const ws2 = FakeWebSocket.instances[1];
  assert.equal(ws2.url, 'ws://opensync.test/app/opensync/api/v1/ws?ticket=tkt-2');
  ws2.readyState = FakeWebSocket.OPEN;
  ws2.onopen?.();
  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws2);

  // Stale events from ws1 must still be completely ignored after ws2 connects
  const beforeTaskRev = useWSStore.getState().taskStateRevision;
  const beforeScheduledCount = scheduled.length;
  ws1.onmessage?.({ data: JSON.stringify({ type: 'task.state', timestamp: Date.now(), payload: {} }) });
  ws1.onerror?.();
  ws1.onclose?.();

  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws2);
  assert.equal(useWSStore.getState().taskStateRevision, beforeTaskRev);
  assert.equal(ws1.closeCalls, 0);
  assert.equal(scheduled.length, beforeScheduledCount);

  // 2. Live ws2 closes -> schedules reconnect timer; manual connect() clears it and fetches fresh ticket
  ws2.readyState = FakeWebSocket.CLOSED;
  ws2.onclose?.();
  assert.equal(useWSStore.getState().status, 'disconnected');
  assert.equal(useWSStore.getState().socket, null);
  assert.equal(scheduled.length, 1);
  const pendingTimerId = scheduled[0].id;
  assert.equal(scheduled[0].ms, 3000);

  useWSStore.getState().connect();
  assert.equal(cleared.has(pendingTimerId), true);
  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 3);
  const ws3 = FakeWebSocket.instances[2];
  assert.equal(ws3.url, 'ws://opensync.test/app/opensync/api/v1/ws?ticket=tkt-3');
  ws3.readyState = FakeWebSocket.CLOSED;
  ws3.onclose?.();
  const secondTimerId = scheduled[1].id;

  // 3. Synchronous WebSocket constructor throw transitions to disconnected & schedules retry
  FakeWebSocket.throwNext = true;
  useWSStore.getState().connect();
  assert.equal(cleared.has(secondTimerId), true);
  await flushMicrotasks();
  assert.equal(useWSStore.getState().status, 'disconnected');
  assert.equal(useWSStore.getState().socket, null);
  assert.equal(scheduled.length, 3);

  // Firing the scheduled reconnect timer succeeds and opens ws4 with a new ticket
  scheduled[2].fn();
  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 4);
  const ws4 = FakeWebSocket.instances[3];
  assert.equal(ws4.url, 'ws://opensync.test/app/opensync/api/v1/ws?ticket=tkt-5');
  ws4.readyState = FakeWebSocket.OPEN;
  ws4.onopen?.();
  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws4);

  // 4. transfer.snapshot parses scan_progress from an initially idle state (without pushing zero speed samples),
  // updates on subsequent pages, ignores empty task_id, and clears when omitted or empty.
  const speedLenBeforeScan = useWSStore.getState().speedHistory.length;
  ws4.onmessage?.({
    data: JSON.stringify({
      type: 'transfer.snapshot',
      timestamp: Date.now(),
      payload: {
        upload_bps: 0,
        download_bps: 0,
        transfers: [],
        task_progress: [],
        scan_progress: [
          {
            task_id: 'task-od',
            phase: 'delta_sync',
            message: '正在拉取云端增量变更（第 3 页，已扫描 600 项）',
            pages: 3,
            items: 600,
            updated_at: 1700000000000,
          },
          {
            task_id: '',
            phase: 'ignored',
          },
        ],
      },
    }),
  });
  assert.equal(useWSStore.getState().speedHistory.length, speedLenBeforeScan);
  assert.deepEqual(useWSStore.getState().transferSnapshot.scan_progress, [
    {
      task_id: 'task-od',
      phase: 'delta_sync',
      message: '正在拉取云端增量变更（第 3 页，已扫描 600 项）',
      pages: 3,
      dirs: undefined,
      items: 600,
      updated_at: 1700000000000,
    },
  ]);

  ws4.onmessage?.({
    data: JSON.stringify({
      type: 'transfer.snapshot',
      timestamp: Date.now(),
      payload: {
        upload_bps: 0,
        download_bps: 0,
        transfers: [],
        task_progress: [],
        scan_progress: [
          {
            task_id: 'task-od',
            phase: 'delta_sync',
            message: '正在拉取云端增量变更（第 4 页，已扫描 800 项）',
            pages: 4,
            items: 800,
            updated_at: 1700000001000,
          },
        ],
      },
    }),
  });
  assert.equal(useWSStore.getState().transferSnapshot.scan_progress[0].pages, 4);
  assert.equal(useWSStore.getState().transferSnapshot.scan_progress[0].items, 800);

  ws4.onmessage?.({
    data: JSON.stringify({
      type: 'transfer.snapshot',
      timestamp: Date.now(),
      payload: {
        upload_bps: 0,
        download_bps: 0,
        transfers: [],
        task_progress: [],
      },
    }),
  });
  assert.deepEqual(useWSStore.getState().transferSnapshot.scan_progress, []);
  useWSStore.getState().disconnect();
});

test('useWSStore falls back on ticket 404, retries on ticket failure, and aborts pending ticket on disconnect', async (t) => {
  const prevWebSocket = globalThis.WebSocket;
  const prevFetch = globalThis.fetch;
  const scheduled = [];
  let nextTimerId = 1;

  mockWindow(t, { protocol: 'http:', host: 'opensync.test', pathname: '/' });
  globalThis.WebSocket = FakeWebSocket;
  FakeWebSocket.instances = [];
  FakeWebSocket.throwNext = false;

  t.mock.method(globalThis, 'setTimeout', (fn, ms) => {
    const id = nextTimerId++;
    scheduled.push({ id, fn, ms });
    return id;
  });
  t.mock.method(globalThis, 'clearTimeout', () => {});

  t.after(() => {
    if (prevWebSocket === undefined) delete globalThis.WebSocket;
    else globalThis.WebSocket = prevWebSocket;
    if (prevFetch === undefined) delete globalThis.fetch;
    else globalThis.fetch = prevFetch;
  });

  const { useWSStore } = await import(`../src/lib/ws.ts?fallback=${Date.now()}`);

  // 1. 404 from /api/v1/ws/ticket falls back to ticketless ws URL.
  globalThis.fetch = async () => new Response('not found', { status: 404 });
  useWSStore.getState().connect();
  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 1);
  assert.equal(FakeWebSocket.instances[0].url, 'ws://opensync.test/api/v1/ws');
  useWSStore.getState().disconnect();

  // 2. 500 error sets disconnected and schedules reconnect.
  globalThis.fetch = async () => new Response('boom', { status: 500 });
  useWSStore.getState().connect();
  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 1);
  assert.equal(useWSStore.getState().status, 'disconnected');
  assert.equal(scheduled.length, 1);
  useWSStore.getState().disconnect();

  // 3. Network error sets disconnected and schedules reconnect.
  globalThis.fetch = async () => {
    throw new Error('network down');
  };
  useWSStore.getState().connect();
  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 1);
  assert.equal(useWSStore.getState().status, 'disconnected');
  assert.equal(scheduled.length, 2);
  useWSStore.getState().disconnect();

  // 4. disconnect() while ticket fetch is pending aborts it and never opens WebSocket.
  let resolveFetch;
  let aborted = false;
  globalThis.fetch = async (_url, init) => {
    init?.signal?.addEventListener('abort', () => {
      aborted = true;
    });
    return new Promise((resolve) => {
      resolveFetch = resolve;
    });
  };
  useWSStore.getState().connect();
  assert.equal(useWSStore.getState().status, 'connecting');
  useWSStore.getState().disconnect();
  assert.equal(aborted, true);
  assert.equal(useWSStore.getState().status, 'disconnected');
  resolveFetch(new Response(JSON.stringify({ data: { ticket: 'late-ticket' } }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  }));
  await flushMicrotasks();
  assert.equal(FakeWebSocket.instances.length, 1);
});
