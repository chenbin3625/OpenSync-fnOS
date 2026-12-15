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
      lib: { entry: 'tests/bugfixes-fixture.tsx', formats: ['iife'], name: 'bugfixesFixture' },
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
    const url = new URL(req.url());
    const path = url.pathname;
    if (path === '/') return route.fulfill({ contentType: 'text/html', body: '<div id="root"></div>' });
    const response = await respond(req, path, url);
    if (response !== undefined) return route.fulfill(response);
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
    if (path.endsWith('/capabilities')) return route.fulfill({ json: { data: { driver: 'webdav', features: {} } } });
    if (path.endsWith('/folders')) {
      return route.fulfill({ json: { data: { path: '/vol1', entries: [{ name: 'photos', path: '/vol1/photos', is_dir: true }] } } });
    }
    if (path.endsWith('/config/auto-backup')) {
      return route.fulfill({
        json: { data: { enabled: false, path: '', interval_hours: 24, retain: 5, last_success_at: 0, last_export_at: 0, passphrase_configured: false, backups: [] } },
      });
    }
    await route.fulfill({ json: { data: [] } });
  });
  await page.goto('http://opensync.test/');
  await page.addScriptTag({ content: script });
  return page;
}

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

const makeAuditRun = (id, taskId, overrides = {}) => ({
  id,
  task_id: taskId,
  trigger_type: 'manual',
  status: 'success',
  total_files: 2,
  processed_files: 2,
  matched_files: 2,
  mismatch_files: 0,
  unverifiable_files: 0,
  skipped_files: 0,
  error_files: 0,
  local_hash_algo: 'sha256',
  audit_mode: 'full',
  sample_percent: 0,
  candidate_files: 0,
  conflict_files: 0,
  error_summary: '',
  started_at: 1700000000,
  finished_at: 1700000010,
  ...overrides,
});

test('1. TaskPlanModal renders real anchor with filtered CSV href, download attribute, and no nested button', async (t) => {
  const page = await setup(t, (_req, path) => {
    if (path.includes('/plans/plan-1')) {
      return {
        json: {
          data: {
            id: 'plan-1',
            created_at: 1700000000,
            summary: {
              total_operations: 1,
              delete_files: 0,
              delete_dirs: 0,
              transfer_files: 1,
              overwrite_files: 0,
              transfer_bytes: 128,
              unknown_transfers: 0,
              cleanup_bytes: 0,
              unknown_cleanup: 0,
            },
            items: [{ operation: 'upload', direction: 'to_remote', path: 'docs/report.pdf', entry_type: 'file', size: 128, size_known: true }],
            total: 1,
            has_more: false,
          },
        },
      };
    }
  });

  await page.evaluate(() => window.show('taskPlan', { taskId: 'task-1', planId: 'plan-1' }));
  const link = page.getByRole('link', { name: '导出 CSV' });
  await link.waitFor();

  const initialMeta = await link.evaluate((el) => ({
    tag: el.tagName,
    href: el.getAttribute('href'),
    hasDownload: el.hasAttribute('download'),
    nestedInteractive: el.querySelectorAll('button, a, input, select').length,
  }));
  assert.equal(initialMeta.tag, 'A');
  assert.equal(initialMeta.hasDownload, true);
  assert.equal(initialMeta.nestedInteractive, 0);
  assert.ok(initialMeta.href?.includes('/api/v1/tasks/task-1/plans/plan-1?'));
  assert.ok(initialMeta.href?.includes('format=csv'));

  // Update search filter and verify CSV href updates with exact filter params
  await page.getByLabel('搜索路径').fill('report.pdf');
  await page.waitForFunction(() => {
    const a = Array.from(document.querySelectorAll('a')).find((el) => el.textContent?.includes('导出 CSV'));
    return a?.getAttribute('href')?.includes('q=report.pdf');
  });
  const filteredHref = await link.getAttribute('href');
  assert.ok(filteredHref?.includes('q=report.pdf'));
  assert.ok(filteredHref?.includes('format=csv'));
});

