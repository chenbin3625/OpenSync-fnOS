import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createBrowserHarness, makeRemote, makeTask, waitForRender } from './browser-harness.mjs';

const { setup } = createBrowserHarness('tests/regression-fixture.tsx', 'regressionFixture');

test('1. GlobalSettingsModal preserves unsaved edits across refetches and cancels stale queries on save', async (t) => {
  let serverSettings = { bandwidth_up_kbps: 100, bandwidth_down_kbps: 200 };
  let settingsGets = 0;
  const page = await setup(t, (req, path) => {
    if (path.endsWith('/settings')) {
      if (req.method() === 'PUT') {
        serverSettings = req.postDataJSON();
        return { json: { data: serverSettings } };
      }
      settingsGets += 1;
      return { json: { data: serverSettings } };
    }
  });

  await page.evaluate(() => window.show('globalSettings', { visible: true }));
  const upInput = page.locator('.semi-input-number input').first();
  await page.waitForFunction(() => document.querySelector('.semi-input-number input')?.value === '100');

  await upInput.fill('2048');
  await upInput.blur();
  await page.getByText('有未保存的更改', { exact: true }).waitFor();

  // Trigger a background refetch returning different server values
  serverSettings = { bandwidth_up_kbps: 512, bandwidth_down_kbps: 200 };
  const beforeGets = settingsGets;
  await page.evaluate(() => window.client.invalidateQueries({ queryKey: ['settings'] }));
  await page.waitForFunction(() => window.client.getQueryData(['settings'])?.bandwidth_up_kbps === 512);
  assert.ok(settingsGets > beforeGets);

  // Unsaved user edit must survive background refetch
  assert.equal(await upInput.inputValue(), '2048');

  // Save updates cache cleanly
  await page.getByRole('button', { name: '保存设置' }).click();
  await page.waitForFunction(() => window.client.getQueryData(['settings'])?.bandwidth_up_kbps === 2048);
  assert.equal(await page.evaluate(() => window.counters.savedCalls), 1);
});

const NOTIFICATION_PROVIDERS = [
  {
    type: 'dingtalk',
    name: '钉钉机器人',
    category: 'im',
    description: '通过钉钉群自定义机器人发送通知',
    supports_proxy: true,
    default_proxy_mode: 'direct',
    fields: [
      { key: 'webhook_url', label: 'Webhook 地址', input_type: 'url', secret: false, required: true, placeholder: 'https://oapi.dingtalk.com/robot/send?access_token=...', group: 'basic' },
      { key: 'secret', label: '加签密钥', input_type: 'password', secret: true, required: false, group: 'security' },
      { key: 'keyword', label: '自定义关键词', input_type: 'text', secret: false, required: false, group: 'security' },
      {
        key: 'msg_type',
        label: '消息格式',
        input_type: 'select',
        secret: false,
        required: false,
        default_value: 'markdown',
        options: [
          { label: 'Markdown', value: 'markdown' },
          { label: '纯文本', value: 'text' },
        ],
        group: 'advanced',
      },
    ],
  },
  {
    type: 'telegram',
    name: 'Telegram',
    category: 'push',
    description: '通过 Telegram Bot API 发送通知',
    supports_proxy: true,
    default_proxy_mode: 'inherit',
    fields: [
      { key: 'bot_token', label: 'Bot Token', input_type: 'password', secret: true, required: true, group: 'basic' },
      { key: 'chat_id', label: 'Chat ID', input_type: 'text', secret: false, required: true, group: 'basic' },
      { key: 'api_base_url', label: 'API 基础地址', input_type: 'url', secret: false, required: false, group: 'advanced' },
    ],
  },
  {
    type: 'webhook',
    name: 'Webhook',
    category: 'webhook',
    description: '发送 JSON 请求到自定义 Webhook 地址',
    supports_proxy: true,
    default_proxy_mode: 'inherit',
    fields: [
      { key: 'url', label: 'Webhook 地址', input_type: 'url', secret: false, required: true, group: 'basic' },
      {
        key: 'method',
        label: '请求方法',
        input_type: 'select',
        secret: false,
        required: false,
        default_value: 'POST',
        options: [
          { label: 'POST', value: 'POST' },
          { label: 'PUT', value: 'PUT' },
        ],
        group: 'advanced',
      },
      { key: 'signing_secret', label: '签名密钥', input_type: 'password', secret: true, required: false, group: 'security' },
      { key: 'auth_header', label: '认证请求头', input_type: 'password', secret: true, required: false, group: 'security' },
    ],
  },
];

