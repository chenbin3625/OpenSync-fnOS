import { useEffect, useMemo, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Empty,
  Progress,
  Spin,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconActivity,
  IconAlertTriangle,
  IconArrowDown,
  IconArrowUp,
  IconCloud,
  IconPlay,
  IconPlus,
  IconRefresh,
  IconSync,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import { api, type RemoteItem, type SyncTaskItem } from '../lib/api';
import { notify } from '../lib/notify';
import { useWSStore } from '../lib/ws';
import {
  DRIVER_META,
  MODE_META,
  formatBytes,
  formatDuration,
  formatSpeed,
  formatTimestamp,
  getStatusTagMeta,
  type SyncModeKey,
} from '../lib/format';
import SpeedChart from '../components/SpeedChart';

const { Text } = Typography;

function getRemoteHealthMeta(remote: RemoteItem): {
  color: 'green' | 'red' | 'orange' | 'grey';
  label: string;
  clickable: boolean;
  hint: string;
} {
  if (remote.status === 'ready') {
    return {
      color: 'green',
      label: '正常',
      clickable: false,
      hint: `${remote.name} (${DRIVER_META[remote.driver]?.shortLabel ?? remote.driver}) 连接正常`,
    };
  }
  if (remote.status === 'auth_expired') {
    return {
      color: 'red',
      label: '凭据过期',
      clickable: true,
      hint: remote.last_error
        ? `凭据已过期：${remote.last_error}（点击前往续期）`
        : '网盘凭据已过期，点击前往网盘管理续期',
    };
  }
  if (remote.status === 'error') {
    return {
      color: 'orange',
      label: '连接异常',
      clickable: true,
      hint: remote.last_error
        ? `最近错误：${remote.last_error}（点击前往排查）`
        : '网盘连接异常，点击前往网盘管理排查',
    };
  }
  return {
    color: 'grey',
    label: remote.status || '未知',
    clickable: false,
    hint: `${remote.name} 当前状态：${remote.status || '未知'}`,
  };
}

export default function DashboardPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const transferSnapshot = useWSStore((s) => s.transferSnapshot);
  const transferUpdatedAt = useWSStore((s) => s.transferUpdatedAt);
  const speedHistory = useWSStore((s) => s.speedHistory);
  const taskStateRevision = useWSStore((s) => s.taskStateRevision);
  const setTransferSnapshot = useWSStore((s) => s.setTransferSnapshot);

  const [runningTaskId, setRunningTaskId] = useState<string | null>(null);

  const {
    data: info,
    isLoading,
    error,
    refetch,
  } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
    refetchInterval: 30_000,
  });

  const { data: stats } = useQuery({
    queryKey: ['system-stats'],
    queryFn: api.getSystemStats,
    refetchInterval: 15_000,
  });

  const { data: remotes = [] } = useQuery({
    queryKey: ['remotes'],
    queryFn: api.listRemotes,
  });

  const { data: tasks = [] } = useQuery({
    queryKey: ['tasks'],
    queryFn: api.listTasks,
  });

  const {
    data: initialTransfers,
    isFetching: transfersFetching,
    refetch: refetchTransfers,
  } = useQuery({
    queryKey: ['active-transfers'],
    queryFn: api.getActiveTransfers,
  });

  useEffect(() => {
    if (taskStateRevision <= 0) return;
    queryClient.invalidateQueries({ queryKey: ['tasks'] });
    queryClient.invalidateQueries({ queryKey: ['system-stats'] });
    queryClient.invalidateQueries({ queryKey: ['system-info'] });
  }, [taskStateRevision, queryClient]);

  useEffect(() => {
    if (error) {
      notify.error(error instanceof Error ? `无法获取同步状态：${error.message}` : '无法获取同步状态', {
        id: 'dashboard-load-error',
      });
    }
  }, [error]);

  const taskNameMap = useMemo(() => {
    const map = new Map<string, string>();
    tasks.forEach((t) => map.set(t.id, t.name));
    return map;
  }, [tasks]);

  const activeSnapshot =
    transferUpdatedAt !== null ? transferSnapshot : (initialTransfers ?? transferSnapshot);

  const handleRefreshTransfers = async () => {
    try {
      const result = await refetchTransfers();
      if (result.data) {
        setTransferSnapshot(result.data);
      }
      notify.success('实时传输状态已刷新', { duration: 2 });
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '刷新传输状态失败');
    }
  };

  const handleQuickRunTask = async (task: SyncTaskItem) => {
    setRunningTaskId(task.id);
    try {
      await api.runTask(task.id);
      notify.success(`已触发任务「${task.name}」立即同步`);
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setRunningTaskId((prev) => (prev === task.id ? null : prev));
    }
  };

  if (isLoading && !info) {
    return (
      <div className="fn-loading-center">
        <Spin size="large" tip="正在加载同步概览..." />
      </div>
    );
  }

  if (error && !info) {
    return (
      <div className="fn-page">
        <Card>
          <Empty
            className="fn-empty"
            image={<IconAlertTriangle className="fn-empty-icon" style={{ color: 'var(--semi-color-danger)' }} />}
            title="无法连接到同步服务"
            description={error instanceof Error ? error.message : '请确认后端服务已启动'}
          >
            <Button type="primary" theme="solid" icon={<IconRefresh />} onClick={() => refetch()}>
              重新加载
            </Button>
          </Empty>
        </Card>
      </div>
    );
  }

  const todayStats = stats?.today ?? {
    uploaded_cnt: 0,
    downloaded_cnt: 0,
    failed_cnt: 0,
    bytes_up: 0,
    bytes_down: 0,
  };

  const enabledTasksCount = tasks.filter((t) => t.enabled).length;
  const activeTasksCount = tasks.filter((t) => ['running', 'scanning', 'diffing'].includes(t.status)).length;
  const readyRemotesCount =
    stats?.remotes_summary.ready ?? remotes.filter((r) => r.status === 'ready').length;
  const abnormalRemotesCount =
    (stats?.remotes_summary.auth_expired ?? remotes.filter((r) => r.status === 'auth_expired').length) +
    (stats?.remotes_summary.error ?? remotes.filter((r) => r.status === 'error').length);
  const openConflicts = info?.db.open_conflicts ?? 0;
  const todayTotalFiles = todayStats.uploaded_cnt + todayStats.downloaded_cnt;

  return (
    <div className="fn-page">
      {/* Top 4 File-Sync KPI Cards */}
      <div className="fn-stat-grid">
        <div
          role="button"
          tabIndex={0}
          className="fn-stat-trigger"
          onClick={() => navigate('/tasks')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') navigate('/tasks');
          }}
        >
          <Card className="fn-stat-card" bodyStyle={{ padding: '14px 16px' }}>
            <div className="fn-stat-label">
              <span>同步任务</span>
              <IconSync style={{ color: 'var(--semi-color-primary)' }} />
            </div>
            <div className="fn-stat-value">
              <span>{info?.db.tasks_count ?? tasks.length}</span>
              <span className="fn-stat-unit">个</span>
            </div>
            <div className="fn-stat-sub">
              <span>已启用 {enabledTasksCount}</span>
              <span>·</span>
              <span>运行中 {activeTasksCount}</span>
            </div>
          </Card>
        </div>

        <div
          role="button"
          tabIndex={0}
          className="fn-stat-trigger"
          onClick={() => navigate('/remotes')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') navigate('/remotes');
          }}
        >
          <Card className="fn-stat-card" bodyStyle={{ padding: '14px 16px' }}>
            <div className="fn-stat-label">
              <span>已连网盘</span>
              <IconCloud style={{ color: 'var(--semi-color-info)' }} />
            </div>
            <div className="fn-stat-value">
              <span>{info?.db.remotes_count ?? remotes.length}</span>
              <span className="fn-stat-unit">个</span>
            </div>
            <div className="fn-stat-sub">
              {abnormalRemotesCount > 0 ? (
                <Tag size="small" color="red" type="light">
                  {abnormalRemotesCount} 个异常
                </Tag>
              ) : (
                <span>正常在线 {readyRemotesCount} 个</span>
              )}
            </div>
          </Card>
        </div>

        <div
          role="button"
          tabIndex={0}
          className="fn-stat-trigger"
          onClick={() => navigate('/activity')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') navigate('/activity');
          }}
        >
          <Card className="fn-stat-card" bodyStyle={{ padding: '14px 16px' }}>
            <div className="fn-stat-label">
              <span>今日传输</span>
              <IconActivity style={{ color: 'var(--semi-color-success)' }} />
            </div>
            <div className="fn-stat-value">
              <span>{todayTotalFiles.toLocaleString()}</span>
              <span className="fn-stat-unit">文件</span>
            </div>
            <div className="fn-stat-sub fn-mono">
              <span>↑ {formatBytes(todayStats.bytes_up)}</span>
              <span>·</span>
              <span>↓ {formatBytes(todayStats.bytes_down)}</span>
            </div>
          </Card>
        </div>

        <div
          role="button"
          tabIndex={0}
          className="fn-stat-trigger"
          onClick={() => navigate('/activity')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') navigate('/activity');
          }}
        >
          <Card className="fn-stat-card" bodyStyle={{ padding: '14px 16px' }}>
            <div className="fn-stat-label">
              <span>待处理冲突</span>
              {openConflicts > 0 ? (
                <IconAlertTriangle style={{ color: 'var(--semi-color-warning)' }} />
              ) : (
                <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />
              )}
            </div>
            <div className="fn-stat-value">
              <span>{openConflicts}</span>
              <span className="fn-stat-unit">条</span>
            </div>
            <div className="fn-stat-sub">
              {openConflicts > 0 ? (
                <Tag size="small" color="orange" type="light">
                  需人工核查
                </Tag>
              ) : (
                <Tag size="small" color="green" type="light">
                  双端一致
                </Tag>
              )}
            </div>
          </Card>
        </div>
      </div>

      {/* Live Transfers & Speed Chart */}
      <Card
        title={
          <div className="fn-card-title">
            <IconActivity style={{ color: 'var(--semi-color-primary)' }} />
            <span>实时传输</span>
            <Tag size="small" color={activeSnapshot.transfers.length > 0 ? 'blue' : 'grey'} type="light">
              活跃 {activeSnapshot.transfers.length} 项
            </Tag>
            <Tag size="small" color="blue" type="light" prefixIcon={<IconArrowUp />}>
              {formatSpeed(activeSnapshot.upload_bps)}
            </Tag>
            <Tag size="small" color="green" type="light" prefixIcon={<IconArrowDown />}>
              {formatSpeed(activeSnapshot.download_bps)}
            </Tag>
          </div>
        }
        headerExtraContent={
          <Button
            size="small"
            theme="light"
            type="tertiary"
            icon={<IconRefresh />}
            loading={transfersFetching}
            onClick={handleRefreshTransfers}
          >
            刷新
          </Button>
        }
        bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 12 }}
      >
        <SpeedChart samples={speedHistory} />

        {activeSnapshot.transfers.length === 0 ? (
          <div className="fn-page-toolbar" style={{ minHeight: 'auto' }}>
            <Text type="tertiary" size="small">
              当前无正在传输的文件，触发同步或本地文件变更时将实时推送进度与速率。
            </Text>
            <Button size="small" theme="light" type="primary" onClick={() => navigate('/tasks')}>
              前往同步任务
            </Button>
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            {activeSnapshot.transfers.map((item, idx) => {
              const percent =
                item.bytes_total > 0
                  ? Math.min(100, Math.round((item.bytes_done / item.bytes_total) * 100))
                  : 0;
              const isUpload = item.direction === 'upload';
              const taskLabel = taskNameMap.get(item.task_id) ?? item.task_id.slice(0, 8);
              return (
                <div key={`${item.task_id}-${item.rel_path}-${idx}`} className="fn-transfer-item">
                  <div className="fn-transfer-item-head">
                    <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                      <Tag
                        size="small"
                        color={isUpload ? 'blue' : 'green'}
                        type="light"
                        prefixIcon={isUpload ? <IconArrowUp /> : <IconArrowDown />}
                      >
                        {isUpload ? '上传' : '下载'}
                      </Tag>
                      <Tag size="small" color="grey" type="light">
                        {taskLabel}
                      </Tag>
                      <span
                        className="fn-mono"
                        style={{
                          fontWeight: 500,
                          overflow: 'hidden',
                          textOverflow: 'ellipsis',
                          whiteSpace: 'nowrap',
                        }}
                        title={item.rel_path}
                      >
                        {item.rel_path}
                      </span>
                    </div>
                    <span className="fn-mono" style={{ fontWeight: 600, color: 'var(--semi-color-primary)' }}>
                      {formatSpeed(item.speed_bps)}
                    </span>
                  </div>

                  <Progress
                    percent={percent}
                    showInfo
                    size="small"
                    stroke={isUpload ? 'var(--semi-color-primary)' : 'var(--semi-color-success)'}
                    aria-label={item.rel_path}
                  />

                  <div className="fn-transfer-meta fn-mono">
                    <span>
                      {formatBytes(item.bytes_done)} / {formatBytes(item.bytes_total)}
                    </span>
                    <span>
                      剩余 {item.eta_sec > 0 ? formatDuration(item.eta_sec) : '计算中...'}
                    </span>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </Card>

      {/* Bottom 2-Column File Sync Workspace */}
      <div className="fn-two-col">
        {/* Quick Sync Tasks */}
        <Card
          title={
            <span className="fn-card-title">
              <IconSync style={{ color: 'var(--semi-color-primary)' }} />
              <span>同步任务</span>
            </span>
          }
          headerExtraContent={
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              onClick={() => navigate('/tasks')}
            >
              管理全部
            </Button>
          }
          bodyStyle={{ padding: '14px 16px' }}
        >
          {tasks.length === 0 ? (
            <Empty
              className="fn-empty"
              style={{ padding: '20px 0' }}
              image={<IconSync className="fn-empty-icon" />}
              title="暂无同步任务"
              description="配置本地目录与云盘路径后即可自动同步文件。"
            >
              <Button
                size="small"
                type="primary"
                theme="solid"
                icon={<IconPlus />}
                onClick={() => navigate('/tasks')}
              >
                新建同步任务
              </Button>
            </Empty>
          ) : (
            <div className="fn-quick-task-list">
              {tasks.slice(0, 6).map((task) => {
                const modeMeta = MODE_META[task.mode as SyncModeKey] ?? MODE_META.upload_only;
                const statusMeta = getStatusTagMeta(task.status);
                const isRunning = ['running', 'scanning', 'diffing'].includes(task.status);
                const isCircuitOpen = task.status === 'circuit_open';
                return (
                  <div key={task.id} className="fn-quick-task-row">
                    <div className="fn-quick-task-main">
                      <div className="fn-quick-task-top">
                        <span className="fn-quick-task-name">{task.name}</span>
                        <Tag size="small" color={modeMeta.color} type="light">
                          {modeMeta.label}
                        </Tag>
                        <Tag size="small" color={statusMeta.color} type="light">
                          {statusMeta.label}
                        </Tag>
                      </div>
                      <span className="fn-quick-task-path" title={`${task.local_path} → ${task.remote_path}`}>
                        {task.local_path} → {task.remote_path} ·{' '}
                        {task.last_sync_at ? formatTimestamp(task.last_sync_at) : '尚未同步'}
                      </span>
                    </div>
                    <Button
                      size="small"
                      theme="light"
                      type="primary"
                      icon={<IconPlay />}
                      disabled={isRunning || isCircuitOpen}
                      loading={runningTaskId === task.id}
                      onClick={() => handleQuickRunTask(task)}
                    >
                      同步
                    </Button>
                  </div>
                );
              })}
            </div>
          )}
        </Card>

        {/* Remote Health & Today Breakdown */}
        <Card
          title={
            <span className="fn-card-title">
              <IconCloud style={{ color: 'var(--semi-color-info)' }} />
              <span>网盘与今日明细</span>
            </span>
          }
          headerExtraContent={
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              onClick={() => navigate('/remotes')}
            >
              管理网盘
            </Button>
          }
          bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 14 }}
        >
          <div className="fn-today-metrics">
            <div className="fn-today-metric">
              <span className="fn-today-metric-label">
                <IconArrowUp style={{ color: 'var(--semi-color-primary)' }} /> 今日上传
              </span>
              <div className="fn-today-metric-val">
                <strong>{todayStats.uploaded_cnt.toLocaleString()}</strong>
                <span className="fn-today-metric-unit">文件</span>
              </div>
              <span className="fn-mono" style={{ color: 'var(--semi-color-text-2)' }}>
                {formatBytes(todayStats.bytes_up)}
              </span>
            </div>

            <div className="fn-today-metric">
              <span className="fn-today-metric-label">
                <IconArrowDown style={{ color: 'var(--semi-color-success)' }} /> 今日下载
              </span>
              <div className="fn-today-metric-val">
                <strong>{todayStats.downloaded_cnt.toLocaleString()}</strong>
                <span className="fn-today-metric-unit">文件</span>
              </div>
              <span className="fn-mono" style={{ color: 'var(--semi-color-text-2)' }}>
                {formatBytes(todayStats.bytes_down)}
              </span>
            </div>

            <div
              className="fn-today-metric"
              style={todayStats.failed_cnt > 0 ? { cursor: 'pointer' } : undefined}
              onClick={todayStats.failed_cnt > 0 ? () => navigate('/activity') : undefined}
            >
              <span className="fn-today-metric-label">
                <IconAlertTriangle
                  style={{
                    color:
                      todayStats.failed_cnt > 0
                        ? 'var(--semi-color-danger)'
                        : 'var(--semi-color-text-2)',
                  }}
                />{' '}
                今日失败
              </span>
              <div className="fn-today-metric-val">
                <strong
                  style={{
                    color:
                      todayStats.failed_cnt > 0
                        ? 'var(--semi-color-danger)'
                        : 'var(--semi-color-text-0)',
                  }}
                >
                  {todayStats.failed_cnt.toLocaleString()}
                </strong>
                <span className="fn-today-metric-unit">次</span>
              </div>
              <span className="fn-today-metric-unit">
                {todayStats.failed_cnt > 0 ? '点击查看日志' : '运行正常'}
              </span>
            </div>
          </div>

          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            <div className="fn-field-header">
              <span className="fn-section-title">网盘连接状态</span>
              <span className="fn-mono" style={{ color: 'var(--semi-color-text-2)' }}>
                正常 {readyRemotesCount} / {stats?.remotes_summary.total ?? remotes.length}
              </span>
            </div>

            <div className="fn-health-pills">
              {remotes.length === 0 ? (
                <Text type="tertiary" size="small">
                  暂未添加网盘连接。{' '}
                  <Text link size="small" onClick={() => navigate('/remotes')}>
                    前往添加
                  </Text>
                </Text>
              ) : (
                remotes.map((remote) => {
                  const health = getRemoteHealthMeta(remote);
                  const driverShort = DRIVER_META[remote.driver]?.shortLabel ?? remote.driver;
                  return (
                    <Tooltip key={remote.id} content={health.hint} position="top">
                      <Tag
                        size="small"
                        color={health.color}
                        type="light"
                        className={health.clickable ? 'fn-health-pill fn-health-pill-clickable' : 'fn-health-pill'}
                        onClick={health.clickable ? () => navigate('/remotes') : undefined}
                      >
                        <span className={`fn-health-dot ${health.color}`} aria-hidden="true" />
                        <span>{remote.name}</span>
                        <span style={{ opacity: 0.72 }}>({driverShort})</span>
                        <span>· {health.label}</span>
                      </Tag>
                    </Tooltip>
                  );
                })
              )}
            </div>
          </div>
        </Card>
      </div>
    </div>
  );
}
