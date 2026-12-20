import { useMemo, useState, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  List,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import { IconRefresh } from '@douyinfe/semi-icons';
import {
  api,
  type RemoteItem,
  type SyncRunItem,
  type SyncTaskItem,
} from '../../lib/api';
import { TRIGGER_TYPE_TEXT } from '../../lib/cloudsync';
import {
  formatBytes,
  formatDuration,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import { useViewport } from '../../lib/useViewport';
import ClearHistoryButton from '../ClearHistoryButton';
import ErrorDetailPopover from '../ErrorDetailPopover';
import LocalScanTag from '../LocalScanTag';
import {
  EmptyState,
  ListSkeleton,
  STATUS_TONE_TAG_COLOR,
  StatusTag,
  TableSkeleton,
  type StatusTone,
} from '../SemiFeedback';

const { Text } = Typography;

function computeRunDurationSec(run: SyncRunItem): number {
  if (!run.started_at || !run.finished_at) return -1;
  const startMs = run.started_at < 1e12 ? run.started_at * 1000 : run.started_at;
  const endMs = run.finished_at < 1e12 ? run.finished_at * 1000 : run.finished_at;
  if (endMs < startMs) return -1;
  return (endMs - startMs) / 1000;
}

export interface SyncRunsPanelProps {
  scope: 'connection' | 'global';
  active: boolean;
  remote?: RemoteItem;
  remotes?: RemoteItem[];
  tasks: SyncTaskItem[];
  headerPrefix?: ReactNode;
}

export default function SyncRunsPanel({
  scope,
  active,
  remote,
  remotes = [],
  tasks,
  headerPrefix,
}: SyncRunsPanelProps) {
  const { isCompact, isNarrow, isMobile } = useViewport();
  const showCardLayout = isMobile || isNarrow;

  const [remoteFilter, setRemoteFilter] = useState<string>('all');
  const [taskFilter, setTaskFilter] = useState<string>('all');

  const effectiveRemoteId = scope === 'connection' ? remote?.id : (remoteFilter === 'all' ? undefined : remoteFilter);

  const remoteNameMap = useMemo(() => {
    const map = new Map<string, string>();
    if (remote) map.set(remote.id, remote.name);
    for (const r of remotes) map.set(r.id, r.name);
    return map;
  }, [remote, remotes]);

  const scopedTasks = useMemo(() => {
    if (!effectiveRemoteId) return tasks;
    return tasks.filter((t) => t.remote_id === effectiveRemoteId);
  }, [tasks, effectiveRemoteId]);

  const taskPathMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tasks) map.set(t.id, t.local_path);
    return map;
  }, [tasks]);

  const taskRemoteMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tasks) map.set(t.id, t.remote_id);
    return map;
  }, [tasks]);

  const scopedTaskIds = useMemo(() => new Set(scopedTasks.map((t) => t.id)), [scopedTasks]);
  const effectiveTaskFilter = taskFilter !== 'all' && scopedTaskIds.has(taskFilter) ? taskFilter : 'all';

  const remoteOptions = useMemo(
    () => [
      { value: 'all', label: '全部连接' },
      ...remotes.map((r) => ({ value: r.id, label: r.name })),
    ],
    [remotes],
  );

  const taskOptions = useMemo(
    () => [
      { value: 'all', label: scope === 'connection' ? '此连接全部任务' : '全部任务' },
      ...scopedTasks.map((t) => ({
        value: t.id,
        label: scope === 'global' && !effectiveRemoteId
          ? `${remoteNameMap.get(t.remote_id) ?? t.remote_id.slice(0, 6)} · ${t.local_path}`
          : t.local_path,
      })),
    ],
    [scope, scopedTasks, effectiveRemoteId, remoteNameMap],
  );

  const runFilters = useMemo(
    () => ({
      remote_id: effectiveRemoteId,
      task_id: effectiveTaskFilter === 'all' ? undefined : effectiveTaskFilter,
    }),
    [effectiveRemoteId, effectiveTaskFilter],
  );

  const {
    data: runs = [],
    error: runsError,
    isFetching: runsLoading,
    refetch,
  } = useQuery({
    queryKey: ['sync-runs', scope, runFilters],
    enabled: active && (scope === 'global' || Boolean(remote?.id)),
    staleTime: 30_000,
    queryFn: ({ signal }) => api.listRuns({ ...runFilters, limit: 50 }, signal),
  });

  const runColumns = useMemo<ColumnProps<SyncRunItem>[]>(() => [
    {
      title: '开始时间 / 任务',
      dataIndex: 'started_at',
      width: '22%',
      ellipsis: { showTitle: false },
      render: (ts: number, record) => {
        const taskPath = taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8);
        const ownerName = scope === 'global'
          ? remoteNameMap.get(taskRemoteMap.get(record.task_id) ?? '')
          : undefined;
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 3, minWidth: 0, width: '100%' }}>
            <Text
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%', fontSize: 'var(--fn-font-xs)' }}
            >
              {formatTimestamp(ts)}
            </Text>
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%', fontSize: 'var(--fn-font-xs)' }}
            >
              {ownerName ? `${ownerName} · ${taskPath}` : taskPath}
            </Text>
          </div>
        );
      },
    },
    {
      title: '触发方式',
      dataIndex: 'trigger_type',
      width: '12%',
      render: (trigger: string, record: SyncRunItem) => (
        <span
          title={TRIGGER_TYPE_TEXT[trigger] ?? trigger}
          style={{ display: 'inline-flex', flexWrap: 'wrap', gap: 4, maxWidth: '100%', minWidth: 0 }}
        >
          <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
            {TRIGGER_TYPE_TEXT[trigger] ?? trigger}
          </Tag>
          <LocalScanTag type={record.local_scan_type} reason={record.local_scan_reason} />
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: '12%',
      render: (status: string) => {
        const isErr = status === 'failed' || status === 'error' || status === 'circuit_open';
        const isRun = status === 'running';
        const isWarn = status === 'partial';
        const tone: StatusTone = isErr ? 'error' : isRun ? 'syncing' : isWarn ? 'warn' : 'normal';
        return <StatusTag label={getStatusTagMeta(status).label} color={STATUS_TONE_TAG_COLOR[tone]} />;
      },
    },
    {
      title: '耗时',
      dataIndex: 'finished_at',
      width: '9%',
      render: (_val, record) => {
        const sec = computeRunDurationSec(record);
        return (
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)', whiteSpace: 'nowrap' }}>
            {sec >= 0 ? formatDuration(sec) : '进行中'}
          </span>
        );
      },
    },
    {
      title: <span style={{ whiteSpace: 'nowrap' }}>变更统计</span>,
      dataIndex: 'uploaded_cnt',
      width: '30%',
      ellipsis: { showTitle: false },
      render: (_val, r) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2, minWidth: 0, width: '100%' }}>
          <Text
            className="cs-mono"
            type="secondary"
            ellipsis={{ showTooltip: true }}
            style={{ display: 'block', maxWidth: '100%', whiteSpace: 'nowrap' }}
          >
            ↑ {r.uploaded_cnt} · ↓ {r.downloaded_cnt} · 删 {r.deleted_cnt}
            {r.moved_cnt > 0 ? ` · 移 ${r.moved_cnt}` : ''}
            {r.conflict_cnt > 0 ? ` · 冲突 ${r.conflict_cnt}` : ''}
            {r.failed_cnt > 0 ? (
              <Text type="danger" className="cs-mono">
                {' '}
                · 错误 {r.failed_cnt}
              </Text>
            ) : null}
          </Text>
          {(r.bytes_up > 0 || r.bytes_down > 0) && (
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%', whiteSpace: 'nowrap' }}
            >
              流量 ↑ {formatBytes(r.bytes_up)} / ↓ {formatBytes(r.bytes_down)}
            </Text>
          )}
        </div>
      ),
    },
    {
      title: '异常信息',
      dataIndex: 'error_summary',
      width: '15%',
      ellipsis: { showTitle: false },
      render: (msg: string, record) =>
        msg ? (
          <ErrorDetailPopover
            title="批次异常摘要"
            message={msg}
            localPath={taskPathMap.get(record.task_id)}
          />
        ) : (
          <Text size="small" type="tertiary">
            —
          </Text>
        ),
    },
  ], [scope, taskPathMap, taskRemoteMap, remoteNameMap]);

  const headerActions = (
    <Space spacing={6} align="center" wrap className="cs-history-header-actions">
      {scope === 'global' && (
        <Select
          size="small"
          className="cs-filter-select-compact"
          value={remoteFilter}
          onChange={(v) => {
            setRemoteFilter(String(v ?? 'all'));
            setTaskFilter('all');
          }}
          optionList={remoteOptions}
        />
      )}
      <Select
        size="small"
        className="cs-filter-select-compact"
        value={effectiveTaskFilter}
        onChange={(v) => setTaskFilter(String(v ?? 'all'))}
        optionList={taskOptions}
      />
      {!isCompact && (
        <Text size="small" type="tertiary" className="cs-mono">
          {runs.length} 批次
        </Text>
      )}
      <ClearHistoryButton
        filters={{ kind: 'runs', ...runFilters }}
        remoteName={effectiveRemoteId ? remoteNameMap.get(effectiveRemoteId) : undefined}
        taskPath={runFilters.task_id ? (taskPathMap.get(runFilters.task_id) ?? runFilters.task_id) : undefined}
        disabled={runs.length === 0}
      />
      <Tooltip content="刷新当前列表" position="topRight">
        <Button
          size="small"
          theme="borderless"
          type="tertiary"
          icon={<IconRefresh />}
          aria-label="刷新"
          loading={runsLoading}
          onClick={() => void refetch()}
        />
      </Tooltip>
    </Space>
  );

  const body = (
    <>
      {!headerPrefix && (
        <div className="cs-filter-toolbar cs-history-filter-bar">
          {headerActions}
        </div>
      )}

      {runsError && (
        <div style={{ padding: '8px 14px' }}>
          <Banner
            fullMode={false}
            type="danger"
            bordered
            closeIcon={null}
            description={
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 10, flexWrap: 'wrap' }}>
                <span>加载执行批次失败：{runsError instanceof Error ? runsError.message : '未知错误'}</span>
                <Button size="small" theme="light" type="danger" icon={<IconRefresh />} onClick={() => void refetch()}>
                  重试
                </Button>
              </div>
            }
          />
        </div>
      )}

      {runsLoading && runs.length === 0 ? (
        showCardLayout ? <ListSkeleton rows={4} /> : <TableSkeleton rows={4} />
      ) : showCardLayout ? (
        runs.length === 0 ? (
          <EmptyState
            variant="noContent"
            title="暂无执行批次记录"
          />
        ) : (
          <Spin spinning={runsLoading}>
            <List
              size="small"
              split
              dataSource={runs}
              renderItem={(record) => {
                const isErr =
                  record.status === 'failed' ||
                  record.status === 'error' ||
                  record.status === 'circuit_open';
                const isRun = record.status === 'running';
                const isWarn = record.status === 'partial';
                const tone: StatusTone = isErr
                  ? 'error'
                  : isRun
                    ? 'syncing'
                    : isWarn
                      ? 'warn'
                      : 'normal';
                const sec = computeRunDurationSec(record);
                const taskPath = taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8);
                const ownerName = scope === 'global'
                  ? remoteNameMap.get(taskRemoteMap.get(record.task_id) ?? '')
                  : undefined;

                return (
                  <List.Item
                    key={record.id}
                    className="cs-mobile-card-item"
                    main={
                      <div className="cs-mobile-card-body">
                        <div className="cs-mobile-card-row">
                          <Space spacing={6} wrap>
                            <StatusTag
                              label={getStatusTagMeta(record.status).label}
                              color={STATUS_TONE_TAG_COLOR[tone]}
                            />
                            <Tag size="small" color="grey" type="light">
                              {TRIGGER_TYPE_TEXT[record.trigger_type] ?? record.trigger_type}
                            </Tag>
                            <LocalScanTag type={record.local_scan_type} reason={record.local_scan_reason} />
                          </Space>
                          <Text size="small" type="tertiary" className="cs-mono">
                            {sec >= 0 ? formatDuration(sec) : '进行中'}
                          </Text>
                        </div>

                        <div className="cs-mobile-card-row">
                          <Text strong size="small" className="cs-mono" ellipsis>
                            {ownerName ? `${ownerName} · ${taskPath}` : taskPath}
                          </Text>
                          <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                            {formatTimestamp(record.started_at)}
                          </Text>
                        </div>

                        <Text size="small" className="cs-mono" type="secondary">
                          ↑ {record.uploaded_cnt} · ↓ {record.downloaded_cnt} · 删 {record.deleted_cnt}
                          {record.moved_cnt > 0 ? ` · 移 ${record.moved_cnt}` : ''}
                          {record.conflict_cnt > 0 ? ` · 冲突 ${record.conflict_cnt}` : ''}
                          {record.failed_cnt > 0 ? (
                            <Text size="small" type="danger" className="cs-mono">
                              {' '}
                              · 错误 {record.failed_cnt}
                            </Text>
                          ) : null}
                        </Text>

                        {(record.bytes_up > 0 || record.bytes_down > 0) && (
                          <Text size="small" type="tertiary" className="cs-mono">
                            流量 ↑ {formatBytes(record.bytes_up)} / ↓ {formatBytes(record.bytes_down)}
                          </Text>
                        )}

                        {record.error_summary && (
                          <ErrorDetailPopover
                            title="批次异常摘要"
                            message={record.error_summary}
                            localPath={taskPathMap.get(record.task_id)}
                          />
                        )}
                      </div>
                    }
                  />
                );
              }}
            />
          </Spin>
        )
      ) : (
        <Table
          size="small"
          rowKey="id"
          loading={runsLoading}
          pagination={false}
          scroll={{ x: 'max(100%, 640px)' }}
          columns={runColumns}
          dataSource={runs}
          empty={
            <EmptyState
              variant="noContent"
              title="暂无执行批次记录"
            />
          }
        />
      )}
    </>
  );

  if (!headerPrefix) return body;

  return (
    <Card
      header={
        <div className="cs-history-card-header">
          {headerPrefix}
          {headerActions}
        </div>
      }
      headerLine
      headerStyle={{ padding: '10px 14px' }}
      bodyStyle={{ padding: 0 }}
    >
      {body}
    </Card>
  );
}