test('2. GlobalSettingsModal keeps NotificationSettingsPanel edits across tabs and guards footer & close', async (t) => {
  const saveGate = Promise.withResolvers();
  let savedNotifications = { enabled: false, events: {} };
  let settingsPuts = 0;
  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/settings')) {
      if (req.method() === 'PUT') settingsPuts += 1;
      return { json: { data: { bandwidth_up_kbps: 0 } } };
    }
    if (path.endsWith('/notification-providers')) {
      return { json: { data: NOTIFICATION_PROVIDERS } };
    }
    if (path.endsWith('/notification-channels')) {
      return { json: { data: [] } };
    }
    if (path.endsWith('/notification-deliveries')) {
      return { json: { data: [] } };
    }
    if (path.endsWith('/notification-settings')) {
      if (req.method() === 'PUT') {
        await saveGate.promise;
        savedNotifications = req.postDataJSON();
      }
      return { json: { data: savedNotifications } };
    }
  });

  await page.evaluate(() => window.show('globalSettings', { visible: true }));
  await page.getByRole('tab', { name: '通知' }).click();
  const notifSwitch = page.getByLabel('启用站外通知');
  await notifSwitch.waitFor();

  // Global "保存设置" footer button must be hidden on notifications tab
  assert.equal(await page.getByRole('button', { name: '保存设置' }).count(), 0);

  await notifSwitch.click();
  assert.equal(await notifSwitch.getAttribute('aria-checked'), 'true');
  await page.getByText('通知有未保存的更改', { exact: true }).waitFor();

  // Switch away to bandwidth tab and back: notification draft must be preserved
  await page.getByRole('tab', { name: '带宽限速' }).click();
  await page.getByRole('tab', { name: '通知' }).click();
  assert.equal(await notifSwitch.getAttribute('aria-checked'), 'true');

  // Clicking cancel while notification edits are dirty prompts confirmation
  await page.getByRole('button', { name: '取消' }).click();
  await page.getByText('放弃未保存的更改？').waitFor();
  await page.getByRole('button', { name: '继续编辑' }).click();
  assert.equal(await page.evaluate(() => window.counters.cancelCalls), 0);

  // Start saving notifications: cancel button must be disabled while saving
  await page.getByRole('button', { name: '保存通知设置' }).click();
  await page.waitForFunction(
    () => Array.from(document.querySelectorAll('button')).find((b) => b.textContent?.trim() === '取消')?.disabled === true,
  );
  assert.equal(await page.getByRole('button', { name: '取消' }).isDisabled(), true);

  saveGate.resolve();
  await page.waitForFunction(() => window.client.getQueryData(['notification-settings'])?.enabled === true);
  assert.equal(await page.getByRole('button', { name: '取消' }).isDisabled(), false);

  // After save completes (clean), cancel closes directly without confirmation
  await page.getByRole('button', { name: '取消' }).click();
  assert.equal(await page.evaluate(() => window.counters.cancelCalls), 1);
  assert.equal(settingsPuts, 0);
});