test('2. Hash Audit modal: live task derivation, remote reset, items refetch, WS invalidation, and mutation task guard', async (t) => {
  let runStatus = 'running';
  let runProcessed = 1;
  let itemsFetches = 0;
  let runsFetches = 0;
  const startT1Gate = Promise.withResolvers();
  let t1AuditsFetchesAfterStart = 0;
  let startT1Resolved = false;

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/tasks/t1/audits')) {
      runsFetches += 1;
      if (startT1Resolved) t1AuditsFetchesAfterStart += 1;
      return {
        json: {
          data: [makeAuditRun('run-1', 't1', { status: runStatus, processed_files: runProcessed })],
        },
      };
    }
    if (path.endsWith('/tasks/t2/audits')) {
      return { json: { data: [makeAuditRun('run-t2', 't2', { status: 'success' })] } };
    }
    if (path.endsWith('/tasks/t1/audit') && req.method() === 'POST') {
      await startT1Gate.promise;
      startT1Resolved = true;
      return { json: { data: makeAuditRun('run-t1-new', 't1', { status: 'running', processed_files: 0 }) } };
    }
    if (path.endsWith('/audits/run-1/items')) {
      itemsFetches += 1;
      return {
        json: {
          data: {
            items: [
              { id: 1, run_id: 'run-1', rel_path: `file-${runProcessed}.txt`, status: 'match', size: 10 },
            ],
            total: 1,
          },
        },
      };
    }
    if (path.endsWith('/audits/run-t2/items')) {
      return {
        json: {
          data: {
            items: [{ id: 2, run_id: 'run-t2', rel_path: 'task2-file.txt', status: 'match', size: 20 }],
            total: 1,
          },
        },
      };
    }
    if (path.endsWith('/remotes')) {
      return { json: { data: [{ id: 'r1', name: 'r1', driver: 'webdav', config: {}, status: 'ready', proxy_url: '', crypt_enabled: false, rate_limit_qps: 0, last_error: '', created_at: 0, updated_at: 0 }] } };
    }
    if (path.endsWith('/tasks')) {
      return { json: { data: [makeTask('t1', 'r1')] } };
    }
  });

  // Part A: TaskListTab derives auditTask live & resets auditTaskId when remote.id changes
  const taskIdle = makeTask('t1', 'r1', { audit_running: false });
  const taskAuditing = makeTask('t1', 'r1', { audit_running: true });
  await page.evaluate((task) => {
    window.show('taskList', { id: 'r1', tasks: [task] });
  }, taskIdle);

  // Open audit history via dropdown menu
  await page.getByRole('button', { name: '更多' }).click();
  await page.getByText('校验历史', { exact: true }).click();
  await page.getByText('哈希校验历史').waitFor();
  await page.getByText('file-1.txt').waitFor();

  // Clicking "刷新" must refetch BOTH runsQuery and itemsQuery
  const beforeRuns = runsFetches;
  const beforeItems = itemsFetches;
  await page.getByRole('button', { name: '刷新' }).click();
  await page.waitForTimeout(150);
  assert.ok(runsFetches > beforeRuns, 'Refresh should refetch runsQuery');
  assert.ok(itemsFetches > beforeItems, 'Refresh should refetch itemsQuery');

  // When selected run progresses / completes, itemsQuery must automatically refetch
  runStatus = 'success';
  runProcessed = 2;
  await page.evaluate(() => window.client.invalidateQueries({ queryKey: ['audits', 't1'] }));
  await page.getByText('file-2.txt').waitFor();

  // Start button is enabled when run is success & task.audit_running is false
  const startBtn = page.getByRole('button', { name: '开始哈希校验' });
  assert.equal(await startBtn.isDisabled(), false);

  // Update tasks prop with audit_running: true -> button disables immediately (live derivation, not frozen snapshot!)
  await page.evaluate((task) => {
    window.show('taskList', { id: 'r1', tasks: [task] });
  }, taskAuditing);
  assert.equal(await startBtn.isDisabled(), true);

  // Switch remote.id to r2 and then back to r1 -> auditTaskId must have reset to null so modal stays closed
  await page.evaluate(() => {
    window.show('taskList', { id: 'r2', tasks: [] });
  });
  await page.waitForFunction(() => document.querySelectorAll('.semi-sidesheet-animation-mask_hide').length > 0);
  await page.evaluate((task) => {
    window.show('taskList', { id: 'r1', tasks: [task] });
  }, taskIdle);
  await page.waitForTimeout(100);
  assert.ok((await page.locator('.semi-sidesheet-animation-mask_hide').count()) > 0, 'Audit modal must remain closed after switching back to r1');
  assert.equal(await page.getByText('file-2.txt').count(), 0);

  // Part B: startMutation variables & currentTaskIdRef guard when switching tasks mid-flight
  await page.evaluate((t1) => {
    window.show('auditHistory', { visible: true, task: t1 });
  }, taskIdle);
  await page.getByText('file-2.txt').waitFor();

  await page.getByRole('button', { name: '开始哈希校验' }).click();
  const task2 = makeTask('t2', 'r1');
  await page.evaluate((t2) => {
    window.show('auditHistory', { visible: true, task: t2 });
  }, task2);
  await page.getByText('task2-file.txt').waitFor();

  // Resolve t1 start mutation after switching to t2
  startT1Gate.resolve();
  await page.waitForTimeout(150);
  // t2's view must remain on task2-file.txt (selectedRunId not clobbered by run-t1-new)
  assert.equal(await page.getByText('task2-file.txt').isVisible(), true);
  // And ['audits', 't1'] was invalidated (variables.taskId)
  const t1AuditState = await page.evaluate(() => window.client.getQueryState(['audits', 't1'])?.isInvalidated);
  assert.equal(t1AuditState, true);

  // Part C: App.tsx WS audit.state invalidates ['audit-items']
  await page.evaluate(() => {
    window.client.setQueryData(['audit-items', 'run-1', 'all', '', 0], { items: [], total: 0 });
    window.show('app');
  });
  await page.waitForTimeout(100);
  await page.evaluate(() => window.triggerAuditWSRevision());
  await page.waitForFunction(() => window.client.getQueryState(['audit-items', 'run-1', 'all', '', 0])?.isInvalidated === true);
});

