import { useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import {
  Badge,
  Button,
  Divider,
  Popover,
  Progress,
  Space,
  Spin,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconArrowDown,
  IconArrowUp,
  IconHistory,
  IconSync,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type ActiveTransfer,
  type RemoteItem,
  type SyncTaskItem,
  type SystemStats,
} from '../lib/api';
import type { SpeedSample } from '../lib/ws';
import { ACTION_TYPE_TEXT } from '../lib/cloudsync';
import { formatBytes, formatDuration, formatSpeed, formatTimestamp } from '../lib/format';
import SpeedChart from './SpeedChart';

const { Text } = Typography;

export type SpeedPoint = SpeedSample;
export type TransferItem = ActiveTransfer;

export interface ActivityPopoverProps {
  stats?: SystemStats | null;
  speedHistory: SpeedSample[];
  activeTransfers: ActiveTransfer[];
  remotes: RemoteItem[];
  tasks: SyncTaskItem[];
  conflictCount: number;
  onOpenGlobalHistory: (initialTab?: 'logs' | 'conflicts' | 'runs') => void;
}

function formatShortLogTime(ts: number): string {
  const full = formatTimestamp(ts);
  if (full === '—') return '—';
  return full.length >= 19 ? full.slice(11, 19) : full;
}

export default function ActivityPopover({
  stats,
  speedHistory,
  activeTransfers,
  remotes,
  tasks,
  conflictCount,
  onOpenGlobalHistory,
}: ActivityPopoverProps) {
  const [open, setOpen] = useState(false);

  const {
    data: recentLogsPage,
    isLoading: logsLoading,
    isFetching: logsFetching,
  } = useQuery({
    queryKey: ['activity-popover-logs'],
    queryFn: () => api.searchLogs({ limit: 5 }),
    enabled: open,
    staleTime: 4_000,
    refetchOnMount: 'always',
  });

  const remoteMap = useMemo(() => {
    const map = new Map<string, RemoteItem>();
    remotes.forEach((r) => map.set(r.id, r));
    return map;
  }, [remotes]);

  const taskMap = useMemo(() => {
    const map = new Map<string, SyncTaskItem>();
    tasks.forEach((t) => map.set(t.id, t));
    return map;
  }, [tasks]);

  const isSyncing = activeTransfers.length > 0;

  const { upBps, downBps, combinedBps } = useMemo(() => {
    let up = 0;
    let down = 0;
    for (const item of activeTransfers) {
      if (item.direction === 'download') {
        down += Math.max(0, item.speed_bps || 0);
      } else {
        up += Math.max(0, item.speed_bps || 0);
      }
    }
    const latest = speedHistory[speedHistory.length - 1];
    if (up === 0 && down === 0 && latest) {
      up = Math.max(0, latest.upBps || 0);
      down = Math.max(0, latest.downBps || 0);
    }
    return { upBps: up, downBps: down, combinedBps: up + down };
  }, [activeTransfers, speedHistory]);

  const today = stats?.today ?? {
    uploaded_cnt: 0,
    downloaded_cnt: 0,
    failed_cnt: 0,
    bytes_up: 0,
    bytes_down: 0,
  };
  const todayFiles = today.uploaded_cnt + today.downloaded_cnt;
  const todayBytes = today.bytes_up + today.bytes_down;
  const totalRemotes = stats?.remotes_summary?.total ?? remotes.length;
  const readyRemotes =
    stats?.remotes_summary?.ready ?? remotes.filter((r) => r.status === 'ready').length;

  const recentLogs = recentLogsPage?.items ?? [];
  const visibleTransfers = activeTransfers.slice(0, 4);

  const handleOpenHistory = (tab: 'logs' | 'conflicts' | 'runs') => {
    setOpen(false);
    onOpenGlobalHistory(tab);
  };

  const popoverContent = (
    <div className="cs-popover-body">
      <div className="cs-popover-head">
        <Space spacing={8}>
          <Text strong>实时活动</Text>
          <Tag size="small" color={isSyncing ? 'blue' : 'grey'} type="light">
            {isSyncing ? `同步中 · ${activeTransfers.length}` : '空闲'}
          </Tag>
        </Space>
        <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
          ↑ {formatSpeed(upBps)} · ↓ {formatSpeed(downBps)}
        </span>
      </div>

      <SpeedChart samples={speedHistory} height={84} />

      <div className="cs-popover-summary">
        <div className="cs-popover-summary-cell">
          <Text size="small" type="tertiary">
            今日文件
          </Text>
          <Text strong size="small" className="cs-mono">
            {todayFiles.toLocaleString()}
          </Text>
        </div>
        <div className="cs-popover-summary-cell">
          <Text size="small" type="tertiary">
            今日流量
          </Text>
          <Text strong size="small" className="cs-mono">
            {formatBytes(todayBytes)}
          </Text>
        </div>
        <div className="cs-popover-summary-cell">
          <Text size="small" type="tertiary">
            正常连接
          </Text>
          <Text strong size="small" className="cs-mono">
            {readyRemotes} / {totalRemotes}
          </Text>
        </div>
      </div>

      <div>
        <div className="cs-popover-section-head">
          <Text size="small" strong>
            正在传输（{activeTransfers.length}）
          </Text>
          {activeTransfers.length > 4 && (
            <Text size="small" type="tertiary">
              仅展示前 4 项
            </Text>
          )}
        </div>
        {visibleTransfers.length > 0 ? (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
            {visibleTransfers.map((tr, idx) => {
              const pct =
                tr.bytes_total > 0
                  ? Math.min(100, Math.round((tr.bytes_done / tr.bytes_total) * 100))
                  : 0;
              const isUpload = tr.direction !== 'download';
              const task = taskMap.get(tr.task_id);
              const remote = task ? remoteMap.get(task.remote_id) : undefined;
              const ownerLabel = remote
                ? `${remote.name} / ${task?.name ?? tr.task_id.slice(0, 8)}`
                : (task?.name ?? tr.task_id.slice(0, 8));

              return (
                <div
                  key={`${tr.task_id}-${tr.rel_path}-${idx}`}
                  className="cs-popover-transfer-item"
                >
                  <div className="cs-popover-transfer-top">
                    <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                      {isUpload ? (
                        <IconArrowUp size="small" style={{ color: 'var(--semi-color-primary)', flexShrink: 0 }} />
                      ) : (
                        <IconArrowDown size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                      )}
                      <Text
                        size="small"
                        className="cs-mono"
                        ellipsis={{ showTooltip: true }}
                        style={{ maxWidth: 230 }}
                      >
                        {tr.rel_path}
                      </Text>
                    </div>
                    <Text size="small" strong className="cs-mono" style={{ flexShrink: 0 }}>
                      {formatSpeed(tr.speed_bps)}
                    </Text>
                  </div>
                  <Progress
                    percent={pct}
                    size="small"
                    stroke={isUpload ? 'var(--semi-color-primary)' : 'var(--semi-color-success)'}
                    aria-label={tr.rel_path}
                  />
                  <div className="cs-popover-transfer-meta">
                    <Text size="small" type="tertiary" ellipsis style={{ maxWidth: 180 }}>
                      {ownerLabel}
                    </Text>
                    <span className="cs-mono">
                      {formatBytes(tr.bytes_done)} / {formatBytes(tr.bytes_total)} ·{' '}
                      {tr.eta_sec > 0 ? formatDuration(tr.eta_sec) : '计算中'}
                    </span>
                  </div>
                </div>
              );
            })}
          </div>
        ) : (
          <Text size="small" type="tertiary">
            当前无活跃传输队列
          </Text>
        )}
      </div>

      <div>
        <div className="cs-popover-section-head">
          <Text size="small" strong>
            最近同步记录
          </Text>
          {logsFetching && <Spin size="small" />}
        </div>
        {logsLoading && recentLogs.length === 0 ? (
          <div style={{ padding: '8px 0', textAlign: 'center' }}>
            <Spin size="small" />
          </div>
        ) : recentLogs.length === 0 ? (
          <Text size="small" type="tertiary">
            暂无近期同步日志
          </Text>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
            {recentLogs.slice(0, 5).map((log) => (
              <div key={log.id} className="cs-popover-log-row">
                <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                  <Tag size="small" color="grey" type="light" style={{ flexShrink: 0 }}>
                    {ACTION_TYPE_TEXT[log.action_type] ?? log.action_type}
                  </Tag>
                  <Text
                    size="small"
                    className="cs-mono"
                    ellipsis={{ showTooltip: true }}
                    style={{ maxWidth: 215 }}
                  >
                    {log.rel_path}
                  </Text>
                  {log.status === 'failed' && (
                    <Tag size="small" color="red" type="light" style={{ flexShrink: 0 }}>
                      失败
                    </Tag>
                  )}
                </div>
                <span
                  className="cs-mono"
                  style={{ color: 'var(--semi-color-text-3)', flexShrink: 0 }}
                >
                  {formatShortLogTime(log.created_at)}
                </span>
              </div>
            ))}
          </div>
        )}
      </div>

      <Divider margin={0} />

      <div className="cs-popover-footer">
        <Button
          size="small"
          theme="borderless"
          type="primary"
          icon={<IconHistory />}
          onClick={() => handleOpenHistory('logs')}
        >
          全部历史记录
        </Button>
        <Button
          size="small"
          theme="borderless"
          type={conflictCount > 0 ? 'warning' : 'tertiary'}
          onClick={() => handleOpenHistory('conflicts')}
        >
          同步冲突 ({conflictCount})
        </Button>
      </div>
    </div>
  );

  return (
    <Popover
      trigger="click"
      position="bottomRight"
      visible={open}
      onVisibleChange={setOpen}
      content={popoverContent}
      stopPropagation
    >
      <Button
        size="small"
        theme="light"
        type="tertiary"
        className="cs-activity-trigger"
        aria-label="查看实时活动与传输状态"
      >
        <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
          {isSyncing ? (
            <>
              <span className="cs-spin" style={{ color: 'var(--semi-color-primary)' }}>
                <IconSync size="small" />
              </span>
              <span>正在同步 ({activeTransfers.length})</span>
              {combinedBps > 0 && (
                <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
                  {formatSpeed(combinedBps)}
                </span>
              )}
            </>
          ) : (
            <>
              <IconTickCircle
                size="small"
                style={{
                  color:
                    conflictCount > 0
                      ? 'var(--semi-color-warning)'
                      : 'var(--semi-color-success)',
                }}
              />
              <span>实时活动</span>
            </>
          )}
          {conflictCount > 0 && (
            <Badge count={conflictCount} type="warning" style={{ marginLeft: 2 }} />
          )}
        </span>
      </Button>
    </Popover>
  );
}