test('3. NotificationSettingsPanel v2 manages global dirty state, channel CRUD, draft test, secret clearing, and delivery actions', async (t) => {
  const draftTestPayloads = [];
  const createPayloads = [];
  const updatePayloads = [];
  const deletedIds = [];
  const retryPayloads = [];
  let clearDeliveriesCalls = 0;

  let channels = [];
  let deliveries = [
    {
      event_id: 'evt-1',
      channel: 'ch-legacy',
      channel_name: '旧推送渠道',
      phase: 'alert',
      event_type: 'remote_error',
      title: '云端连接异常告警',
      message: 'remote unreachable',
      due_at: 0,
      attempts: 3,
      last_error: 'HTTP 502 Bad Gateway',
      event_created_at: 1700000000,
    },
  ];

  const page = await setup(t, (req, path) => {
    const method = req.method();
    if (path.endsWith('/notification-providers')) {
      return { json: { data: NOTIFICATION_PROVIDERS } };
    }
    if (path.endsWith('/notification-settings')) {
      return {
        json: {
          data: {
            enabled: true,
            events: { task_error: false },
          },
        },
      };
    }
    if (path.endsWith('/notification-channels/test') && method === 'POST') {
      draftTestPayloads.push(req.postDataJSON());
      return { json: { data: { ok: true, channel: 'dingtalk', message: '钉钉测试消息已发送' } } };
    }
    if (path.endsWith('/notification-channels')) {
      if (method === 'POST') {
        const body = req.postDataJSON();
        createPayloads.push(body);
        const created = {
          id: 'ch-ding-1',
          name: body.name,
          type: body.type,
          enabled: body.enabled,
          config: body.config,
          secret_status: { secret: Boolean(body.secrets?.secret) },
          events: body.events,
          proxy_url: body.proxy_url,
          sort_order: 1,
          last_success_at: 0,
          last_error_at: 0,
          last_error: '',
          pending_count: 0,
          created_at: 1700000100,
          updated_at: 1700000100,
        };
        channels = [created];
        return { json: { data: created } };
      }
      return { json: { data: channels } };
    }
    if (path.includes('/notification-channels/')) {
      const id = decodeURIComponent(path.split('/notification-channels/')[1]);
      if (method === 'PUT') {
        const body = req.postDataJSON();
        updatePayloads.push({ id, body });
        const existing = channels.find((c) => c.id === id);
        const nextSecretStatus = { ...(existing?.secret_status ?? {}) };
        for (const key of body.clear_secrets ?? []) {
          nextSecretStatus[key] = false;
        }
        if (body.secrets) {
          for (const [key, value] of Object.entries(body.secrets)) {
            if (value) nextSecretStatus[key] = true;
          }
        }
        const updated = {
          ...existing,
          name: body.name,
          type: body.type,
          enabled: body.enabled,
          config: body.config,
          secret_status: nextSecretStatus,
          events: body.events,
          proxy_url: body.proxy_url,
          sort_order: body.sort_order ?? existing.sort_order,
          updated_at: 1700000200,
        };
        channels = channels.map((c) => (c.id === id ? updated : c));
        return { json: { data: updated } };
      }
      if (method === 'DELETE') {
        deletedIds.push(id);
        channels = channels.filter((c) => c.id !== id);
        return { json: { data: { deleted: true } } };
      }
    }
    if (path.endsWith('/notification-deliveries/retry') && method === 'POST') {
      retryPayloads.push(req.postDataJSON());
      return { json: { data: { retried: deliveries.length } } };
    }
    if (path.endsWith('/notification-deliveries')) {
      if (method === 'DELETE') {
        clearDeliveriesCalls += 1;
        const cleared = deliveries.length;
        deliveries = [];
        return { json: { data: { cleared } } };
      }
      return { json: { data: deliveries } };
    }
  });

  await page.evaluate(() => window.show('notifications'));
  const enabledSwitch = page.getByLabel('启用站外通知');
  const saveBtn = page.getByRole('button', { name: '保存通知设置' });
  await enabledSwitch.waitFor();

  // Global dirty tracking recomputes back to clean when reverted
  assert.equal(await saveBtn.isDisabled(), true);
  await enabledSwitch.click();
  assert.equal(await saveBtn.isDisabled(), false);
  await enabledSwitch.click();
  assert.equal(await saveBtn.isDisabled(), true);

  const taskErrorCheckbox = page.getByText('同步失败', { exact: true });
  await taskErrorCheckbox.click();
  assert.equal(await saveBtn.isDisabled(), false);
  await taskErrorCheckbox.click();
  assert.equal(await saveBtn.isDisabled(), true);

  // Add a new DingTalk channel and run draft test before saving
  await page.getByRole('button', { name: '添加推送渠道' }).click();
  const modal = page.getByRole('dialog');
  await modal.getByRole('button', { name: /钉钉机器人/ }).click();

  const webhookUrl = 'https://oapi.dingtalk.com/robot/send?access_token=test-token';
  await modal.getByLabel('Webhook 地址').fill(webhookUrl);
  await modal.getByLabel('加签密钥').fill('SEC-test');

  await modal.getByRole('button', { name: '发送测试消息' }).click();
  await modal.getByText('钉钉测试消息已发送', { exact: true }).waitFor();
  assert.equal(draftTestPayloads.length, 1);
  assert.deepEqual(draftTestPayloads[0], {
    type: 'dingtalk',
    config: { webhook_url: webhookUrl, keyword: '', msg_type: 'markdown' },
    secrets: { secret: 'SEC-test' },
    proxy_url: 'direct',
  });
  // Modal must remain open after draft test
  assert.equal(await modal.getByRole('button', { name: '添加渠道' }).isVisible(), true);

  const waitForDialogClosed = () =>
    page.waitForFunction(() =>
      Array.from(document.querySelectorAll('[role="dialog"]')).every((el) =>
        el.classList.contains('semi-modal-content-animate-hide'),
      ),
    );

  // Save channel and verify tags in channel list
  await modal.getByRole('button', { name: '添加渠道' }).click();
  await waitForDialogClosed();
  assert.equal(createPayloads.length, 1);
  assert.equal(createPayloads[0].type, 'dingtalk');
  assert.equal(createPayloads[0].events, null);
  assert.equal(createPayloads[0].proxy_url, 'direct');
  assert.deepEqual(createPayloads[0].secrets, { secret: 'SEC-test' });

  await page.getByText('跟随全局', { exact: true }).waitFor();
  await page.getByText('直连', { exact: true }).waitFor();

  // Inline enable toggle sends PUT without secrets
  const channelSwitch = page.getByLabel('启用钉钉机器人');
  assert.equal(await channelSwitch.getAttribute('aria-checked'), 'true');
  await channelSwitch.click();
  await page.waitForFunction(
    () => document.querySelector('[aria-label="启用钉钉机器人"]')?.getAttribute('aria-checked') === 'false',
  );
  assert.equal(updatePayloads.length, 1);
  assert.equal(updatePayloads[0].id, 'ch-ding-1');
  assert.equal(updatePayloads[0].body.enabled, false);
  assert.equal('secrets' in updatePayloads[0].body, false);

  // Edit channel and clear optional saved secret
  await page.getByRole('button', { name: '编辑' }).click();
  const editModal = page.getByRole('dialog');
  await editModal.getByRole('button', { name: '清除已保存密钥' }).click();
  await editModal.getByText('保存后将清除已保存的密钥', { exact: true }).waitFor();
  await editModal.getByRole('button', { name: '保存渠道' }).click();
  await waitForDialogClosed();
  assert.equal(updatePayloads.length, 2);
  assert.deepEqual(updatePayloads[1].body.clear_secrets, ['secret']);
  assert.equal('secrets' in updatePayloads[1].body, false);

  // Delete channel via confirm modal
  await page.getByRole('button', { name: '删除' }).click();
  const confirmDialog = page.getByRole('dialog').filter({ hasText: '删除推送渠道' });
  await confirmDialog.waitFor();
  await confirmDialog.getByRole('button', { name: '删除' }).click();
  await page.getByText('尚未配置站外推送渠道', { exact: true }).waitFor();
  assert.deepEqual(deletedIds, ['ch-ding-1']);

  // Failed delivery retry and clear actions
  await page.getByText('云端连接异常告警', { exact: true }).waitFor();
  await page.getByText('HTTP 502 Bad Gateway', { exact: true }).waitFor();
  await page.getByRole('button', { name: '全部重试' }).click();
  await page.getByText('已重新入队 1 条投递', { exact: true }).waitFor();
  await page.getByRole('button', { name: '清除记录' }).click();
  await page.getByText('待重试与失败投递', { exact: true }).waitFor({ state: 'detached' });
  assert.deepEqual(retryPayloads, [{}]);
  assert.equal(clearDeliveriesCalls, 1);
});

