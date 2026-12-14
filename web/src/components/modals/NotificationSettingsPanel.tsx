import { useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { Banner, Button, Card, Checkbox, Input, Space, Switch, Typography } from '@douyinfe/semi-ui';
import { operationsApi, type NotificationChannel, type NotificationSettings } from '../../lib/operationsApi';
import { notify } from '../../lib/notify';

const { Text } = Typography;

const eventLabels = {
  credential_expired: '认证失败', credential_expiring: '凭据临近到期', remote_error: '连接异常',
  task_error: '同步失败', circuit_open: '删除待确认', conflicts: '待处理冲突',
  capacity: '空间不足', stale_sync: '长期未成功', watch_degraded: '监听降级',
  backup_failed: '备份失败', daily_summary: '每日摘要',
};

const channelLabels = { webhook: 'Webhook', wecom: '企业微信机器人', smtp: 'SMTP 邮件' };

function NotificationForm({ settings }: { settings: NotificationSettings }) {
  const [form, setForm] = useState(settings);
  const [dirty, setDirty] = useState(false);
  const save = useMutation({
    mutationFn: operationsApi.saveNotificationSettings,
    onSuccess: (saved) => { setForm(saved); setDirty(false); notify.success('通知设置已保存'); },
    onError: (err) => notify.error(err.message),
  });
  const test = useMutation({
    mutationFn: operationsApi.testNotification,
    onSuccess: (result) => notify.success(result.message),
    onError: (err) => notify.error(err.message),
  });
  const updateChannel = (name: string, value: Partial<NotificationChannel>) => {
    setDirty(true);
    setForm((previous) => ({ ...previous, channels: { ...previous.channels,
      [name]: { ...(previous.channels[name] ?? { enabled: false }), ...value },
    } }));
  };
  return (
    <Space vertical align="start" style={{ width: '100%' }}>
      <Space wrap><Switch aria-label="启用站外通知" checked={form.enabled} onChange={(enabled) => { setDirty(true); setForm({ ...form, enabled }); }} />启用站外通知</Space>
      <Text type="secondary">应用内通知始终可用。站外消息只包含事件类型、数量和处理提示。</Text>
      <Space wrap>
        {Object.entries(eventLabels).map(([kind, label]) => (
          <Checkbox key={kind} checked={form.events[kind] ?? false} onChange={(event) => {
            setDirty(true);
            setForm({ ...form, events: { ...form.events, [kind]: Boolean(event.target.checked) } });
          }}>{label}</Checkbox>
        ))}
      </Space>
      {Object.entries(channelLabels).map(([name, label]) => {
        const channel = form.channels[name];
        return (
          <Card key={name} title={label} style={{ width: '100%' }}>
            <Space vertical align="start" style={{ width: '100%' }}>
              <Space wrap><Switch aria-label={`启用${label}`} checked={channel?.enabled ?? false} onChange={(enabled) => updateChannel(name, { enabled })} />启用渠道</Space>
              {name === 'smtp' && (
                <>
                  <Input aria-label="SMTP 主机和端口" placeholder="主机:端口（465 TLS，其他 STARTTLS）" value={channel?.address ?? ''} onChange={(address) => updateChannel(name, { address })} />
                  <Input aria-label="SMTP 用户名" placeholder="SMTP 用户名" value={channel?.username ?? ''} onChange={(username) => updateChannel(name, { username })} />
                  <Text type="tertiary" size="small">更改服务器或用户名后请重新输入密码。清空用户名和密码可取消认证。</Text>
                  <Input aria-label="发件邮箱" placeholder="发件邮箱" value={channel?.sender ?? ''} onChange={(sender) => updateChannel(name, { sender })} />
                  <Input aria-label="收件邮箱" placeholder="收件邮箱" value={channel?.recipient ?? ''} onChange={(recipient) => updateChannel(name, { recipient })} />
                </>
              )}
              <Input mode="password" aria-label={name === 'smtp' ? 'SMTP 密码' : 'Webhook 地址'}
                placeholder={channel?.configured ? '已加密保存，留空保留原值' : name === 'smtp' ? 'SMTP 密码' : 'Webhook 地址'}
                value={channel?.credential ?? ''} onChange={(credential) => updateChannel(name, { credential })} />
              <Button size="small" disabled={dirty || !channel?.enabled} loading={test.isPending && test.variables === name} onClick={() => test.mutate(name)}>发送测试通知</Button>
            </Space>
          </Card>
        );
      })}
      <Space wrap>
        <Button theme="solid" loading={save.isPending} disabled={!dirty} onClick={() => save.mutate(form)}>保存通知设置</Button>
        <Button loading={test.isPending && test.variables === 'in_app'} onClick={() => test.mutate('in_app')}>测试应用内通知</Button>
      </Space>
    </Space>
  );
}

export default function NotificationSettingsPanel() {
  const query = useQuery({ queryKey: ['notification-settings'], queryFn: operationsApi.getNotificationSettings });
  if (query.isPending) return <Text type="secondary">正在读取通知设置…</Text>;
  if (query.isError) return <Banner type="danger" description={query.error.message} />;
  return <NotificationForm settings={query.data} />;
}