test('3. CreateConnectionWizard blocks keyboard double-submit on Next and Finish', async (t) => {
  const createRemoteGate = Promise.withResolvers();
  const createTaskGate = Promise.withResolvers();
  let createRemoteCalls = 0;
  let createTaskCalls = 0;

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/remotes') && req.method() === 'POST') {
      createRemoteCalls += 1;
      await createRemoteGate.promise;
      return {
        json: {
          data: {
            id: 'draft-1',
            name: 'WebDAV',
            driver: 'webdav',
            config: { url: 'https://dav.example.com' },
            status: 'ready',
            proxy_url: '',
            crypt_enabled: false,
            rate_limit_qps: 0,
            last_error: '',
            created_at: 0,
            updated_at: 0,
          },
        },
      };
    }
    if (path.endsWith('/remotes/draft-1') && req.method() === 'PUT') {
      return {
        json: {
          data: {
            id: 'draft-1',
            name: 'WebDAV',
            driver: 'webdav',
            config: { url: 'https://dav.example.com' },
            status: 'ready',
            proxy_url: '',
            crypt_enabled: false,
            rate_limit_qps: 0,
            last_error: '',
            created_at: 0,
            updated_at: 0,
          },
        },
      };
    }
    if (path.endsWith('/tasks/precheck')) {
      return {
        json: {
          data: {
            applicable: true,
            driver_name: 'WebDAV',
            checked_paths: 0,
            incompatible_count: 0,
            unreadable_count: 0,
            items: [],
            remote_path_issues: [],
          },
        },
      };
    }
    if (path.endsWith('/tasks') && req.method() === 'POST') {
      createTaskCalls += 1;
      await createTaskGate.promise;
      return { json: { data: makeTask('created-task', 'draft-1') } };
    }
  });

  await page.evaluate(() => window.show('wizard', { visible: true, initialDriver: 'webdav' }));
  await page.getByPlaceholder('https://dav.example.com/remote.php/dav/files/user').fill('https://dav.example.com/dav');

  const nextBtn = page.getByRole('button', { name: '下一步' });
  await nextBtn.focus();
  await page.keyboard.press('Enter');
  await page.waitForFunction(() => {
    const b = Array.from(document.querySelectorAll('button')).find((el) => el.textContent?.trim() === '下一步');
    return b?.disabled === true;
  });
  await page.keyboard.press('Enter');
  await page.keyboard.press('Space');
  assert.equal(createRemoteCalls, 1);

  createRemoteGate.resolve();
  await page.getByText('同步方向 *').waitFor();

  // Move to Step 3 (summary)
  await page.getByRole('button', { name: '下一步' }).click();
  const finishBtn = page.getByRole('button', { name: '完成' });
  await page.waitForFunction(() => {
    const b = Array.from(document.querySelectorAll('button')).find((el) => el.textContent?.trim() === '完成');
    return b && !b.disabled;
  });

  const taskReq = page.waitForRequest((req) => new URL(req.url()).pathname.endsWith('/tasks') && req.method() === 'POST');
  await finishBtn.focus();
  await page.keyboard.press('Enter');
  await page.waitForFunction(() => {
    const b = Array.from(document.querySelectorAll('button')).find((el) => el.textContent?.trim() === '完成');
    return b?.disabled === true;
  });
  await page.keyboard.press('Enter');
  await page.keyboard.press('Space');
  await taskReq;
  await page.keyboard.press('Enter');
  await page.keyboard.press('Space');
  assert.equal(createTaskCalls, 1);

  createTaskGate.resolve();
  await page.waitForFunction(() => window.counters.createdCalls === 1);
  assert.equal(createRemoteCalls, 1);
  assert.equal(createTaskCalls, 1);
});