test('4. ConnectionSettingsTab keeps partial edits and preserves concurrent unedited remote updates', async (t) => {
  const savedPayloads = [];
  const page = await setup(t, (req, path) => {
    if (req.method() === 'PUT' && path.endsWith('/remotes/a')) {
      const body = req.postDataJSON();
      savedPayloads.push(body);
      return { json: { data: makeRemote('a', body) } };
    }
  });

  await page.evaluate(() => window.show('settings', {
    id: 'a',
    remote: { name: 'alpha', proxy_url: '', rate_limit_qps: 0, bandwidth_up_kbps: 0 },
  }));

  const nameInput = page.getByPlaceholder(/OneDrive 家庭备份/);
  await nameInput.fill('alpha-edited');

  // Simulate concurrent update to unedited fields (e.g., from ReauthRemoteModal)
  await page.evaluate(() => window.show('settings', {
    id: 'a',
    remote: { name: 'alpha', proxy_url: 'direct', rate_limit_qps: 5, bandwidth_up_kbps: 1024 },
  }));

  assert.equal(await nameInput.inputValue(), 'alpha-edited');
  await page.getByRole('button', { name: '保存' }).click();
  await page.waitForFunction(() => window.counters.savedCalls === 1);

  assert.equal(savedPayloads.length, 1);
  assert.equal(savedPayloads[0].name, 'alpha-edited');
  assert.equal(savedPayloads[0].proxy_url, 'direct');
  assert.equal(savedPayloads[0].rate_limit_qps, 5);
  assert.equal(savedPayloads[0].bandwidth_up_kbps, 1024);

  // Verify proxyMode + proxyUrl are preserved together as one unit when another field updates
  await page.evaluate(() => window.show('settings', {
    id: 'a',
    remote: { name: 'alpha-edited', proxy_url: 'direct', rate_limit_qps: 5, bandwidth_up_kbps: 1024 },
  }));
  await page.getByText('自定义代理', { exact: true }).click();
  const proxyInput = page.getByPlaceholder(/127\.0\.0\.1:7890/);
  await proxyInput.fill('http://127.0.0.1:7890');

  // Concurrent remote update changes proxy_url and bandwidth_up_kbps
  await page.evaluate(() => window.show('settings', {
    id: 'a',
    remote: { name: 'alpha-edited', proxy_url: '', rate_limit_qps: 5, bandwidth_up_kbps: 2048 },
  }));
  assert.equal(await proxyInput.inputValue(), 'http://127.0.0.1:7890');
  await page.getByRole('button', { name: '保存' }).click();
  await page.waitForFunction(() => window.counters.savedCalls === 2);

  assert.equal(savedPayloads[1].proxy_url, 'http://127.0.0.1:7890');
  assert.equal(savedPayloads[1].bandwidth_up_kbps, 2048);
});

