import { useEffect, useMemo, useState } from 'react';
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query';
import {
  Badge,
  Button,
  Empty,
  Input,
  Modal,
  Popover,
  Select,
  Space,
  Switch,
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
  IconCopy,
  IconDownload,
  IconEyeOpened,
  IconHistory,
  IconRefresh,
  IconSearch,
  IconTick,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type RemoteItem,
  type SyncRunItem,
  type SyncTaskItem,
  type TransferLogItem,
} from '../../lib/api';
import {
  ACTION_TYPE_TEXT,
  CONFLICT_TYPE_TEXT,
  TRIGGER_TYPE_TEXT,
} from '../../lib/cloudsync';
import { copyText } from '../../lib/clipboard';
import { notify } from '../../lib/notify';
import {
  formatBytes,
  formatDuration,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';

const { Text } = Typography;

export interface GlobalHistoryModalProps {
  visible: boolean;
  initialTab?: 'logs' | 'conflicts' | 'runs';
  remotes: RemoteItem[];
  tasks: SyncTaskItem[];
  conflictCount: number;
  onCancel: () => void;
  onInspectConflict: (conflict: ConflictItem) => void;
  onConflictsChanged: () => void;
}

function escapeCsvCell(value: unknown): string {
  const str = String(value ?? '');
  if (/[",\r\n]/.test(str)) {
    return `"${str.replace(/"/g, '""')}"`;
  }
  return str;
}

function getRunDurationSeconds(run: SyncRunItem): number | null {
  if (!run.started_at || !run.finished_at) return null;
  const startSec = run.started_at >= 1e12 ? run.started_at / 1000 : run.started_at;
  const finishSec = run.finished_at >= 1e12 ? run.finished_at / 1000 : run.finished_at;
  const diff = finishSec - startSec;
  return diff >= 0 ? diff : 0;
}

function getRunStatusMeta(status: string): { dot: string; label: string; isError?: boolean } {
  switch (status) {
    case 'ok':
    case 'completed':
    case 'success':
      return { dot: 'cs-status-dot-ok', label: '完成' };
    case 'running':
    case 'scanning':
    case 'diffing':
      return { dot: 'cs-status-dot-syncing', label: '运行中' };
    case 'partial':
      return { dot: 'cs-status-dot-warn', label: '部分完成' };
    case 'circuit_open':
      return { dot: 'cs-status-dot-error', label: '熔断拦截', isError: true };
    case 'failed':
    case 'error':
      return { dot: 'cs-status-dot-error', label: '失败', isError: true };
    case 'cancelled':
    case 'canceled':
      return { dot: 'cs-status-dot-paused', label: '已取消' };
    default:
      return { dot: 'cs-status-dot-paused', label: status || '未知' };
  }
}

export default function GlobalHistoryModal({
  visible,
  initialTab = 'logs',
  remotes,
  tasks,
  conflictCount,
  onCancel,
  onInspectConflict,
  onConflictsChanged,
}: GlobalHistoryModalProps) {
  const queryClient = useQueryClient();
  const [activeTab, setActiveTab] = useState<'logs' | 'conflicts' | 'runs'>(initialTab);

  // Logs tab filters
  const [logRemoteFilter, setLogRemoteFilter] = useState<string>('all');
  const [logTaskFilter, setLogTaskFilter] = useState<string>('all');
  const [logActionFilter, setLogActionFilter] = useState<string>('all');
  const [logStatusFilter, setLogStatusFilter] = useState<string>('all');
  const [logKeyword, setLogKeyword] = useState<string>('');
  const [debouncedLogKeyword, setDebouncedLogKeyword] = useState<string>('');

  // Conflicts tab filters
  const [conflictRemoteFilter, setConflictRemoteFilter] = useState<string>('all');
  const [unresolvedOnly, setUnresolvedOnly] = useState<boolean>(true);
  const [conflictKeyword, setConflictKeyword] = useState<string>('');
  const [debouncedConflictKeyword, setDebouncedConflictKeyword] = useState<string>('');

  // Runs tab filters
  const [runRemoteFilter, setRunRemoteFilter] = useState<string>('all');

  useEffect(() => {
    if (visible) {
      setActiveTab(initialTab);
    }
  }, [visible, initialTab]);

  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedLogKeyword(logKeyword.trim()), 280);
    return () => window.clearTimeout(timer);
  }, [logKeyword]);

  useEffect(() => {
    const timer = window.setTimeout(
      () => setDebouncedConflictKeyword(conflictKeyword.trim()),
      280,
    );
    return () => window.clearTimeout(timer);
  }, [conflictKeyword]);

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

  const remoteOptions = useMemo(
    () => [
      { value: 'all', label: '全部云端连接' },
      ...remotes.map((r) => ({ value: r.id, label: r.name })),
    ],
    [remotes],
  );

  const filteredTasksForLogs = useMemo(() => {
    if (logRemoteFilter === 'all') return tasks;
    return tasks.filter((t) => t.remote_id === logRemoteFilter);
  }, [tasks, logRemoteFilter]);

  useEffect(() => {
    if (logTaskFilter !== 'all' && !filteredTasksForLogs.some((t) => t.id === logTaskFilter)) {
      setLogTaskFilter('all');
    }
  }, [filteredTasksForLogs, logTaskFilter]);

  const taskOptions = useMemo(
    () => [
      { value: 'all', label: '全部任务' },
      ...filteredTasksForLogs.map((t) => ({ value: t.id, label: t.name })),
    ],
    [filteredTasksForLogs],
  );

  const actionOptions = useMemo(
    () => [
      { value: 'all', label: '全部动作' },
      ...Object.entries(ACTION_TYPE_TEXT).map(([value, label]) => ({ value, label })),
    ],
    [],
  );

  // Tab 1: Logs infinite query
  const {
    data: logsPages,
    isLoading: logsLoading,
    isFetching: logsFetching,
    hasNextPage: logsHasMore,
    isFetchingNextPage: logsFetchingMore,
    fetchNextPage: fetchMoreLogs,
    refetch: refetchLogs,
  } = useInfiniteQuery({
    queryKey: [
      'global-logs-search',
      logRemoteFilter,
      logTaskFilter,
      logStatusFilter,
      debouncedLogKeyword,
    ],
    enabled: visible && activeTab === 'logs',
    initialPageParam: 0,
    queryFn: ({ pageParam }) =>
      api.searchLogs({
        remote_id: logRemoteFilter,
        task_id: logTaskFilter,
        status: logStatusFilter,
        q: debouncedLogKeyword,
        limit: 50,
        before_id: pageParam > 0 ? pageParam : undefined,
      }),
    getNextPageParam: (lastPage) =>
      lastPage.has_more && lastPage.next_before_id > 0 ? lastPage.next_before_id : undefined,
  });

  const allLoadedLogs = useMemo(() => {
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

  const visibleLogs = useMemo(() => {
    if (logActionFilter === 'all') return allLoadedLogs;
    return allLoadedLogs.filter((item) => item.action_type === logActionFilter);
  }, [allLoadedLogs, logActionFilter]);

  const totalMatchedLogs = logsPages?.pages?.[0]?.total ?? 0;

  // Tab 2: Conflicts infinite query
  const {
    data: conflictPages,
    isLoading: conflictsLoading,
    isFetching: conflictsFetching,
    hasNextPage: conflictsHasMore,
    isFetchingNextPage: conflictsFetchingMore,
    fetchNextPage: fetchMoreConflicts,
    refetch: refetchConflicts,
  } = useInfiniteQuery({
    queryKey: [
      'global-conflicts',
      conflictRemoteFilter,
      unresolvedOnly ? 'open' : 'all',
      debouncedConflictKeyword,
    ],
    enabled: visible && activeTab === 'conflicts',
    initialPageParam: { before_id: undefined, before_created_at: undefined } as {
      before_id?: string;
      before_created_at?: number;
    },
    queryFn: ({ pageParam }) =>
      api.searchConflicts({
        remote_id: conflictRemoteFilter,
        status: unresolvedOnly ? 'open' : 'all',
        q: debouncedConflictKeyword,
        ...pageParam,
      }),
    getNextPageParam: (page) =>
      page.next_id
        ? { before_id: page.next_id, before_created_at: page.next_created_at }
        : undefined,
  });

  const conflicts = useMemo(() => {
    const byId = new Map<string, ConflictItem>();
    for (const page of conflictPages?.pages ?? []) {
      for (const item of page.items ?? []) {
        byId.set(item.id, item);
      }
    }
    return Array.from(byId.values());
  }, [conflictPages]);

  const quickAckMutation = useMutation({
    mutationFn: (id: string) => api.resolveConflict(id, 'acknowledge'),
    onSuccess: () => {
      notify.success('已确认该冲突并标记为已处理');
      queryClient.invalidateQueries({ queryKey: ['global-conflicts'] });
      queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      onConflictsChanged();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '操作失败');
    },
  });

  // Tab 3: Runs query
  const {
    data: runs = [],
    isLoading: runsLoading,
    isFetching: runsFetching,
    refetch: refetchRuns,
  } = useQuery({
    queryKey: ['global-runs', runRemoteFilter],
    enabled: visible && activeTab === 'runs',
    queryFn: () => api.listRuns({ remote_id: runRemoteFilter, limit: 80 }),
  });

  const handleCopy = async (text: string, label: string) => {
    const ok = await copyText(text);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('复制失败，请手动选中复制');
    }
  };

  const resolveOwner = (taskId: string): { remoteName: string; taskName: string } => {
    const task = taskMap.get(taskId);
    const remote = task ? remoteMap.get(task.remote_id) : undefined;
    return {
      remoteName: remote?.name ?? '—',
      taskName: task?.name ?? taskId.slice(0, 8),
    };
  };

  const handleExportCsv = () => {
    if (visibleLogs.length === 0) {
      notify.warning('当前没有可导出的日志记录');
      return;
    }
    const header = [
      '时间',
      '云端连接',
      '同步任务',
      '动作',
      '相对路径',
      '大小(B)',
      '耗时(ms)',
      '状态',
      '错误信息',
    ];
    const lines = [
      header.map(escapeCsvCell).join(','),
      ...visibleLogs.map((row) => {
        const owner = resolveOwner(row.task_id);
        return [
          formatTimestamp(row.created_at),
          owner.remoteName,
          owner.taskName,
          ACTION_TYPE_TEXT[row.action_type] ?? row.action_type,
          row.rel_path,
          row.bytes,
          row.duration_ms,
          getStatusTagMeta(row.status).label,
          row.error_msg || '',
        ]
          .map(escapeCsvCell)
          .join(',');
      }),
    ];
    const blob = new Blob([`\uFEFF${lines.join('\r\n')}`], {
      type: 'text/csv;charset=utf-8;',
    });
    const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
    const filename = `fn-cloudsync-logs-${stamp}.csv`;
    const url = window.URL.createObjectURL(blob);
    const anchor = document.createElement('a');
    anchor.href = url;
    anchor.download = filename;
    anchor.style.display = 'none';
    document.body.appendChild(anchor);
    anchor.click();
    document.body.removeChild(anchor);
    window.setTimeout(() => window.URL.revokeObjectURL(url), 1000);
    notify.success(`已导出 ${visibleLogs.length} 条记录至 ${filename}`);
  };

  const renderErrorPopover = (errorText: string, title: string) => (
    <Popover
      trigger="click"
      position="bottomLeft"
      content={
        <div style={{ maxWidth: 460, padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 8 }}>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
            <Text strong type="danger" size="small">
              {title}
            </Text>
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconCopy />}
              onClick={() => void handleCopy(errorText, '错误信息')}
            >
              复制
            </Button>
          </div>
          <div
            className="cs-mono"
            style={{
              maxHeight: 220,
              overflowY: 'auto',
              whiteSpace: 'pre-wrap',
              wordBreak: 'break-all',
              backgroundColor: 'var(--semi-color-fill-0)',
              border: '1px solid var(--semi-color-border)',
              borderRadius: 6,
              padding: '8px 10px',
              color: 'var(--semi-color-danger)',
              lineHeight: 1.5,
            }}
          >
            {errorText}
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
        <Tooltip content="点击展开完整错误信息">
          <Text
            type="danger"
            size="small"
            ellipsis={{ showTooltip: false }}
            style={{
              maxWidth: 320,
              textDecoration: 'underline',
              textDecorationStyle: 'dotted',
            }}
          >
            {errorText}
          </Text>
        </Tooltip>
        <Tag size="small" color="red" type="light" style={{ flexShrink: 0 }}>
          详情
        </Tag>
      </span>
    </Popover>
  );

  const logColumns: ColumnProps<TransferLogItem>[] = [
    {
      title: '时间',
      dataIndex: 'created_at',
      width: 152,
      render: (ts: number) => <span className="cs-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '连接 / 任务',
      dataIndex: 'task_id',
      width: 164,
      render: (id: string) => {
        const owner = resolveOwner(id);
        return (
          <div style={{ minWidth: 0 }}>
            <Text size="small" strong ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: 148 }}>
              {owner.remoteName}
            </Text>
            <Text size="small" type="tertiary" ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: 148 }}>
              {owner.taskName}
            </Text>
          </div>
        );
      },
    },
    {
      title: '动作',
      dataIndex: 'action_type',
      width: 96,
      render: (act: string) => (
        <Tag size="small" color="grey" type="light">
          {ACTION_TYPE_TEXT[act] ?? act}
        </Tag>
      ),
    },
    {
      title: '相对路径',
      dataIndex: 'rel_path',
      render: (path: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
          <span className="cs-mono" style={{ wordBreak: 'break-all' }}>
            {path}
          </span>
          {record.error_msg && renderErrorPopover(record.error_msg, '传输错误详情')}
        </div>
      ),
    },
    {
      title: '大小 / 耗时',
      dataIndex: 'bytes',
      width: 120,
      render: (bytes: number, record) => (
        <div className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
          <div>{formatBytes(bytes)}</div>
          <div style={{ color: 'var(--semi-color-text-3)' }}>{record.duration_ms} ms</div>
        </div>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 74,
      render: (status: string) => {
        if (status === 'failed' || status === 'error') {
          return (
            <Tag size="small" color="red" type="light">
              失败
            </Tag>
          );
        }
        return (
          <Text size="small" type="secondary">
            {getStatusTagMeta(status).label}
          </Text>
        );
      },
    },
  ];

  const conflictColumns: ColumnProps<ConflictItem>[] = [
    {
      title: '冲突文件路径',
      dataIndex: 'rel_path',
      render: (val: string, record) => (
        <div
          style={{ display: 'flex', flexDirection: 'column', gap: 2, cursor: 'pointer' }}
          onClick={() => onInspectConflict(record)}
        >
          <span className="cs-mono" style={{ fontWeight: 500, wordBreak: 'break-all' }}>
            {val}
          </span>
          {record.conflict_copy_path && (
            <span
              className="cs-mono"
              style={{ color: 'var(--semi-color-text-2)', wordBreak: 'break-all' }}
            >
              副本：{record.conflict_copy_path}
            </span>
          )}
        </div>
      ),
    },
    {
      title: '连接 / 任务',
      dataIndex: 'task_id',
      width: 156,
      render: (id: string) => {
        const owner = resolveOwner(id);
        return (
          <div>
            <Text size="small" strong ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: 140 }}>
              {owner.remoteName}
            </Text>
            <Text size="small" type="tertiary" ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: 140 }}>
              {owner.taskName}
            </Text>
          </div>
        );
      },
    },
    {
      title: '冲突类型',
      dataIndex: 'conflict_type',
      width: 118,
      render: (val: string) => (
        <Tag size="small" color="grey" type="light">
          {CONFLICT_TYPE_TEXT[val] ?? val}
        </Tag>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 78,
      render: (status: string) => (
        <Tag size="small" color={status === 'open' ? 'amber' : 'grey'} type="light">
          {getStatusTagMeta(status).label}
        </Tag>
      ),
    },
    {
      title: '发现时间',
      dataIndex: 'created_at',
      width: 148,
      render: (ts: number) => <span className="cs-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '操作',
      dataIndex: 'id',
      width: 186,
      align: 'right',
      render: (id: string, record) => {
        const ackLoading = quickAckMutation.isPending && quickAckMutation.variables === id;
        return (
          <Space spacing={6}>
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
                loading={ackLoading}
                onClick={() => quickAckMutation.mutate(id)}
              >
                确认已知
              </Button>
            )}
          </Space>
        );
      },
    },
  ];

  const runColumns: ColumnProps<SyncRunItem>[] = [
    {
      title: '开始时间',
      dataIndex: 'started_at',
      width: 152,
      render: (ts: number) => <span className="cs-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '连接 / 任务',
      dataIndex: 'task_id',
      width: 160,
      render: (id: string) => {
        const owner = resolveOwner(id);
        return (
          <div>
            <Text size="small" strong ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: 144 }}>
              {owner.remoteName}
            </Text>
            <Text size="small" type="tertiary" ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: 144 }}>
              {owner.taskName}
            </Text>
          </div>
        );
      },
    },
    {
      title: '触发',
      dataIndex: 'trigger_type',
      width: 92,
      render: (val: string) => (
        <Tag size="small" color="grey" type="light">
          {TRIGGER_TYPE_TEXT[val] ?? val}
        </Tag>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 94,
      render: (status: string) => {
        const meta = getRunStatusMeta(status);
        return (
          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
            <span className={`cs-status-dot ${meta.dot}`} />
            <Text size="small" type={meta.isError ? 'danger' : 'secondary'}>
              {meta.label}
            </Text>
          </span>
        );
      },
    },
    {
      title: '耗时',
      dataIndex: 'finished_at',
      width: 78,
      render: (_val, record) => {
        const sec = getRunDurationSeconds(record);
        return (
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
            {sec === null ? '进行中' : formatDuration(sec)}
          </span>
        );
      },
    },
    {
      title: '变更统计',
      dataIndex: 'files_scanned',
      render: (_val, r) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-1)' }}>
            ↑ {r.uploaded_cnt} · ↓ {r.downloaded_cnt} · 删 {r.deleted_cnt}
            {r.moved_cnt > 0 ? ` · 移 ${r.moved_cnt}` : ''}
            {r.conflict_cnt > 0 && (
              <span style={{ color: 'var(--semi-color-warning)', marginLeft: 6 }}>
                冲突 {r.conflict_cnt}
              </span>
            )}
            {r.failed_cnt > 0 && (
              <span style={{ color: 'var(--semi-color-danger)', marginLeft: 6 }}>
                失败 {r.failed_cnt}
              </span>
            )}
          </span>
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-3)' }}>
            扫描 {r.files_scanned} · ↑ {formatBytes(r.bytes_up)} · ↓ {formatBytes(r.bytes_down)}
          </span>
          {r.error_summary && renderErrorPopover(r.error_summary, '执行批次错误详情')}
        </div>
      ),
    },
  ];

  const handleRefreshActiveTab = () => {
    if (activeTab === 'logs') {
      void refetchLogs();
    } else if (activeTab === 'conflicts') {
      void refetchConflicts();
    } else {
      void refetchRuns();
    }
  };

  const activeTabFetching =
    activeTab === 'logs'
      ? logsFetching
      : activeTab === 'conflicts'
        ? conflictsFetching
        : runsFetching;

  return (
    <Modal
      visible={visible}
      title="全局历史记录与冲突中心"
      width="min(980px, 95vw)"
      centered
      onCancel={onCancel}
      bodyStyle={{ paddingTop: 4 }}
      footer={
        <div className="cs-modal-footer">
          <Text size="small" type="tertiary">
            跨云端连接统一检索传输日志、文件冲突与执行批次
          </Text>
          <Button theme="solid" type="primary" onClick={onCancel}>
            关闭
          </Button>
        </div>
      }
    >
      <Tabs
        type="line"
        activeKey={activeTab}
        onChange={(k) => setActiveTab(k as 'logs' | 'conflicts' | 'runs')}
        tabBarExtraContent={
          <Button
            size="small"
            theme="light"
            type="tertiary"
            icon={<IconRefresh />}
            loading={activeTabFetching}
            onClick={handleRefreshActiveTab}
          >
            刷新
          </Button>
        }
      >
        <TabPane
          itemKey="logs"
          tab={
            <Space spacing={6}>
              <IconHistory size="small" />
              <span>全部历史记录</span>
            </Space>
          }
        >
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, paddingTop: 12 }}>
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Space wrap spacing={8}>
                <Select
                  size="small"
                  style={{ width: 156 }}
                  value={logRemoteFilter}
                  onChange={(v) => setLogRemoteFilter(String(v ?? 'all'))}
                  optionList={remoteOptions}
                />
                <Select
                  size="small"
                  style={{ width: 146 }}
                  value={logTaskFilter}
                  onChange={(v) => setLogTaskFilter(String(v ?? 'all'))}
                  optionList={taskOptions}
                />
                <Select
                  size="small"
                  style={{ width: 112 }}
                  value={logActionFilter}
                  onChange={(v) => setLogActionFilter(String(v ?? 'all'))}
                  optionList={actionOptions}
                />
                <Select
                  size="small"
                  style={{ width: 104 }}
                  value={logStatusFilter}
                  onChange={(v) => setLogStatusFilter(String(v ?? 'all'))}
                  optionList={[
                    { value: 'all', label: '全部状态' },
                    { value: 'ok', label: '成功' },
                    { value: 'failed', label: '失败' },
                    { value: 'skipped', label: '已跳过' },
                  ]}
                />
                <Input
                  size="small"
                  style={{ width: 210 }}
                  prefix={<IconSearch />}
                  showClear
                  value={logKeyword}
                  onChange={setLogKeyword}
                  placeholder="搜索路径或错误关键词..."
                />
              </Space>

              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconDownload />}
                disabled={visibleLogs.length === 0}
                onClick={handleExportCsv}
              >
                导出 CSV
              </Button>
            </div>

            <Table
              size="small"
              rowKey="id"
              loading={logsLoading}
              columns={logColumns}
              dataSource={visibleLogs}
              pagination={false}
              scroll={{ y: 360 }}
              empty={
                <Empty
                  className="cs-empty"
                  image={<IconHistory className="cs-empty-icon" />}
                  title="暂无匹配的历史记录"
                  description="调整筛选条件或触发同步任务后，单文件传输明细将显示在此。"
                />
              }
            />

            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                paddingTop: 6,
                borderTop: '1px solid var(--semi-color-border)',
              }}
            >
              <Text size="small" type="tertiary">
                已展示 <span className="cs-mono">{visibleLogs.length}</span> 条（服务端匹配{' '}
                <span className="cs-mono">{totalMatchedLogs}</span> 条）
              </Text>
              {logsHasMore ? (
                <Button
                  size="small"
                  theme="light"
                  type="primary"
                  loading={logsFetchingMore}
                  onClick={() => void fetchMoreLogs()}
                >
                  加载更多
                </Button>
              ) : (
                <Text size="small" type="tertiary">
                  已加载全部记录
                </Text>
              )}
            </div>
          </div>
        </TabPane>

        <TabPane
          itemKey="conflicts"
          tab={
            <Space spacing={6}>
              <IconAlertTriangle size="small" />
              <span>同步冲突</span>
              {conflictCount > 0 && <Badge count={conflictCount} type="danger" />}
            </Space>
          }
        >
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, paddingTop: 12 }}>
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Space wrap spacing={8}>
                <Select
                  size="small"
                  style={{ width: 170 }}
                  value={conflictRemoteFilter}
                  onChange={(v) => setConflictRemoteFilter(String(v ?? 'all'))}
                  optionList={remoteOptions}
                />
                <Input
                  size="small"
                  style={{ width: 220 }}
                  prefix={<IconSearch />}
                  showClear
                  value={conflictKeyword}
                  onChange={setConflictKeyword}
                  placeholder="按文件路径或副本名搜索..."
                />
              </Space>

              <Space spacing={8}>
                <Switch size="small" checked={unresolvedOnly} onChange={setUnresolvedOnly} />
                <Text size="small" type="secondary">
                  仅显示待处理冲突
                </Text>
              </Space>
            </div>

            <Table
              size="small"
              rowKey="id"
              loading={conflictsLoading}
              columns={conflictColumns}
              dataSource={conflicts}
              pagination={false}
              scroll={{ y: 360 }}
              empty={
                <Empty
                  className="cs-empty"
                  image={
                    <IconTickCircle
                      className="cs-empty-icon"
                      style={{ color: 'var(--semi-color-success)' }}
                    />
                  }
                  title={unresolvedOnly ? '无待处理同步冲突' : '暂无同步冲突记录'}
                  description="当本地与云端同时修改同一文件时，冲突副本与双端快照将汇总于此。"
                />
              }
            />

            {conflictsHasMore && (
              <div
                style={{
                  display: 'flex',
                  justifyContent: 'flex-end',
                  paddingTop: 6,
                  borderTop: '1px solid var(--semi-color-border)',
                }}
              >
                <Button
                  size="small"
                  theme="light"
                  type="primary"
                  loading={conflictsFetchingMore}
                  onClick={() => void fetchMoreConflicts()}
                >
                  加载更多冲突
                </Button>
              </div>
            )}
          </div>
        </TabPane>

        <TabPane itemKey="runs" tab="执行批次">
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, paddingTop: 12 }}>
            <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
              <Select
                size="small"
                style={{ width: 180 }}
                value={runRemoteFilter}
                onChange={(v) => setRunRemoteFilter(String(v ?? 'all'))}
                optionList={remoteOptions}
              />
              <Text size="small" type="tertiary">
                最近 <span className="cs-mono">{runs.length}</span> 次执行批次
              </Text>
            </div>

            <Table
              size="small"
              rowKey="id"
              loading={runsLoading}
              columns={runColumns}
              dataSource={runs}
              pagination={false}
              scroll={{ y: 380 }}
              empty={
                <Empty
                  className="cs-empty"
                  image={<IconHistory className="cs-empty-icon" />}
                  title="暂无执行批次记录"
                  description="触发手动同步、定时校验或实时监听同步后，每次运行的统计将记录在此。"
                />
              }
            />
          </div>
        </TabPane>
      </Tabs>
    </Modal>
  );
}
