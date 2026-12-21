import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  CHANNEL_VISUAL_META,
  CRITICAL_EVENT_KEYS,
  EVENT_GROUPS,
  EVENT_KEYS,
  countEnabledEvents,
  formatProxyBadge,
  getChannelVisualMeta,
  isGlobalSettingsEqual,
  parseProxyMode,
  serializeProxyMode,
} from '../src/components/modals/NotificationChannelMeta.ts';

const EXPECTED_CHANNEL_TYPES = [
  'dingtalk',
  'feishu',
  'wecom',
  'wecom_app',
  'telegram',
  'bark',
  'serverchan',
  'pushplus',
  'gotify',
  'ntfy',
  'smtp',
  'webhook',
];

test('all 12 channel types have visual metadata and unknown types fall back gracefully', () => {
  assert.deepEqual(Object.keys(CHANNEL_VISUAL_META).sort(), [...EXPECTED_CHANNEL_TYPES].sort());
  for (const type of EXPECTED_CHANNEL_TYPES) {
    const meta = getChannelVisualMeta(type);
    assert.equal(typeof meta.short, 'string');
    assert.ok(meta.short.length > 0, `expected non-empty short for ${type}`);
    assert.equal(typeof meta.color, 'string');
    assert.ok(meta.color.length > 0, `expected non-empty color for ${type}`);
    assert.equal(typeof meta.bg, 'string');
    assert.ok(meta.bg.length > 0, `expected non-empty bg for ${type}`);
    assert.equal(typeof meta.tagColor, 'string');
    assert.ok(meta.tagColor.length > 0, `expected non-empty tagColor for ${type}`);
  }

  assert.deepEqual(getChannelVisualMeta('custom_bot'), {
    short: 'CU',
    color: '#475569',
    bg: 'rgba(71, 85, 105, 0.12)',
    tagColor: 'grey',
  });
  assert.deepEqual(getChannelVisualMeta('x'), {
    short: 'X',
    color: '#475569',
    bg: 'rgba(71, 85, 105, 0.12)',
    tagColor: 'grey',
  });
  assert.deepEqual(getChannelVisualMeta('   '), {
    short: 'CH',
    color: '#475569',
    bg: 'rgba(71, 85, 105, 0.12)',
    tagColor: 'grey',
  });
  assert.equal(getChannelVisualMeta('constructor').short, 'CO');
  assert.equal(getChannelVisualMeta('__proto__').tagColor, 'grey');
});

test('EVENT_GROUPS covers all EVENT_KEYS with no duplicates or missing keys', () => {
  const grouped = EVENT_GROUPS.flatMap((group) => group.keys);
  assert.equal(new Set(grouped).size, grouped.length, 'EVENT_GROUPS must not contain duplicates');
  assert.deepEqual([...grouped].sort(), [...EVENT_KEYS].sort());

  assert.equal(new Set(CRITICAL_EVENT_KEYS).size, CRITICAL_EVENT_KEYS.length);
  for (const key of CRITICAL_EVENT_KEYS) {
    assert.ok(EVENT_KEYS.includes(key), `critical event key ${key} must exist in EVENT_KEYS`);
  }
});

test('parseProxyMode and serializeProxyMode round-trip inherit, direct, and custom URLs', () => {
  assert.deepEqual(parseProxyMode(undefined), { mode: 'inherit', customUrl: '' });
  assert.deepEqual(parseProxyMode(''), { mode: 'inherit', customUrl: '' });
  assert.deepEqual(parseProxyMode('   '), { mode: 'inherit', customUrl: '' });
  assert.deepEqual(parseProxyMode('direct'), { mode: 'direct', customUrl: '' });
  assert.deepEqual(parseProxyMode('DIRECT'), { mode: 'direct', customUrl: '' });
  assert.deepEqual(parseProxyMode('  Direct  '), { mode: 'direct', customUrl: '' });
  assert.deepEqual(parseProxyMode('  http://127.0.0.1:7890  '), {
    mode: 'custom',
    customUrl: 'http://127.0.0.1:7890',
  });

  for (const raw of ['', 'direct', 'DIRECT', 'http://127.0.0.1:7890', 'socks5://127.0.0.1:1080']) {
    const parsed = parseProxyMode(raw);
    const serialized = serializeProxyMode(parsed.mode, parsed.customUrl);
    if (raw === 'DIRECT') {
      assert.equal(serialized, 'direct');
    } else {
      assert.equal(serialized, raw);
    }
    assert.deepEqual(parseProxyMode(serialized), parsed);
  }
  assert.equal(serializeProxyMode('custom', '  http://proxy.local:8080  '), 'http://proxy.local:8080');
});

test('formatProxyBadge handles unsupported proxy, direct, inherit, and custom URLs', () => {
  assert.deepEqual(formatProxyBadge('', false), { label: '直连 SMTP', color: 'grey' });
  assert.deepEqual(formatProxyBadge('http://127.0.0.1:7890', false), { label: '直连 SMTP', color: 'grey' });
  assert.deepEqual(formatProxyBadge('direct', true), { label: '直连', color: 'grey' });
  assert.deepEqual(formatProxyBadge('DIRECT', true), { label: '直连', color: 'grey' });
  assert.deepEqual(formatProxyBadge('', true), { label: '跟随全局代理', color: 'blue' });
  assert.deepEqual(formatProxyBadge(undefined, true), { label: '跟随全局代理', color: 'blue' });
  assert.deepEqual(formatProxyBadge('socks5://127.0.0.1:1080', true), { label: '自定义代理', color: 'violet' });
});

test('isGlobalSettingsEqual handles missing keys, false vs undefined, extra keys, and reverts', () => {
  assert.equal(
    isGlobalSettingsEqual({ enabled: true, events: {} }, { enabled: true, events: { task_error: false } }),
    true,
  );
  assert.equal(
    isGlobalSettingsEqual(
      { enabled: false, events: { task_error: undefined, capacity: false } },
      { enabled: false, events: {} },
    ),
    true,
  );
  assert.equal(
    isGlobalSettingsEqual({ enabled: true, events: {} }, { enabled: false, events: {} }),
    false,
  );
  assert.equal(
    isGlobalSettingsEqual(
      { enabled: true, events: { task_error: true } },
      { enabled: true, events: {} },
    ),
    false,
  );
  assert.equal(
    isGlobalSettingsEqual(
      { enabled: true, events: { extra_event: true } },
      { enabled: true, events: {} },
    ),
    false,
  );
  assert.equal(
    isGlobalSettingsEqual(
      { enabled: true, events: { extra_event: false } },
      { enabled: true, events: {} },
    ),
    true,
  );

  // Revert back to original state
  const base = { enabled: true, events: { task_error: true, daily_summary: false } };
  const toggled = { enabled: false, events: { ...base.events, task_error: false, daily_summary: true } };
  assert.equal(isGlobalSettingsEqual(toggled, base), false);
  const reverted = { enabled: true, events: { ...toggled.events, task_error: true, daily_summary: false } };
  assert.equal(isGlobalSettingsEqual(reverted, base), true);
});

test('countEnabledEvents counts only truthy values', () => {
  assert.equal(countEnabledEvents(null), 0);
  assert.equal(countEnabledEvents(undefined), 0);
  assert.equal(countEnabledEvents({}), 0);
  assert.equal(
    countEnabledEvents({ task_error: true, capacity: false, backup_failed: true, daily_summary: undefined }),
    2,
  );
});