test('5. App deleting selected connection optimistically updates caches/selection and refreshAll invalidates sync-runs', async (t) => {
  let remotes = [makeRemote('a'), makeRemote('b')];
  let tasks = [makeTask('ta', 'a'), makeTask('tb', 'b')];
  let deleted = false;
  let runsFetches = 0;
  let settingsInvalidated = 0;
  const postDeleteRemotesGate = Promise.withResolvers();

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/remotes/a') && req.method() === 'DELETE') {
      deleted = true;
      remotes = [makeRemote('b')];
      tasks = [makeTask('tb', 'b')];
      return { json: { data: { deleted: true } } };
    }
    if (path.endsWith('/remotes')) {
      if (deleted) await postDeleteRemotesGate.promise;
      return { json: { data: remotes } };
    }
    if (path.endsWith('/tasks')) {
      if (deleted) await postDeleteRemotesGate.promise;
      return { json: { data: tasks } };
    }
    if (path.endsWith('/runs')) {
      runsFetches += 1;
      return { json: { data: [] } };
    }
    if (path.endsWith('/settings')) {
      if (req.method() === 'PUT') return { json: { data: req.postDataJSON() } };
      settingsInvalidated += 1;
      return { json: { data: { bandwidth_up_kbps: 0 } } };
    }
  });

  await page.evaluate(() => window.show('app'));
  await page.locator('.cs-conn-item-active').filter({ hasText: 'a' }).first().waitFor();

  // Delete connection a while holding the post-delete remotes/tasks refetch
  await page.getByLabel('移除连接').click();
  await page.getByRole('button', { name: '确认移除连接' }).click();

  try {
    await page.locator('.cs-conn-item-active').filter({ hasText: 'b' }).first().waitFor();
    const state = await page.evaluate(() => ({
      selected: sessionStorage.getItem('opensync-selected-remote'),
      remoteIds: (window.client.getQueryData(['remotes']) ?? []).map((r) => r.id),
      taskIds: (window.client.getQueryData(['tasks']) ?? []).map((task) => task.id),
    }));
    assert.equal(state.selected, 'b');
    assert.deepEqual(state.remoteIds, ['b']);
    assert.deepEqual(state.taskIds, ['tb']);
  } finally {
    postDeleteRemotesGate.resolve();
  }

  // Navigate to History -> Runs and verify refreshAll invalidates ['sync-runs']
  await page.getByRole('tab', { name: '历史记录' }).click();
  const initialRunsRes = page.waitForResponse((res) => new URL(res.url()).pathname.endsWith('/runs'));
  await page.getByText('执行批次', { exact: true }).click();
  await initialRunsRes;
  await waitForRender(page);
  const beforeRuns = runsFetches;
  const refreshedRunsRes = page.waitForResponse((res) => new URL(res.url()).pathname.endsWith('/runs'));
  await page.getByLabel('刷新').first().click();
  await refreshedRunsRes;
  assert.ok(runsFetches > beforeRuns, 'refreshAll should refetch sync-runs');

  // Verify App.tsx GlobalSettingsModal onSaved invalidates ['settings'] (not ['app-settings'])
  await page.getByRole('button', { name: '全局设置' }).click();
  await page.getByRole('button', { name: '保存设置' }).waitFor();
  const beforeSettings = settingsInvalidated;
  const settingsRefetch = page.waitForResponse(
    (res) => new URL(res.url()).pathname.endsWith('/settings') && res.request().method() === 'GET',
  );
  await page.getByRole('button', { name: '保存设置' }).click();
  await page.getByRole('button', { name: '保存设置' }).waitFor({ state: 'detached' });
  await settingsRefetch;
  assert.ok(settingsInvalidated > beforeSettings, 'GlobalSettingsModal onSaved should invalidate ["settings"]');
});