test('4. CreateConnectionWizard ignores stale OneDrive OAuth/Device responses and SFTP errors after switching', async (t) => {
  const odAuthGate = Promise.withResolvers();
  const odDeviceGate = Promise.withResolvers();
  const sftpGate = Promise.withResolvers();

  const page = await setup(t, async (_req, path) => {
    if (path.endsWith('/onedrive/auth/start')) {
      await odAuthGate.promise;
      return { status: 500, json: { error: { message: 'STALE_OD_AUTH_ERROR' } } };
    }
    if (path.endsWith('/onedrive/device/start')) {
      await odDeviceGate.promise;
      return {
        json: {
          data: {
            session_id: 'stale-dev-session',
            user_code: 'STALE-CODE-999',
            verification_uri: 'https://microsoft.com/devicelogin',
            interval: 5,
            expires_in: 600,
          },
        },
      };
    }
    if (path.endsWith('/sftp/hostkey')) {
      await sftpGate.promise;
      return { status: 500, json: { error: { message: 'STALE_SFTP_ERROR' } } };
    }
  });

  await page.evaluate(() => window.show('wizard', { visible: true, initialDriver: 'onedrive' }));
  await page.getByPlaceholder('应用程序(客户端) ID，如 xxxxxxxx-xxxx-...').fill('client-id-1');
  await page.getByRole('button', { name: '生成微软授权链接' }).click();

  // Switch to Device Code tab while OAuth start is in-flight
  await page.getByRole('tab', { name: '在线设备码（无需密钥）' }).click();
  odAuthGate.resolve();
  await page.waitForTimeout(150);
  assert.equal(await page.getByText('STALE_OD_AUTH_ERROR').count(), 0);

  // Start device code, then switch region to cn while in-flight
  await page.getByRole('button', { name: '获取设备码' }).click();
  await page.getByText('中国版 (21Vianet 世纪互联)').click();
  // Loading must reset immediately on region change
  const devBtn = page.getByRole('button', { name: '获取设备码' });
  assert.equal(await devBtn.isDisabled(), false);

  odDeviceGate.resolve();
  await page.waitForTimeout(150);
  assert.equal(await page.getByText('STALE-CODE-999').count(), 0);

  // SFTP stale error must be ignored after switching driver away
  await page.evaluate(() => window.show('wizard', { visible: true, initialDriver: 'sftp' }));
  await page.getByPlaceholder('例如：192.168.1.50 或 sftp.example.com').fill('10.0.0.1');
  await page.getByRole('button', { name: '获取主机公钥' }).click();

  // Navigate back to step 0 and switch driver to webdav
  await page.getByRole('button', { name: '上一步' }).click();
  await page.getByText('WebDAV', { exact: false }).first().click();
  sftpGate.resolve();
  await page.waitForTimeout(150);
  assert.equal(await page.getByText('STALE_SFTP_ERROR').count(), 0);
});

