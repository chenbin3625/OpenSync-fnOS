import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Checkbox,
  Modal,
  Space,
  Switch,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import { IconDelete, IconEdit, IconPlus, IconRefresh, IconSend } from '@douyinfe/semi-icons';
import {
  operationsApi,
  type NotificationChannelItem,
  type NotificationDeliveryItem,
  type NotificationGlobalSettings,
  type NotificationProviderMeta,
} from '../../lib/operationsApi';
import { formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';
import {
  CRITICAL_EVENT_KEYS,
  EVENT_GROUPS,
  EVENT_KEYS,
  EVENT_LABELS,
  POPULAR_CHANNEL_TYPES,
  countEnabledEvents,
  formatProxyBadge,
  getChannelVisualMeta,
  isGlobalSettingsEqual,
} from './NotificationChannelMeta';
import { NotificationChannelModal } from './NotificationChannelModal';

const { Text } = Typography;

export interface NotificationSettingsState {
  dirty: boolean;
  saving: boolean;
}

export interface NotificationSettingsPanelProps {
  onStateChange?: (state: NotificationSettingsState) => void;
}

function makeEventSelection(keys: Iterable<string>): Record<string, boolean> {
  const active = new Set(keys);
  const result: Record<string, boolean> = {};
  for (const key of EVENT_KEYS) {
    result[key] = active.has(key);
  }
  return result;
}

function formatDeliveryPhase(phase: string): { label: string; color: 'green' | 'blue' | 'amber' } {
  const normalized = phase.trim().toLowerCase();
  if (normalized === 'resolved' || normalized === 'recovery' || normalized === 'recover') {
    return { label: '恢复', color: 'green' };
  }
  if (normalized === 'summary' || normalized === 'daily_summary') {
    return { label: '摘要', color: 'blue' };
  }
  return { label: '告警', color: 'amber' };
}

function GlobalSettingsCard({
  settings,
  onStateChange,
}: {
  settings: NotificationGlobalSettings;
  onStateChange?: (state: NotificationSettingsState) => void;
}) {
  const queryClient = useQueryClient();
  const [draft, setDraft] = useState<NotificationGlobalSettings | null>(null);
  const form = draft ?? settings;

  const dirty = useMemo(
    () => draft !== null && !isGlobalSettingsEqual(draft, settings),
    [draft, settings],
  );

  const save = useMutation({
    mutationFn: operationsApi.saveNotificationSettings,
    onSuccess: async (saved, submitted) => {
      await queryClient.cancelQueries({ queryKey: ['notification-settings'], exact: true });
      queryClient.setQueryData(['notification-settings'], saved);
      setDraft((current) => (current === submitted ? null : current));
      notify.success('通知设置已保存');
    },
    onError: (err) => notify.error(err instanceof Error ? err.message : '保存通知设置失败'),
  });

  const testInApp = useMutation({
    mutationFn: () => operationsApi.testNotification('in_app'),
    onSuccess: (result) => notify.success(result.message),
    onError: (err) => notify.error(err instanceof Error ? err.message : '测试应用内通知失败'),
  });

  useEffect(() => {
    if (draft !== null && !dirty) {
      setDraft(null);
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

  const updateForm = (updater: (current: NotificationGlobalSettings) => NotificationGlobalSettings) => {
    setDraft((previous) => {
      const current = previous ?? settings;
      const next = updater(current);
      return isGlobalSettingsEqual(next, settings) ? null : next;
    });
  };

  const saving = save.isPending;

  return (
    <Card
      title="全局推送策略"
      style={{ width: '100%' }}
      bodyStyle={{ display: 'flex', flexDirection: 'column', gap: 14 }}
    >
      <Space wrap align="center">
        <Switch
          aria-label="启用站外通知"
          disabled={saving}
          checked={form.enabled}
          onChange={(enabled) => updateForm((current) => ({ ...current, enabled }))}
        />
        <Text strong>启用站外通知</Text>
      </Space>

      <Text type="secondary" size="small">
        应用内通知始终可用。站外消息只包含事件类型、状态、数量和处理提示，不包含路径、连接名称和凭据。
      </Text>

      <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
          <Text size="small" strong>默认订阅事件</Text>
          <Space spacing={6} wrap>
            <Button
              size="small"
              disabled={saving}
              onClick={() =>
                updateForm((current) => ({
                  ...current,
                  events: { ...current.events, ...makeEventSelection(EVENT_KEYS) },
                }))
              }
            >
              全选
            </Button>
            <Button
              size="small"
              disabled={saving}
              onClick={() =>
                updateForm((current) => ({
                  ...current,
                  events: { ...current.events, ...makeEventSelection(CRITICAL_EVENT_KEYS) },
                }))
              }
            >
              仅严重告警
            </Button>
            <Button
              size="small"
              disabled={saving}
              onClick={() =>
                updateForm((current) => ({
                  ...current,
                  events: { ...current.events, ...makeEventSelection([]) },
                }))
              }
            >
              清空
            </Button>
          </Space>
        </div>

        {EVENT_GROUPS.map((group) => (
          <div key={group.id} style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
            <Text type="tertiary" size="small">
              {group.label}
            </Text>
            <Space wrap spacing={14}>
              {group.keys.map((key) => (
                <Checkbox
                  key={key}
                  disabled={saving}
                  checked={Boolean(form.events?.[key])}
                  onChange={(event) => {
                    const checked = Boolean(event.target.checked);
                    updateForm((current) => ({
                      ...current,
                      events: { ...current.events, [key]: checked },
                    }));
                  }}
                >
                  {EVENT_LABELS[key] ?? key}
                </Checkbox>
              ))}
            </Space>
          </div>
        ))}
      </div>

      <Space wrap>
        <Button
          theme="solid"
          type="primary"
          loading={saving}
          disabled={!dirty || saving}
          onClick={() => save.mutate(form)}
        >
          保存通知设置
        </Button>
        <Button
          disabled={saving || testInApp.isPending}
          loading={testInApp.isPending}
          onClick={() => testInApp.mutate()}
        >
          测试应用内通知
        </Button>
      </Space>
    </Card>
  );
}

export default function NotificationSettingsPanel({ onStateChange }: NotificationSettingsPanelProps) {
  const queryClient = useQueryClient();

  const [modalState, setModalState] = useState<{
    visible: boolean;
    editingChannel: NotificationChannelItem | null;
    initialProviderType?: string;
  }>({ visible: false, editingChannel: null });

  const [togglingIds, setTogglingIds] = useState<Set<string>>(() => new Set());
  const [testingChannelId, setTestingChannelId] = useState<string | null>(null);
  const [retryingKey, setRetryingKey] = useState<string | null>(null);

  const settingsQuery = useQuery({
    queryKey: ['notification-settings'],
    queryFn: ({ signal }) => operationsApi.getNotificationSettings(signal),
  });
  const providersQuery = useQuery({
    queryKey: ['notification-providers'],
    queryFn: ({ signal }) => operationsApi.getNotificationProviders(signal),
  });
  const channelsQuery = useQuery({
    queryKey: ['notification-channels'],
    queryFn: ({ signal }) => operationsApi.listNotificationChannels(signal),
  });
  const deliveriesQuery = useQuery({
    queryKey: ['notification-deliveries'],
    queryFn: ({ signal }) => operationsApi.listNotificationDeliveries(signal),
  });

  const providers: NotificationProviderMeta[] = providersQuery.data ?? [];
  const channels: NotificationChannelItem[] = channelsQuery.data ?? [];
  const deliveries: NotificationDeliveryItem[] = deliveriesQuery.data ?? [];

  const providerMap = useMemo(
    () => new Map(providers.map((p) => [p.type, p])),
    [providers],
  );
  const channelMap = useMemo(
    () => new Map(channels.map((c) => [c.id, c])),
    [channels],
  );

  const enabledCount = useMemo(
    () => channels.filter((c) => c.enabled).length,
    [channels],
  );

  const toggleChannelMutation = useMutation({
    mutationFn: ({ channel, enabled }: { channel: NotificationChannelItem; enabled: boolean }) =>
      operationsApi.updateNotificationChannel(channel.id, {
        name: channel.name,
        type: channel.type,
        enabled,
        config: channel.config,
        events: channel.events,
        proxy_url: channel.proxy_url,
        sort_order: channel.sort_order,
      }),
    onMutate: ({ channel }) => {
      setTogglingIds((prev) => {
        const next = new Set(prev);
        next.add(channel.id);
        return next;
      });
    },
    onSuccess: async (_, { channel, enabled }) => {
      await queryClient.invalidateQueries({ queryKey: ['notification-channels'] });
      notify.success(enabled ? `已启用「${channel.name}」` : `已停用「${channel.name}」`);
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '更新渠道状态失败');
    },
    onSettled: (_, __, { channel }) => {
      setTogglingIds((prev) => {
        if (!prev.has(channel.id)) return prev;
        const next = new Set(prev);
        next.delete(channel.id);
        return next;
      });
    },
  });

  const testChannelMutation = useMutation({
    mutationFn: (id: string) => operationsApi.testNotificationChannel(id),
    onMutate: (id) => setTestingChannelId(id),
    onSuccess: async (result) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['notification-channels'] }),
        queryClient.invalidateQueries({ queryKey: ['notification-deliveries'] }),
      ]);
      notify.success(result.message || '测试消息已发送');
    },
    onError: async (err) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['notification-channels'] }),
        queryClient.invalidateQueries({ queryKey: ['notification-deliveries'] }),
      ]);
      notify.error(err instanceof Error ? err.message : '测试推送渠道失败');
    },
    onSettled: () => setTestingChannelId(null),
  });

  const deleteChannelMutation = useMutation({
    mutationFn: (id: string) => operationsApi.deleteNotificationChannel(id),
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['notification-channels'] }),
        queryClient.invalidateQueries({ queryKey: ['notification-deliveries'] }),
      ]);
      notify.success('推送渠道已删除');
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '删除推送渠道失败');
    },
  });

  const retryDeliveriesMutation = useMutation({
    mutationFn: (payload: { event_id?: string; channel?: string; phase?: string }) =>
      operationsApi.retryNotificationDeliveries(payload),
    onMutate: (payload) => {
      const key = payload.event_id
        ? `${payload.event_id}:${payload.channel ?? ''}:${payload.phase ?? ''}`
        : '__all__';
      setRetryingKey(key);
    },
    onSuccess: async (result) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['notification-deliveries'] }),
        queryClient.invalidateQueries({ queryKey: ['notification-channels'] }),
      ]);
      notify.success(result.retried > 0 ? `已重新入队 ${result.retried} 条投递` : '没有需要重试的投递');
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '重试投递失败');
    },
    onSettled: () => setRetryingKey(null),
  });

  const clearDeliveriesMutation = useMutation({
    mutationFn: () => operationsApi.clearFailedNotificationDeliveries(),
    onSuccess: async (result) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['notification-deliveries'] }),
        queryClient.invalidateQueries({ queryKey: ['notification-channels'] }),
      ]);
      notify.success(result.cleared > 0 ? `已清除 ${result.cleared} 条失败记录` : '没有可清除的记录');
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '清除失败记录出错');
    },
  });

  const openCreateModal = (initialProviderType?: string) => {
    setModalState({ visible: true, editingChannel: null, initialProviderType });
  };

  const openEditModal = (channel: NotificationChannelItem) => {
    setModalState({ visible: true, editingChannel: channel });
  };

  const confirmDeleteChannel = (channel: NotificationChannelItem) => {
    Modal.confirm({
      title: '删除推送渠道',
      content: `确定要删除渠道「${channel.name}」吗？删除后将无法恢复，且相关待重试投递也会被清理。`,
      okText: '删除',
      okType: 'danger',
      cancelText: '取消',
      onOk: () => deleteChannelMutation.mutateAsync(channel.id).catch(() => {}),
    });
  };

  if (settingsQuery.isPending) {
    return <Text type="secondary">正在读取通知设置…</Text>;
  }
  if (settingsQuery.isError) {
    return (
      <Banner
        type="danger"
        fullMode={false}
        closeIcon={null}
        description={settingsQuery.error.message}
      />
    );
  }

  const popularProviders = POPULAR_CHANNEL_TYPES.map((type) => providerMap.get(type)).filter(
    (p): p is NotificationProviderMeta => Boolean(p),
  );

  return (
    <Space vertical align="start" spacing={16} style={{ width: '100%' }}>
      {/* Section 1: Global Policy */}
      <GlobalSettingsCard settings={settingsQuery.data} onStateChange={onStateChange} />

      {/* Section 2: Channels */}
      <Card
        title="推送渠道"
        style={{ width: '100%' }}
        headerExtraContent={
          <Space spacing={8} wrap>
            <Tag size="small" color={enabledCount > 0 ? 'green' : 'grey'} type="light">
              已启用 {enabledCount} / {channels.length}
            </Tag>
            <Button
              size="small"
              theme="solid"
              type="primary"
              icon={<IconPlus />}
              aria-label="添加推送渠道"
              onClick={() => openCreateModal()}
            >
              添加推送渠道
            </Button>
          </Space>
        }
        bodyStyle={{ display: 'flex', flexDirection: 'column', gap: 12 }}
      >
        {providersQuery.isError && (
          <Banner
            type="warning"
            fullMode={false}
            closeIcon={null}
            description={
              <Space spacing={8} wrap>
                <span>读取渠道类型定义失败：{providersQuery.error.message}</span>
                <Button size="small" theme="borderless" onClick={() => void providersQuery.refetch()}>
                  重试
                </Button>
              </Space>
            }
          />
        )}

        {channelsQuery.isError ? (
          <Banner
            type="danger"
            fullMode={false}
            closeIcon={null}
            description={
              <Space spacing={8} wrap>
                <span>读取推送渠道失败：{channelsQuery.error.message}</span>
                <Button size="small" theme="borderless" onClick={() => void channelsQuery.refetch()}>
                  重试
                </Button>
              </Space>
            }
          />
        ) : channelsQuery.isPending ? (
          <Text type="secondary" size="small">正在读取推送渠道…</Text>
        ) : channels.length === 0 ? (
          <div
            style={{
              display: 'flex',
              flexDirection: 'column',
              alignItems: 'flex-start',
              gap: 10,
              padding: '8px 0',
            }}
          >
            <Text type="secondary">尚未配置站外推送渠道</Text>
            {popularProviders.length > 0 && (
              <Space wrap spacing={8}>
                {popularProviders.map((provider) => {
                  const visual = getChannelVisualMeta(provider.type);
                  return (
                    <Button
                      key={provider.type}
                      size="small"
                      theme="light"
                      type="tertiary"
                      onClick={() => openCreateModal(provider.type)}
                    >
                      <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                        <span
                          style={{
                            width: 18,
                            height: 18,
                            borderRadius: 4,
                            display: 'inline-flex',
                            alignItems: 'center',
                            justifyContent: 'center',
                            fontSize: 10,
                            fontWeight: 600,
                            color: visual.color,
                            backgroundColor: visual.bg,
                          }}
                        >
                          {visual.short}
                        </span>
                        <span>{provider.name}</span>
                      </span>
                    </Button>
                  );
                })}
              </Space>
            )}
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, width: '100%' }}>
            {channels.map((ch) => {
              const provider = providerMap.get(ch.type);
              const visual = getChannelVisualMeta(ch.type);
              const proxyBadge = formatProxyBadge(ch.proxy_url, provider?.supports_proxy ?? true);
              const eventScopeLabel = ch.events === null
                ? '跟随全局'
                : `自定义 ${countEnabledEvents(ch.events)} 项`;
              const isToggling = togglingIds.has(ch.id);
              const isTesting = testingChannelId === ch.id;

              return (
                <div
                  key={ch.id}
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 12,
                    flexWrap: 'wrap',
                    padding: '10px 12px',
                    borderRadius: 8,
                    border: '1px solid var(--semi-color-border)',
                    backgroundColor: ch.enabled ? 'var(--semi-color-bg-0)' : 'var(--semi-color-fill-0)',
                  }}
                >
                  <div style={{ display: 'flex', alignItems: 'flex-start', gap: 10, minWidth: 0, flex: '1 1 240px' }}>
                    <div
                      style={{
                        width: 34,
                        height: 34,
                        borderRadius: 8,
                        flexShrink: 0,
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                        fontWeight: 600,
                        fontSize: 12,
                        color: visual.color,
                        backgroundColor: visual.bg,
                      }}
                    >
                      {visual.short}
                    </div>
                    <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0, flex: 1 }}>
                      <Space spacing={6} wrap>
                        <Text strong>{ch.name}</Text>
                        <Tag size="small" color={visual.tagColor} type="light">
                          {provider?.name ?? ch.type}
                        </Tag>
                      </Space>
                      <Space spacing={6} wrap>
                        <Tag size="small" color="grey" type="light">
                          {eventScopeLabel}
                        </Tag>
                        <Tag size="small" color={proxyBadge.color} type="light">
                          {proxyBadge.label}
                        </Tag>
                        {ch.last_error ? (
                          <Tooltip
                            content={
                              ch.last_error_at > 0
                                ? `${ch.last_error}（${formatTimestamp(ch.last_error_at)}）`
                                : ch.last_error
                            }
                          >
                            <Tag size="small" color="red" type="light">
                              投递异常
                            </Tag>
                          </Tooltip>
                        ) : ch.last_success_at > 0 ? (
                          <Tooltip content={`最近成功：${formatTimestamp(ch.last_success_at)}`}>
                            <Tag size="small" color="green" type="light">
                              最近正常
                            </Tag>
                          </Tooltip>
                        ) : null}
                        {ch.pending_count > 0 && (
                          <Tag size="small" color="amber" type="light">
                            待投递 {ch.pending_count}
                          </Tag>
                        )}
                      </Space>
                    </div>
                  </div>

                  <Space spacing={8} wrap>
                    <Switch
                      aria-label={`启用${ch.name}`}
                      size="small"
                      checked={ch.enabled}
                      disabled={isToggling}
                      onChange={(enabled) => toggleChannelMutation.mutate({ channel: ch, enabled })}
                    />
                    <Button
                      size="small"
                      icon={<IconSend />}
                      loading={isTesting}
                      disabled={testingChannelId !== null && !isTesting}
                      onClick={() => testChannelMutation.mutate(ch.id)}
                    >
                      测试
                    </Button>
                    <Button
                      size="small"
                      icon={<IconEdit />}
                      onClick={() => openEditModal(ch)}
                    >
                      编辑
                    </Button>
                    <Button
                      size="small"
                      type="danger"
                      theme="borderless"
                      icon={<IconDelete />}
                      onClick={() => confirmDeleteChannel(ch)}
                    >
                      删除
                    </Button>
                  </Space>
                </div>
              );
            })}
          </div>
        )}
      </Card>

      {/* Section 3: Pending / Failed Deliveries */}
      {(deliveries.length > 0 || deliveriesQuery.isError) && (
        <Card
          title="待重试与失败投递"
          style={{ width: '100%' }}
          headerExtraContent={
            deliveries.length > 0 ? (
              <Space spacing={8} wrap>
                <Button
                  size="small"
                  icon={<IconRefresh />}
                  loading={retryDeliveriesMutation.isPending && retryingKey === '__all__'}
                  disabled={retryDeliveriesMutation.isPending || clearDeliveriesMutation.isPending}
                  onClick={() => retryDeliveriesMutation.mutate({})}
                >
                  全部重试
                </Button>
                <Button
                  size="small"
                  type="danger"
                  theme="borderless"
                  loading={clearDeliveriesMutation.isPending}
                  disabled={retryDeliveriesMutation.isPending || clearDeliveriesMutation.isPending}
                  onClick={() => clearDeliveriesMutation.mutate()}
                >
                  清除记录
                </Button>
              </Space>
            ) : undefined
          }
          bodyStyle={{ display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          {deliveriesQuery.isError ? (
            <Banner
              type="danger"
              fullMode={false}
              closeIcon={null}
              description={
                <Space spacing={8} wrap>
                  <span>读取投递队列失败：{deliveriesQuery.error.message}</span>
                  <Button size="small" theme="borderless" onClick={() => void deliveriesQuery.refetch()}>
                    重试
                  </Button>
                </Space>
              }
            />
          ) : (
            deliveries.map((d) => {
              const phase = formatDeliveryPhase(d.phase);
              const channelName = d.channel_name || channelMap.get(d.channel)?.name || d.channel;
              const itemKey = `${d.event_id}:${d.channel}:${d.phase}`;
              const isRetrying = retryDeliveriesMutation.isPending && retryingKey === itemKey;

              return (
                <div
                  key={itemKey}
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 12,
                    flexWrap: 'wrap',
                    padding: '10px 12px',
                    borderRadius: 8,
                    border: '1px solid var(--semi-color-border)',
                  }}
                >
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0, flex: '1 1 240px' }}>
                    <Space spacing={6} wrap>
                      <Text strong>{d.title}</Text>
                      <Tag size="small" color="grey" type="light">
                        {channelName}
                      </Tag>
                      <Tag size="small" color={phase.color} type="light">
                        {phase.label}
                      </Tag>
                      <Tag size="small" color={d.due_at > 0 ? 'amber' : 'red'} type="light">
                        {d.due_at > 0 ? '待重试' : '已停止重试'}
                      </Tag>
                    </Space>
                    <Space spacing={10} wrap>
                      <Text type="tertiary" size="small">
                        已尝试 {d.attempts} 次
                      </Text>
                      {d.event_created_at > 0 && (
                        <Text type="tertiary" size="small">
                          {formatTimestamp(d.event_created_at)}
                        </Text>
                      )}
                    </Space>
                    {d.last_error && (
                      <Text type="danger" size="small" style={{ wordBreak: 'break-word' }}>
                        {d.last_error}
                      </Text>
                    )}
                  </div>
                  <Button
                    size="small"
                    icon={<IconRefresh />}
                    loading={isRetrying}
                    disabled={retryDeliveriesMutation.isPending || clearDeliveriesMutation.isPending}
                    onClick={() =>
                      retryDeliveriesMutation.mutate({
                        event_id: d.event_id,
                        channel: d.channel,
                        phase: d.phase,
                      })
                    }
                  >
                    重试
                  </Button>
                </div>
              );
            })
          )}
        </Card>
      )}

      <NotificationChannelModal
        visible={modalState.visible}
        providers={providers}
        editingChannel={modalState.editingChannel}
        initialProviderType={modalState.initialProviderType}
        onCancel={() => setModalState({ visible: false, editingChannel: null })}
        onSaved={() => setModalState({ visible: false, editingChannel: null })}
      />
    </Space>
  );
}
