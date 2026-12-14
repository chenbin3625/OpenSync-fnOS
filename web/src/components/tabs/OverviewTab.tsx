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
import { operationsApi } from '../../lib/operationsApi';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import { useViewport } from '../../lib/useViewport';
import {
  EmptyState,
  ListSkeleton,
  STATUS_TONE_TAG_COLOR,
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

export interface OverviewTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  tasksLoading?: boolean;
  stats: SystemStats | null;
  statsLoading?: boolean;
  activeTransfers: ActiveTransfer[];
  taskProgress: TaskTransferProgress[];
  conflictCount: number;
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
  const { data: recentLogsPage, isFetching: logsLoading, refetch: loadRecentLogs } = useQuery({
    queryKey: ['transfer-logs', 'overview', remote.id, tasks.length],
    staleTime: 0,
    queryFn: ({ signal }) => api.searchLogs({ remote_id: remote.id, limit: 12 }, signal),
  });
  const recentLogs = recentLogsPage?.items ?? [];
  const health = useQuery({ queryKey: ['health-report'], queryFn: operationsApi.getHealthReport, refetchInterval: 30000 });
  const credentialExpiry = useQuery({ queryKey: ['credential-expiry'], queryFn: operationsApi.getCredentialExpiry, refetchInterval: 30000 });
  const expiry = credentialExpiry.data?.find((item) => item.remote_id === remote.id);
  const healthByTask = new Map(health.data?.tasks.map((task) => [task.task_id, task]));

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
  const circuitTasks = useMemo(
    () => tasks.filter((t) => t.status === 'circuit_open'),
    [tasks],
  );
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
      <Card title="同步健康" headerStyle={{ padding: cardHeaderPadding }} bodyStyle={{ padding: cardBodyPadding }}>
        <Space vertical align="start" style={{ width: '100%' }}>
          <Text size="small" type="secondary">
            凭据有效期 · {credentialExpiry.isError || !expiry?.expires_at ? '未知' : formatTimestamp(expiry.expires_at)}
            {Boolean(expiry?.expires_at) && (expiry?.auto_refresh ? ' · 驱动支持自动刷新' : ' · 需要手动更新')}
          </Text>
          {(expiry?.status === 'expiring' || expiry?.status === 'expired') && remote.status !== 'auth_expired' && (
            <Banner type="warning" fullMode={false} description={
              <Space wrap>
                <Text>{expiry.status === 'expired' ? '访问凭据的有效期已到' : '访问凭据将在七天内到期'}</Text>
                <Button size="small" onClick={() => onOpenReauth(remote)}>检查授权</Button>
              </Space>
            } />
          )}
          {health.isError && <Text type="danger">健康报告读取失败：{health.error.message}</Text>}
          {health.isPending && <Text type="secondary">正在读取健康报告…</Text>}
          {health.data && tasks.length === 0 && <Text type="secondary">此连接暂无同步任务</Text>}
          {health.data && tasks.map((task) => {
            const report = healthByTask.get(task.id);
            if (!report) return null;
            const status = !report.enabled || report.status === 'paused' ? '已暂停' : report.status === 'idle' ? '空闲' :
              report.status === 'partial' ? '部分失败' : getStatusTagMeta(report.status).label;
            return <div key={task.id} style={{ width: '100%', overflowWrap: 'anywhere' }}>
              <Space wrap><Text strong>{task.local_path}</Text><Tag size="small">{status}</Tag>
                {report.long_time_without_sync && <Tag size="small" color="orange">长期未成功</Tag>}
              </Space>
              <Text size="small" type="secondary" style={{ display: 'block' }}>
                上次成功 {report.last_success_known ? formatTimestamp(report.last_success_at) : '未知'} · 连续失败 {report.consecutive_failures} · 待处理 {report.pending_count ?? '未知'}
              </Text>
            </div>;
          })}
        </Space>
      </Card>
      {/* Conditional Alert Banners */}
      {(remote.status === 'error' ||
        (Boolean(remote.last_error) && remote.status !== 'auth_expired')) && (
        <RemoteErrorNotice
          message={remote.last_error}
          status={remote.status}
          onEdit={() => onOpenReauth(remote)}
          onTest={handleTestCard}
          testing={testing}
        />
      )}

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
                      ? describeRemoteError(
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
          headerExtraContent={
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              style={{ display: 'inline-flex', alignItems: 'center', height: 24 }}
            >
              {remoteTransfers.length > 0
                ? `${remoteTransfers.length} 项同步中`
                : '队列空闲'}
            </Text>
          }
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
                description="本地变更或轮询触发后将实时展示传输进度"
              />
            </div>
          )}
        </Card>

        <Card
          title={`同步任务概览（${tasks.length}）`}
          headerExtraContent={
            <Space spacing={4}>
              {tasks.length > 0 && (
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
              onClick={() => onSwitchTab('history', 'logs')}
            >
              查看完整历史
            </Button>
          </Space>
        }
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
              description="此连接完成文件同步后，近期明细将展示于此"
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
                description="此连接完成文件同步后，近期明细将展示于此"
              />
            }
          />
        )}
      </Card>
    </div>
  );
}