test('5. PikPak verify shows feedback/loading, preserves in-flight edits, and blocks cross-driver contamination', async (t) => {
  const pikpakGate = Promise.withResolvers();
  const guangyapanGate = Promise.withResolvers();
  let pikpakCalls = 0;

  const page = await setup(t, async (_req, path) => {
    if (path.endsWith('/pikpak/verify')) {
      pikpakCalls += 1;
      if (pikpakCalls === 1) {
        return { status: 400, json: { error: { message: 'PIKPAK_API_REJECTED' } } };
      }
      await pikpakGate.promise;
      return {
        json: {
          data: {
            access_token: 'verified-access-token',
            refresh_token: 'verified-refresh-token',
            device_id: 'a'.repeat(32),
          },
        },
      };
    }
    if (path.endsWith('/guangyapan/verify')) {
      await guangyapanGate.promise;
      return {
        json: {
          data: {
            valid: true,
            access_token: 'gyp-new-token',
          },
        },
      };
    }
  });

  await page.evaluate(() => window.show('wizard', { visible: true, initialDriver: 'pikpak' }));

  // 1. Validation error shows toast instead of unhandled rejection
  await page.getByRole('button', { name: '测试连接' }).click();
  await page.getByText(/请填写 PikPak Refresh Token/).waitFor();

  // 2. API error shows error toast and clears loading
  await page.getByPlaceholder('推荐填写 Refresh Token').fill('bad-refresh-token');
  await page.getByRole('button', { name: '测试连接' }).click();
  await page.getByText('PIKPAK_API_REJECTED').waitFor();

  // 3. In-flight verify shows loading/disabled and preserves edits made while in-flight
  const verifyBtn = page.getByRole('button', { name: '测试连接' });
  await verifyBtn.click();
  await page.waitForFunction(() => {
    const b = Array.from(document.querySelectorAll('button')).find((el) => el.textContent?.trim() === '测试连接');
    return b?.disabled === true;
  });

  const rootInput = page.getByPlaceholder('留空使用 PikPak 网盘根目录');
  await rootInput.fill('my-custom-root-folder');
  const concInput = page.locator('.semi-input-number input').first();
  await concInput.fill('9');
  await concInput.blur();

  pikpakGate.resolve();
  await page.getByText('PikPak 连接验证成功').first().waitFor();
  assert.equal(await verifyBtn.isDisabled(), false);
  // In-flight edits must survive verify patch!
  assert.equal(await rootInput.inputValue(), 'my-custom-root-folder');
  assert.equal(await concInput.inputValue(), '9');
  // Returned tokens and auto-generated device_id were applied
  assert.equal(await page.getByPlaceholder('没有 Refresh Token 时可临时填写').inputValue(), 'verified-access-token');
  assert.equal(await page.getByPlaceholder('32 个字符；留空自动生成并持久化').inputValue(), 'a'.repeat(32));

  // 4. Cross-driver contamination guard (GuangYaPan verify resolves after switching driver)
  await page.evaluate(() => window.show('wizard', { visible: true, initialDriver: 'guangyapan' }));
  await page.getByRole('tab', { name: 'Token 导入' }).click();
  await page.getByPlaceholder('粘贴光鸭云盘 Access Token').fill('gyp-initial-token');
  await page.getByRole('button', { name: '验证光鸭云盘凭据' }).click();

  await page.getByRole('button', { name: '上一步' }).click();
  await page.getByText('WebDAV', { exact: false }).first().click();
  await page.getByRole('button', { name: '下一步' }).click();

  guangyapanGate.resolve();
  await page.waitForTimeout(150);
  assert.equal(await page.getByText('光鸭云盘连接验证成功').count(), 0);
});

