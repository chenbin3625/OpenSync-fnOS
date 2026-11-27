import { useEffect, useMemo, useState } from 'react';
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Badge,
  Button,
  Card,
  Empty,
  Input,
  Modal,
  Popconfirm,
  Popover,
  Select,
  TabPane,
  Tabs,
  Table,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconAlertTriangle,
  IconCloud,
  IconCopy,
  IconDelete,
  IconEyeOpened,
  IconHistory,
  IconRefresh,
  IconSearch,
  IconServer,
  IconTick,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type ConflictResolveAction,
  type TransferLogItem,
} from '../lib/api';
import { copyText } from '../lib/clipboard';
import { notify } from '../lib/notify';
import {
  CONFLICT_POLICY_LABELS,
  formatBytes,
  formatTimestamp,
  getStatusTagMeta,
} from '../lib/format';

const { Text } = Typography;

const CONFLICT_TYPE_LABELS: Record<string, string> = {
  modify_modify: '双端同时修改',
  create_create: '双端同名新建',
  modify_delete: '一端修改一端删除',
  type_mismatch: '文件与目录类型冲突',
  move_move: '双端同时移动',
};

const ACTION_TYPE_LABELS: Record<
  string,
  { label: string; color: 'blue' | 'cyan' | 'purple' | 'orange' | 'grey' }
> = {
  upload: { label: '上传', color: 'blue' },
  download: { label: '下载', color: 'cyan' },
  move_local: { label: '本地移动', color: 'purple' },
  move_remote: { label: '远端移动', color: 'purple' },
  delete_local: { label: '删除本地', color: 'orange' },
  trash_local: { label: '移入回收站', color: 'orange' },
  delete_remote: { label: '删除远端', color: 'orange' },
  mkdir_local: { label: '建本地目录', color: 'grey' },
  mkdir_remote: { label: '建远端目录', color: 'grey' },
  conflict_keep_both: { label: '冲突保留副本', color: 'orange' },
};

interface ConflictEntrySnapshot {
  present?: boolean;
  entry_type?: string;
  size?: number;
  mtime_ns?: number;
  hash_algo?: string;
  hash?: string;
  remote_id?: string;
  etag?: string;
}

function parseEntrySnapshot(raw?: string): { data: ConflictEntrySnapshot | null; parseError: boolean } {
  if (!raw || !raw.trim()) {
    return { data: null, parseError: false };
  }
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return { data: parsed as ConflictEntrySnapshot, parseError: false };
    }
    return { data: null, parseError: true };
  } catch {
    return { data: null, parseError: true };
  }
}

