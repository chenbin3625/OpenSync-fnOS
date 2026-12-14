import { useEffect, useMemo, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  List,
  Popover,
  Progress,
  Skeleton,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import type { TagColor } from '@douyinfe/semi-ui/lib/es/tag';
import {
  IconActivity,
  IconArrowDown,
  IconArrowUp,
  IconCloudStroked,
  IconEdit,
  IconKey,
  IconLayers,
  IconPlus,
  IconRefresh,
  IconSync,
  IconUpload,
} from '@douyinfe/semi-icons';
import {
  api,
  type ActiveTransfer,
  type RemoteItem,
  type RemoteTestResult,
  type SyncTaskItem,
  type SystemStats,
  type TaskTransferProgress,
  type TransferLogItem,
} from '../../lib/api';
import { isTrimAclPermissionError } from '../../lib/aclDiagnosis';
import { describeRemoteError } from '../../lib/remoteError';
import {
  ACTION_TYPE_TEXT,
  SYNOLOGY_MODE_LABELS,
  getSyncDirectionArrow,
} from '../../lib/cloudsync';
import {
  formatBytes,
  formatDuration,
  formatSpeed,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { operationsApi, type HealthTask, type PendingItem } from '../../lib/operationsApi';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import { useViewport } from '../../lib/useViewport';
import {
  EmptyState,
  ListSkeleton,
  STATUS_TONE_TAG_COLOR,
  StatusBadge,
  StatusTag,
  TableSkeleton,
  type StatusTone,
} from '../SemiFeedback';
import RemoteErrorNotice from '../RemoteErrorNotice';
import TrimAclHint from '../TrimAclHint';

const { Text } = Typography;

function splitSpeedDisplay(bps: number): { value: string; unit: string } {
  if (!Number.isFinite(bps) || bps <= 0) {
    return { value: '0', unit: 'B/s' };
  }
  const formatted = formatSpeed(bps).trim();
  const idx = formatted.indexOf(' ');
  if (idx === -1) return { value: formatted, unit: '' };
  return { value: formatted.slice(0, idx), unit: formatted.slice(idx + 1) };
}

function progressPercent(
  filesDone: number,
  filesTotal: number,
  bytesDone: number,
  bytesTotal: number,
): number {
  if (bytesTotal > 0) {
    return Math.min(100, Math.max(0, Math.round((bytesDone / bytesTotal) * 100)));
  }
  if (filesTotal > 0) {
    return Math.min(100, Math.max(0, Math.round((filesDone / filesTotal) * 100)));
  }
  return 0;
}

function getHealthTaskMeta(report: HealthTask): {
  label: string;
  color: TagColor;
  accent: StatusTone;
} {
  if (!report.enabled || report.status === 'paused') {
    return { label: '已暂停', color: 'grey', accent: 'paused' };
  }
  if (report.status === 'error' || report.status === 'failed' || report.status === 'circuit_open') {
    const meta = getStatusTagMeta(report.status);
    return { label: meta.label, color: 'red', accent: 'error' };
  }
  if (report.status === 'auth_expired') {
    return { label: '凭据过期', color: 'orange', accent: 'error' };
  }
  if (report.status === 'partial') {
    return { label: '部分失败', color: 'amber', accent: 'warn' };
  }
  if (['running', 'scanning', 'diffing'].includes(report.status)) {
    const meta = getStatusTagMeta(report.status);
    return { label: meta.label, color: meta.color, accent: 'syncing' };
  }
  if (report.status === 'idle') {
    if (report.consecutive_failures > 0 || report.long_time_without_sync) {
      return { label: '空闲', color: 'amber', accent: 'warn' };
    }
    return { label: '空闲', color: 'green', accent: 'normal' };
  }
  const meta = getStatusTagMeta(report.status);
  return {
    label: meta.label,
    color: meta.color,
    accent: report.consecutive_failures > 0 || report.long_time_without_sync ? 'warn' : 'normal',
  };
}

export interface OverviewTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  tasksLoading?: boolean;
  stats: SystemStats | null;
  statsLoading?: boolean;
  activeTransfers: ActiveTransfer[];
  taskProgress: TaskTransferProgress[];
  conflictCount: number;
  pendingItems?: PendingItem[];
  pendingLoading: boolean;
  onRefreshAll: () => void;
  onOpenReauth: (remote: RemoteItem) => void;
  onSwitchTab: (
    tab: 'overview' | 'tasks' | 'schedule' | 'settings' | 'history',
    subView?: 'logs' | 'conflicts' | 'runs',
  ) => void;
  onCreateTask: () => void;
  onEditTask: (task: SyncTaskItem) => void;
}

export default function OverviewTab({
  remote,
  tasks,
  tasksLoading = false,
  stats,
  statsLoading = false,
  activeTransfers,
  taskProgress,
  conflictCount,
  pendingItems = [],
  pendingLoading,
  onRefreshAll,
  onOpenReauth,
  onSwitchTab,
  onCreateTask,
  onEditTask,
}: OverviewTabProps) {
  const { isMobile, isCompact, isWide, isNarrow } = useViewport();
  const showCardLayout = isMobile || isNarrow;
  const { result: testResult, testing, run: runTest } = useConnectivityTest<RemoteTestResult>(
    JSON.stringify([remote.id, remote.proxy_url]),
  );
  const [triggeringTaskId, setTriggeringTaskId] = useState<string | null>(null);
  const { data: recentLogsPage, isFetching: logsLoading } = useQuery({
    queryKey: ['transfer-logs', 'overview', remote.id, tasks.length],
    staleTime: 0,
    queryFn: ({ signal }) => api.searchLogs({ remote_id: remote.id, limit: 12 }, signal),
  });
  const recentLogs = recentLogsPage?.items ?? [];
  const health = useQuery({ queryKey: ['health-report'], queryFn: operationsApi.getHealthReport, refetchInterval: 30000 });
  const credentialExpiry = useQuery({ queryKey: ['credential-expiry'], queryFn: operationsApi.getCredentialExpiry, refetchInterval: 30000 });
  const expiry = credentialExpiry.data?.find((item) => item.remote_id === remote.id);
  const healthByTask = useMemo(
    () => new Map(health.data?.tasks.map((task) => [task.task_id, task])),
    [health.data],
  );
  const healthRows = useMemo(() => {
    if (!health.data) return [];
    return tasks
      .map((task) => {
        const report = healthByTask.get(task.id);
        if (!report) return null;
        return { task, report, meta: getHealthTaskMeta(report) };
      })
      .filter((item): item is NonNullable<typeof item> => item !== null);
  }, [health.data, healthByTask, tasks]);
  const healthSummary = useMemo(() => {
    let errorCount = 0;
    let warnCount = 0;
    let pendingTotal = 0;
    for (const row of healthRows) {
      if (row.meta.accent === 'error') {
        errorCount += 1;
      } else if (row.meta.accent === 'warn') {
        warnCount += 1;
      }
      if (typeof row.report.pending_count === 'number' && row.report.pending_count > 0) {
        pendingTotal += row.report.pending_count;
      }
    }
    return { errorCount, warnCount, pendingTotal };
  }, [healthRows]);
  const pendingKinds = new Set(pendingItems.map((item) => item.kind));
  const hasCenterIssue = pendingItems.length > 0;
  const showExpiryWarning =
    !pendingLoading &&
    (expiry?.status === 'expiring' || expiry?.status === 'expired') &&
    !expiry.auto_refresh &&
    !pendingKinds.has('credential_expiring') &&
    remote.status !== 'auth_expired';

  const taskIdSet = useMemo(() => new Set(tasks.map((t) => t.id)), [tasks]);
  const taskPathMap = useMemo(() => {
    const map = new Map<string, string>();
    tasks.forEach((t) => map.set(t.id, t.local_path));
    return map;
  }, [tasks]);

  const remoteTransfers = useMemo(
    () => activeTransfers.filter((tr) => taskIdSet.has(tr.task_id)),
    [activeTransfers, taskIdSet],
  );

  const remoteTaskProgress = useMemo(
    () => taskProgress.filter((item) => taskIdSet.has(item.task_id)),
    [taskProgress, taskIdSet],
  );

  const taskProgressByTask = useMemo(() => {
    const map = new Map<string, TaskTransferProgress[]>();
    for (const item of remoteTaskProgress) {
      const list = map.get(item.task_id);
      if (list) {
        list.push(item);
      } else {
        map.set(item.task_id, [item]);
      }
    }
    return map;
  }, [remoteTaskProgress]);

  const overallProgress = useMemo(
    () => remoteTaskProgress.reduce(
      (acc, item) => ({
        filesDone: acc.filesDone + item.files_done,
        filesTotal: acc.filesTotal + item.files_total,
        bytesDone: acc.bytesDone + item.bytes_done,
        bytesTotal: acc.bytesTotal + item.bytes_total,
      }),
      { filesDone: 0, filesTotal: 0, bytesDone: 0, bytesTotal: 0 },
    ),
    [remoteTaskProgress],
  );
  const overallPercent = progressPercent(
    overallProgress.filesDone,
    overallProgress.filesTotal,
    overallProgress.bytesDone,
    overallProgress.bytesTotal,
  );
  const hasOverallProgress = overallProgress.filesTotal > 0 || overallProgress.bytesTotal > 0;

  const runningTasks = useMemo(
    () => tasks.filter((t) => ['running', 'scanning', 'diffing'].includes(t.status)),
    [tasks],
  );
  const circuitTasks = tasks.filter((task) => task.status === 'circuit_open' &&
    !pendingItems.some((item) => item.kind === 'circuit_open' && item.task_id === task.id));
  const pausedTasks = useMemo(
    () => tasks.filter((t) => t.status === 'paused' || !t.enabled),
    [tasks],
  );

  const todayRemote = stats?.today_by_remote?.[remote.id];
  const todayFiles = (todayRemote?.uploaded_cnt ?? 0) + (todayRemote?.downloaded_cnt ?? 0);
  const combinedSpeedBps = useMemo(
    () => remoteTransfers.reduce((sum, tr) => sum + (tr.speed_bps || 0), 0),
    [remoteTransfers],
  );

  const handleTestRemote = () => runTest(
    (signal) => api.testRemote(remote.id, signal),
    (res) => {
      if (res.ok) {
        const quotaPart =
          res.account?.total_bytes && res.account.total_bytes > 0
            ? ` · 已用 ${formatBytes(res.account.used_bytes ?? 0)} / ${formatBytes(res.account.total_bytes)}`
            : '';
        notify.success(`连接「${remote.name}」正常（延迟 ${res.latency_ms} ms${quotaPart}）`);
      } else {
        notify.error(res.message || '连接测试未通过');
      }
    },
    (err) => notify.error(err instanceof Error ? err.message : '测试连接失败'),
  );

  const handleTestCard = () => {
    if (!testing) void handleTestRemote();
  };

  const runTestRef = useRef(runTest);
  runTestRef.current = runTest;
  useEffect(() => {
    void runTestRef.current(
      (signal) => api.testRemote(remote.id, signal),
      () => {},
      () => {},
    );
  }, [remote.id]);

  const handleQuickRunTask = async (task: SyncTaskItem) => {
    setTriggeringTaskId(task.id);
    try {
      const result = await api.runTask(task.id);
      notify.success(result.status === 'queued'
        ? `任务「${task.local_path}」已排队等待同步`
        : `已触发任务「${task.local_path}」立即同步`);
      onRefreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setTriggeringTaskId((prev) => (prev === task.id ? null : prev));
    }
  };

  const quotaTotal = testResult?.account?.total_bytes ?? 0;
  const quotaUsed = testResult?.account?.used_bytes ?? 0;
  const quotaPercent = quotaTotal > 0 ? Math.min(100, Math.round((quotaUsed / quotaTotal) * 100)) : 0;

  const kpiPlaceholder = (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 6, marginTop: 4 }}>
      <Skeleton.Title style={{ width: '58%', height: 22 }} />
      <Skeleton.Paragraph rows={1} style={{ width: '82%' }} />
    </div>
  );

  const logColumns = useMemo<ColumnProps<TransferLogItem>[]>(() => [
    {
      title: '时间',
      dataIndex: 'created_at',
      width: '18%',
      render: (ts: number) => (
        <Text
          className="cs-mono"
          ellipsis={{ showTooltip: true }}
          style={{ display: 'block', maxWidth: '100%' }}
        >
          {formatTimestamp(ts)}
        </Text>
      ),
    },
    {
      title: '动作',
      dataIndex: 'action_type',
      width: '12%',
      render: (action: string, record) => (
        <span title={ACTION_TYPE_TEXT[action] ?? action} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag
            size="small"
            color={record.status === 'failed' ? 'red' : 'grey'}
            type="light"
            style={{ whiteSpace: 'nowrap' }}
          >
            {ACTION_TYPE_TEXT[action] ?? action}
          </Tag>
        </span>
      ),
    },
    {
      title: '文件路径 / 任务',
      dataIndex: 'rel_path',
      width: '50%',
      ellipsis: { showTitle: false },
      render: (path: string, record) => {
        const isAclErr = Boolean(record.error_msg && isTrimAclPermissionError(record.error_msg));
        return (
          <div style={{ minWidth: 0, width: '100%' }}>
            <Text
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%' }}
            >
              {path}
            </Text>
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%', marginTop: 2 }}
            >
              {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
            </Text>
            {record.error_msg &&
              (isAclErr ? (
                <Popover
                  trigger="click"
                  position="bottomLeft"
                  content={
                    <div
                      style={{
                        maxWidth: 'min(480px, calc(100vw - 32px))',
                        padding: '10px 12px',
                        display: 'flex',
                        flexDirection: 'column',
                        gap: 8,
                      }}
                    >
                      <Text strong type="danger" size="small">
                        传输权限异常
                      </Text>
                      <div
                        className="cs-code"
                        style={{
                          maxHeight: 160,
                          overflowY: 'auto',
                          whiteSpace: 'pre-wrap',
                          wordBreak: 'break-all',
                          color: 'var(--semi-color-danger)',
                        }}
                      >
                        {record.error_msg}
                      </div>
                      <TrimAclHint
                        error={record.error_msg}
                        localPath={taskPathMap.get(record.task_id)}
                        relPath={record.rel_path}
                        compact
                      />
                    </div>
                  }
                >
                  <span
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: 6,
                      marginTop: 2,
                      cursor: 'pointer',
                      minWidth: 0,
                      width: '100%',
                    }}
                  >
                    <Text
                      size="small"
                      type="danger"
                      ellipsis={{ showTooltip: true }}
                      style={{ minWidth: 0, flex: '0 1 auto' }}
                    >
                      {record.error_msg}
                    </Text>
                    <Tag size="small" color="amber" type="light" style={{ flexShrink: 0 }}>
                      权限排查
                    </Tag>
                  </span>
                </Popover>
              ) : (
                <Text
                  size="small"
                  type="danger"
                  ellipsis={{ showTooltip: true }}
                  style={{ display: 'block', maxWidth: '100%', marginTop: 2 }}
                >
                  {record.error_msg}
                </Text>
              ))}
          </div>
        );
      },
    },
    {
      title: '大小',
      dataIndex: 'bytes',
      width: '10%',
      render: (bytes: number) => (
        <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)', whiteSpace: 'nowrap' }}>
          {formatBytes(bytes)}
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: '10%',
      render: (status: string) => {
        const meta = getStatusTagMeta(status);
        return (
          <StatusTag
            label={status === 'failed' || status === 'error' ? '失败' : meta.label}
            color={meta.color}
          />
        );
      },
    },
  ], [taskPathMap]);

  const speedParts = useMemo(() => splitSpeedDisplay(combinedSpeedBps), [combinedSpeedBps]);

  const cardHeaderPadding = isMobile ? '10px 12px' : isWide ? '13px 18px' : '11px 16px';
  const cardBodyPadding = isMobile ? '10px 12px' : isWide ? '14px 18px' : '12px 16px';

  return (
    <div className="cs-stack">
      {/* Conditional Alert Banners */}
      {!pendingLoading && !pendingKinds.has('remote_error') && (remote.status === 'error' ||
        (Boolean(remote.last_error) && remote.status !== 'auth_expired')) && (
        <RemoteErrorNotice
          message={remote.last_error}
          status={remote.status}
          onEdit={() => onOpenReauth(remote)}
          onTest={handleTestCard}
          testing={testing}
        />
      )}

      {!pendingLoading && remote.status === 'auth_expired' && !pendingKinds.has('credential_expired') && (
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

      {!pendingLoading && circuitTasks.length > 0 && (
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
                {circuitTasks.map((t) => t.local_path).join('、')}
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

      {!pendingLoading && conflictCount > 0 && !pendingKinds.has('conflicts') && (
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
                onClick={() => onSwitchTab('history', 'conflicts')}
              >
                查看冲突
              </Button>
            </div>
          }
        />
      )}

      {/* 4-Column Responsive Equal-Height KPI Grid */}
      <div className="cs-kpi-grid cs-metrics-grid">
        <Card className="cs-metric-card" shadows="hover" bodyStyle={{ padding: 0 }}>
          <Button
            theme="borderless"
            type="tertiary"
            block
            className="cs-metric-btn"
            onClick={() => onSwitchTab('tasks')}
          >
            <span className="cs-metric-label">
              {!isCompact && (
                <span className="cs-tile cs-tile-blue">
                  <IconLayers />
                </span>
              )}
              <span>同步任务</span>
            </span>
            <Skeleton active loading={tasksLoading} placeholder={kpiPlaceholder}>
              <span className="cs-metric-value-row">
                <strong className="cs-metric-value">
                  {tasks.length}
                  <small className="cs-metric-unit">个</small>
                </strong>
              </span>
              <span className="cs-metric-detail cs-truncate">
                {circuitTasks.length > 0
                  ? `熔断 ${circuitTasks.length} · 暂停 ${pausedTasks.length}`
                  : `${runningTasks.length} 运行 · ${pausedTasks.length} 暂停`}
              </span>
            </Skeleton>
          </Button>
        </Card>

        <Card className="cs-metric-card" shadows="hover" bodyStyle={{ padding: 0 }}>
          <Button
            theme="borderless"
            type="tertiary"
            block
            className="cs-metric-btn"
            onClick={() => onSwitchTab('history', 'logs')}
          >
            <span className="cs-metric-label">
              {!isCompact && (
                <span className="cs-tile cs-tile-green">
                  <IconUpload />
                </span>
              )}
              <span>今日同步</span>
            </span>
            <Skeleton active loading={statsLoading && !stats} placeholder={kpiPlaceholder}>
              <span className="cs-metric-value-row">
                <strong className="cs-metric-value">
                  {todayFiles}
                  <small className="cs-metric-unit">个文件</small>
                </strong>
              </span>
              <span className="cs-metric-detail cs-mono cs-truncate">
                ↑ {formatBytes(todayRemote?.bytes_up ?? 0)}&nbsp;&nbsp;↓ {formatBytes(todayRemote?.bytes_down ?? 0)}
              </span>
            </Skeleton>
          </Button>
        </Card>

        <Card className="cs-metric-card" shadows="hover" bodyStyle={{ padding: 0 }}>
          <div className="cs-metric-static">
            <span className="cs-metric-label">
              {!isCompact && (
                <span className="cs-tile cs-tile-purple">
                  <IconActivity />
                </span>
              )}
              <span>实时传输</span>
            </span>
            <span className="cs-metric-value-row">
              <strong className="cs-metric-value">
                {speedParts.value}
                {speedParts.unit && <small className="cs-metric-unit">{speedParts.unit}</small>}
              </strong>
            </span>
            <span className="cs-metric-detail cs-truncate">
              {hasOverallProgress
                ? `${overallPercent}% · ${formatBytes(overallProgress.bytesDone)} / ${formatBytes(overallProgress.bytesTotal)}`
                : remoteTransfers.length > 0
                  ? `${remoteTransfers.length} 个文件传输中`
                  : '当前无传输'}
            </span>
          </div>
        </Card>

        <Card className="cs-metric-card" shadows="hover" bodyStyle={{ padding: 0 }}>
          <Button
            theme="borderless"
            type="tertiary"
            block
            className="cs-metric-btn"
            aria-label="测试云端连通性与配额"
            onClick={handleTestCard}
          >
            <span className="cs-metric-label">
              {!isCompact && (
                <span className="cs-tile cs-tile-orange">
                  <IconCloudStroked />
                </span>
              )}
              <span>{quotaTotal > 0 ? '云端容量' : '云端状态'}</span>
            </span>
            {quotaTotal > 0 ? (
              <>
                <span className="cs-metric-value-row">
                  <strong className="cs-metric-value">{quotaPercent}%</strong>
                  {!isMobile && (
                    <Progress
                      percent={quotaPercent}
                      stroke="var(--semi-color-success)"
                      style={{ flex: 1, minWidth: 36 }}
                    />
                  )}
                </span>
                <span className="cs-metric-detail cs-mono cs-truncate">
                  {formatBytes(quotaUsed)} / {formatBytes(quotaTotal)}
                </span>
              </>
            ) : (
              <>
                <span className="cs-metric-value-row">
                  <strong
                    className="cs-metric-value cs-metric-value-text"
                    style={{
                      color: testResult
                        ? testResult.ok
                          ? 'var(--semi-color-success)'
                          : 'var(--semi-color-danger)'
                        : undefined,
                    }}
                  >
                    {testing
                      ? '检测中'
                      : testResult
                        ? testResult.ok
                          ? '连接正常'
                          : '连接异常'
                        : '待检测'}
                  </strong>
                </span>
                <span className="cs-metric-detail cs-truncate">
                  {testResult?.ok
                    ? `延迟 ${testResult.latency_ms} ms`
                    : testResult
                        ? hasCenterIssue
                          ? '待处理中心有重要通知'
                          : describeRemoteError(
                          testResult.message || remote.last_error,
                          remote.status,
                            ).summary
                      : '点击测试连接与配额'}
                </span>
              </>
            )}
          </Button>
        </Card>
      </div>

      {/* 2-Column Content Grid */}
      <div className="cs-overview-split">
        <Card
          title="同步任务队列"
          headerExtraContent={remoteTransfers.length > 0 && (
            <Text size="small" type="tertiary" className="cs-mono">
              {remoteTransfers.length} 项同步中
            </Text>
          )}
          headerStyle={{ padding: cardHeaderPadding }}
          bodyStyle={{
            padding: cardBodyPadding,
            display: 'flex',
            flexDirection: 'column',
            gap: 10,
            flex: 1,
            minHeight: 0,
          }}
          style={{ height: '100%', minWidth: 0, display: 'flex', flexDirection: 'column' }}
        >
          {hasOverallProgress && (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4, padding: '0 2px' }}>
              <div
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  gap: 8,
                }}
              >
                <Text size="small" type="tertiary">
                  整体进度 · {overallProgress.filesDone}/{overallProgress.filesTotal} 个文件
                </Text>
                <Text size="small" type="tertiary" className="cs-mono">
                  {formatBytes(overallProgress.bytesDone)} / {formatBytes(overallProgress.bytesTotal)}
                  {combinedSpeedBps > 0 ? ` · ${formatSpeed(combinedSpeedBps)}` : ''}
                </Text>
              </div>
              <Progress percent={overallPercent} size="small" />
            </div>
          )}
          {remoteTransfers.length > 0 ? (
            <List
              size="small"
              bordered
              style={{ maxHeight: isWide ? 280 : 220, overflowY: 'auto' }}
              dataSource={remoteTransfers}
              renderItem={(tr) => {
                const pct =
                  tr.bytes_total > 0
                    ? Math.min(100, Math.round((tr.bytes_done / tr.bytes_total) * 100))
                    : 0;
                return (
                  <List.Item
                    key={`${tr.task_id}-${tr.rel_path}-${tr.direction}`}
                    style={{ padding: '8px 10px' }}
                    main={
                      <div style={{ width: '100%', display: 'flex', flexDirection: 'column', gap: 4 }}>
                        <div
                          style={{
                            display: 'flex',
                            alignItems: 'center',
                            justifyContent: 'space-between',
                            gap: 8,
                            minWidth: 0,
                          }}
                        >
                          <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                            {tr.direction === 'upload' ? (
                              <IconArrowUp size="small" style={{ color: 'var(--semi-color-primary)', flexShrink: 0 }} />
                            ) : (
                              <IconArrowDown size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                            )}
                            <Text
                              className="cs-mono"
                              ellipsis={{ showTooltip: true }}
                              style={{ minWidth: 0, flex: 1 }}
                            >
                              {tr.rel_path}
                            </Text>
                          </div>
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
                    }
                  />
                );
              }}
            />
          ) : hasOverallProgress ? (
            <div style={{ flex: 1, display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
              <Text size="small" type="tertiary">
                当前批次仍在执行，等待下一项传输
              </Text>
            </div>
          ) : (
            <div style={{ flex: 1, display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
              <EmptyState
                variant="idle"
                layout="horizontal"
                compact
                title="当前同步队列为空"
              />
            </div>
          )}
        </Card>

        <Card
          title="同步任务概览"
          headerExtraContent={tasks.length > 0 && (
            <Button
              size="small"
              theme="borderless"
              type="primary"
              icon={<IconPlus />}
              onClick={onCreateTask}
            >
              新建任务
            </Button>
          )}
          headerStyle={{ padding: cardHeaderPadding }}
          bodyStyle={{
            padding: cardBodyPadding,
            display: 'flex',
            flexDirection: 'column',
            gap: 10,
            flex: 1,
            minHeight: 0,
          }}
          style={{ height: '100%', minWidth: 0, display: 'flex', flexDirection: 'column' }}
        >
          {tasksLoading && tasks.length === 0 ? (
            <ListSkeleton rows={3} />
          ) : tasks.length === 0 ? (
            <div style={{ flex: 1, display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
              <EmptyState
                variant="noContent"
                compact
                title="暂无同步任务"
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
              </EmptyState>
            </div>
          ) : (
            <List
              size="small"
              bordered
              style={{ maxHeight: isWide ? 340 : 268, overflowY: 'auto' }}
              dataSource={tasks.slice(0, isWide ? 10 : 6)}
              renderItem={(task) => {
                const modeLabel = SYNOLOGY_MODE_LABELS[task.mode]?.short ?? task.mode;
                const isRun = ['running', 'scanning', 'diffing'].includes(task.status);
                const isErr =
                  task.status === 'circuit_open' ||
                  task.status === 'error' ||
                  task.status === 'auth_expired';
                const isPaused = task.status === 'paused' || !task.enabled;
                const tone: StatusTone = isErr
                  ? 'error'
                  : isRun
                    ? 'syncing'
                    : isPaused
                      ? 'paused'
                      : 'normal';

                return (
                  <List.Item
                    key={task.id}
                    style={{ padding: isMobile ? '9px 10px' : '9px 12px' }}
                    main={
                      <div style={{ minWidth: 0, flex: 1 }}>
                        <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0 }}>
                          <Text
                            strong
                            className="cs-mono"
                            ellipsis={{ showTooltip: true }}
                            style={{ minWidth: 0, flex: '0 1 auto', maxWidth: '100%' }}
                          >
                            {task.local_path}
                          </Text>
                          <Tag size="small" color="grey" type="light" style={{ flexShrink: 0 }}>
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
                          {getSyncDirectionArrow(task.mode)} {task.remote_path}
                        </Text>
                        {(taskProgressByTask.get(task.id) ?? []).map((progress) => {
                          const pct = progressPercent(
                            progress.files_done,
                            progress.files_total,
                            progress.bytes_done,
                            progress.bytes_total,
                          );
                          return (
                            <div
                              key={`${task.id}-${progress.direction}`}
                              style={{ display: 'flex', flexDirection: 'column', gap: 2, marginTop: 6 }}
                            >
                              <div
                                style={{
                                  display: 'flex',
                                  alignItems: 'center',
                                  justifyContent: 'space-between',
                                  gap: 8,
                                }}
                              >
                                <Text size="small" type="tertiary">
                                  {progress.direction === 'upload' ? '上传' : '下载'}{' '}
                                  {progress.files_done}/{progress.files_total} · {pct}%
                                </Text>
                                <Text size="small" type="tertiary" className="cs-mono">
                                  {formatBytes(progress.bytes_done)} / {formatBytes(progress.bytes_total)}
                                </Text>
                              </div>
                              <Progress percent={pct} size="small" />
                            </div>
                          );
                        })}
                        <Space spacing={6} style={{ marginTop: 3 }} wrap>
                          <StatusTag
                            label={getStatusTagMeta(task.status).label}
                            color={STATUS_TONE_TAG_COLOR[tone]}
                          />
                          {isTrimAclPermissionError(task.last_error) && (
                            <Popover
                              trigger="click"
                              position="bottomLeft"
                              content={
                                <div
                                  style={{
                                    maxWidth: 'min(480px, calc(100vw - 32px))',
                                    padding: '10px 12px',
                                    display: 'flex',
                                    flexDirection: 'column',
                                    gap: 8,
                                  }}
                                >
                                  <Text strong type="danger" size="small">
                                    任务权限异常（{task.local_path}）
                                  </Text>
                                  <div
                                    className="cs-code"
                                    style={{
                                      maxHeight: 160,
                                      overflowY: 'auto',
                                      whiteSpace: 'pre-wrap',
                                      wordBreak: 'break-all',
                                      color: 'var(--semi-color-danger)',
                                    }}
                                  >
                                    {task.last_error}
                                  </div>
                                  <TrimAclHint
                                    error={task.last_error}
                                    localPath={task.local_path}
                                    compact
                                  />
                                </div>
                              }
                            >
                              <Tag size="small" color="amber" type="light" style={{ cursor: 'pointer' }}>
                                权限排查
                              </Tag>
                            </Popover>
                          )}
                          <Text size="small" type="tertiary" className="cs-mono">
                            · {task.last_sync_at ? formatTimestamp(task.last_sync_at) : '尚未同步'}
                          </Text>
                        </Space>
                      </div>
                    }
                    extra={
                      <Space spacing={2} style={{ flexShrink: 0 }}>
                        <Tooltip content="立即同步">
                          <Button
                            size="small"
                            theme="borderless"
                            type="tertiary"
                            icon={<IconSync />}
                            disabled={isRun || task.status === 'queued'}
                            loading={triggeringTaskId === task.id}
                            onClick={() => void handleQuickRunTask(task)}
                            aria-label="立即同步任务"
                          />
                        </Tooltip>
                        <Tooltip content="编辑任务">
                          <Button
                            size="small"
                            theme="borderless"
                            type="tertiary"
                            icon={<IconEdit />}
                            onClick={() => onEditTask(task)}
                            aria-label="编辑任务"
                          />
                        </Tooltip>
                      </Space>
                    }
                  />
                );
              }}
            />
          )}
        </Card>
      </div>

      {/* Sync Health Card (2nd from bottom) */}
      <Card
        title="同步健康"
        headerExtraContent={
          healthRows.length > 0 ? (
            <Space spacing={8} wrap>
              {healthSummary.errorCount > 0 && (
                <StatusBadge tone="error" label={`${healthSummary.errorCount} 项异常`} />
              )}
              {healthSummary.warnCount > 0 && (
                <StatusBadge tone="warn" label={`${healthSummary.warnCount} 项需关注`} />
              )}
              {healthSummary.errorCount === 0 && healthSummary.warnCount === 0 && (
                <StatusBadge tone="normal" label="运行健康" />
              )}
              {healthSummary.pendingTotal > 0 && !pendingKinds.size && (
                <Tag size="small" color="blue" type="light" className="cs-mono">
                  待处理 {healthSummary.pendingTotal}
                </Tag>
              )}
            </Space>
          ) : undefined
        }
        headerStyle={{ padding: cardHeaderPadding }}
        bodyStyle={{
          padding: cardBodyPadding,
          display: 'flex',
          flexDirection: 'column',
          gap: 10,
        }}
      >
        {showExpiryWarning && expiry ? (
          <Banner
            fullMode={false}
            type={expiry.status === 'expired' ? 'danger' : 'warning'}
            bordered
            closeIcon={null}
            description={
              <div className="cs-health-banner-row">
                <div className="cs-health-banner-text">
                  <strong>
                    {expiry.status === 'expired' ? '访问凭据的有效期已到' : '访问凭据将在七天内到期'}
                  </strong>
                  <Text size="small" type="secondary" className="cs-mono">
                    凭据有效期 {formatTimestamp(expiry.expires_at)} · 需要手动更新
                  </Text>
                </div>
                <Button
                  size="small"
                  theme="light"
                  type={expiry.status === 'expired' ? 'danger' : 'warning'}
                  icon={<IconKey />}
                  onClick={() => onOpenReauth(remote)}
                >
                  检查授权
                </Button>
              </div>
            }
          />
        ) : (
          <div className="cs-health-cred-bar">
            <div className="cs-health-cred-main">
              <IconKey size="small" className="cs-health-cred-icon" />
              <Text size="small" type="secondary">
                凭据有效期
              </Text>
              <Text
                size="small"
                className="cs-mono"
                strong={!credentialExpiry.isError && Boolean(expiry?.expires_at)}
                type={credentialExpiry.isError || !expiry?.expires_at ? 'tertiary' : undefined}
              >
                {credentialExpiry.isError || !expiry?.expires_at
                  ? '未知'
                  : formatTimestamp(expiry.expires_at)}
              </Text>
            </div>
            {Boolean(expiry?.expires_at) && !credentialExpiry.isError && (
              <Tag
                size="small"
                type="light"
                color={expiry?.auto_refresh ? 'green' : 'amber'}
                style={{ flexShrink: 0 }}
              >
                {expiry?.auto_refresh ? '驱动支持自动刷新' : '需要手动更新'}
              </Tag>
            )}
          </div>
        )}

        {health.isError ? (
          <Banner
            fullMode={false}
            type="danger"
            bordered
            closeIcon={null}
            description={
              <div className="cs-health-banner-row">
                <span>健康报告读取失败：{health.error.message}</span>
                <Button
                  size="small"
                  theme="light"
                  type="danger"
                  icon={<IconRefresh />}
                  onClick={() => void health.refetch()}
                >
                  重试
                </Button>
              </div>
            }
          />
        ) : health.isPending ? (
          <ListSkeleton rows={Math.max(2, Math.min(tasks.length || 3, 4))} compact />
        ) : tasks.length === 0 ? null : healthRows.length === 0 ? (
          <Text size="small" type="tertiary" style={{ padding: '4px 2px' }}>
            暂无任务健康数据
          </Text>
        ) : (
          <List
            size="small"
            bordered
            className="cs-health-list"
            dataSource={healthRows}
            renderItem={({ task, report, meta }) => {
              const hasFailures = report.consecutive_failures > 0;
              const hasPending = typeof report.pending_count === 'number' && report.pending_count > 0;
              return (
                <List.Item
                  key={task.id}
                  className={`cs-health-row cs-health-row-${meta.accent}`}
                  main={
                    <div className="cs-health-row-inner">
                      <div className="cs-health-row-title">
                        <Text
                          strong
                          className="cs-mono"
                          ellipsis={{ showTooltip: true }}
                          style={{ minWidth: 0, flex: '0 1 auto', maxWidth: '100%' }}
                        >
                          {task.local_path}
                        </Text>
                        <StatusTag label={meta.label} color={meta.color} />
                        {report.long_time_without_sync && (
                          <Tag size="small" color="orange" type="light" style={{ flexShrink: 0 }}>
                            长期未成功
                          </Tag>
                        )}
                      </div>
                      <div className="cs-health-metrics">
                        <span className="cs-health-metric cs-health-metric-time">
                          <span className="cs-health-metric-label">上次成功</span>
                          <span
                            className={`cs-health-metric-value cs-mono${
                              report.last_success_known ? '' : ' is-muted'
                            }`}
                          >
                            {report.last_success_known ? formatTimestamp(report.last_success_at) : '未知'}
                          </span>
                        </span>
                        <span className="cs-health-metric cs-health-metric-fail">
                          <span className="cs-health-metric-label">连续失败</span>
                          <span
                            className={`cs-health-metric-value cs-mono${
                              hasFailures ? ' is-danger' : ' is-muted'
                            }`}
                          >
                            {report.consecutive_failures}
                          </span>
                        </span>
                        <span className="cs-health-metric cs-health-metric-pending">
                          <span className="cs-health-metric-label">待处理</span>
                          <span
                            className={`cs-health-metric-value cs-mono${
                              hasPending ? ' is-active' : ' is-muted'
                            }`}
                          >
                            {report.pending_count ?? '未知'}
                          </span>
                        </span>
                      </div>
                    </div>
                  }
                />
              );
            }}
          />
        )}
      </Card>

      {/* Bottom Recent Synced Files Table */}
      <Card
        title="最近同步文件"
        headerStyle={{ padding: cardHeaderPadding }}
        bodyStyle={{ padding: 0 }}
      >
        {logsLoading && recentLogs.length === 0 ? (
          showCardLayout ? (
            <ListSkeleton rows={4} />
          ) : (
            <TableSkeleton rows={4} />
          )
        ) : showCardLayout ? (
          recentLogs.length === 0 ? (
            <EmptyState
              variant="noContent"
              compact
              title="暂无最近同步记录"
            />
          ) : (
            <List
              size="small"
              split
              dataSource={recentLogs}
              renderItem={(record) => {
                const isFailed = record.status === 'failed' || record.status === 'error';
                const statusMeta = getStatusTagMeta(record.status);
                return (
                  <List.Item
                    key={record.id}
                    className="cs-mobile-card-item"
                    main={
                      <div className="cs-mobile-card-body">
                        <div className="cs-mobile-card-row">
                          <Space spacing={6}>
                            <Tag size="small" color={isFailed ? 'red' : 'grey'} type="light">
                              {ACTION_TYPE_TEXT[record.action_type] ?? record.action_type}
                            </Tag>
                            <StatusTag
                              label={isFailed ? '失败' : statusMeta.label}
                              color={statusMeta.color}
                            />
                          </Space>
                          <Text size="small" type="tertiary" className="cs-mono">
                            {formatTimestamp(record.created_at)}
                          </Text>
                        </div>

                        <div className="cs-mobile-card-path">{record.rel_path}</div>

                        {record.error_msg && (
                          <>
                            <Text size="small" type="danger" style={{ wordBreak: 'break-word' }}>
                              {record.error_msg}
                            </Text>
                            <TrimAclHint
                              error={record.error_msg}
                              localPath={taskPathMap.get(record.task_id)}
                              relPath={record.rel_path}
                              compact
                            />
                          </>
                        )}

                        <div className="cs-mobile-card-row">
                          <Text size="small" type="tertiary" className="cs-mono" ellipsis>
                            {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
                          </Text>
                          <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                            {formatBytes(record.bytes)}
                          </Text>
                        </div>
                      </div>
                    }
                  />
                );
              }}
            />
          )
        ) : (
          <Table
            size="small"
            rowKey="id"
            loading={logsLoading}
            pagination={false}
            columns={logColumns}
            dataSource={recentLogs}
            empty={
              <EmptyState
                variant="noContent"
                compact
                title="暂无最近同步记录"
              />
            }
          />
        )}
      </Card>
    </div>
  );
}