test('6. ReauthRemoteModal cancels pre-save connectivity test on Save and prevents duplicate Save', async (t) => {
  const preTestGate = Promise.withResolvers();
  const saveGate = Promise.withResolvers();
  let testCalls = 0;
  let updateCalls = 0;

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/remotes/r1/test') && req.method() === 'POST') {
      testCalls += 1;
      if (testCalls === 1) {
        await preTestGate.promise;
        return { json: { data: { ok: true, latency_ms: 5, message: 'STALE_PRE_SAVE_TEST' } } };
      }
      return { json: { data: { ok: false, latency_ms: 12, message: 'POST_SAVE_TEST_FAILED' } } };
    }
    if (path.endsWith('/remotes/r1') && req.method() === 'PUT') {
      updateCalls += 1;
      await saveGate.promise;
      return {
        json: {
          data: {
            id: 'r1',
            name: 'r1',
            driver: 'webdav',
            config: { url: 'https://dav.example.com/dav' },
            status: 'ready',
            proxy_url: '',
            crypt_enabled: false,
            rate_limit_qps: 0,
            last_error: '',
            created_at: 0,
            updated_at: 0,
          },
        },
      };
    }
  });

  await page.evaluate(() => window.show('reauth', { visible: true, id: 'r1' }));
  // Start pre-save connectivity test
  await page.getByRole('button', { name: '测试已保存配置' }).click();
  await page.waitForTimeout(50);

  // Trigger "保存并测试" while pre-save test is still in-flight
  const saveBtn = page.getByRole('button', { name: '保存更新' });
  const saveAndTestBtn = page.getByRole('button', { name: '保存并测试' });
  await saveAndTestBtn.focus();
  await page.keyboard.press('Enter');
  await page.waitForFunction(() => {
    const buttons = Array.from(document.querySelectorAll('button'));
    const a = buttons.find((el) => el.textContent?.trim() === '保存更新');
    const b = buttons.find((el) => el.textContent?.trim() === '保存并测试');
    return a?.disabled === true && b?.disabled === true;
  });

  // Duplicate Enter/Space must not trigger another PUT
  await page.keyboard.press('Enter');
  await page.keyboard.press('Space');
  assert.equal(updateCalls, 1);

  saveGate.resolve();
  await page.getByText('POST_SAVE_TEST_FAILED').first().waitFor();

  // Now resolve the stale pre-save test #1: it must NOT show stale banner or stale toast
  preTestGate.resolve();
  await page.waitForTimeout(150);
  assert.equal(await page.getByText('STALE_PRE_SAVE_TEST').count(), 0);
  assert.equal(await page.getByText('已保存凭据连通正常').count(), 0);
  assert.equal(await page.getByText('POST_SAVE_TEST_FAILED').first().isVisible(), true);
  assert.equal(updateCalls, 1);
});

test('7. TaskTransferSafetyModal clamps offset when restoring last item on page 2', async (t) => {
  let items = [
    { path: 'trash/1', original_path: '/vol1/t1/a.txt', size: 10, deleted_at: 1700000000, expires_at: 1700086400 },
    { path: 'trash/2', original_path: '/vol1/t1/b.txt', size: 20, deleted_at: 1700000000, expires_at: 1700086400 },
    { path: 'trash/3', original_path: '/vol1/t1/c.txt', size: 30, deleted_at: 1700000000, expires_at: 1700086400 },
  ];

  const page = await setup(t, (req, path, url) => {
    if (path.endsWith('/tasks/t1/trash') && req.method() === 'GET') {
      const offset = Number(url.searchParams.get('offset') ?? '0');
      const limit = 2;
      return {
        json: {
          data: {
            items: items.slice(offset, offset + limit),
            total: items.length,
            limit,
            offset,
          },
        },
      };
    }
    if (path.endsWith('/tasks/t1/trash/restore') && req.method() === 'POST') {
      const body = req.postDataJSON();
      const restoredPaths = new Set((body.items ?? []).map((entry) => entry.path));
      items = items.filter((entry) => !restoredPaths.has(entry.path));
      return {
        json: {
          data: (body.items ?? []).map((entry) => ({ path: entry.path, target: entry.original_path || '/vol1/t1/restored' })),
        },
      };
    }
  });

  await page.evaluate(() => window.show('transferSafety', { view: 'trash' }));
  await page.getByText('/vol1/t1/a.txt').waitFor();

  // Go to page 2
  await page.locator('.semi-page-item', { hasText: '2' }).click();
  await page.getByText('/vol1/t1/c.txt').waitFor();

  // Select and restore the sole item on page 2
  await page.getByText('/vol1/t1/c.txt').click();
  await page.getByRole('button', { name: '恢复选中的 1 个文件' }).click();

  // Modal must clamp offset from 2 -> 0 and render page 1 items instead of empty page 2
  await page.getByText('/vol1/t1/a.txt').waitFor();
  await page.getByText('/vol1/t1/b.txt').waitFor();
  assert.equal(await page.getByText('没有符合条件的回收站文件').count(), 0);
});

