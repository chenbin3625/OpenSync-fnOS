import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Empty,
  Progress,
  Space,
  Table,
  Tag,
  Toast,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconArrowDown,
  IconArrowUp,
  IconEdit,
  IconKey,
  IconLock,
  IconPause,
  IconPlay,
  IconPlus,
  IconRefresh,
  IconSync,
} from '@douyinfe/semi-icons';
import {
  api,
  type ActiveTransfer,
  type RemoteItem,
  type RemoteTestResult,
  type SyncTaskItem,
  type SystemStats,
  type TransferLogItem,
} from '../../lib/api';
import type { SpeedSample } from '../../lib/ws';
import {
  ACTION_TYPE_TEXT,
  SYNOLOGY_MODE_LABELS,
  formatDriverStatusText,
  formatSpeedLimitHint,
  getRemoteAccountSummary,
} from '../../lib/cloudsync';
import {
  DRIVER_META,
  formatBytes,
  formatDuration,
  formatSpeed,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import ProviderIcon from '../ProviderIcon';
import SpeedChart from '../SpeedChart';

const { Text, Title } = Typography;

export interface OverviewTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  stats: SystemStats | null;
  speedHistory: SpeedSample[];
  activeTransfers: ActiveTransfer[];
  conflictCount: number;
  onRefreshAll: () => void;
  onOpenReauth: (remote: RemoteItem) => void;
  onOpenCryptGuide: (remote: RemoteItem) => void;
  onSwitchTab: (tab: 'overview' | 'tasks' | 'schedule' | 'settings' | 'history') => void;
  onCreateTask: () => void;
  onEditTask: (task: SyncTaskItem) => void;
}

