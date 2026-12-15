import assert from 'node:assert/strict';
import { before, after, test } from 'node:test';
import { build } from 'vite';
import { chromium } from 'playwright-core';

let browser, script;
before(async () => {
  const bundle = await build({
    configFile: false,
    logLevel: 'error',
    plugins: [{
      name: 'omit-help-content',
      enforce: 'pre',
      load(id) {
        if (id.endsWith('.md?raw')) return 'export default ""';
      },
    }],
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false,
      minify: false,
      lib: { entry: 'tests/regression-fixture.tsx', formats: ['iife'], name: 'regressionFixture' },
      rollupOptions: { output: { inlineDynamicImports: true } },
    },
  });
  script = bundle[0].output.find((item) => item.type === 'chunk').code;
  browser = await chromium.launch();
});
after(async () => browser?.close());

async function setup(t, respond = () => undefined) {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', (err) => errors.push(err.stack ?? err.message));
  t.after(async () => {
    await page.close();
    assert.deepEqual(errors, []);
  });
  await page.route('**/*', async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (path === '/') return route.fulfill({ contentType: 'text/html', body: '<div id="root"></div>' });
    if (path.endsWith('/system/health')) return route.fulfill({ json: { data: { tasks: [] } } });
    if (path.endsWith('/system/pending')) return route.fulfill({ json: { data: { items: [], count: 0 } } });
    if (path.endsWith('/system/info')) {
      return route.fulfill({
        json: {
          data: {
            version: '1.0.0',
            uptime_sec: 100,
            os: 'linux',
            arch: 'amd64',
            go_version: 'go1.24',
            db: { file_size_bytes: 1024, journal_mode: 'wal', open_conflicts: 0 },
            fnos: { authorized_roots: ['/vol1'] },
          },
        },
      });
    }
    if (path.endsWith('/system/stats')) return route.fulfill({ json: { data: {} } });
    if (path.endsWith('/system/update')) return route.fulfill({ json: { data: { current_version: '1.0.0', has_update: false } } });
    if (path.endsWith('/file-categories')) return route.fulfill({ json: { data: [] } });
    if (path.endsWith('/config/auto-backup')) {
      return route.fulfill({
        json: { data: { enabled: false, path: '', interval_hours: 24, retain: 5, last_success_at: 0, last_export_at: 0, passphrase_configured: false, backups: [] } },
      });
    }
    const response = await respond(req, path);
    await route.fulfill(response ?? { json: { data: [] } });
  });
  await page.goto('http://opensync.test/');
  await page.addScriptTag({ content: script });
  return page;
}

const makeRemote = (id, overrides = {}) => ({
  id,
  name: id,
  driver: 'webdav',
  config: {},
  status: 'ready',
  proxy_url: '',
  crypt_enabled: false,
  rate_limit_qps: 0,
  bandwidth_up_kbps: 0,
  bandwidth_down_kbps: 0,
  polling_interval_sec: 60,
  schedule_enabled: false,
  last_error: '',
  created_at: 0,
  updated_at: 0,
  ...overrides,
});

const makeTask = (id, remoteId, overrides = {}) => ({
  id,
  remote_id: remoteId,
  local_path: `/vol1/${id}`,
  remote_path: `/${id}`,
  mode: 'bidirectional',
  delete_policy: 'trash_local',
  conflict_policy: 'keep_both_rename_local',
  ignore_rules: [],
  watch_enabled: true,
  concurrency: 2,
  enabled: true,
  status: 'idle',
  created_at: 100,
  updated_at: 100,
  ...overrides,
});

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