test('6. ConnectionHistoryTab tracks concurrent conflict resolutions in a Set and guards bulk ack', async (t) => {
  const c1Gate = Promise.withResolvers();
  const c2Gate = Promise.withResolvers();
  const ackAllGate = Promise.withResolvers();
  let c1Calls = 0;
  let c2Calls = 0;

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/conflicts/search')) {
      return {
        json: {
          data: {
            items: [
              { id: 'c1', task_id: 't1', status: 'open', rel_path: 'one.txt', conflict_type: 'modify_modify', created_at: 100 },
              { id: 'c2', task_id: 't1', status: 'open', rel_path: 'two.txt', conflict_type: 'modify_modify', created_at: 200 },
            ],
          },
        },
      };
    }
    if (path.endsWith('/conflicts/c1/resolve')) {
      c1Calls += 1;
      await c1Gate.promise;
      return { json: { data: { ok: true } } };
    }
    if (path.endsWith('/conflicts/c2/resolve')) {
      c2Calls += 1;
      await c2Gate.promise;
      return { json: { data: { ok: true } } };
    }
    if (path.endsWith('/conflicts/acknowledge-all')) {
      await ackAllGate.promise;
      return { json: { data: { acknowledged: 2 } } };
    }
  });

  await page.evaluate(() => window.show('history', { id: 'a' }));
  await page.getByText('one.txt').waitFor();
  await page.getByText('two.txt').waitFor();

  const row1Ack = page.locator('tr', { hasText: 'one.txt' }).getByRole('button', { name: '确认' });
  const row2Ack = page.locator('tr', { hasText: 'two.txt' }).getByRole('button', { name: '确认' });

  // Start resolving c1
  await row1Ack.click();
  assert.equal(await row1Ack.isDisabled(), true);
  assert.equal(await row2Ack.isDisabled(), false);

  // Open bulk dropdown: "全部确认已知" must be disabled while c1 is resolving
  await page.getByRole('button', { name: '批量' }).click();
  const ackAllItem = page.getByRole('menuitem', { name: '全部确认已知' });
  await ackAllItem.waitFor();
  assert.equal(await ackAllItem.getAttribute('aria-disabled'), 'true');
  // Close dropdown
  await page.getByRole('button', { name: '批量' }).click();

  // Concurrently start resolving c2
  await row2Ack.click();
  assert.equal(await row1Ack.isDisabled(), true);
  assert.equal(await row2Ack.isDisabled(), true);

  // Resolve c1 only: c2 must remain disabled/loading!
  c1Gate.resolve();
  await page.waitForFunction(
    () => !document.querySelector('tr:nth-child(1) button.semi-button-primary')?.disabled,
  );
  assert.equal(await row2Ack.isDisabled(), true);
  assert.equal(c1Calls, 1);
  assert.equal(c2Calls, 1);

  // Finish c2
  c2Gate.resolve();
  await page.waitForFunction(
    () => !document.querySelector('tr:nth-child(2) button.semi-button-primary')?.disabled,
  );

  // Now trigger bulk ack-all and verify per-row buttons are disabled while ackingAll is true
  await page.getByRole('button', { name: '批量' }).click();
  await page.getByText('全部确认已知', { exact: true }).click();
  await page.getByRole('button', { name: '全部确认已知' }).click();

  try {
    await page.waitForFunction(
      () => Array.from(document.querySelectorAll('tbody button.semi-button-primary')).every((btn) => btn.disabled),
    );
    assert.equal(await row1Ack.isDisabled(), true);
    assert.equal(await row2Ack.isDisabled(), true);
  } finally {
    ackAllGate.resolve();
  }
});

test('7. TaskEditModal copy mode does not leak task.id or task.last_sync_at', async (t) => {
  const existingTask = makeTask('t1', 'a', {
    local_path: '/vol1/photos',
    remote_path: '/photos',
    last_sync_at: 1700000000,
    compression_enabled: true,
    compression_mode: 'gzip',
  });

  const page = await setup(t, (_, path) => {
    if (path.endsWith('/settings')) {
      return { json: { data: {} } };
    }
    if (path.includes('/remotes/a/browse')) {
      return { json: { data: { path: '/', entries: [{ name: 'photos', path: '/photos', is_dir: true }] } } };
    }
    if (path.endsWith('/folders')) {
      return {
        json: {
          data: {
            entries: [
              { name: 'photos', path: '/vol1/photos', is_root: false, readable: true },
              { name: 'docs', path: '/vol1/docs', is_root: false, readable: true },
            ],
          },
        },
      };
    }
    if (path.endsWith('/capabilities')) {
      return { json: { data: { items: [], recommendations: [] } } };
    }
  });

  await page.evaluate((task) => {
    window.show('taskEdit', { id: 'a', task, allTasks: [task] });
  }, existingTask);

  // In edit mode, compression switch & algorithm select are disabled because last_sync_at is set
  await page.getByRole('tab', { name: '任务设置' }).click();
  const compressionSwitch = page.locator('.cs-field', { hasText: '客户端压缩' }).locator('.semi-switch');
  assert.ok((await compressionSwitch.getAttribute('class'))?.includes('semi-switch-disabled'));

  // Enter copy mode
  await page.getByRole('button', { name: '复制任务' }).click();
  await page.getByText('新建同步任务 — a').waitFor();

  // Inline local FolderPickerModal must NOT exclude task.id (so /vol1/photos shows as occupied)
  await page.getByText('当前网盘已同步').waitFor();
  const localInput = page.locator('input[placeholder="请选择本地目录"]');
  await localInput.fill('/vol1/photos');
  await page.getByText(/已存在同步任务|目录重叠|路径冲突|已用于|已同步/).first().waitFor();

  // Enter a clean path and go to step 1 (任务设置)
  await localInput.fill('/vol1/docs');
  await page.getByRole('button', { name: '下一步' }).click();

  // In copy mode, compression switch and algorithm select must be enabled!
  const copyCompressionSwitch = page.locator('.cs-field', { hasText: '客户端压缩' }).locator('.semi-switch');
  assert.ok(!(await copyCompressionSwitch.getAttribute('class'))?.includes('semi-switch-disabled'));
  const algoSelect = page.locator('.cs-field', { hasText: '压缩算法' }).locator('.semi-select');
  assert.ok(!(await algoSelect.getAttribute('class'))?.includes('semi-select-disabled'));
});

