import { useCallback, useMemo, useRef, useState, type ReactNode } from 'react';
import { useInfiniteQuery, useMutation, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Checkbox,
  Dropdown,
  Input,
  List,
  Modal,
  Select,
  Space,
  Spin,
  Table,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconEyeOpened,
  IconMore,
  IconRefresh,
  IconSearch,
  IconTick,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type RemoteItem,
  type SyncTaskItem,
} from '../../lib/api';
import { CONFLICT_TYPE_TEXT } from '../../lib/cloudsync';
import { formatTimestamp, getStatusTagMeta } from '../../lib/format';
import { notify } from '../../lib/notify';
import { useDebouncedValue } from '../../lib/useDebouncedValue';
import { useViewport } from '../../lib/useViewport';
import {
  EmptyState,
  ListSkeleton,
  TableSkeleton,
} from '../SemiFeedback';

const { Text } = Typography;

type ConflictCursor = { before_id: string; before_created_at?: number } | undefined;

export interface ConflictsPanelProps {
  scope: 'connection' | 'global';
  active: boolean;
  remote?: RemoteItem;
  remotes?: RemoteItem[];
  tasks: SyncTaskItem[];
  onInspectConflict: (conflict: ConflictItem) => void;
  onConflictsChanged: () => void;
  headerPrefix?: ReactNode;
}