function formatNanoTimestamp(mtimeNs?: number): string {
  if (typeof mtimeNs !== 'number' || !Number.isFinite(mtimeNs) || mtimeNs <= 0) {
    return '—';
  }
  const ms = Math.floor(mtimeNs / 1e6);
  const d = new Date(ms);
  if (Number.isNaN(d.getTime())) {
    return '—';
  }
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(
    d.getMinutes(),
  )}:${pad(d.getSeconds())}`;
}

function formatEntryType(entryType?: string): string {
  if (entryType === 'file') return '文件 (file)';
  if (entryType === 'dir') return '目录 (dir)';
  return entryType || '—';
}

export default function ActivityPage() {
  const queryClient = useQueryClient();
  const [activeTab, setActiveTab] = useState<'conflicts' | 'logs'>('conflicts');

  const [taskFilter, setTaskFilter] = useState<string>('all');
  const [conflictStatusFilter, setConflictStatusFilter] = useState<string>('all');
  const [conflictSearch, setConflictSearch] = useState('');
  const [debouncedConflictSearch, setDebouncedConflictSearch] = useState('');

  const [logStatusFilter, setLogStatusFilter] = useState<string>('all');
  const [logSearch, setLogSearch] = useState('');
  const [debouncedLogSearch, setDebouncedLogSearch] = useState('');

  const [detailConflict, setDetailConflict] = useState<ConflictItem | null>(null);

  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedLogSearch(logSearch.trim());
    }, 300);
    return () => window.clearTimeout(timer);
  }, [logSearch]);
  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedConflictSearch(conflictSearch.trim()), 300);
    return () => window.clearTimeout(timer);
  }, [conflictSearch]);

  const { data: tasks = [] } = useQuery({
    queryKey: ['tasks'],
    queryFn: api.listTasks,
  });

  const {
    data: conflictPages,
    isLoading: conflictsLoading,
    isFetching: conflictsFetching,
    hasNextPage: conflictsHaveMore,
    isFetchingNextPage: conflictsFetchingMore,
    fetchNextPage: fetchMoreConflicts,
    refetch: refetchConflicts,
  } = useInfiniteQuery({
    queryKey: ['conflicts', taskFilter, conflictStatusFilter, debouncedConflictSearch],
    initialPageParam: { before_id: undefined, before_created_at: undefined } as {
      before_id?: string;
      before_created_at?: number;
    },
    queryFn: ({ pageParam }) => api.searchConflicts({
      task_id: taskFilter, status: conflictStatusFilter, q: debouncedConflictSearch, ...pageParam,
    }),
    getNextPageParam: (page) => page.next_id
      ? { before_id: page.next_id, before_created_at: page.next_created_at }
      : undefined,
  });
  const { data: systemInfo } = useQuery({ queryKey: ['system-info'], queryFn: api.getSystemInfo });

  const {
    data: logsPages,
    isLoading: logsLoading,
    isFetching: logsFetching,
    isFetchingNextPage: logsFetchingMore,
    hasNextPage: logsHasMore,
    fetchNextPage: fetchMoreLogs,
    refetch: refetchLogs,
  } = useInfiniteQuery({
    queryKey: ['logs-search', taskFilter, logStatusFilter, debouncedLogSearch],
    initialPageParam: 0,
    queryFn: ({ pageParam }) =>
      api.searchLogs({
        task_id: taskFilter,
        status: logStatusFilter,
        q: debouncedLogSearch,
        before_id: pageParam > 0 ? pageParam : undefined,
        limit: 50,
      }),
    getNextPageParam: (lastPage) =>
      lastPage.has_more && lastPage.next_before_id > 0 ? lastPage.next_before_id : undefined,
  });

  const resolveMutation = useMutation({
    mutationFn: ({ id, action }: { id: string; action: ConflictResolveAction }) =>
      api.resolveConflict(id, action),
    onSuccess: (_data, vars) => {
      notify.success(
        vars.action === 'delete_copy' ? '冲突副本已删除并标记解决' : '已标记该冲突为已处理',
      );
      setDetailConflict((prev) => (prev && prev.id === vars.id ? null : prev));
      queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '冲突处理失败');
    },
  });

  const handleCopy = async (text: string, label: string) => {
    const ok = await copyText(text);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('复制失败，请手动选中复制');
    }
  };

  const taskNameMap = useMemo(() => {
    const map = new Map<string, string>();
    tasks.forEach((t) => map.set(t.id, t.name));
    return map;
  }, [tasks]);

  const openCount = systemInfo?.db.open_conflicts ?? 0;
  const filteredConflicts = useMemo(() => {
    const byID = new Map<string, ConflictItem>();
    for (const page of conflictPages?.pages ?? []) {
      for (const item of page.items) byID.set(item.id, item);
    }
    return Array.from(byID.values());
  }, [conflictPages]);

  const searchedLogs = useMemo(() => {
    const seen = new Set<number>();
    const out: TransferLogItem[] = [];
    for (const page of logsPages?.pages ?? []) {
      for (const item of page.items ?? []) {
        if (!seen.has(item.id)) {
          seen.add(item.id);
          out.push(item);
        }
      }
    }
    return out;
  }, [logsPages]);

  const totalMatchedLogs = logsPages?.pages?.[0]?.total ?? 0;

  const taskOptions = useMemo(
    () => [
      { value: 'all', label: '全部任务' },
      ...tasks.map((t) => ({ value: t.id, label: t.name })),
    ],
    [tasks],
  );

  const parsedDiff = useMemo(() => {
    if (!detailConflict) {
      return null;
    }
    const local = parseEntrySnapshot(detailConflict.local_meta_json);
    const remote = parseEntrySnapshot(detailConflict.remote_meta_json);
    const bothPresent = Boolean(local.data?.present && remote.data?.present);
    const diffs = {
      entryType: bothPresent && local.data?.entry_type !== remote.data?.entry_type,
      size: bothPresent && (local.data?.size ?? 0) !== (remote.data?.size ?? 0),
      mtime: bothPresent && (local.data?.mtime_ns ?? 0) !== (remote.data?.mtime_ns ?? 0),
      hash:
        bothPresent &&
        Boolean(local.data?.hash && remote.data?.hash) &&
        (local.data?.hash !== remote.data?.hash || local.data?.hash_algo !== remote.data?.hash_algo),
    };
    return { local, remote, diffs };
  }, [detailConflict]);

  const conflictColumns: ColumnProps<ConflictItem>[] = [
    {
      title: '冲突文件路径',
      dataIndex: 'rel_path',
      render: (val: string, record) => (
        <div
          style={{ display: 'flex', flexDirection: 'column', gap: 2, cursor: 'pointer' }}
          onClick={() => setDetailConflict(record)}
        >
          <span className="fn-mono" style={{ fontWeight: 500, wordBreak: 'break-all' }}>
            {val}
          </span>
          {record.conflict_copy_path && (
            <span className="fn-mono" style={{ color: 'var(--semi-color-text-2)', wordBreak: 'break-all' }}>
              副本: {record.conflict_copy_path}
            </span>
          )}
        </div>
      ),
    },
    {
      title: '所属任务',
      dataIndex: 'task_id',
      width: 130,
      render: (id: string) => taskNameMap.get(id) ?? <span className="fn-mono">{id.slice(0, 8)}</span>,
    },
    {
      title: '冲突类型',
      dataIndex: 'conflict_type',
      width: 126,
      render: (val: string) => (
        <Tag size="small" color="orange" type="light">
          {CONFLICT_TYPE_LABELS[val] ?? val}
        </Tag>
      ),
    },
    {
      title: '已应用策略',
      dataIndex: 'resolution_applied',
      width: 150,
      render: (val: string) => <span>{CONFLICT_POLICY_LABELS[val] ?? val}</span>,
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 82,
      render: (status: string) => {
        const meta = getStatusTagMeta(status);
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
    {
      title: '发生时间',
      dataIndex: 'created_at',
      width: 148,
      render: (ts: number) => <span className="fn-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '操作',
      dataIndex: 'id',
      width: 248,
      align: 'right',
      render: (id: string, record) => {
        const ackLoading =
          resolveMutation.isPending &&
          resolveMutation.variables?.id === id &&
          resolveMutation.variables?.action === 'acknowledge';
        const delLoading =
          resolveMutation.isPending &&
          resolveMutation.variables?.id === id &&
          resolveMutation.variables?.action === 'delete_copy';

        return (
          <div className="fn-inline-actions-end" onClick={(e) => e.stopPropagation()}>
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<IconEyeOpened />}
              onClick={() => setDetailConflict(record)}
            >
              详情
            </Button>

            {record.status === 'open' ? (
              <>
                <Button
                  size="small"
                  theme="light"
                  type="primary"
                  icon={<IconTick />}
                  loading={ackLoading}
                  onClick={() => resolveMutation.mutate({ id, action: 'acknowledge' })}
                >
                  标记处理
                </Button>
                {record.conflict_copy_path && (
                  <Popconfirm
                    title="确认删除本地和网盘上的冲突副本？"
                    content={`本地和网盘上的「${record.conflict_copy_path}」都将被删除。`}
                    okType="danger"
                    onConfirm={() => resolveMutation.mutate({ id, action: 'delete_copy' })}
                  >
                    <Button
                      size="small"
                      theme="borderless"
                      type="danger"
                      icon={<IconDelete />}
                      loading={delLoading}
                    >
                      删副本
                    </Button>
                  </Popconfirm>
                )}
              </>
            ) : (
              <Text type="tertiary" size="small">
                已处理
              </Text>
            )}
          </div>
        );
      },
    },
  ];

  const logColumns: ColumnProps<TransferLogItem>[] = [
    {
      title: '时间',
      dataIndex: 'created_at',
      width: 152,
      render: (ts: number) => <span className="fn-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '任务',
      dataIndex: 'task_id',
      width: 130,
      render: (id: string) => taskNameMap.get(id) ?? <span className="fn-mono">{id.slice(0, 8)}</span>,
    },
    {
      title: '动作',
      dataIndex: 'action_type',
      width: 108,
      render: (act: string) => {
        const meta = ACTION_TYPE_LABELS[act] ?? { label: act, color: 'grey' as const };
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
    {
      title: '相对路径',
      dataIndex: 'rel_path',
      render: (path: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
          <span className="fn-mono" style={{ wordBreak: 'break-all' }}>
            {path}
          </span>
          {record.error_msg && (
            <Popover
              trigger="click"
              position="bottomLeft"
              content={
                <div style={{ maxWidth: 460, padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <div className="fn-field-header">
                    <Text strong type="danger" size="small">
                      传输错误详情
                    </Text>
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => handleCopy(record.error_msg, '错误信息')}
                    >
                      复制错误
                    </Button>
                  </div>
                  <div
                    className="fn-mono"
                    style={{
                      maxHeight: 220,
                      overflowY: 'auto',
                      whiteSpace: 'pre-wrap',
                      wordBreak: 'break-all',
                      backgroundColor: 'var(--semi-color-fill-0)',
                      border: '1px solid var(--semi-color-border)',
                      borderRadius: 'var(--fn-radius-sm)',
                      padding: '8px 10px',
                      color: 'var(--semi-color-danger)',
                      lineHeight: 1.5,
                    }}
                  >
                    {record.error_msg}
                  </div>
                </div>
              }
            >
              <span
                style={{
                  display: 'inline-flex',
                  alignItems: 'center',
                  gap: 6,
                  cursor: 'pointer',
                  maxWidth: '100%',
                }}
              >
                <Tooltip content="点击展开完整错误信息并复制">
                  <Text
                    type="danger"
                    size="small"
                    ellipsis={{ showTooltip: false }}
                    style={{ maxWidth: 380, textDecoration: 'underline', textDecorationStyle: 'dotted' }}
                  >
                    {record.error_msg}
                  </Text>
                </Tooltip>
                <Tag size="small" color="red" type="light" style={{ flexShrink: 0 }}>
                  详情
                </Tag>
              </span>
            </Popover>
          )}
        </div>
      ),
    },
    {
      title: '大小 / 耗时',
      dataIndex: 'bytes',
      width: 126,
      render: (bytes: number, record) => (
        <span className="fn-mono">
          {formatBytes(bytes)} · {record.duration_ms}ms
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 82,
      render: (status: string) => {
        const meta = getStatusTagMeta(status);
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
  ];

  const renderSnapshotCard = (
    side: 'local' | 'remote',
    parsed: { data: ConflictEntrySnapshot | null; parseError: boolean },
    diffs: { entryType: boolean; size: boolean; mtime: boolean; hash: boolean },
  ) => {
    const isLocal = side === 'local';
    const snap = parsed.data;
    const diffTag = (
      <Tag size="small" color="amber" type="light">
        有差异
      </Tag>
    );

    return (
      <Card
        bodyStyle={{ padding: '12px 14px' }}
        style={{ backgroundColor: 'var(--semi-color-bg-1)' }}
      >
        <div
          className="fn-field-header"
          style={{
            marginBottom: 10,
            paddingBottom: 8,
            borderBottom: '1px solid var(--semi-color-border)',
          }}
        >
          <span className="fn-section-title">
            {isLocal ? (
              <IconServer style={{ color: 'var(--semi-color-primary)' }} />
            ) : (
              <IconCloud style={{ color: 'var(--semi-color-info)' }} />
            )}
            <span>{isLocal ? '本地文件快照（NAS）' : '远端文件快照（云盘）'}</span>
          </span>
          {snap ? (
            <Tag size="small" color={snap.present ? 'green' : 'red'} type="light">
              {snap.present ? '存在' : '不存在 / 已删除'}
            </Tag>
          ) : (
            <Tag size="small" color="grey" type="light">
              无快照
            </Tag>
          )}
        </div>

        {parsed.parseError ? (
          <Text type="danger" size="small">
            快照元数据解析失败
          </Text>
        ) : !snap ? (
          <Text type="tertiary" size="small">
            该冲突记录未保存{isLocal ? '本地' : '远端'}文件元数据快照。
          </Text>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column' }}>
            <div className="fn-detail-kv-row">
              <Text type="secondary" size="small" style={{ flexShrink: 0 }}>
                存在状态
              </Text>
              <Text strong size="small" type={snap.present ? 'success' : 'danger'}>
                {snap.present ? '文件存在' : '不存在 / 已删除'}
              </Text>
            </div>

            <div className="fn-detail-kv-row">
              <span className="fn-inline-actions" style={{ flexShrink: 0 }}>
                <Text type="secondary" size="small">
                  条目类型
                </Text>
                {diffs.entryType && diffTag}
              </span>
              <span className="fn-mono">{snap.present ? formatEntryType(snap.entry_type) : '—'}</span>
            </div>

            <div className="fn-detail-kv-row">
              <span className="fn-inline-actions" style={{ flexShrink: 0 }}>
                <Text type="secondary" size="small">
                  文件大小
                </Text>
                {diffs.size && diffTag}
              </span>
              <span className="fn-mono" style={{ textAlign: 'right' }}>
                {snap.present && typeof snap.size === 'number' ? (
                  <>
                    <strong>{formatBytes(snap.size)}</strong>
                    {snap.size > 0 && (
                      <Text type="tertiary" size="small" style={{ marginLeft: 4 }}>
                        ({snap.size.toLocaleString()} B)
                      </Text>
                    )}
                  </>
                ) : (
                  '—'
                )}
              </span>
            </div>

            <div className="fn-detail-kv-row">
              <span className="fn-inline-actions" style={{ flexShrink: 0 }}>
                <Text type="secondary" size="small">
                  修改时间
                </Text>
                {diffs.mtime && diffTag}
              </span>
              <span className="fn-mono">{snap.present ? formatNanoTimestamp(snap.mtime_ns) : '—'}</span>
            </div>

            <div className="fn-detail-kv-row">
              <span className="fn-inline-actions" style={{ flexShrink: 0 }}>
                <Text type="secondary" size="small">
                  内容校验
                </Text>
                {diffs.hash && diffTag}
              </span>
              {snap.hash ? (
                <div className="fn-inline-actions" style={{ justifyContent: 'flex-end', minWidth: 0 }}>
                  {snap.hash_algo && (
                    <Tag size="small" color="blue" type="light">
                      {snap.hash_algo.toUpperCase()}
                    </Tag>
                  )}
                  <Tooltip content={snap.hash}>
                    <span
                      className="fn-code-pill"
                      style={{ maxWidth: 160, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                    >
                      {snap.hash}
                    </span>
                  </Tooltip>
                  <Tooltip content="复制哈希值">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => handleCopy(snap.hash!, `${isLocal ? '本地' : '远端'}哈希值`)}
                    />
                  </Tooltip>
                </div>
              ) : (
                <Text type="tertiary" size="small">
                  {snap.hash_algo ? `${snap.hash_algo.toUpperCase()} (未计算)` : '—'}
                </Text>
              )}
            </div>

            <div className="fn-detail-kv-row">
              <Text type="secondary" size="small" style={{ flexShrink: 0 }}>
                Remote ID
              </Text>
              {snap.remote_id ? (
                <div className="fn-inline-actions" style={{ minWidth: 0 }}>
                  <Tooltip content={snap.remote_id}>
                    <span
                      className="fn-code-pill"
                      style={{ maxWidth: 180, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                    >
                      {snap.remote_id}
                    </span>
                  </Tooltip>
                  <Tooltip content="复制 Remote ID">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => handleCopy(snap.remote_id!, 'Remote ID')}
                    />
                  </Tooltip>
                </div>
              ) : (
                <Text type="tertiary" size="small">
                  —
                </Text>
              )}
            </div>

            <div className="fn-detail-kv-row">
              <Text type="secondary" size="small" style={{ flexShrink: 0 }}>
                ETag
              </Text>
              {snap.etag ? (
                <div className="fn-inline-actions" style={{ minWidth: 0 }}>
                  <Tooltip content={snap.etag}>
                    <span
                      className="fn-code-pill"
                      style={{ maxWidth: 180, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                    >
                      {snap.etag}
                    </span>
                  </Tooltip>
                  <Tooltip content="复制 ETag">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => handleCopy(snap.etag!, 'ETag')}
                    />
                  </Tooltip>
                </div>
              ) : (
                <Text type="tertiary" size="small">
                  —
                </Text>
              )}
            </div>
          </div>
        )}
      </Card>
    );
  };

  const modalAckLoading =
    Boolean(detailConflict) &&
    resolveMutation.isPending &&
    resolveMutation.variables?.id === detailConflict?.id &&
    resolveMutation.variables?.action === 'acknowledge';
  const modalDelLoading =
    Boolean(detailConflict) &&
    resolveMutation.isPending &&
    resolveMutation.variables?.id === detailConflict?.id &&
    resolveMutation.variables?.action === 'delete_copy';

  return (
    <div className="fn-page">
      <Card bodyStyle={{ padding: '10px 16px 16px' }}>
        <Tabs
          type="line"
          activeKey={activeTab}
          onChange={(key) => setActiveTab(key as 'conflicts' | 'logs')}
          tabBarExtraContent={
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconRefresh />}
              loading={activeTab === 'conflicts' ? conflictsFetching : logsFetching}
              onClick={() => (activeTab === 'conflicts' ? refetchConflicts() : refetchLogs())}
            >
              刷新
            </Button>
          }
        >
          <TabPane
            itemKey="conflicts"
            tab={
              <span className="fn-inline-actions">
                <IconAlertTriangle />
                <span>冲突中心</span>
                {openCount > 0 && <Badge count={openCount} type="danger" />}
              </span>
            }
          >
            <div style={{ paddingTop: 12 }}>
              <div className="fn-filter-bar">
                <div className="fn-filter-group">
                  <Select
                    size="small"
                    style={{ width: 170 }}
                    value={taskFilter}
                    onChange={(v) => setTaskFilter(String(v ?? 'all'))}
                    optionList={taskOptions}
                  />
                  <Select
                    size="small"
                    style={{ width: 126 }}
                    value={conflictStatusFilter}
                    onChange={(v) => setConflictStatusFilter(String(v ?? 'all'))}
                    optionList={[
                      { value: 'all', label: '全部状态' },
                      { value: 'open', label: '待处理' },
                      { value: 'acknowledged', label: '已确认' },
                      { value: 'resolved', label: '已解决' },
                    ]}
                  />
                  <Input
                    size="small"
                    style={{ width: 240 }}
                    prefix={<IconSearch />}
                    showClear
                    value={conflictSearch}
                    onChange={setConflictSearch}
                    placeholder="按文件路径或副本名检索..."
                  />
                </div>
              </div>

              <Table
                size="small"
                rowKey="id"
                loading={conflictsLoading}
                columns={conflictColumns}
                dataSource={filteredConflicts}
                pagination={false}
                empty={
                  <Empty
                    className="fn-empty"
                    image={<IconTickCircle className="fn-empty-icon" style={{ color: 'var(--semi-color-success)' }} />}
                    title="暂无文件冲突"
                    description="本地与云端同一文件同时发生并发变更时，将保留副本并在此展示对比记录。"
                  />
                }
              />
              {conflictsHaveMore && (
                <div className="fn-field-header" style={{ marginTop: 12 }}>
                  <Button size="small" theme="light" loading={conflictsFetchingMore} onClick={() => void fetchMoreConflicts()}>
                    加载更多冲突
                  </Button>
                </div>
              )}
            </div>
          </TabPane>

          <TabPane
            itemKey="logs"
            tab={
              <span className="fn-inline-actions">
                <IconHistory />
                <span>传输日志</span>
              </span>
            }
          >
            <div style={{ paddingTop: 12 }}>
              <div className="fn-filter-bar">
                <div className="fn-filter-group">
                  <Select
                    size="small"
                    style={{ width: 170 }}
                    value={taskFilter}
                    onChange={(v) => setTaskFilter(String(v ?? 'all'))}
                    optionList={taskOptions}
                  />
                  <Select
                    size="small"
                    style={{ width: 126 }}
                    value={logStatusFilter}
                    onChange={(v) => setLogStatusFilter(String(v ?? 'all'))}
                    optionList={[
                      { value: 'all', label: '全部结果' },
                      { value: 'ok', label: '成功' },
                      { value: 'failed', label: '失败' },
                      { value: 'skipped', label: '已跳过' },
                    ]}
                  />
                  <Input
                    size="small"
                    style={{ width: 260 }}
                    prefix={<IconSearch />}
                    showClear
                    value={logSearch}
                    onChange={setLogSearch}
                    placeholder="检索路径、动作或错误信息..."
                  />
                </div>
                <Text type="secondary" size="small">
                  共 <strong className="fn-mono">{totalMatchedLogs}</strong> 条记录
                  {searchedLogs.length > 0 ? `（已展示 ${searchedLogs.length} 条）` : ''}
                </Text>
              </div>

              <Table
                size="small"
                rowKey="id"
                loading={logsLoading}
                columns={logColumns}
                dataSource={searchedLogs}
                pagination={false}
                empty={
                  <Empty
                    className="fn-empty"
                    image={<IconHistory className="fn-empty-icon" />}
                    title={
                      debouncedLogSearch || taskFilter !== 'all' || logStatusFilter !== 'all'
                        ? '无匹配传输日志'
                        : '暂无传输日志'
                    }
                    description={
                      debouncedLogSearch || taskFilter !== 'all' || logStatusFilter !== 'all'
                        ? '请尝试调整筛选条件或清空搜索关键词。'
                        : '执行同步任务后，单文件上传、下载、移动与删除明细将记录在此。'
                    }
                  />
                }
              />

              {searchedLogs.length > 0 && (
                <div
                  className="fn-field-header"
                  style={{
                    marginTop: 12,
                    paddingTop: 10,
                    borderTop: '1px solid var(--semi-color-border)',
                  }}
                >
                  <Text type="tertiary" size="small">
                    已加载 {searchedLogs.length} / {totalMatchedLogs} 条记录
                  </Text>
                  {logsHasMore ? (
                    <Button
                      size="small"
                      theme="light"
                      type="primary"
                      loading={logsFetchingMore}
                      onClick={() => fetchMoreLogs()}
                    >
                      加载更多
                    </Button>
                  ) : (
                    <Text type="tertiary" size="small">
                      已加载全部记录
                    </Text>
                  )}
                </div>
              )}
            </div>
          </TabPane>
        </Tabs>
      </Card>

      {/* Conflict Side-by-Side Diff Modal */}
      <Modal
        title="冲突双端详情对比"
        visible={Boolean(detailConflict)}
        onCancel={() => setDetailConflict(null)}
        width="min(840px, 94vw)"
        centered
        footer={
          detailConflict ? (
            <div className="fn-modal-footer">
              <div>
                {detailConflict.status !== 'open' && (
                  <Text type="tertiary" size="small">
                    该冲突已处理
                    {detailConflict.resolved_at ? `（${formatTimestamp(detailConflict.resolved_at)}）` : ''}
                  </Text>
                )}
              </div>
              <div className="fn-toolbar-actions">
                <Button theme="light" type="tertiary" onClick={() => setDetailConflict(null)}>
                  关闭
                </Button>
                {detailConflict.status === 'open' && (
                  <>
                    <Button
                      theme="light"
                      type="primary"
                      icon={<IconTick />}
                      loading={modalAckLoading}
                      onClick={() =>
                        resolveMutation.mutate({ id: detailConflict.id, action: 'acknowledge' })
                      }
                    >
                      保留两份并标记处理
                    </Button>
                    {detailConflict.conflict_copy_path && (
                      <Popconfirm
                        title="确认删除本地和网盘上的冲突副本？"
                        content={`本地和网盘上的「${detailConflict.conflict_copy_path}」都将被删除。`}
                        okType="danger"
                        onConfirm={() =>
                          resolveMutation.mutate({ id: detailConflict.id, action: 'delete_copy' })
                        }
                      >
                        <Button
                          theme="solid"
                          type="danger"
                          icon={<IconDelete />}
                          loading={modalDelLoading}
                        >
                          删除冲突副本
                        </Button>
                      </Popconfirm>
                    )}
                  </>
                )}
              </div>
            </div>
          ) : null
        }
      >
        {detailConflict && parsedDiff && (
          <div className="fn-form-section">
            <div
              style={{
                padding: '10px 12px',
                borderRadius: 'var(--fn-radius-sm)',
                border: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-fill-0)',
                display: 'flex',
                flexDirection: 'column',
                gap: 6,
              }}
            >
              <div className="fn-field-header">
                <div className="fn-inline-actions">
                  <Tag size="small" color="orange" type="light">
                    {CONFLICT_TYPE_LABELS[detailConflict.conflict_type] ?? detailConflict.conflict_type}
                  </Tag>
                  <Tag
                    size="small"
                    color={getStatusTagMeta(detailConflict.status).color}
                    type="light"
                  >
                    {getStatusTagMeta(detailConflict.status).label}
                  </Tag>
                  <Text type="secondary" size="small">
                    任务：{taskNameMap.get(detailConflict.task_id) ?? detailConflict.task_id}
                  </Text>
                </div>
                <Text type="tertiary" size="small" className="fn-mono">
                  发生时间：{formatTimestamp(detailConflict.created_at)}
                </Text>
              </div>

              <div className="fn-inline-actions">
                <Text type="secondary" size="small">
                  冲突路径：
                </Text>
                <span className="fn-code-pill">{detailConflict.rel_path}</span>
                <Tooltip content="复制相对路径">
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    icon={<IconCopy />}
                    onClick={() => handleCopy(detailConflict.rel_path, '冲突路径')}
                  />
                </Tooltip>
              </div>

              {detailConflict.conflict_copy_path && (
                <div className="fn-inline-actions">
                  <Text type="secondary" size="small">
                    冲突副本：
                  </Text>
                  <span className="fn-code-pill">{detailConflict.conflict_copy_path}</span>
                  <Tooltip content="复制副本路径">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => handleCopy(detailConflict.conflict_copy_path, '冲突副本路径')}
                    />
                  </Tooltip>
                </div>
              )}

              <Text type="tertiary" size="small">
                已应用策略：
                {CONFLICT_POLICY_LABELS[detailConflict.resolution_applied] ?? detailConflict.resolution_applied}
              </Text>
            </div>

            <div className="fn-two-col">
              {renderSnapshotCard('local', parsedDiff.local, parsedDiff.diffs)}
              {renderSnapshotCard('remote', parsedDiff.remote, parsedDiff.diffs)}
            </div>
          </div>
        )}
      </Modal>
    </div>
  );
}