test('8. ConfigBackupModal locks sheet & checkboxes while importing, preserves retry selection, resets on file switch, and guards session onDone', async (t) => {
  let importAttempts = 0;
  const secondImportGate = Promise.withResolvers();
  const exportGate = Promise.withResolvers();
  const importedPayloads = [];

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/config/import/preview')) {
      const payload = req.postDataJSON();
      if (payload.backup === 'file1') {
        return {
          json: {
            data: {
              has_settings: true,
              remotes: [makeRemote('r1')],
              tasks: [
                { source_id: 't1', status: 'ready', original_local_path: '/a', local_path: '/a', remote_path: '/a', mode: 'bidirectional' },
                { source_id: 't2', status: 'ready', original_local_path: '/b', local_path: '/b', remote_path: '/b', mode: 'bidirectional' },
              ],
            },
          },
        };
      }
      return {
        json: {
          data: {
            has_settings: false,
            remotes: [makeRemote('r2')],
            tasks: [
              { source_id: 't3', status: 'ready', original_local_path: '/c', local_path: '/c', remote_path: '/c', mode: 'bidirectional' },
            ],
          },
        },
      };
    }
    if (path.endsWith('/config/import')) {
      importAttempts += 1;
      const body = req.postDataJSON();
      importedPayloads.push(body);
      if (importAttempts === 1) {
        return { status: 500, json: { error: { message: 'temporary failure' } } };
      }
      if (importAttempts === 2) {
        await secondImportGate.promise;
      }
      return {
        json: {
          data: {
            remotes: [makeRemote('r1')],
            tasks: body.task_ids.map((id) => ({ source_id: id, status: 'ready' })),
            settings_imported: body.import_settings,
          },
        },
      };
    }
    if (path.endsWith('/config/export')) {
      await exportGate.promise;
      return {
        status: 200,
        headers: { 'Content-Disposition': 'attachment; filename="backup.osbak"' },
        contentType: 'application/octet-stream',
        body: 'encrypted-data',
      };
    }
  });

  await page.evaluate(() => window.show('backup', { visible: true, mode: 'import' }));
  const fileInput = page.locator('input[type="file"]');
  const passInput = page.getByPlaceholder('导出备份时设置的口令');
  const setFile = (name) =>
    fileInput.setInputFiles({ name: `${name}.osbak`, mimeType: 'application/json', buffer: Buffer.from(name) });

  // Preview file1 -> uncheck t2, check importSettings -> switch to file2 -> verify no stale selections leak
  await setFile('file1');
  await passInput.fill('secret1234');
  await page.getByRole('button', { name: '解密并检查' }).click();
  await page.getByText('/b', { exact: false }).waitFor();

  const settingsCheckbox = page.locator('.semi-checkbox', { hasText: '同时导入全局设置' }).locator('input[type="checkbox"]');
  await settingsCheckbox.click();
  assert.equal(await settingsCheckbox.isChecked(), true);

  // Switch file to file2: stale selection & importSettings must clear
  await setFile('file2');
  await page.getByRole('button', { name: '解密并检查' }).click();
  await page.getByText('/c', { exact: false }).waitFor();
  assert.equal(await page.getByText(/同时导入全局设置/).count(), 0);

  // Switch back to file1, uncheck t2, check importSettings, fail first import, then retry
  await setFile('file1');
  await page.getByRole('button', { name: '解密并检查' }).click();
  await page.getByText('/b', { exact: false }).waitFor();
  const taskCheckboxes = page.locator('.semi-list input[type="checkbox"]');
  await taskCheckboxes.nth(1).click(); // uncheck t2
  await page.getByText(/同时导入全局设置/).click(); // check importSettings

  const importBtn = page.getByRole('button', { name: /导入 1 个连接、1 个任务/ });
  await importBtn.click();
  await page.getByText('temporary failure').waitFor();

  // Retry after failure: selection must be preserved and locked while importing
  await importBtn.click();
  try {
    await page.waitForFunction(() => document.querySelectorAll('.semi-list input[type="checkbox"]')[0]?.disabled === true);
    assert.equal(await taskCheckboxes.nth(0).isDisabled(), true);
    assert.equal(await taskCheckboxes.nth(1).isDisabled(), true);
    assert.equal(await page.locator('.semi-checkbox', { hasText: '同时导入全局设置' }).locator('input[type="checkbox"]').isDisabled(), true);
    // SideSheet close button hidden & Escape does not cancel while busy
    assert.equal(await page.locator('.semi-sidesheet-close').count(), 0);
    await page.keyboard.press('Escape');
    assert.equal(await page.evaluate(() => window.counters.cancelCalls), 0);
  } finally {
    secondImportGate.resolve();
  }

  await page.waitForFunction(() => window.counters.cancelCalls === 1);
  assert.deepEqual(importedPayloads[1].task_ids, ['t1']);
  assert.equal(importedPayloads[1].import_settings, true);

  // Session-guarded onDone: close & reopen while export is in-flight must NOT close the new session
  await page.evaluate(() => {
    window.resetCounters();
    window.show('backup', { visible: true, mode: 'export' });
  });
  await page.getByPlaceholder('验证管理员身份').fill('adminpass');
  await page.getByPlaceholder(/至少 8 个字符/).fill('passphrase123');
  await page.getByPlaceholder('再次输入口令').fill('passphrase123');
  const exportReq = page.waitForRequest('**/config/export');
  await page.getByRole('button', { name: /导出加密备份/ }).click();
  const req = await exportReq;
  const exportDone = Promise.race([
    page.waitForResponse((res) => res.request() === req).then((r) => r.finished()),
    page.waitForEvent('requestfailed', (r) => r === req),
  ]);

  // Parent closes and reopens modal with a fresh session
  await page.evaluate(() => window.show('backup', { visible: false, mode: 'export' }));
  await page.waitForFunction(() => document.querySelectorAll('input[placeholder="验证管理员身份"]').length === 0);
  await page.evaluate(() => window.show('backup', { visible: true, mode: 'export' }));
  await page.getByPlaceholder('验证管理员身份').waitFor();
  exportGate.resolve();
  await exportDone;
  await waitForRender(page);
  assert.equal(await page.evaluate(() => window.counters.cancelCalls), 0);
});

