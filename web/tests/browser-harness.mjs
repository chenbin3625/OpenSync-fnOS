import assert from 'node:assert/strict';
import { after, before } from 'node:test';
import { build } from 'vite';
import { chromium } from 'playwright-core';

const DEFAULT_SYSTEM_INFO = {
  version: '1.0.0',
  uptime_sec: 100,
  os: 'linux',
  arch: 'amd64',
  go_version: 'go1.24',
  db: { file_size_bytes: 1024, journal_mode: 'wal', open_conflicts: 0 },
  fnos: { authorized_roots: ['/vol1'] },
};

const DEFAULT_AUTO_BACKUP = {
  enabled: false,
  path: '',
  interval_hours: 24,
  retain: 5,
  last_success_at: 0,
  last_export_at: 0,
  passphrase_configured: false,
  backups: [],
};

function defaultResponse(path) {
  if (path.endsWith('/system/health')) return { json: { data: { tasks: [] } } };
  if (path.endsWith('/system/pending')) return { json: { data: { items: [], count: 0 } } };
  if (path.endsWith('/system/info')) return { json: { data: DEFAULT_SYSTEM_INFO } };
  if (path.endsWith('/system/stats')) return { json: { data: {} } };
  if (path.endsWith('/system/update')) return { json: { data: { current_version: '1.0.0', has_update: false } } };
  if (path.endsWith('/file-categories')) return { json: { data: [] } };
  if (path.endsWith('/capabilities')) return { json: { data: { items: [], recommendations: [] } } };
  if (path.endsWith('/folders')) {
    return {
      json: {
        data: {
          entries: [{ name: 'photos', path: '/vol1/photos', is_root: false, readable: true }],
        },
      },
    };
  }
  if (path.endsWith('/conflicts/search')) return { json: { data: { items: [] } } };
  if (path.endsWith('/config/auto-backup')) return { json: { data: DEFAULT_AUTO_BACKUP } };
  return { json: { data: [] } };
}

export async function buildFixtureScript(entry, name = 'fixture') {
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
      lib: { entry, formats: ['iife'], name },
      rollupOptions: { output: { inlineDynamicImports: true } },
    },
  });
  return bundle[0].output.find((item) => item.type === 'chunk').code;
}

export async function launchChromium() {
  return chromium.launch();
}

export function createBrowserHarness(entry, name = 'fixture') {
  let browser;
  let script;

  before(async () => {
    script = await buildFixtureScript(entry, name);
    browser = await launchChromium();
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
      if (path === '/') {
        return route.fulfill({ contentType: 'text/html', body: '<div id="root"></div>' });
      }
      const response = await respond(req, path, url);
      if (response !== undefined) return route.fulfill(response);
      return route.fulfill(defaultResponse(path));
    });
    await page.goto('http://opensync.test/');
    await page.addScriptTag({ content: script });
    return page;
  }

  return { setup };
}

export async function waitForRender(page) {
  await page.evaluate(() => new Promise((resolve) => {
    requestAnimationFrame(() => requestAnimationFrame(resolve));
  }));
}

export function makeRemote(id = 'r1', overrides = {}) {
  return {
    id,
    name: overrides.name ?? id,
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
  };
}

export function makeTask(id = 't1', remoteId = 'r1', overrides = {}) {
  return {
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
  };
}