test('2. GlobalSettingsModal keeps NotificationSettingsPanel edits across tabs and guards footer & close', async (t) => {
  const saveGate = Promise.withResolvers();
  let savedNotifications = { enabled: false, events: {}, channels: {} };
  let settingsPuts = 0;
  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/settings')) {
      if (req.method() === 'PUT') settingsPuts += 1;
      return { json: { data: { bandwidth_up_kbps: 0 } } };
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

test('3. NotificationSettingsPanel recomputes dirty when edits are reverted and re-enables test button', async (t) => {
  const page = await setup(t, (_, path) => {
    if (path.endsWith('/notification-settings')) {
      return {
        json: {
          data: {
            enabled: true,
            events: { task_error: false },
            channels: { webhook: { enabled: true, configured: true } },
          },
        },
      };
    }
  });

  await page.evaluate(() => window.show('notifications'));
  const enabledSwitch = page.getByLabel('启用站外通知');
  const testWebhookBtn = page.getByRole('button', { name: '发送测试通知' }).first();
  const saveBtn = page.getByRole('button', { name: '保存通知设置' });
  await enabledSwitch.waitFor();

  assert.equal(await testWebhookBtn.isDisabled(), false);
  assert.equal(await saveBtn.isDisabled(), true);

  // Toggle switch off and back on
  await enabledSwitch.click();
  assert.equal(await testWebhookBtn.isDisabled(), true);
  assert.equal(await saveBtn.isDisabled(), false);

  await enabledSwitch.click();
  assert.equal(await testWebhookBtn.isDisabled(), false);
  assert.equal(await saveBtn.isDisabled(), true);

  // Toggle event checkbox on and back off
  const taskErrorCheckbox = page.getByText('同步失败', { exact: true });
  await taskErrorCheckbox.click();
  assert.equal(await testWebhookBtn.isDisabled(), true);
  await taskErrorCheckbox.click();
  assert.equal(await testWebhookBtn.isDisabled(), false);

  // Type and clear webhook credential
  const webhookInput = page.getByLabel('Webhook 地址').first();
  await webhookInput.fill('https://example.invalid/hook');
  assert.equal(await testWebhookBtn.isDisabled(), true);
  await webhookInput.fill('');
  assert.equal(await testWebhookBtn.isDisabled(), false);
  assert.equal(await saveBtn.isDisabled(), true);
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
  await page.getByText('执行批次', { exact: true }).click();
  await page.waitForFunction(() => true);
  await page.waitForTimeout(100);
  const beforeRuns = runsFetches;
  await page.getByLabel('刷新').first().click();
  await page.waitForFunction(() => true);
  await page.waitForTimeout(100);
  assert.ok(runsFetches > beforeRuns, 'refreshAll should refetch sync-runs');

  // Verify App.tsx GlobalSettingsModal onSaved invalidates ['settings'] (not ['app-settings'])
  await page.getByRole('button', { name: '全局设置' }).click();
  await page.getByRole('button', { name: '保存设置' }).waitFor();
  const beforeSettings = settingsInvalidated;
  await page.getByRole('button', { name: '保存设置' }).click();
  await page.getByRole('button', { name: '保存设置' }).waitFor({ state: 'detached' });
  await page.waitForTimeout(100);
  assert.ok(settingsInvalidated > beforeSettings, 'GlobalSettingsModal onSaved should invalidate ["settings"]');
});

test('6. ConnectionHistoryTab tracks concurrent conflict resolutions in a Set and guards bulk ack', async (t) => {
  const c1Gate = Promise.withResolvers();
  const c2Gate = Promise.withResolvers();
  const ackAllGate = Promise.withResolvers();
  let c1Calls = 0;
  let c2Calls = 0;

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/conflicts')) {
      return {
        json: {
          data: [
            { id: 'c1', task_id: 't1', status: 'open', rel_path: 'one.txt', conflict_type: 'modify_modify', created_at: 100 },
            { id: 'c2', task_id: 't1', status: 'open', rel_path: 'two.txt', conflict_type: 'modify_modify', created_at: 200 },
          ],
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
            path: '/vol1',
            entries: [
              { name: 'photos', path: '/vol1/photos', is_dir: true },
              { name: 'docs', path: '/vol1/docs', is_dir: true },
            ],
          },
        },
      };
    }
    if (path.endsWith('/capabilities')) {
      return { json: { data: { driver: 'webdav', features: {} } } };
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
  await exportReq;

  // Parent closes and reopens modal with a fresh session
  await page.evaluate(() => window.show('backup', { visible: false, mode: 'export' }));
  await page.waitForFunction(() => document.querySelectorAll('input[placeholder="验证管理员身份"]').length === 0);
  await page.evaluate(() => window.show('backup', { visible: true, mode: 'export' }));
  await page.getByPlaceholder('验证管理员身份').waitFor();
  exportGate.resolve();
  await page.waitForTimeout(150);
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
  await page.evaluate(() => window.client.invalidateQueries({ queryKey: ['remotes'] }));
  await page.waitForTimeout(100);
  assert.equal(await page.getByText('有未保存的更改', { exact: true }).isVisible(), true);
  assert.equal(await page.getByText('本周运行 49 / 168 小时').isVisible(), true);

  // Save schedule while holding the subsequent refreshAll() ['remotes'] refetch
  await page.getByRole('button', { name: '应用' }).click();
  await page.getByText('当前计划设置已生效').waitFor();

  try {
    // Immediately switch tab while refetch is still pending: NO discard modal should appear!
    await page.getByRole('tab', { name: '总览' }).click();
    await page.waitForTimeout(100);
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
