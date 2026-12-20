import { useMemo, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Banner, Button, Card, Select, SideSheet, Space, Tabs, TabPane, Tag, Typography } from '@douyinfe/semi-ui';
import type { RemoteItem, SyncTaskItem } from '../../lib/api';
import { operationsApi, type PendingItem } from '../../lib/operationsApi';
import { formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';

const { Text } = Typography;

export default function OperationsCenter({ remotes, tasks, onCancel, onOpen }: {
  remotes: RemoteItem[];
  tasks: SyncTaskItem[];
  onCancel: () => void;
  onOpen: (item: PendingItem) => void;
}) {
  const queryClient = useQueryClient();
  const [remoteId, setRemoteId] = useState('');
  const [taskId, setTaskId] = useState('');
  const [tab, setTab] = useState('pending');
  const pending = useQuery({
    queryKey: ['pending-center'],
    queryFn: ({ signal }) => operationsApi.getPendingCenter(signal),
    refetchInterval: 15000,
  });
  const history = useQuery({
    queryKey: ['notifications', 'history'],
    queryFn: ({ signal }) => operationsApi.getCenterHistory(signal),
    enabled: tab === 'history',
    refetchInterval: 15000,
  });
  const read = useMutation({
    mutationFn: operationsApi.markNotificationsRead,
    onSuccess: () => { void queryClient.invalidateQueries({ queryKey: ['notifications', 'history'] }); },
    onError: (err) => notify.error(err.message),
  });

  const remoteMap = useMemo(() => new Map(remotes.map((r) => [r.id, r])), [remotes]);
  const taskMap = useMemo(() => new Map(tasks.map((t) => [t.id, t])), [tasks]);

  const remoteOptions = useMemo(
    () => [{ label: '全部连接', value: '' }, ...remotes.map((r) => ({ label: r.name, value: r.id }))],
    [remotes],
  );
  const taskOptions = useMemo(
    () => [
      { label: '全部任务', value: '' },
      ...tasks.filter((t) => !remoteId || t.remote_id === remoteId).map((t) => ({ label: t.local_path, value: t.id })),
    ],
    [tasks, remoteId],
  );

  const items = useMemo(
    () => (pending.data?.items ?? []).filter((item) => (!remoteId || item.remote_id === remoteId) && (!taskId || item.task_id === taskId)),
    [pending.data, remoteId, taskId],
  );
  // The two queries can refresh on opposite sides of a recovery.
  const pendingIds = useMemo(
    () => new Set(pending.data?.items.map((item) => item.id)),
    [pending.data],
  );
  const recovered = useMemo(
    () => (history.data?.items ?? []).filter((item) => item.status === 'resolved' && !pendingIds.has(item.id)),
    [history.data, pendingIds],
  );
  const unread = useMemo(() => recovered.filter((item) => !item.read_at), [recovered]);

  return (
    <SideSheet
      title="待处理中心"
      visible
      placement="right"
      className="cs-app-drawer"
      onCancel={onCancel}
      width="min(520px, 100vw)"
    >
      <Tabs activeKey={tab} onChange={setTab}>
        <TabPane itemKey="pending" tab="待处理">
          <Space vertical align="start" style={{ width: '100%' }}>
            <Space wrap>
              <Select aria-label="筛选连接" value={remoteId} onChange={(v) => { setRemoteId(String(v)); setTaskId(''); }}
                optionList={remoteOptions} />
              <Select aria-label="筛选任务" value={taskId} onChange={(v) => setTaskId(String(v))}
                optionList={taskOptions} />
            </Space>
            {pending.isError && <Banner type="danger" description={pending.error.message} />}
            {pending.isPending && <Text type="secondary">正在读取待处理事项…</Text>}
            {pending.data && !items.length && <Text type="secondary">{remoteId || taskId ? '当前没有符合筛选条件的待处理事项' : '暂无需要处理的重要通知'}</Text>}
            {items.map((item) => (
              <Card key={item.id} style={{ width: '100%' }}>
                <Space vertical align="start" spacing={6}>
                  <Text strong>{item.title}</Text>
                  <Text>{item.message}</Text>
                  <Text type="secondary" size="small">
                    {[
                      item.remote_id ? remoteMap.get(item.remote_id)?.name : undefined,
                      item.task_id ? taskMap.get(item.task_id)?.local_path : undefined,
                      formatTimestamp(item.created_at),
                    ].filter(Boolean).join(' · ')}
                  </Text>
                  <Button size="small" onClick={() => onOpen(item)}>前往处理</Button>
                </Space>
              </Card>
            ))}
          </Space>
        </TabPane>
        <TabPane itemKey="history" tab="通知历史">
          <Space vertical align="start" style={{ width: '100%' }}>
            {history.isError && <Banner type="danger" description={history.error.message} />}
            {history.isFetching && !history.data && <Text type="secondary">正在读取历史…</Text>}
            {Boolean(unread.length) && <Button size="small" loading={read.isPending} onClick={() => read.mutate(unread.map((item) => item.id))}>标记已读</Button>}
            {history.data && !recovered.length && <Text type="secondary">暂无已恢复的重要通知</Text>}
            {recovered.map((item) => (
              <Card key={item.id} style={{ width: '100%' }}>
                <Space vertical align="start" spacing={6}>
                  <Space wrap><Text strong>{item.title}</Text>{!item.read_at && <Tag size="small" color="blue">未读</Tag>}<Tag size="small" color="green">已恢复</Tag></Space>
                  <Text>{item.message}</Text>
                  <Text type="secondary" size="small">{formatTimestamp(item.updated_at)}</Text>
                </Space>
              </Card>
            ))}
          </Space>
        </TabPane>
      </Tabs>
    </SideSheet>
  );
}