test('8. AutomaticBackupPanel clears dirty on revert and disables inputs while saving', async (t) => {
  const saveGate = Promise.withResolvers();
  let serverStatus = {
    enabled: true,
    path: '/vol1/backup',
    interval_hours: 24,
    retain: 5,
    last_success_at: 1700000000,
    last_export_at: 1700000000,
    passphrase_configured: true,
    changed_since_export: false,
    changed_since_backup: false,
    backups: [],
  };

  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/config/auto-backup')) {
      if (req.method() === 'PUT') {
        await saveGate.promise;
        const body = req.postDataJSON();
        serverStatus = {
          ...serverStatus,
          enabled: body.enabled,
          path: body.path,
          interval_hours: body.interval_hours,
          retain: body.retain,
        };
        return { json: { data: { saved: true } } };
      }
      return { json: { data: serverStatus } };
    }
  });

  await page.evaluate(() => window.show('autoBackup'));
  const enabledSwitch = page.getByLabel('启用自动加密备份');
  const intervalInput = page.getByLabel('备份周期');
  const retainInput = page.getByLabel('保留份数');
  const passInput = page.getByLabel('独立恢复口令');
  const confirmInput = page.getByLabel('确认恢复口令');
  const adminPassInput = page.getByLabel('fnOS 管理员密码');
  const pickDirBtn = page.getByRole('button', { name: '选择目录' });
  const saveBtn = page.getByRole('button', { name: '保存自动备份设置' });
  const runBtn = page.getByRole('button', { name: '立即备份' });

  await enabledSwitch.waitFor();
  await adminPassInput.fill('admin-secret');

  // Clean state: run enabled, save disabled
  assert.equal(await runBtn.isDisabled(), false);
  assert.equal(await saveBtn.isDisabled(), true);

  // Toggle switch off and back on -> dirty clears and 立即备份 is re-enabled
  await enabledSwitch.click();
  assert.equal(await runBtn.isDisabled(), true);
  assert.equal(await saveBtn.isDisabled(), false);
  await enabledSwitch.click();
  assert.equal(await runBtn.isDisabled(), false);
  assert.equal(await saveBtn.isDisabled(), true);

  // Change interval_hours and restore original value -> dirty clears
  await intervalInput.fill('12');
  await intervalInput.blur();
  assert.equal(await runBtn.isDisabled(), true);
  assert.equal(await saveBtn.isDisabled(), false);
  await intervalInput.fill('24');
  await intervalInput.blur();
  assert.equal(await runBtn.isDisabled(), false);
  assert.equal(await saveBtn.isDisabled(), true);

  // Change interval_hours to 12 and save: all form inputs must be disabled while saving
  await intervalInput.fill('12');
  await intervalInput.blur();
  await saveBtn.click();

  try {
    await page.waitForFunction(() => document.querySelector('input[aria-label="备份周期"]')?.disabled === true);
    assert.equal(await intervalInput.isDisabled(), true);
    assert.equal(await retainInput.isDisabled(), true);
    assert.equal(await passInput.isDisabled(), true);
    assert.equal(await confirmInput.isDisabled(), true);
    assert.equal(await adminPassInput.isDisabled(), true);
    assert.equal(await pickDirBtn.isDisabled(), true);
    assert.equal(await enabledSwitch.getAttribute('aria-disabled'), 'true');
  } finally {
    saveGate.resolve();
  }

  await page.getByText('自动备份设置已保存').waitFor();
  assert.equal(await intervalInput.isDisabled(), false);
  assert.equal(await intervalInput.inputValue(), '12');
});