test('9. ScheduleGrid7x24 survives background polls, resets on remote switch, and avoids spurious discard prompt after save', async (t) => {
  let remoteA = makeRemote('a', { schedule_enabled: false });
  const remoteB = makeRemote('b', { schedule_enabled: false });
  let holdNextRemotes = false;
  let remotesGate = null;

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/remotes/a') && req.method() === 'PUT') {
      const body = req.postDataJSON();
      remoteA = makeRemote('a', body);
      holdNextRemotes = true;
      remotesGate = Promise.withResolvers();
      return { json: { data: remoteA } };
    }
    if (path.endsWith('/remotes')) {
      if (holdNextRemotes && remotesGate) {
        await remotesGate.promise;
      }
      return { json: { data: [remoteA, remoteB] } };
    }
    if (path.endsWith('/tasks')) return { json: { data: [] } };
  });

  await page.evaluate(() => window.show('app'));
  await page.locator('.cs-conn-item-active').filter({ hasText: 'a' }).first().waitFor();
  await page.getByRole('tab', { name: '计划' }).click();

  // Enable schedule & apply night preset
  await page.getByText('计划未启用 · 当前全天候运行').waitFor();
  const scheduleSwitch = page.locator('.semi-card', { hasText: '仅夜间 00–07' }).getByRole('switch').first();
  await scheduleSwitch.click();
  await page.getByRole('button', { name: '仅夜间 00–07' }).click();
  await page.getByText('有未保存的更改', { exact: true }).waitFor();

  // Trigger background poll of ['remotes'] returning untouched remoteA
  const prevRemotesUpdate = await page.evaluate(
    () => window.client.getQueryState(['remotes'])?.dataUpdateCount ?? 0,
  );
  const remotesPollRes = page.waitForResponse((res) => new URL(res.url()).pathname.endsWith('/remotes'));
  await page.evaluate(() => window.client.invalidateQueries({ queryKey: ['remotes'] }));
  await remotesPollRes;
  await page.waitForFunction(
    (prev) => (window.client.getQueryState(['remotes'])?.dataUpdateCount ?? 0) > prev,
    prevRemotesUpdate,
  );
  assert.equal(await page.getByText('有未保存的更改', { exact: true }).isVisible(), true);
  assert.equal(await page.getByText('本周运行 49 / 168 小时').isVisible(), true);

  // Save schedule while holding the subsequent refreshAll() ['remotes'] refetch
  await page.getByRole('button', { name: '应用' }).click();
  await page.getByText('当前计划设置已生效').waitFor();

  try {
    // Immediately switch tab while refetch is still pending: NO discard modal should appear!
    await page.getByRole('tab', { name: '总览' }).click();
    await page.getByRole('tab', { name: '总览', selected: true }).waitFor();
    await waitForRender(page);
    assert.equal(await page.getByText('放弃未保存的更改？').count(), 0);
  } finally {
    holdNextRemotes = false;
    remotesGate?.resolve();
  }

  // Verify switching remote resets schedule grid via key={selectedRemote.id}
  await page.getByRole('tab', { name: '计划' }).click();
  await page.getByText('本周运行 49 / 168 小时').waitFor();
  await page.locator('.cs-conn-item').filter({ hasText: 'b' }).first().click();
  await page.getByText('计划未启用 · 当前全天候运行').waitFor();
});
