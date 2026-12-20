import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Banner, Button, Card, Checkbox, Input, Space, Switch, Typography } from '@douyinfe/semi-ui';
import { operationsApi, type NotificationChannel, type NotificationSettings } from '../../lib/operationsApi';
import { notify } from '../../lib/notify';

const { Text } = Typography;

export interface NotificationSettingsState {
  dirty: boolean;
  saving: boolean;
}

export interface NotificationSettingsPanelProps {
  onStateChange?: (state: NotificationSettingsState) => void;
}

const eventLabels = {
  credential_expired: '认证失败', credential_expiring: '凭据临近到期', remote_error: '连接异常',
  task_error: '同步失败', circuit_open: '删除待确认', conflicts: '待处理冲突',
  capacity: '空间不足', stale_sync: '长期未成功', watch_degraded: '监听降级',
  backup_failed: '备份失败', daily_summary: '每日摘要',
};

const channelLabels = { webhook: 'Webhook', wecom: '企业微信机器人', smtp: 'SMTP 邮件' };

const EVENT_KEYS = Object.keys(eventLabels);
const CHANNEL_KEYS = Object.keys(channelLabels);

function isNotificationSettingsEqual(a: NotificationSettings, b: NotificationSettings): boolean {
  if (Boolean(a.enabled) !== Boolean(b.enabled)) return false;

  const eventKeys = new Set([...EVENT_KEYS, ...Object.keys(a.events ?? {}), ...Object.keys(b.events ?? {})]);
  for (const key of eventKeys) {
    if (Boolean(a.events?.[key]) !== Boolean(b.events?.[key])) return false;
  }

  const channelKeys = new Set([...CHANNEL_KEYS, ...Object.keys(a.channels ?? {}), ...Object.keys(b.channels ?? {})]);
  for (const key of channelKeys) {
    const ca = a.channels?.[key];
    const cb = b.channels?.[key];
    if (
      Boolean(ca?.enabled) !== Boolean(cb?.enabled) ||
      (ca?.credential ?? '') !== (cb?.credential ?? '') ||
      Boolean(ca?.configured) !== Boolean(cb?.configured) ||
      (ca?.sender ?? '') !== (cb?.sender ?? '') ||
      (ca?.recipient ?? '') !== (cb?.recipient ?? '') ||
      (ca?.address ?? '') !== (cb?.address ?? '') ||
      (ca?.username ?? '') !== (cb?.username ?? '')
    ) {
      return false;
    }
  }
  return true;
}