export default function OverviewTab({
  remote,
  tasks,
  stats,
  speedHistory,
  activeTransfers,
  conflictCount,
  onRefreshAll,
  onOpenReauth,
  onOpenCryptGuide,
  onSwitchTab,
  onCreateTask,
  onEditTask,
}: OverviewTabProps) {
  const [busyAction, setBusyAction] = useState<'run' | 'pause' | 'resume' | 'test' | null>(null);
  const [triggeringTaskId, setTriggeringTaskId] = useState<string | null>(null);
  const [testResult, setTestResult] = useState<RemoteTestResult | null>(null);
  const [recentLogs, setRecentLogs] = useState<TransferLogItem[]>([]);
  const [logsLoading, setLogsLoading] = useState<boolean>(false);

  useEffect(() => {
    setTestResult(null);
  }, [remote.id]);

  const loadRecentLogs = useCallback(async () => {
    setLogsLoading(true);
    try {
      const res = await api.searchLogs({ remote_id: remote.id, limit: 8 });
      setRecentLogs(res.items ?? []);
    } catch {
      setRecentLogs([]);
    } finally {
      setLogsLoading(false);
    }
  }, [remote.id]);

  useEffect(() => {
    let active = true;
    setLogsLoading(true);
    api
      .searchLogs({ remote_id: remote.id, limit: 8 })
      .then((res) => {
        if (active) setRecentLogs(res.items ?? []);
      })
      .catch(() => {
        if (active) setRecentLogs([]);
      })
      .finally(() => {
        if (active) setLogsLoading(false);
      });
    return () => {
      active = false;
    };
  }, [remote.id, tasks.length]);

  const driverMeta = DRIVER_META[remote.driver];
  const accountSummary = useMemo(() => getRemoteAccountSummary(remote), [remote]);

  const taskIdSet = useMemo(() => new Set(tasks.map((t) => t.id)), [tasks]);
  const taskNameMap = useMemo(() => {
    const map = new Map<string, string>();
    tasks.forEach((t) => map.set(t.id, t.name));
    return map;
  }, [tasks]);

  const remoteTransfers = useMemo(
    () => activeTransfers.filter((tr) => taskIdSet.has(tr.task_id)),
    [activeTransfers, taskIdSet],
  );

  const enabledTasks = useMemo(() => tasks.filter((t) => t.enabled), [tasks]);
  const runningTasks = useMemo(
    () => tasks.filter((t) => ['running', 'scanning', 'diffing'].includes(t.status)),
    [tasks],
  );
  const circuitTasks = useMemo(
    () => tasks.filter((t) => t.status === 'circuit_open'),
    [tasks],
  );
  const pausedTasks = useMemo(
    () => tasks.filter((t) => t.status === 'paused' || !t.enabled),
    [tasks],
  );
  const allPaused = tasks.length > 0 && pausedTasks.length === tasks.length;

  const todayRemote = stats?.today_by_remote?.[remote.id];
  const todayFiles = (todayRemote?.uploaded_cnt ?? 0) + (todayRemote?.downloaded_cnt ?? 0);
  const combinedSpeedBps = useMemo(
    () => remoteTransfers.reduce((sum, tr) => sum + (tr.speed_bps || 0), 0),
    [remoteTransfers],
  );

  const statusDotClass = useMemo(() => {
    if (remote.status === 'auth_expired' || remote.status === 'error' || circuitTasks.length > 0) {
      return 'error';
    }
    if (runningTasks.length > 0) return 'syncing';
    if (allPaused) return 'paused';
    return 'normal';
  }, [remote.status, circuitTasks.length, runningTasks.length, allPaused]);

  const statusSummaryText = useMemo(() => {
    if (remote.status !== 'ready') return formatDriverStatusText(remote.status);
    if (circuitTasks.length > 0) return '熔断拦截';
    if (runningTasks.length > 0) return '正在同步';
    if (allPaused) return '已暂停';
    return formatDriverStatusText(remote.status);
  }, [remote.status, circuitTasks.length, runningTasks.length, allPaused]);

  const handleRunRemote = async () => {
    setBusyAction('run');
    try {
      const res = await api.runRemote(remote.id);
      Toast.success(`已触发「${remote.name}」下 ${res.triggered} 个任务立即同步`);
      onRefreshAll();
      void loadRecentLogs();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setBusyAction(null);
    }
  };

  const handleTogglePauseRemote = async () => {
    const action = allPaused ? 'resume' : 'pause';
    setBusyAction(action);
    try {
      if (allPaused) {
        const res = await api.resumeRemote(remote.id);
        Toast.success(`已恢复「${remote.name}」（影响 ${res.affected} 个任务）`);
      } else {
        const res = await api.pauseRemote(remote.id);
        Toast.info(`已暂停「${remote.name}」（影响 ${res.affected} 个任务）`);
      }
      onRefreshAll();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '操作失败');
    } finally {
      setBusyAction(null);
    }
  };

  const handleTestRemote = async () => {
    setBusyAction('test');
    try {
      const res = await api.testRemote(remote.id);
      setTestResult(res);
      if (res.ok) {
        const quotaPart =
          res.account?.total_bytes && res.account.total_bytes > 0
            ? ` · 已用 ${formatBytes(res.account.used_bytes ?? 0)} / ${formatBytes(res.account.total_bytes)}`
            : '';
        Toast.success(`连接「${remote.name}」正常（延迟 ${res.latency_ms} ms${quotaPart}）`);
      } else {
        Toast.error(res.message || '连接测试未通过');
      }
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '测试连接失败');
    } finally {
      setBusyAction(null);
    }
  };

  const handleQuickRunTask = async (task: SyncTaskItem) => {
    setTriggeringTaskId(task.id);
    try {
      await api.runTask(task.id);
      Toast.success(`已触发任务「${task.name}」立即同步`);
      onRefreshAll();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setTriggeringTaskId((prev) => (prev === task.id ? null : prev));
    }
  };

  const quotaTotal = testResult?.account?.total_bytes ?? 0;
  const quotaUsed = testResult?.account?.used_bytes ?? 0;
  const quotaPercent = quotaTotal > 0 ? Math.min(100, Math.round((quotaUsed / quotaTotal) * 100)) : 0;

  const logColumns: ColumnProps<TransferLogItem>[] = [
    {
      title: '时间',
      dataIndex: 'created_at',
      width: 152,
      render: (ts: number) => <span className="cs-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '任务',
      dataIndex: 'task_id',
      width: 132,
      render: (taskId: string) => (
        <Text size="small" ellipsis={{ showTooltip: true }} style={{ maxWidth: 120 }}>
          {taskNameMap.get(taskId) ?? taskId.slice(0, 8)}
        </Text>
      ),
    },
    {
      title: '动作',
      dataIndex: 'action_type',
      width: 96,
      render: (action: string, record) => (
        <Tag size="small" color={record.status === 'failed' ? 'red' : 'grey'} type="light">
          {ACTION_TYPE_TEXT[action] ?? action}
        </Tag>
      ),
    },
    {
      title: '文件路径',
      dataIndex: 'rel_path',
      render: (path: string, record) => (
        <div style={{ minWidth: 0 }}>
          <div className="cs-mono" style={{ wordBreak: 'break-all' }}>
            {path}
          </div>
          {record.error_msg && (
            <Text size="small" type="danger" ellipsis={{ showTooltip: true }} style={{ maxWidth: 360 }}>
              {record.error_msg}
            </Text>
          )}
        </div>
      ),
    },
    {
      title: '大小',
      dataIndex: 'bytes',
      width: 96,
      render: (bytes: number) => (
        <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
          {formatBytes(bytes)}
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 76,
      render: (status: string) => {
        if (status === 'ok' || status === 'success') {
          return (
            <Text size="small" type="secondary">
              成功
            </Text>
          );
        }
        if (status === 'failed' || status === 'error') {
          return (
            <Tag size="small" color="red" type="light">
              失败
            </Tag>
          );
        }
        return (
          <Tag size="small" color="grey" type="light">
            {getStatusTagMeta(status).label}
          </Tag>
        );
      },
    },
  ];

  return (
    <div className="cs-stack">
      {/* Conditional Alert Banners */}
      {remote.status === 'auth_expired' && (
        <Banner
          fullMode={false}
          type="danger"
          bordered
          closeIcon={null}
          description={
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 12,
                flexWrap: 'wrap',
              }}
            >
              <span>
                <strong>凭据已过期：</strong>
                {remote.last_error || '当前云端账号授权已失效，同步已自动暂停。'}
              </span>
              <Button
                size="small"
                theme="solid"
                type="danger"
                icon={<IconKey />}
                onClick={() => onOpenReauth(remote)}
              >
                重新认证
              </Button>
            </div>
          }
        />
      )}

      {circuitTasks.length > 0 && (
        <Banner
          fullMode={false}
          type="warning"
          bordered
          closeIcon={null}
          description={
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 12,
                flexWrap: 'wrap',
              }}
            >
              <span>
                <strong>防误删熔断触发：</strong>
                {circuitTasks.length} 个同步任务（
                {circuitTasks.map((t) => t.name).join('、')}
                ）检测到大规模删除计划，待人工核实后放行。
              </span>
              <Button
                size="small"
                theme="light"
                type="warning"
                onClick={() => onSwitchTab('tasks')}
              >
                前往任务列表处理
              </Button>
            </div>
          }
        />
      )}

      {conflictCount > 0 && (
        <Banner
          fullMode={false}
          type="warning"
          bordered
          closeIcon={null}
          description={
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 12,
                flexWrap: 'wrap',
              }}
            >
              <span>
                此连接当前存在 <strong>{conflictCount} 条</strong>待处理的文件同步冲突。
              </span>
              <Button
                size="small"
                theme="light"
                type="warning"
                onClick={() => onSwitchTab('history')}
              >
                查看冲突
              </Button>
            </div>
          }
        />
      )}

      {/* Neutral Connection Status Hero Card */}
      <Card bodyStyle={{ padding: '16px 20px' }}>
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            gap: 16,
            flexWrap: 'wrap',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 14, minWidth: 0 }}>
            <ProviderIcon driver={remote.driver} size="md" framed />
            <div style={{ minWidth: 0 }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                <Title heading={5} style={{ margin: 0 }}>
                  {remote.name}
                </Title>
                <Tag size="small" color="grey" type="light">
                  {driverMeta?.label ?? remote.driver}
                </Tag>
                <Space spacing={5}>
                  <span className={`cs-dot ${statusDotClass}`} />
                  <Text
                    size="small"
                    type={statusDotClass === 'error' ? 'danger' : 'secondary'}
                  >
                    {statusSummaryText}
                  </Text>
                </Space>
              </div>
              <Text
                size="small"
                type="tertiary"
                style={{ display: 'block', marginTop: 4 }}
              >
                <span className="cs-mono">{accountSummary}</span>
                {' · '}轮询 {remote.polling_interval_sec || 120}s
                {' · '}限速 ↑ {formatSpeedLimitHint(remote.bandwidth_up_kbps || 0)} / ↓{' '}
                {formatSpeedLimitHint(remote.bandwidth_down_kbps || 0)}
                {' · '}
                {remote.crypt_enabled ? 'rclone crypt 加密' : '明文传输'}
                {' · '}
                {remote.schedule_enabled ? '7×24 计划已启用' : '全天候运行'}
              </Text>
            </div>
          </div>

          <Space wrap spacing={8}>
            {remote.status === 'auth_expired' ? (
              <Button
                size="small"
                theme="solid"
                type="danger"
                icon={<IconKey />}
                onClick={() => onOpenReauth(remote)}
              >
                重新认证
              </Button>
            ) : (
              <>
                <Button
                  size="small"
                  theme="solid"
                  type="primary"
                  icon={<IconSync />}
                  disabled={tasks.length === 0}
                  loading={busyAction === 'run'}
                  onClick={() => void handleRunRemote()}
                >
                  立即同步
                </Button>
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={allPaused ? <IconPlay /> : <IconPause />}
                  disabled={tasks.length === 0}
                  loading={busyAction === 'pause' || busyAction === 'resume'}
                  onClick={() => void handleTogglePauseRemote()}
                >
                  {allPaused ? '恢复' : '暂停'}
                </Button>
              </>
            )}
            <Button
              size="small"
              theme="light"
              type="tertiary"
              loading={busyAction === 'test'}
              onClick={() => void handleTestRemote()}
            >
              测试连接
            </Button>
          </Space>
        </div>
      </Card>

      {/* 4-Column Neutral KPI Strip */}
      <div className="cs-kpi-grid">
        <div
          role="button"
          tabIndex={0}
          style={{ cursor: 'pointer' }}
          onClick={() => onSwitchTab('tasks')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault();
              onSwitchTab('tasks');
            }
          }}
        >
          <Card bodyStyle={{ padding: '14px 16px' }}>
            <Text size="small" type="tertiary">
              同步任务
            </Text>
            <Title heading={4} style={{ margin: '4px 0 2px' }}>
              {enabledTasks.length}{' '}
              <Text size="small" type="tertiary">
                / {tasks.length} 个启用
              </Text>
            </Title>
            <Text size="small" type="tertiary">
              {circuitTasks.length > 0
                ? `熔断 ${circuitTasks.length} · 暂停 ${pausedTasks.length}`
                : `运行中 ${runningTasks.length} · 暂停 ${pausedTasks.length}`}
            </Text>
          </Card>
        </div>

        <div
          role="button"
          tabIndex={0}
          style={{ cursor: 'pointer' }}
          onClick={() => onSwitchTab('history')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault();
              onSwitchTab('history');
            }
          }}
        >
          <Card bodyStyle={{ padding: '14px 16px' }}>
            <Text size="small" type="tertiary">
              今日同步
            </Text>
            <Title heading={4} style={{ margin: '4px 0 2px' }}>
              {todayFiles}{' '}
              <Text size="small" type="tertiary">
                文件
              </Text>
            </Title>
            <Text size="small" type="tertiary" className="cs-mono">
              ↑ {formatBytes(todayRemote?.bytes_up ?? 0)} · ↓{' '}
              {formatBytes(todayRemote?.bytes_down ?? 0)}
            </Text>
          </Card>
        </div>

        <Card bodyStyle={{ padding: '14px 16px' }}>
          <Text size="small" type="tertiary">
            实时传输
          </Text>
          <Title heading={4} style={{ margin: '4px 0 2px' }}>
            {remoteTransfers.length}{' '}
            <Text size="small" type="tertiary">
              项活跃
            </Text>
          </Title>
          <Text size="small" type="tertiary" className="cs-mono">
            {remoteTransfers.length > 0 ? formatSpeed(combinedSpeedBps) : '当前无传输队列'}
          </Text>
        </Card>

        <Card bodyStyle={{ padding: '14px 16px' }}>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 6 }}>
            <Text size="small" type="tertiary">
              云端状态
            </Text>
            {quotaTotal > 0 ? (
              <Text size="small" type="tertiary" className="cs-mono">
                {quotaPercent}%
              </Text>
            ) : (
              remote.crypt_enabled && (
                <Button
                  size="small"
                  theme="borderless"
                  type="tertiary"
                  icon={<IconLock size="small" />}
                  style={{ padding: '0 4px', height: 20 }}
                  onClick={() => onOpenCryptGuide(remote)}
                >
                  解密指南
                </Button>
              )
            )}
          </div>

          {quotaTotal > 0 ? (
            <div style={{ marginTop: 4, display: 'flex', flexDirection: 'column', gap: 6 }}>
              <Text strong className="cs-mono" style={{ fontSize: 14 }}>
                {formatBytes(quotaUsed)} / {formatBytes(quotaTotal)}
              </Text>
              <Progress percent={quotaPercent} size="small" />
            </div>
          ) : (
            <div style={{ marginTop: 4, display: 'flex', flexDirection: 'column', gap: 4 }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                <Text
                  strong
                  style={{
                    fontSize: 15,
                    color: conflictCount > 0 ? 'var(--semi-color-warning)' : undefined,
                  }}
                >
                  {conflictCount > 0 ? `${conflictCount} 条待处理冲突` : '双端一致'}
                </Text>
                <Tag
                  size="small"
                  color="grey"
                  type="light"
                  prefixIcon={remote.crypt_enabled ? <IconLock size="small" /> : undefined}
                >
                  {remote.crypt_enabled ? 'rclone crypt' : '明文同步'}
                </Tag>
              </div>
              <Text size="small" type="tertiary">
                {testResult?.ok
                  ? `延迟 ${testResult.latency_ms} ms · 服务端未上报容量`
                  : '点击「测试连接」检查连通与空间配额'}
              </Text>
            </div>
          )}
        </Card>
      </div>

      {/* 2-Column Content Grid */}
      <div className="cs-overview-grid">
        <Card
          title="实时传输速率"
          headerExtraContent={
            <Text size="small" type="tertiary" className="cs-mono">
              {remoteTransfers.length > 0
                ? `${remoteTransfers.length} 项 · ${formatSpeed(combinedSpeedBps)}`
                : '空闲'}
            </Text>
          }
          headerStyle={{ padding: '11px 16px' }}
          bodyStyle={{ padding: '12px 16px', display: 'flex', flexDirection: 'column', gap: 10 }}
        >
          <SpeedChart samples={speedHistory} height={104} />

          {remoteTransfers.length > 0 ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              {remoteTransfers.map((tr) => {
                const pct =
                  tr.bytes_total > 0
                    ? Math.min(100, Math.round((tr.bytes_done / tr.bytes_total) * 100))
                    : 0;
                return (
                  <div
                    key={`${tr.task_id}-${tr.rel_path}-${tr.direction}`}
                    style={{
                      padding: '8px 10px',
                      borderRadius: 6,
                      border: '1px solid var(--semi-color-border)',
                      display: 'flex',
                      flexDirection: 'column',
                      gap: 4,
                    }}
                  >
                    <div
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        gap: 8,
                      }}
                    >
                      <Space spacing={6} style={{ minWidth: 0 }}>
                        {tr.direction === 'upload' ? (
                          <IconArrowUp size="small" style={{ color: 'var(--semi-color-primary)' }} />
                        ) : (
                          <IconArrowDown size="small" style={{ color: 'var(--semi-color-text-2)' }} />
                        )}
                        <Text
                          size="small"
                          className="cs-mono"
                          ellipsis={{ showTooltip: true }}
                          style={{ maxWidth: 260 }}
                        >
                          {tr.rel_path}
                        </Text>
                      </Space>
                      <Text size="small" className="cs-mono" strong>
                        {formatSpeed(tr.speed_bps)}
                      </Text>
                    </div>
                    <Progress percent={pct} size="small" />
                    <div
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                      }}
                    >
                      <Text size="small" type="tertiary" className="cs-mono">
                        {formatBytes(tr.bytes_done)} / {formatBytes(tr.bytes_total)}
                      </Text>
                      <Text size="small" type="tertiary" className="cs-mono">
                        剩余 {tr.eta_sec > 0 ? formatDuration(tr.eta_sec) : '—'}
                      </Text>
                    </div>
                  </div>
                );
              })}
            </div>
          ) : (
            <Text size="small" type="tertiary">
              当前无此连接的活跃传输队列；本地变更或轮询触发后将实时展示进度。
            </Text>
          )}
        </Card>

        <Card
          title={`同步任务概览（${tasks.length}）`}
          headerExtraContent={
            <Space spacing={4}>
              <Button
                size="small"
                theme="borderless"
                type="primary"
                icon={<IconPlus />}
                onClick={onCreateTask}
              >
                新建任务
              </Button>
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                onClick={() => onSwitchTab('tasks')}
              >
                管理全部
              </Button>
            </Space>
          }
          headerStyle={{ padding: '11px 16px' }}
          bodyStyle={{ padding: '12px 16px', display: 'flex', flexDirection: 'column', gap: 8 }}
        >
          {tasks.length === 0 ? (
            <Empty
              style={{ padding: '20px 0' }}
              title="暂无同步任务"
              description="绑定本地 NAS 目录与云端路径即可开始自动同步"
            >
              <Button
                size="small"
                theme="solid"
                type="primary"
                icon={<IconPlus />}
                onClick={onCreateTask}
              >
                新建任务
              </Button>
            </Empty>
          ) : (
            tasks.slice(0, 6).map((task) => {
              const modeLabel = SYNOLOGY_MODE_LABELS[task.mode]?.short ?? task.mode;
              const isRun = ['running', 'scanning', 'diffing'].includes(task.status);
              const isErr =
                task.status === 'circuit_open' ||
                task.status === 'error' ||
                task.status === 'auth_expired';
              const isPaused = task.status === 'paused' || !task.enabled;
              const dotClass = isErr ? 'error' : isRun ? 'syncing' : isPaused ? 'paused' : 'normal';

              return (
                <div
                  key={task.id}
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 10,
                    padding: '9px 11px',
                    borderRadius: 6,
                    border: '1px solid var(--semi-color-border)',
                  }}
                >
                  <div style={{ minWidth: 0, flex: 1 }}>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                      <Text strong ellipsis={{ showTooltip: true }} style={{ maxWidth: 180 }}>
                        {task.name}
                      </Text>
                      <Tag size="small" color="grey" type="light">
                        {modeLabel}
                      </Tag>
                    </div>
                    <Text
                      size="small"
                      type="tertiary"
                      className="cs-mono"
                      ellipsis={{ showTooltip: true }}
                      style={{ display: 'block', marginTop: 2 }}
                    >
                      {task.local_path} ↔ {task.remote_path}
                    </Text>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 6, marginTop: 3 }}>
                      <span className={`cs-dot ${dotClass}`} />
                      <Text size="small" type={isErr ? 'danger' : 'tertiary'}>
                        {getStatusTagMeta(task.status).label}
                      </Text>
                      <Text size="small" type="tertiary" className="cs-mono">
                        · {task.last_sync_at ? formatTimestamp(task.last_sync_at) : '尚未同步'}
                      </Text>
                    </div>
                  </div>

                  <Space spacing={2} style={{ flexShrink: 0 }}>
                    <Tooltip content="立即同步">
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<IconSync />}
                        disabled={isRun}
                        loading={triggeringTaskId === task.id}
                        onClick={() => void handleQuickRunTask(task)}
                      />
                    </Tooltip>
                    <Tooltip content="编辑任务">
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<IconEdit />}
                        onClick={() => onEditTask(task)}
                      />
                    </Tooltip>
                  </Space>
                </div>
              );
            })
          )}
        </Card>
      </div>

      {/* Bottom Recent Synced Files Table */}
      <Card
        title="最近同步文件"
        headerExtraContent={
          <Space spacing={4}>
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<IconRefresh />}
              loading={logsLoading}
              onClick={() => void loadRecentLogs()}
            >
              刷新
            </Button>
            <Button
              size="small"
              theme="borderless"
              type="primary"
              onClick={() => onSwitchTab('history')}
            >
              查看完整历史
            </Button>
          </Space>
        }
        headerStyle={{ padding: '11px 16px' }}
        bodyStyle={{ padding: 0 }}
      >
        <Table
          size="small"
          rowKey="id"
          loading={logsLoading}
          pagination={false}
          columns={logColumns}
          dataSource={recentLogs}
          empty={<Empty style={{ padding: '24px 0' }} description="此连接暂无最近同步文件记录" />}
        />
      </Card>
    </div>
  );
}
