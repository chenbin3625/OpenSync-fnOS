import assert from 'node:assert/strict';
import { before, after, test } from 'node:test';
import { build } from 'vite';
import { chromium } from 'playwright-core';

let browser, script;
before(async () => {
  const bundle = await build({
    configFile: false, logLevel: 'error',
    plugins: [{
      name: 'omit-help-content',
      enforce: 'pre',
      load(id) { if (id.endsWith('.md?raw')) return 'export default ""'; },
    }],
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false, minify: false,
      lib: { entry: 'tests/connection-fixture.tsx', formats: ['iife'], name: 'fixture' },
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
    const response = await respond(req, path);
    await route.fulfill(response ?? { json: { data: [] } });
  });
  await page.goto('http://opensync.test/');
  await page.addScriptTag({ content: script });
  return page;
}

const remote = (id) => ({ id, name: id, driver: 'webdav', config: {}, status: 'ready' });

test('connection refresh keeps unsaved edits and switching connections resets them', async (t) => {
  const page = await setup(t);
  await page.evaluate(() => window.show('settings'));
  const name = page.getByPlaceholder(/OneDrive 家庭备份/);
  await name.fill('draft');
  await page.evaluate(() => window.show('settings', 'a', 'refreshed'));
  await page.getByText('未保存', { exact: true }).first().waitFor();
  assert.equal(await name.inputValue(), 'draft');
  await page.evaluate(() => window.show('settings', 'b'));
  await page.waitForFunction(() => document.querySelector('input').value === 'b');
});

test('saving notifications refreshes the cache before reopening', async (t) => {
  const page = await setup(t, (req, path) => {
    if (path.endsWith('/notification-settings')) {
      return { json: { data: req.method() === 'PUT' ? req.postDataJSON() : { enabled: false, events: {}, channels: {} } } };
    }
  });
  await page.evaluate(() => window.show('notifications'));
  await page.getByLabel('启用站外通知').click();
  await page.getByText('保存通知设置', { exact: true }).click();
  await page.waitForFunction(() => window.client.getQueryData(['notification-settings'])?.enabled);
  await page.evaluate(() => window.show('none'));
  await page.getByLabel('启用站外通知').waitFor({ state: 'detached' });
  await page.evaluate(() => window.show('notifications'));
  assert.equal(await page.getByLabel('启用站外通知').getAttribute('aria-checked'), 'true');
});

test('conflicts refresh after resolution and never carry over on a failed switch', async (t) => {
  let file = 'first.txt';
  const page = await setup(t, (req, path) => {
    if (path.endsWith('/conflicts')) {
      if (req.url().includes('remote_id=b')) return { status: 500, json: { error: { message: 'offline' } } };
      return { json: { data: [{ id: '1', task_id: 'task', status: 'open', rel_path: file, conflict_type: 'modify_modify', created_at: 100 }] } };
    }
  });
  await page.evaluate(() => window.show('history'));
  await page.getByText('first.txt').first().waitFor();
  file = 'second.txt';
  await page.evaluate(() => window.client.invalidateQueries({ queryKey: ['conflicts'] }));
  await page.getByText('second.txt').first().waitFor();
  await page.evaluate(() => window.show('history', 'b'));
  await page.getByText(/加载同步冲突失败/).waitFor();
  assert.equal(await page.getByText('second.txt').count(), 0);
});

test('cold start waits for the connection list before replacing the saved selection', async (t) => {
  const loading = Promise.withResolvers();
  const page = await setup(t, async (_, path) => {
    if (path.endsWith('/remotes')) {
      await loading.promise;
      return { json: { data: [remote('a'), remote('b')] } };
    }
  });
  await page.evaluate(() => {
    sessionStorage.setItem('opensync-selected-remote', 'b');
    window.show('app');
  });
  await page.waitForFunction(() => window.client.isFetching({ queryKey: ['remotes'] }) > 0);
  loading.resolve();
  await page.getByText('b', { exact: true }).first().waitFor();
  assert.equal(await page.evaluate(() => sessionStorage.getItem('opensync-selected-remote')), 'b');
});

test('new connection stays selected while a refresh is pending', async (t) => {
  let created = false;
  const refresh = Promise.withResolvers();
  const page = await setup(t, async (req, path) => {
    if (path.endsWith('/folders')) return { json: { data: { entries: [] } } };
    if (!path.endsWith('/remotes')) return;
    if (req.method() === 'POST') {
      created = true;
      return { json: { data: remote('new-connection') } };
    }
    if (created) await refresh.promise;
    return { json: { data: created ? [remote('original'), remote('new-connection')] : [remote('original')] } };
  });
  await page.evaluate(() => window.show('app'));
  await page.getByLabel('创建新连接').first().click();
  await page.getByPlaceholder('搜索云提供商或协议...').fill('webdav');
  await page.getByText('WebDAV', { exact: true }).last().click();
  await page.getByText('下一步', { exact: true }).last().click();
  await page.getByPlaceholder(/dav.example.com/).fill('https://example.invalid');
  await page.getByText(/仅保存网盘连接/).click();
  await page.getByText('保存连接', { exact: true }).last().click();
  try {
    await page.locator('.cs-conn-item-active').filter({ hasText: 'new-connection' }).first().waitFor();
  } finally {
    refresh.resolve();
  }
  assert.equal(await page.evaluate(() => sessionStorage.getItem('opensync-selected-remote')), 'new-connection');
});

test('backup import waits for the current file, password and path preview', async (t) => {
  const pending = Promise.withResolvers();
  const imported = Promise.withResolvers();
  const page = await setup(t, async (req, path) => {
    if (!path.includes('/config/import')) return;
    const payload = req.postDataJSON();
    if (payload.backup === 'old') await pending.promise;
    if (path.endsWith('/import')) imported.resolve(payload);
    const mapped = payload.local_path_overrides.t;
    return { json: { data: {
      remotes: [remote(payload.backup)],
      tasks: [{ source_id: 't', status: mapped ? 'ready' : 'missing_path', original_local_path: '/old',
        local_path: mapped || '/old', remote_path: '/', mode: 'bidirectional' }],
    } } };
  });
  await page.evaluate(() => window.show('backup'));
  const file = page.locator('input[type="file"]');
  const select = (name) => file.setInputFiles({ name: name + '.osbak', mimeType: 'application/json', buffer: Buffer.from(name) });
  const pass = page.getByPlaceholder('导出备份时设置的口令');
  const check = page.getByText('解密并检查', { exact: true });
  const submit = page.getByRole('button', { name: /导入 1 个连接/ });
  await select('old');
  await pass.fill('first');
  const first = page.waitForRequest('**/import/preview');
  await check.click();
  await first;
  await select('new');
  await pass.fill('second');
  await check.click();
  await page.getByText('new', { exact: true }).waitFor();
  const oldResponse = page.waitForResponse('**/import/preview');
  pending.resolve();
  await oldResponse;
  const override = page.getByPlaceholder(/新的本地目录/);
  await override.fill('/new');
  assert.equal(await submit.isDisabled(), true);
  await page.getByText('重新检查', { exact: true }).click();
  await page.getByText(/导入 1 个连接、1 个任务/).first().waitFor();
  await override.fill('');
  assert.equal(await submit.isDisabled(), true);
  await override.fill('/final');
  await page.getByText('重新检查', { exact: true }).click();
  await submit.click();
  assert.deepEqual(await imported.promise, { backup: 'new', passphrase: 'second',
    task_ids: ['t'], local_path_overrides: { t: '/final' }, import_settings: false });
});

test('closing a draft after task creation requests only non-cascading deletion', async (t) => {
  const deleted = Promise.withResolvers();
  const page = await setup(t, (req, path) => {
    if (req.method() === 'POST' && path.endsWith('/remotes')) return { json: { data: remote('draft') } };
    if (req.method() === 'DELETE') {
      deleted.resolve(req.url());
      return { status: 409, json: { error: { code: 'REMOTE_IN_USE', message: 'in use' } } };
    }
    if (path.endsWith('/folders')) return { json: { data: { entries: [] } } };
  });
  await page.evaluate(() => window.show('wizard'));
  await page.getByPlaceholder(/dav.example.com/).fill('https://example.invalid');
  const created = page.waitForResponse((res) => res.request().method() === 'POST' && res.url().endsWith('/remotes'));
  await page.getByText('下一步', { exact: true }).last().click();
  await created;
  await page.waitForFunction(() => !document.querySelector('input[placeholder*="dav.example"]'));
  await page.evaluate(() => window.show('none'));
  await page.getByText(/已保留连接和任务/).waitFor();
  assert.equal(await deleted.promise, 'http://opensync.test/api/v1/remotes/draft');
});