function NotificationForm({
  settings,
  onStateChange,
}: {
  settings: NotificationSettings;
  onStateChange?: (state: NotificationSettingsState) => void;
}) {
  const queryClient = useQueryClient();
  const [draft, setForm] = useState<NotificationSettings | null>(null);
  const form = draft ?? settings;
  const dirty = useMemo(
    () => draft !== null && !isNotificationSettingsEqual(draft, settings),
    [draft, settings],
  );
  const save = useMutation({
    mutationFn: operationsApi.saveNotificationSettings,
    onSuccess: async (saved, submitted) => {
      await queryClient.cancelQueries({ queryKey: ['notification-settings'], exact: true });
      queryClient.setQueryData(['notification-settings'], saved);
      setForm((current) => (current === submitted ? null : current));
      notify.success('通知设置已保存');
    },
    onError: (err) => notify.error(err.message),
  });
  const test = useMutation({
    mutationFn: operationsApi.testNotification,
    onSuccess: (result) => notify.success(result.message),
    onError: (err) => notify.error(err.message),
  });

  useEffect(() => {
    if (draft !== null && !dirty) {
      setForm(null);
    }
  }, [draft, dirty]);

  const onStateChangeRef = useRef(onStateChange);
  onStateChangeRef.current = onStateChange;

  useEffect(() => {
    onStateChangeRef.current?.({ dirty, saving: save.isPending });
  }, [dirty, save.isPending]);

  useEffect(
    () => () => {
      onStateChangeRef.current?.({ dirty: false, saving: false });
    },
    [],
  );

  const updateForm = (updater: (current: NotificationSettings) => NotificationSettings) => {
    setForm((previous) => {
      const current = previous ?? settings;
      const next = updater(current);
      return isNotificationSettingsEqual(next, settings) ? null : next;
    });
  };

  const updateChannel = (name: string, value: Partial<NotificationChannel>) => {
    updateForm((current) => ({
      ...current,
      channels: {
        ...current.channels,
        [name]: { ...(current.channels[name] ?? { enabled: false }), ...value },
      },
    }));
  };

  const saving = save.isPending;

  return (
    <Space vertical align="start" style={{ width: '100%' }}>
      <Space wrap>
        <Switch
          aria-label="启用站外通知"
          disabled={saving}
          checked={form.enabled}
          onChange={(enabled) => updateForm((current) => ({ ...current, enabled }))}
        />
        启用站外通知
      </Space>
      <Text type="secondary">应用内通知始终可用。站外消息只包含事件类型、数量和处理提示。</Text>
      <Space wrap>
        {Object.entries(eventLabels).map(([kind, label]) => (
          <Checkbox
            key={kind}
            disabled={saving}
            checked={form.events[kind] ?? false}
            onChange={(event) => {
              const checked = Boolean(event.target.checked);
              updateForm((current) => ({ ...current, events: { ...current.events, [kind]: checked } }));
            }}
          >
            {label}
          </Checkbox>
        ))}
      </Space>
      {Object.entries(channelLabels).map(([name, label]) => {
        const channel = form.channels[name];
        return (
          <Card key={name} title={label} style={{ width: '100%' }}>
            <Space vertical align="start" style={{ width: '100%' }}>
              <Space wrap>
                <Switch
                  aria-label={`启用${label}`}
                  disabled={saving}
                  checked={channel?.enabled ?? false}
                  onChange={(enabled) => updateChannel(name, { enabled })}
                />
                启用渠道
              </Space>
              {name === 'smtp' && (
                <>
                  <Input aria-label="SMTP 主机和端口" disabled={saving} placeholder="主机:端口（465 TLS，其他 STARTTLS）" value={channel?.address ?? ''} onChange={(address) => updateChannel(name, { address })} />
                  <Input aria-label="SMTP 用户名" disabled={saving} placeholder="SMTP 用户名" value={channel?.username ?? ''} onChange={(username) => updateChannel(name, { username })} />
                  <Text type="tertiary" size="small">更改服务器或用户名后请重新输入密码。清空用户名和密码可取消认证。</Text>
                  <Input aria-label="发件邮箱" disabled={saving} placeholder="发件邮箱" value={channel?.sender ?? ''} onChange={(sender) => updateChannel(name, { sender })} />
                  <Input aria-label="收件邮箱" disabled={saving} placeholder="收件邮箱" value={channel?.recipient ?? ''} onChange={(recipient) => updateChannel(name, { recipient })} />
                </>
              )}
              <Input
                mode="password"
                disabled={saving}
                aria-label={name === 'smtp' ? 'SMTP 密码' : 'Webhook 地址'}
                placeholder={channel?.configured ? '已加密保存，留空保留原值' : name === 'smtp' ? 'SMTP 密码' : 'Webhook 地址'}
                value={channel?.credential ?? ''}
                onChange={(credential) => updateChannel(name, { credential })}
              />
              <Button
                size="small"
                disabled={saving || dirty || test.isPending || !channel?.enabled}
                loading={test.isPending && test.variables === name}
                onClick={() => test.mutate(name)}
              >
                发送测试通知
              </Button>
            </Space>
          </Card>
        );
      })}
      <Space wrap>
        <Button theme="solid" loading={saving} disabled={!dirty || saving} onClick={() => save.mutate(form)}>保存通知设置</Button>
        <Button disabled={saving || test.isPending} loading={test.isPending && test.variables === 'in_app'} onClick={() => test.mutate('in_app')}>测试应用内通知</Button>
      </Space>
    </Space>
  );
}

export default function NotificationSettingsPanel({ onStateChange }: NotificationSettingsPanelProps) {
  const query = useQuery({
    queryKey: ['notification-settings'],
    queryFn: ({ signal }) => operationsApi.getNotificationSettings(signal),
  });
  if (query.isPending) return <Text type="secondary">正在读取通知设置…</Text>;
  if (query.isError) return <Banner type="danger" description={query.error.message} />;
  return <NotificationForm settings={query.data} onStateChange={onStateChange} />;
}