export default function ConflictsPanel({
  scope,
  active,
  remote,
  remotes = [],
  tasks,
  onInspectConflict,
  onConflictsChanged,
  headerPrefix,
}: ConflictsPanelProps) {
  const queryClient = useQueryClient();
  const { isMobile, isCompact, isNarrow } = useViewport();
  const showCardLayout = isMobile || isNarrow;

  const [remoteFilter, setRemoteFilter] = useState<string>('all');
  const [onlyOpenConflicts, setOnlyOpenConflicts] = useState<boolean>(false);
  const [queryText, setQueryText] = useState<string>('');
  const debouncedQuery = useDebouncedValue(queryText.trim(), 300);

  const [resolvingIds, setResolvingIds] = useState<Set<string>>(() => new Set());
  const resolvingIdsRef = useRef<Set<string>>(new Set());
  const ackingAllRef = useRef(false);

  const effectiveRemoteId = scope === 'connection' ? remote?.id : (remoteFilter === 'all' ? undefined : remoteFilter);

  const remoteNameMap = useMemo(() => {
    const map = new Map<string, string>();
    if (remote) map.set(remote.id, remote.name);
    for (const r of remotes) map.set(r.id, r.name);
    return map;
  }, [remote, remotes]);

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

  const remoteOptions = useMemo(
    () => [
      { value: 'all', label: '全部连接' },
      ...remotes.map((r) => ({ value: r.id, label: r.name })),
    ],
    [remotes],
  );

  const queryKey = useMemo(
    () => [
      'conflicts',
      scope,
      effectiveRemoteId ?? 'all',
      onlyOpenConflicts,
      debouncedQuery,
    ] as const,
    [scope, effectiveRemoteId, onlyOpenConflicts, debouncedQuery],
  );

  const {
    data: conflictPages,
    error: conflictsError,
    isFetching: conflictsFetching,
    isFetchingNextPage: conflictsLoadingMore,
    hasNextPage: hasMoreConflicts,
    fetchNextPage: fetchMoreConflicts,
    refetch,
  } = useInfiniteQuery({
    queryKey,
    enabled: active && (scope === 'global' || Boolean(remote?.id)),
    initialPageParam: undefined as ConflictCursor,
    staleTime: 30_000,
    queryFn: ({ pageParam, signal }) =>
      api.searchConflicts(
        {
          remote_id: effectiveRemoteId,
          status: onlyOpenConflicts ? 'open' : undefined,
          q: debouncedQuery || undefined,
          before_id: pageParam?.before_id,
          before_created_at: pageParam?.before_created_at,
        },
        signal,
      ),
    getNextPageParam: (lastPage): ConflictCursor =>
      lastPage.next_id
        ? { before_id: lastPage.next_id, before_created_at: lastPage.next_created_at }
        : undefined,
  });

  const conflicts = useMemo(() => {
    const seen = new Set<string>();
    const result: ConflictItem[] = [];
    for (const page of conflictPages?.pages ?? []) {
      for (const item of page.items ?? []) {
        if (seen.has(item.id)) continue;
        seen.add(item.id);
        result.push(item);
      }
    }
    return result;
  }, [conflictPages]);

  const conflictsLoading = conflictsFetching && !conflictsLoadingMore;
  const openConflictsCount = useMemo(
    () => conflicts.filter((c) => c.status === 'open').length,
    [conflicts],
  );

  const ackMutation = useMutation({
    mutationFn: (id: string) => api.resolveConflict(id, 'acknowledge'),
    onSuccess: () => {
      notify.success('已将该冲突标记为确认已知');
      void queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      onConflictsChanged();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '操作失败');
    },
    onSettled: (_data, _err, id) => {
      resolvingIdsRef.current.delete(id);
      setResolvingIds(new Set(resolvingIdsRef.current));
    },
  });

  const ackAllMutation = useMutation({
    mutationFn: (params?: { remote_id?: string }) => api.acknowledgeAllConflicts(params),
    onSuccess: (res) => {
      const targetName = effectiveRemoteId ? remoteNameMap.get(effectiveRemoteId) : undefined;
      notify.success(
        res.acknowledged > 0
          ? targetName
            ? `已批量确认「${targetName}」的 ${res.acknowledged} 条待处理冲突`
            : `已批量确认 ${res.acknowledged} 条待处理冲突`
          : '当前无待处理冲突',
      );
      void queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      onConflictsChanged();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '批量确认失败');
    },
    onSettled: () => {
      ackingAllRef.current = false;
    },
  });

  const ackingAll = ackAllMutation.isPending;

  const handleQuickAckConflict = useCallback((conflict: ConflictItem) => {
    if (ackingAllRef.current || resolvingIdsRef.current.has(conflict.id)) return;
    resolvingIdsRef.current.add(conflict.id);
    setResolvingIds(new Set(resolvingIdsRef.current));
    ackMutation.mutate(conflict.id);
  }, [ackMutation]);

  const handleAckAllConflicts = useCallback(async () => {
    if (ackingAllRef.current || resolvingIdsRef.current.size > 0) return;
    ackingAllRef.current = true;
    await ackAllMutation.mutateAsync(effectiveRemoteId ? { remote_id: effectiveRemoteId } : undefined);
  }, [ackAllMutation, effectiveRemoteId]);

  const conflictColumns = useMemo<ColumnProps<ConflictItem>[]>(() => [
    {
      title: '冲突文件路径',
      dataIndex: 'rel_path',
      width: '41%',
      ellipsis: { showTitle: false },
      render: (path: string, record) => {
        const taskPath = taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8);
        const ownerName = scope === 'global'
          ? remoteNameMap.get(taskRemoteMap.get(record.task_id) ?? '')
          : undefined;
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 2, minWidth: 0, width: '100%' }}>
            <Text
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%', fontWeight: 500 }}
            >
              {path}
            </Text>
            {record.conflict_copy_path && (
              <Text
                size="small"
                type="secondary"
                className="cs-mono"
                ellipsis={{ showTooltip: true }}
                style={{ display: 'block', maxWidth: '100%' }}
              >
                副本：{record.conflict_copy_path}
              </Text>
            )}
            {record.reason && (
              <Text
                size="small"
                type="warning"
                ellipsis={{ showTooltip: true }}
                style={{ display: 'block', maxWidth: '100%' }}
              >
                {record.reason}
              </Text>
            )}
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
      title: '冲突类型',
      dataIndex: 'conflict_type',
      width: '12%',
      render: (type: string) => (
        <span title={CONFLICT_TYPE_TEXT[type] ?? type} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
            {CONFLICT_TYPE_TEXT[type] ?? type}
          </Tag>
        </span>
      ),
    },
    {
      title: '发现时间',
      dataIndex: 'created_at',
      width: '15%',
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
      title: '状态',
      dataIndex: 'status',
      width: '10%',
      render: (status: string) => {
        const label = status === 'open' ? '待处理' : getStatusTagMeta(status).label;
        return (
          <span title={label} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
            <Tag size="small" color={status === 'open' ? 'amber' : 'grey'} type="light" style={{ whiteSpace: 'nowrap' }}>
              {label}
            </Tag>
          </span>
        );
      },
    },
    {
      title: '操作',
      dataIndex: 'id',
      width: '22%',
      align: 'right',
      render: (_id: string, record) => (
        <Space spacing={4} style={{ justifyContent: 'flex-end' }}>
          <Tooltip content="比对冲突详情">
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconEyeOpened />}
              onClick={() => onInspectConflict(record)}
            >
              比对
            </Button>
          </Tooltip>
          {record.status === 'open' && (
            <Tooltip content="确认已知">
              <Button
                size="small"
                theme="light"
                type="primary"
                icon={<IconTick />}
                loading={resolvingIds.has(record.id)}
                disabled={ackingAll || resolvingIds.has(record.id)}
                onClick={() => handleQuickAckConflict(record)}
              >
                确认
              </Button>
            </Tooltip>
          )}
        </Space>
      ),
    },
  ], [scope, taskPathMap, taskRemoteMap, remoteNameMap, onInspectConflict, resolvingIds, ackingAll, handleQuickAckConflict]);

  const headerActions = (
    <Space spacing={6} align="center" wrap className="cs-history-header-actions">
      <Checkbox
        checked={onlyOpenConflicts}
        onChange={(e) => setOnlyOpenConflicts(Boolean(e.target.checked))}
      >
        仅待处理
      </Checkbox>
      {!isCompact && (
        <Text size="small" type="tertiary" className="cs-mono">
          {conflicts.length} 条
        </Text>
      )}
      {openConflictsCount > 0 && (
        <Dropdown
          trigger="click"
          position="bottomRight"
          render={
            <Dropdown.Menu>
              <Dropdown.Item
                icon={<IconTick />}
                disabled={ackingAll || resolvingIds.size > 0}
                onClick={() => {
                  if (ackingAll || resolvingIds.size > 0) return;
                  const targetName = effectiveRemoteId ? remoteNameMap.get(effectiveRemoteId) : undefined;
                  Modal.confirm({
                    title: targetName
                      ? `确认「${targetName}」下的全部待处理冲突？`
                      : '确认全部待处理冲突？',
                    content:
                      '仅将待处理冲突记录标记为已确认已知，不会修改或删除任何本地或云端文件。',
                    okText: '全部确认已知',
                    cancelText: '取消',
                    onOk: () => handleAckAllConflicts(),
                  });
                }}
              >
                全部确认已知
              </Dropdown.Item>
            </Dropdown.Menu>
          }
        >
          <Button
            size="small"
            theme="light"
            type="tertiary"
            icon={<IconMore />}
            loading={ackingAll}
          >
            批量
          </Button>
        </Dropdown>
      )}
      <Tooltip content="刷新当前列表" position="topRight">
        <Button
          size="small"
          theme="borderless"
          type="tertiary"
          icon={<IconRefresh />}
          aria-label="刷新"
          loading={conflictsLoading}
          onClick={() => void refetch()}
        />
      </Tooltip>
    </Space>
  );

  const hasFilter = (scope === 'global' && remoteFilter !== 'all') || Boolean(debouncedQuery) || onlyOpenConflicts;

  const body = (
    <>
      {scope === 'global' && (
        <div className="cs-filter-toolbar cs-history-filter-bar">
          <div className="cs-filter-controls cs-history-filter-controls">
            <Select
              size="small"
              className="cs-filter-select-compact"
              value={remoteFilter}
              onChange={(v) => setRemoteFilter(String(v ?? 'all'))}
              optionList={remoteOptions}
            />
            <Input
              size="small"
              className="cs-filter-search-flex"
              prefix={<IconSearch />}
              placeholder="搜索冲突文件路径..."
              value={queryText}
              onChange={setQueryText}
              showClear
            />
          </div>
          {!headerPrefix && headerActions}
        </div>
      )}

      {conflictsError && (
        <div style={{ padding: '8px 14px' }}>
          <Banner
            fullMode={false}
            type="danger"
            bordered
            closeIcon={null}
            description={
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 10, flexWrap: 'wrap' }}>
                <span>加载同步冲突失败：{conflictsError instanceof Error ? conflictsError.message : '未知错误'}</span>
                <Button size="small" theme="light" type="danger" icon={<IconRefresh />} onClick={() => void refetch()}>
                  重试
                </Button>
              </div>
            }
          />
        </div>
      )}

      {conflictsLoading && conflicts.length === 0 ? (
        showCardLayout ? <ListSkeleton rows={4} /> : <TableSkeleton rows={4} />
      ) : showCardLayout ? (
        conflicts.length === 0 ? (
          <EmptyState
            variant={hasFilter ? 'noResult' : 'success'}
            title={
              hasFilter
                ? '没有符合条件的冲突记录'
                : scope === 'connection'
                  ? '此连接无同步冲突'
                  : '当前无同步冲突'
            }
          />
        ) : (
          <Spin spinning={conflictsLoading}>
            <List
              size="small"
              split
              dataSource={conflicts}
              renderItem={(record) => {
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
                            <Tag size="small" color="grey" type="light">
                              {CONFLICT_TYPE_TEXT[record.conflict_type] ?? record.conflict_type}
                            </Tag>
                            <Tag
                              size="small"
                              color={record.status === 'open' ? 'amber' : 'grey'}
                              type="light"
                            >
                              {record.status === 'open'
                                ? '待处理'
                                : getStatusTagMeta(record.status).label}
                            </Tag>
                          </Space>
                          <Text size="small" type="tertiary" className="cs-mono">
                            {formatTimestamp(record.created_at)}
                          </Text>
                        </div>

                        <div className="cs-mobile-card-path" style={{ fontWeight: 500 }}>
                          {record.rel_path}
                        </div>

                        {record.conflict_copy_path && (
                          <Text size="small" type="secondary" className="cs-mono" style={{ wordBreak: 'break-all' }}>
                            副本：{record.conflict_copy_path}
                          </Text>
                        )}

                        {record.reason && (
                          <Text size="small" type="warning" style={{ wordBreak: 'break-all' }}>
                            {record.reason}
                          </Text>
                        )}

                        <Text size="small" type="tertiary" className="cs-mono">
                          {ownerName ? `${ownerName} · ` : ''}源目录：{taskPath}
                        </Text>

                        <div className="cs-mobile-card-actions">
                          <Button
                            size="small"
                            theme="light"
                            type="tertiary"
                            icon={<IconEyeOpened />}
                            onClick={() => onInspectConflict(record)}
                          >
                            比对详情
                          </Button>
                          {record.status === 'open' && (
                            <Button
                              size="small"
                              theme="light"
                              type="primary"
                              icon={<IconTick />}
                              loading={resolvingIds.has(record.id)}
                              disabled={ackingAll || resolvingIds.has(record.id)}
                              onClick={() => handleQuickAckConflict(record)}
                            >
                              确认已知
                            </Button>
                          )}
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
          loading={conflictsLoading}
          pagination={false}
          scroll={{ x: 'max(100%, 680px)' }}
          columns={conflictColumns}
          dataSource={conflicts}
          empty={
            <EmptyState
              variant={hasFilter ? 'noResult' : 'success'}
              title={
                hasFilter
                  ? '没有符合条件的冲突记录'
                  : scope === 'connection'
                    ? '此连接无同步冲突'
                    : '当前无同步冲突'
              }
            />
          }
        />
      )}

      {hasMoreConflicts && (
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
            已加载 {conflicts.length} 条
          </Text>
          <Button
            size="small"
            theme="light"
            type="primary"
            loading={conflictsLoadingMore}
            onClick={() => void fetchMoreConflicts()}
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
