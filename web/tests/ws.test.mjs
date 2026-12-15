import assert from 'node:assert/strict';
import { test } from 'node:test';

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

test('useWSStore ignores stale events from CLOSING socket, clears pending timers, and recovers from constructor errors', async (t) => {
  const prevWindow = globalThis.window;
  const prevWebSocket = globalThis.WebSocket;
  const scheduled = [];
  let nextTimerId = 1;
  const cleared = new Set();

  globalThis.window = {
    location: { protocol: 'http:', host: 'opensync.test', pathname: '/' },
  };
  globalThis.WebSocket = FakeWebSocket;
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
    if (prevWindow === undefined) delete globalThis.window;
    else globalThis.window = prevWindow;
    if (prevWebSocket === undefined) delete globalThis.WebSocket;
    else globalThis.WebSocket = prevWebSocket;
  });

  const { useWSStore } = await import(`../src/lib/ws.ts?case=${Date.now()}`);

  // 1. Initial connect opens ws1, then transitions to CLOSING
  useWSStore.getState().connect();
  assert.equal(FakeWebSocket.instances.length, 1);
  const ws1 = FakeWebSocket.instances[0];
  ws1.readyState = FakeWebSocket.OPEN;
  ws1.onopen?.();
  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws1);

  // ws1 enters CLOSING (e.g. error/close in flight) before onclose fires
  ws1.readyState = FakeWebSocket.CLOSING;

  // connect() creates live ws2 while ws1 is still CLOSING
  useWSStore.getState().connect();
  assert.equal(FakeWebSocket.instances.length, 2);
  const ws2 = FakeWebSocket.instances[1];
  ws2.readyState = FakeWebSocket.OPEN;
  ws2.onopen?.();
  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws2);

  // Stale events from ws1 must be completely ignored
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

  // 2. Live ws2 closes -> schedules reconnect timer; manual connect() clears it
  ws2.readyState = FakeWebSocket.CLOSED;
  ws2.onclose?.();
  assert.equal(useWSStore.getState().status, 'disconnected');
  assert.equal(useWSStore.getState().socket, null);
  assert.equal(scheduled.length, 1);
  const pendingTimerId = scheduled[0].id;
  assert.equal(scheduled[0].ms, 3000);

  useWSStore.getState().connect();
  assert.equal(cleared.has(pendingTimerId), true);
  assert.equal(FakeWebSocket.instances.length, 3);
  const ws3 = FakeWebSocket.instances[2];
  ws3.readyState = FakeWebSocket.CLOSED;
  ws3.onclose?.();
  const secondTimerId = scheduled[1].id;

  // 3. Synchronous WebSocket constructor throw transitions to disconnected & schedules retry
  FakeWebSocket.throwNext = true;
  useWSStore.getState().connect();
  assert.equal(cleared.has(secondTimerId), true);
  assert.equal(useWSStore.getState().status, 'disconnected');
  assert.equal(useWSStore.getState().socket, null);
  assert.equal(scheduled.length, 3);

  // Firing the scheduled reconnect timer succeeds and opens ws4
  scheduled[2].fn();
  assert.equal(FakeWebSocket.instances.length, 4);
  const ws4 = FakeWebSocket.instances[3];
  ws4.readyState = FakeWebSocket.OPEN;
  ws4.onopen?.();
  assert.equal(useWSStore.getState().status, 'connected');
  assert.equal(useWSStore.getState().socket, ws4);
});
