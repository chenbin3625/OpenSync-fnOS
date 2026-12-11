import { useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import {
  Button,
  List,
  Popover,
  Progress,
  SideSheet,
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
import { useViewport } from '../lib/useViewport';
import { ListSkeleton } from './SemiFeedback';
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
  const { isMobile, isCompact } = useViewport();
  const [open, setOpen] = useState(false);

  const {
    data: recentLogsPage,
    isLoading: logsLoading,
    isFetching: logsFetching,
  } = useQuery({
    queryKey: ['transfer-logs', 'activity'],
    queryFn: ({ signal }) => api.searchLogs({ limit: 5 }, signal),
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

  const { upBps, downBps } = useMemo(() => {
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
    return { upBps: up, downBps: down };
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
        <Space spacing={8} align="center">
          {!isMobile && <Text strong className="cs-section-title">实时活动</Text>}
          <Tag size="small" color={isSyncing ? 'blue' : 'grey'} type="light">
            {isSyncing ? `同步中 · ${activeTransfers.length}` : '空闲'}
          </Tag>
        </Space>
        <Text size="small" type="secondary" className="cs-mono">
          ↑ {formatSpeed(upBps)} · ↓ {formatSpeed(downBps)}
        </Text>
      </div>

      <div className="cs-popover-scroll">
        <SpeedChart samples={speedHistory} height={76} />

        <div className="cs-popover-kpi-grid">
          <div className="cs-popover-kpi-item">
            <span className="cs-popover-kpi-label">今日文件</span>
            <span className="cs-popover-kpi-value cs-mono">
              {todayFiles.toLocaleString()}
            </span>
          </div>
          <div className="cs-popover-kpi-item">
            <span className="cs-popover-kpi-label">今日流量</span>
            <span className="cs-popover-kpi-value cs-mono">
              {formatBytes(todayBytes)}
            </span>
          </div>
          <div className="cs-popover-kpi-item">
            <span className="cs-popover-kpi-label">正常连接</span>
            <span className="cs-popover-kpi-value cs-mono">
              {readyRemotes} / {totalRemotes}
            </span>
          </div>
        </div>

        <div className="cs-popover-section">
          <div className="cs-popover-section-head">
            <Text strong>
              正在传输（{activeTransfers.length}）
            </Text>
            {activeTransfers.length > 4 && (
              <Text size="small" type="tertiary">
                仅展示前 4 项
              </Text>
            )}
          </div>
          {visibleTransfers.length > 0 ? (
            <List
              size="small"
              bordered
              dataSource={visibleTransfers}
              renderItem={(tr, idx) => {
                const pct =
                  tr.bytes_total > 0
                    ? Math.min(100, Math.round((tr.bytes_done / tr.bytes_total) * 100))
                    : 0;
                const isUpload = tr.direction !== 'download';
                const task = taskMap.get(tr.task_id);
                const remote = task ? remoteMap.get(task.remote_id) : undefined;
                const ownerLabel = remote
                  ? `${remote.name} · ${task?.local_path ?? tr.task_id.slice(0, 8)}`
                  : (task?.local_path ?? tr.task_id.slice(0, 8));

                return (
                  <List.Item
                    key={`${tr.task_id}-${tr.rel_path}-${idx}`}
                    style={{ padding: '7px 10px' }}
                    main={
                      <div style={{ width: '100%', display: 'flex', flexDirection: 'column', gap: 4 }}>
                        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, minWidth: 0 }}>
                          <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                            {isUpload ? (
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
                          <Text strong className="cs-mono" style={{ flexShrink: 0 }}>
                            {formatSpeed(tr.speed_bps)}
                          </Text>
                        </div>
                        <Progress
                          percent={pct}
                          size="small"
                          stroke={isUpload ? 'var(--semi-color-primary)' : 'var(--semi-color-success)'}
                          aria-label={tr.rel_path}
                        />
                        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, minWidth: 0 }}>
                          <Text size="small" type="tertiary" ellipsis style={{ minWidth: 0, flex: 1 }}>
                            {ownerLabel}
                          </Text>
                          <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                            {formatBytes(tr.bytes_done)} / {formatBytes(tr.bytes_total)} ·{' '}
                            {tr.eta_sec > 0 ? formatDuration(tr.eta_sec) : '计算中'}
                          </Text>
                        </div>
                      </div>
                    }
                  />
                );
              }}
            />
          ) : (
            <div className="cs-popover-empty">
              <span className="cs-popover-empty-icon is-idle" aria-hidden="true">
                <IconTickCircle size="small" />
              </span>
              <div className="cs-popover-empty-text">
                <Text strong size="small">当前无活跃传输</Text>
                <Text size="small" type="tertiary">文件变更或轮询触发后将在此实时显示进度</Text>
              </div>
            </div>
          )}
        </div>

        <div className="cs-popover-section">
          <div className="cs-popover-section-head">
            <Text strong>
              最近同步记录
            </Text>
          </div>
          {logsLoading && recentLogs.length === 0 ? (
            <ListSkeleton rows={3} compact />
          ) : recentLogs.length === 0 ? (
            <div className="cs-popover-empty">
              <span className="cs-popover-empty-icon" aria-hidden="true">
                <IconHistory size="small" />
              </span>
              <div className="cs-popover-empty-text">
                <Text strong size="small">暂无近期同步日志</Text>
                <Text size="small" type="tertiary">完成同步后的单文件记录将显示于此</Text>
              </div>
            </div>
          ) : (
            <Spin spinning={logsFetching} size="small">
              <List
                size="small"
                bordered
                dataSource={recentLogs.slice(0, 5)}
                renderItem={(log) => (
                  <List.Item
                    key={log.id}
                    style={{ padding: isMobile ? '7px 10px' : '4px 8px' }}
                    main={
                      isMobile ? (
                        <div style={{ width: '100%', minWidth: 0, display: 'flex', flexDirection: 'column', gap: 3 }}>
                          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 6 }}>
                            <Space spacing={5}>
                              <Tag size="small" color="grey" type="light">
                                {ACTION_TYPE_TEXT[log.action_type] ?? log.action_type}
                              </Tag>
                              {log.status === 'failed' && (
                                <Tag size="small" color="red" type="light">
                                  失败
                                </Tag>
                              )}
                            </Space>
                            <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                              {formatShortLogTime(log.created_at)}
                            </Text>
                          </div>
                          <Text
                            size="small"
                            className="cs-mono"
                            ellipsis={{ showTooltip: true }}
                            style={{ display: 'block', maxWidth: '100%' }}
                          >
                            {log.rel_path}
                          </Text>
                        </div>
                      ) : (
                        <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1, overflow: 'hidden' }}>
                          <Tag size="small" color="grey" type="light" style={{ flexShrink: 0 }}>
                            {ACTION_TYPE_TEXT[log.action_type] ?? log.action_type}
                          </Tag>
                          <Text
                            size="small"
                            className="cs-mono"
                            ellipsis={{ showTooltip: true }}
                            style={{ minWidth: 0, flex: 1 }}
                          >
                            {log.rel_path}
                          </Text>
                          {log.status === 'failed' && (
                            <Tag size="small" color="red" type="light" style={{ flexShrink: 0 }}>
                              失败
                            </Tag>
                          )}
                        </div>
                      )
                    }
                    extra={
                      isMobile ? undefined : (
                        <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                          {formatShortLogTime(log.created_at)}
                        </Text>
                      )
                    }
                  />
                )}
              />
            </Spin>
          )}
        </div>
      </div>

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

  const triggerButton = (
    <Button
      size="small"
      theme="light"
      type="tertiary"
      className={`cs-activity-trigger${isCompact ? ' is-compact' : ''}${open ? ' is-open' : ''}`}
      onClick={isMobile ? () => setOpen(true) : undefined}
      icon={
        isSyncing ? (
          <IconSync size="small" spin style={{ color: 'var(--semi-color-primary)' }} />
        ) : (
          <IconTickCircle
            size="small"
            style={{
              color:
                conflictCount > 0
                  ? 'var(--semi-color-warning)'
                  : 'var(--semi-color-success)',
            }}
          />
        )
      }
      aria-label="查看实时活动与传输状态"
    >
      <span className="cs-activity-speeds cs-mono">
        {isCompact && !isSyncing && upBps === 0 && downBps === 0 ? (
          <span className="cs-activity-speed-item">空闲</span>
        ) : (
          <>
            <span className={`cs-activity-speed-item${upBps > 0 ? ' is-active' : ''}`}>
              <span className="cs-activity-arrow-up" aria-hidden="true">↑</span>
              <span>{formatSpeed(upBps)}</span>
            </span>
            {!isCompact && (
              <span className="cs-activity-sep" aria-hidden="true">·</span>
            )}
            <span className={`cs-activity-speed-item${downBps > 0 ? ' is-active' : ''}`}>
              <span className="cs-activity-arrow-down" aria-hidden="true">↓</span>
              <span>{formatSpeed(downBps)}</span>
            </span>
            {isSyncing && !isCompact && (
              <span className="cs-activity-count" title={`${activeTransfers.length} 项正在传输`}>
                {activeTransfers.length}
              </span>
            )}
          </>
        )}
      </span>
    </Button>
  );

  if (isMobile) {
    return (
      <>
        {triggerButton}
        <SideSheet
          placement="bottom"
          visible={open}
          onCancel={() => setOpen(false)}
          height="min(80dvh, 620px)"
          title="实时活动与传输状态"
          className="cs-mobile-sheet"
        >
          {popoverContent}
        </SideSheet>
      </>
    );
  }

  return (
    <Popover
      trigger="click"
      position="bottomRight"
      spacing={8}
      className="cs-activity-popover-wrapper"
      contentClassName="cs-activity-popover"
      visible={open}
      onVisibleChange={setOpen}
      content={popoverContent}
      rePosKey={`${visibleTransfers.length}-${recentLogs.length}-${logsLoading ? 1 : 0}`}
      stopPropagation
    >
      {triggerButton}
    </Popover>
  );
}
