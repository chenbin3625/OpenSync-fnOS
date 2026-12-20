import { useMemo, useState, type ReactNode } from 'react';
import { useInfiniteQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Input,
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
import { IconDownload, IconRefresh, IconSearch } from '@douyinfe/semi-icons';
import {
  api,
  type RemoteItem,
  type SyncTaskItem,
  type TransferLogItem,
} from '../../lib/api';
import { ACTION_TYPE_TEXT } from '../../lib/cloudsync';
import { exportCsv } from '../../lib/download';
import {
  durationMsToSeconds,
  formatBytes,
  formatDurationMs,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { useDebouncedValue } from '../../lib/useDebouncedValue';
import { useViewport } from '../../lib/useViewport';
import ClearHistoryButton from '../ClearHistoryButton';
import ErrorDetailPopover from '../ErrorDetailPopover';
import FileHistoryTools from '../FileHistoryTools';
import {
  EmptyState,
  ListSkeleton,
  StatusTag,
  TableSkeleton,
} from '../SemiFeedback';

const { Text } = Typography;

const ACTION_OPTIONS = [
  { value: 'all', label: '全部动作' },
  ...Object.entries(ACTION_TYPE_TEXT).map(([k, v]) => ({ value: k, label: v })),
];

const STATUS_OPTIONS = [
  { value: 'all', label: '全部状态' },
  { value: 'ok', label: '成功' },
  { value: 'failed', label: '失败' },
  { value: 'skipped', label: '已跳过' },
];

export interface TransferLogsPanelProps {
  scope: 'connection' | 'global';
  active: boolean;
  remote?: RemoteItem;
  remotes?: RemoteItem[];
  tasks: SyncTaskItem[];
  headerPrefix?: ReactNode;
}

export default function TransferLogsPanel({
  scope,
  active,
  remote,
  remotes = [],
  tasks,
  headerPrefix,
}: TransferLogsPanelProps) {
  const queryClient = useQueryClient();
  const { isMobile, isCompact, isNarrow } = useViewport();
  const showCardLayout = isMobile || isNarrow;

  const [remoteFilter, setRemoteFilter] = useState<string>('all');
  const [taskFilter, setTaskFilter] = useState<string>('all');
  const [actionFilter, setActionFilter] = useState<string>('all');
  const [statusFilter, setStatusFilter] = useState<string>('all');
  const [queryText, setQueryText] = useState<string>('');
  const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false);

  const trimmedQuery = queryText.trim();
  const debouncedQuery = useDebouncedValue(trimmedQuery, 300);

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

  const logFilters = useMemo(
    () => ({
      remote_id: effectiveRemoteId,
      task_id: effectiveTaskFilter === 'all' ? undefined : effectiveTaskFilter,
      action_type: actionFilter === 'all' ? undefined : actionFilter,
      status: statusFilter === 'all' ? undefined : statusFilter,
      q: debouncedQuery || undefined,
    }),
    [effectiveRemoteId, effectiveTaskFilter, actionFilter, statusFilter, debouncedQuery],
  );

  const logsQueryKey = useMemo(
    () => ['transfer-logs', scope, logFilters] as const,
    [scope, logFilters],
  );

  const {
    data: logsPages,
    error: logsError,
    isFetching: logsFetching,
    isFetchingNextPage: logsLoadingMore,
    hasNextPage: hasMoreLogs,
    fetchNextPage: fetchMoreLogs,
    refetch,
  } = useInfiniteQuery({
    queryKey: logsQueryKey,
    enabled: active && (scope === 'global' || Boolean(remote?.id)),
    initialPageParam: 0,
    staleTime: 30_000,
    queryFn: ({ pageParam, signal }) =>
      api.searchLogs(
        {
          ...logFilters,
          limit: 50,
          before_id: pageParam > 0 ? pageParam : undefined,
        },
        signal,
      ),
    getNextPageParam: (lastPage) =>
      lastPage.has_more && lastPage.next_before_id > 0 ? lastPage.next_before_id : undefined,
  });

  const logs = useMemo(() => {
    const seen = new Set<number>();
    const result: TransferLogItem[] = [];
    for (const page of logsPages?.pages ?? []) {
      for (const item of page.items ?? []) {
        if (seen.has(item.id)) continue;
        seen.add(item.id);
        result.push(item);
      }
    }
    return result;
  }, [logsPages]);

  const totalLogs = logsPages?.pages[0]?.total ?? 0;
  const logsLoading = logsFetching && !logsLoadingMore;

  const hasLogFilter =
    (scope === 'global' && remoteFilter !== 'all') ||
    effectiveTaskFilter !== 'all' ||
    actionFilter !== 'all' ||
    statusFilter !== 'all' ||
    Boolean(debouncedQuery);

  const handleExportCsv = () => {
    if (logs.length === 0) {
      notify.warning('当前没有可导出的日志记录');
      return;
    }
    const headers = scope === 'global'
      ? ['时间', '连接', '源目录', '动作', '文件路径', '大小(Bytes)', '耗时(s)', '状态', '错误信息']
      : ['时间', '源目录', '动作', '文件路径', '大小(Bytes)', '耗时(s)', '状态', '错误信息'];
    const rows = logs.map((item) => {
      const taskPath = taskPathMap.get(item.task_id) ?? item.task_id;
      const base = [
        formatTimestamp(item.created_at),
        ...(scope === 'global'
          ? [remoteNameMap.get(taskRemoteMap.get(item.task_id) ?? '') ?? '—']
          : []),
        taskPath,
        ACTION_TYPE_TEXT[item.action_type] ?? item.action_type,
        item.rel_path,
        item.bytes,
        durationMsToSeconds(item.duration_ms),
        getStatusTagMeta(item.status).label,
        item.error_msg || '',
      ];
      return base;
    });
    const suffix = scope === 'connection' && remote
      ? remote.name.replace(/[^\w\u4e00-\u9fa5-]+/g, '_')
      : 'global';
    exportCsv(headers, rows, `opensync-history-${suffix}.csv`);
    notify.success(`已导出 ${logs.length} 条历史记录 CSV`);
  };

  const logColumns = useMemo<ColumnProps<TransferLogItem>[]>(() => [
    {
      title: '时间',
      dataIndex: 'created_at',
      width: '18%',
      render: (ts: number) => (
        <Text
          className="cs-mono"
          ellipsis={{ showTooltip: true }}
          style={{ display: 'block', maxWidth: '100%', fontSize: 'var(--fn-font-xs)' }}
        >
          {formatTimestamp(ts)}
        </Text>
      ),
    },
    {
      title: '动作',
      dataIndex: 'action_type',
      width: '10%',
      render: (act: string) => (
        <span title={ACTION_TYPE_TEXT[act] ?? act} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
            {ACTION_TYPE_TEXT[act] ?? act}
          </Tag>
        </span>
      ),
    },
    {
      title: '文件路径 / 任务',
      dataIndex: 'rel_path',
      width: '45%',
      ellipsis: { showTitle: false },
      render: (path: string, record) => {
        const taskPath = taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8);
        const ownerName = scope === 'global'
          ? remoteNameMap.get(taskRemoteMap.get(record.task_id) ?? '')
          : undefined;
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 3, minWidth: 0, width: '100%' }}>
            <Text className="cs-mono" ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: '100%' }}>
              {path}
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
            {record.error_msg && (
              <ErrorDetailPopover
                title="传输错误详情"
                message={record.error_msg}
                localPath={taskPathMap.get(record.task_id)}
                relPath={record.rel_path}
              />
            )}
          </div>
        );
      },
    },
    {
      title: '大小 / 耗时',
      dataIndex: 'bytes',
      width: '15%',
      render: (bytes: number, record) => (
        <Text
          className="cs-mono"
          ellipsis={{ showTooltip: true }}
          style={{ display: 'block', maxWidth: '100%', color: 'var(--semi-color-text-2)' }}
        >
          {formatBytes(bytes)} · {formatDurationMs(record.duration_ms)}
        </Text>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: '12%',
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
  ], [scope, taskPathMap, taskRemoteMap, remoteNameMap]);

  const headerActions = (
    <Space spacing={6} align="center" wrap className="cs-history-header-actions">
      {!isCompact && (
        <Text size="small" type="tertiary" className="cs-mono">
          {`${logs.length} / ${totalLogs}`}
        </Text>
      )}
      <Button
        size="small"
        theme="light"
        type="tertiary"
        icon={<IconDownload />}
        disabled={logs.length === 0}
        onClick={handleExportCsv}
      >
        {isCompact ? 'CSV' : '导出 CSV'}
      </Button>
      <ClearHistoryButton
        filters={{ kind: 'logs', ...logFilters }}
        remoteName={effectiveRemoteId ? remoteNameMap.get(effectiveRemoteId) : undefined}
        taskPath={logFilters.task_id ? (taskPathMap.get(logFilters.task_id) ?? logFilters.task_id) : undefined}
        disabled={totalLogs === 0 || trimmedQuery !== debouncedQuery}
      />
      <Tooltip content="刷新当前列表" position="topRight">
        <Button
          size="small"
          theme="borderless"
          type="tertiary"
          icon={<IconRefresh />}
          aria-label="刷新"
          loading={logsLoading}
          onClick={() => void queryClient.resetQueries({ queryKey: logsQueryKey, exact: true })}
        />
      </Tooltip>
    </Space>
  );

  const body = (
    <>
      <FileHistoryTools
        tasks={scopedTasks}
        logs={logs}
        onRetried={() => void queryClient.invalidateQueries({ queryKey: ['tasks'] })}
      />
      <div className="cs-filter-toolbar cs-history-filter-bar">
        <div className="cs-filter-controls cs-history-filter-controls">
          {isMobile && (
            <Button
              size="small"
              theme={mobileFiltersOpen ? 'light' : 'borderless'}
              type="tertiary"
              icon={<IconSearch />}
              onClick={() => setMobileFiltersOpen((open) => !open)}
            >
              {mobileFiltersOpen ? '收起筛选' : hasLogFilter ? '筛选已启用' : '筛选 / 搜索'}
            </Button>
          )}
          {(!isMobile || mobileFiltersOpen) && (
            <>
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
                className="cs-filter-select-compact cs-filter-span-full"
                value={effectiveTaskFilter}
                onChange={(v) => setTaskFilter(String(v ?? 'all'))}
                optionList={taskOptions}
              />
              <Select
                size="small"
                className="cs-filter-select-xs"
                value={actionFilter}
                onChange={(v) => setActionFilter(String(v ?? 'all'))}
                optionList={ACTION_OPTIONS}
              />
              <Select
                size="small"
                className="cs-filter-select-xs"
                value={statusFilter}
                onChange={(v) => setStatusFilter(String(v ?? 'all'))}
                optionList={STATUS_OPTIONS}
              />
              <Input
                size="small"
                className="cs-filter-search-flex"
                prefix={<IconSearch />}
                placeholder="搜索路径或错误信息..."
                value={queryText}
                onChange={setQueryText}
                showClear
              />
            </>
          )}
        </div>
        {!headerPrefix && headerActions}
      </div>

      {logsError && (
        <div style={{ padding: '8px 14px' }}>
          <Banner
            fullMode={false}
            type="danger"
            bordered
            closeIcon={null}
            description={
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 10, flexWrap: 'wrap' }}>
                <span>加载传输日志失败：{logsError instanceof Error ? logsError.message : '未知错误'}</span>
                <Button size="small" theme="light" type="danger" icon={<IconRefresh />} onClick={() => void refetch()}>
                  重试
                </Button>
              </div>
            }
          />
        </div>
      )}

      {logsLoading && logs.length === 0 ? (
        showCardLayout ? <ListSkeleton rows={5} /> : <TableSkeleton rows={5} />
      ) : showCardLayout ? (
        logs.length === 0 ? (
          <EmptyState
            variant={hasLogFilter ? 'noResult' : 'noContent'}
            title={hasLogFilter ? '无符合条件的文件操作记录' : '暂无文件操作历史'}
          />
        ) : (
          <Spin spinning={logsLoading}>
            <List
              size="small"
              split
              dataSource={logs}
              renderItem={(record) => {
                const isFailed = record.status === 'failed' || record.status === 'error';
                const statusMeta = getStatusTagMeta(record.status);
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
                          <Space spacing={6}>
                            <Tag size="small" color="grey" type="light">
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
                          <ErrorDetailPopover
                            title="传输错误详情"
                            message={record.error_msg}
                            localPath={taskPathMap.get(record.task_id)}
                            relPath={record.rel_path}
                          />
                        )}

                        <div className="cs-mobile-card-row">
                          <Text size="small" type="tertiary" className="cs-mono" ellipsis>
                            {ownerName ? `${ownerName} · ${taskPath}` : taskPath}
                          </Text>
                          <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                            {formatBytes(record.bytes)} · {formatDurationMs(record.duration_ms)}
                          </Text>
                        </div>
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
          loading={logsLoading}
          pagination={false}
          scroll={{ x: 'max(100%, 640px)' }}
          columns={logColumns}
          dataSource={logs}
          empty={
            <EmptyState
              variant={hasLogFilter ? 'noResult' : 'noContent'}
              title={hasLogFilter ? '无符合条件的文件操作记录' : '暂无文件操作历史'}
            />
          }
        />
      )}

      {hasMoreLogs && (
        <div
          style={{
            padding: '10px 14px',
            borderTop: '1px solid var(--semi-color-border)',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
          }}
        >
          <Text size="small" type="tertiary">
            已加载 {logs.length} / {totalLogs} 条
          </Text>
          <Button
            size="small"
            theme="light"
            type="primary"
            loading={logsLoadingMore}
            onClick={() => void fetchMoreLogs()}
          >
            加载更多
          </Button>
        </div>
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
