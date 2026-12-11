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
  Card,
  Input,
  List,
  Popconfirm,
  Popover,
  Select,
  SideSheet,
  Space,
  Spin,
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
  IconCopy,
  IconDownload,
  IconEyeOpened,
  IconRefresh,
  IconSearch,
  IconTick,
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
import { isTrimAclPermissionError } from '../../lib/aclDiagnosis';
import { copyText } from '../../lib/clipboard';
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import {
  durationMsToSeconds,
  formatBytes,
  formatDuration,
  formatDurationMs,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import {
  EmptyState,
  ListSkeleton,
  STATUS_TONE_TAG_COLOR,
  StatusTag,
  TableSkeleton,
  type StatusTone,
} from '../SemiFeedback';
import ClearHistoryButton from '../ClearHistoryButton';
import TrimAclHint from '../TrimAclHint';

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
  let str = String(value ?? '');
  if (/^[=+\-@]/.test(str)) str = `'${str}`;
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

function getRunStatusMeta(status: string): { tone: StatusTone; label: string; isError?: boolean } {
  switch (status) {
    case 'ok':
    case 'completed':
    case 'success':
      return { tone: 'normal', label: '完成' };
    case 'running':
    case 'scanning':
    case 'diffing':
      return { tone: 'syncing', label: '运行中' };
    case 'partial':
      return { tone: 'warn', label: '部分完成' };
    case 'circuit_open':
      return { tone: 'error', label: '熔断拦截', isError: true };
    case 'failed':
    case 'error':
      return { tone: 'error', label: '失败', isError: true };
    case 'cancelled':
    case 'canceled':
      return { tone: 'paused', label: '已取消' };
    default:
      return { tone: 'paused', label: status || '未知' };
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
  const { isMobile, isCompact, isWide } = useViewport();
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
      ...filteredTasksForLogs.map((t) => {
        const remoteName = remoteMap.get(t.remote_id)?.name;
        const label =
          logRemoteFilter === 'all' && remoteName
            ? `${remoteName} · ${t.local_path}`
            : t.local_path;
        return { value: t.id, label };
      }),
    ],
    [filteredTasksForLogs, logRemoteFilter, remoteMap],
  );

  const actionOptions = useMemo(
    () => [
      { value: 'all', label: '全部动作' },
      ...Object.entries(ACTION_TYPE_TEXT).map(([value, label]) => ({ value, label })),
    ],
    [],
  );

  const logFilters = {
    remote_id: logRemoteFilter === 'all' ? undefined : logRemoteFilter,
    task_id: logTaskFilter === 'all' ? undefined : logTaskFilter,
    action_type: logActionFilter === 'all' ? undefined : logActionFilter,
    status: logStatusFilter === 'all' ? undefined : logStatusFilter,
    q: debouncedLogKeyword || undefined,
  };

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
    queryKey: ['transfer-logs', 'global', logFilters],
    enabled: visible && activeTab === 'logs',
    initialPageParam: 0,
    queryFn: ({ pageParam, signal }) =>
      api.searchLogs({
        ...logFilters,
        limit: 50,
        before_id: pageParam > 0 ? pageParam : undefined,
      }, signal),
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

  const visibleLogs = allLoadedLogs;

  const hasLogFilters =
    logRemoteFilter !== 'all' ||
    logTaskFilter !== 'all' ||
    logActionFilter !== 'all' ||
    logStatusFilter !== 'all' ||
    Boolean(debouncedLogKeyword);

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
      queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      onConflictsChanged();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '操作失败');
    },
  });

  const ackAllMutation = useMutation({
    mutationFn: () =>
      api.acknowledgeAllConflicts({
        remote_id: conflictRemoteFilter !== 'all' ? conflictRemoteFilter : undefined,
      }),
    onSuccess: (res) => {
      notify.success(
        res.acknowledged > 0
          ? `已批量确认 ${res.acknowledged} 条待处理冲突`
          : '当前无待处理冲突',
      );
      queryClient.invalidateQueries({ queryKey: ['global-conflicts'] });
      queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      onConflictsChanged();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '批量确认失败');
    },
  });

  const runFilters = { remote_id: runRemoteFilter === 'all' ? undefined : runRemoteFilter };

  // Tab 3: Runs query
  const {
    data: runs = [],
    isLoading: runsLoading,
    isFetching: runsFetching,
    refetch: refetchRuns,
  } = useQuery({
    queryKey: ['sync-runs', 'global', runFilters],
    enabled: visible && activeTab === 'runs',
    queryFn: ({ signal }) => api.listRuns({ ...runFilters, limit: 80 }, signal),
  });

  const handleCopy = async (text: string, label: string) => {
    const ok = await copyText(text);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('复制失败，请手动选中复制');
    }
  };

  const resolveOwner = (taskId: string): { remoteName: string; taskPath: string } => {
    const task = taskMap.get(taskId);
    const remote = task ? remoteMap.get(task.remote_id) : undefined;
    return {
      remoteName: remote?.name ?? '—',
      taskPath: task?.local_path ?? taskId.slice(0, 8),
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
      '源目录',
      '动作',
      '相对路径',
      '大小(B)',
      '耗时(s)',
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
          owner.taskPath,
          ACTION_TYPE_TEXT[row.action_type] ?? row.action_type,
          row.rel_path,
          row.bytes,
          durationMsToSeconds(row.duration_ms),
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
    const filename = `opensync-logs-${stamp}.csv`;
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

  const renderErrorPopover = (
    errorText: string,
    title: string,
    ctx?: { localPath?: string; relPath?: string },
  ) => {
    const isAclErr = isTrimAclPermissionError(errorText);
    return (
      <Popover
        trigger="click"
        position="bottomLeft"
        content={
          <div style={{ maxWidth: 'min(480px, calc(100vw - 32px))', padding: '10px 12px', display: 'flex', flexDirection: 'column', gap: 8 }}>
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
              className="cs-code"
              style={{
                maxHeight: 220,
                overflowY: 'auto',
                whiteSpace: 'pre-wrap',
                wordBreak: 'break-all',
                color: 'var(--semi-color-danger)',
              }}
            >
              {errorText}
            </div>
            {isAclErr && (
              <TrimAclHint
                error={errorText}
                localPath={ctx?.localPath}
                relPath={ctx?.relPath}
                compact
              />
            )}
          </div>
        }
      >
        <span
          style={{
            display: 'flex',
            alignItems: 'center',
            gap: 6,
            cursor: 'pointer',
            minWidth: 0,
            width: '100%',
          }}
        >
          <Tooltip
            content={
              <div style={{ maxWidth: 420, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
                {errorText}
              </div>
            }
          >
            <Text
              type="danger"
              size="small"
              ellipsis={{ showTooltip: false }}
              style={{
                minWidth: 0,
                flex: '0 1 auto',
                overflow: 'hidden',
                textOverflow: 'ellipsis',
                whiteSpace: 'nowrap',
                textDecoration: 'underline',
                textDecorationStyle: 'dotted',
              }}
            >
              {errorText}
            </Text>
          </Tooltip>
          <Tag
            size="small"
            color={isAclErr ? 'amber' : 'red'}
            type="light"
            style={{ flexShrink: 0 }}
          >
            {isAclErr ? '权限排查' : '详情'}
          </Tag>
        </span>
      </Popover>
    );
  };

  const logColumns: ColumnProps<TransferLogItem>[] = [
    {
      title: '时间',
      dataIndex: 'created_at',
      width: '17%',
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
      title: '连接 / 源目录',
      dataIndex: 'task_id',
      width: '18%',
      ellipsis: { showTitle: false },
      render: (id: string) => {
        const owner = resolveOwner(id);
        return (
          <div style={{ minWidth: 0 }}>
            <Text strong ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: '100%' }}>
              {owner.remoteName}
            </Text>
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%' }}
            >
              {owner.taskPath}
            </Text>
          </div>
        );
      },
    },
    {
      title: '动作',
      dataIndex: 'action_type',
      width: '14%',
      render: (act: string) => (
        <span title={ACTION_TYPE_TEXT[act] ?? act} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
            {ACTION_TYPE_TEXT[act] ?? act}
          </Tag>
        </span>
      ),
    },
    {
      title: '相对路径',
      dataIndex: 'rel_path',
      width: '30%',
      ellipsis: { showTitle: false },
      render: (path: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 3, minWidth: 0, width: '100%' }}>
          <Text className="cs-mono" ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: '100%' }}>
            {path}
          </Text>
          {record.error_msg &&
            renderErrorPopover(record.error_msg, '传输错误详情', {
              localPath: taskMap.get(record.task_id)?.local_path,
              relPath: record.rel_path,
            })}
        </div>
      ),
    },
    {
      title: '大小 / 耗时',
      dataIndex: 'bytes',
      width: '11%',
      render: (bytes: number, record) => (
        <div className="cs-mono" style={{ color: 'var(--semi-color-text-2)', whiteSpace: 'nowrap' }}>
          <div>{formatBytes(bytes)}</div>
          <div style={{ color: 'var(--semi-color-text-3)', fontSize: 'var(--fn-font-xs)' }}>
            {formatDurationMs(record.duration_ms)}
          </div>
        </div>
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
  ];

  const conflictColumns: ColumnProps<ConflictItem>[] = [
    {
      title: '冲突文件路径',
      dataIndex: 'rel_path',
      width: '21%',
      ellipsis: { showTitle: false },
      render: (val: string, record) => (
        <div
          style={{ display: 'flex', flexDirection: 'column', gap: 2, cursor: 'pointer', minWidth: 0, width: '100%' }}
          onClick={() => onInspectConflict(record)}
        >
          <Text
            className="cs-mono"
            ellipsis={{ showTooltip: true }}
            style={{ display: 'block', maxWidth: '100%', fontWeight: 500 }}
          >
            {val}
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
        </div>
      ),
    },
    {
      title: '连接 / 源目录',
      dataIndex: 'task_id',
      width: '15%',
      ellipsis: { showTitle: false },
      render: (id: string) => {
        const owner = resolveOwner(id);
        return (
          <div style={{ minWidth: 0 }}>
            <Text strong ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: '100%' }}>
              {owner.remoteName}
            </Text>
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%' }}
            >
              {owner.taskPath}
            </Text>
          </div>
        );
      },
    },
    {
      title: '冲突类型',
      dataIndex: 'conflict_type',
      width: '16%',
      render: (val: string) => (
        <span title={CONFLICT_TYPE_TEXT[val] ?? val} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
            {CONFLICT_TYPE_TEXT[val] ?? val}
          </Tag>
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: '11%',
      render: (status: string) => {
        const label = getStatusTagMeta(status).label;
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
      title: '操作',
      dataIndex: 'id',
      width: '22%',
      align: 'right',
      render: (id: string, record) => {
        const ackLoading = quickAckMutation.isPending && quickAckMutation.variables === id;
        return (
          <Space wrap spacing={6} style={{ justifyContent: 'flex-end' }}>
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
      title: '连接 / 源目录',
      dataIndex: 'task_id',
      width: '13%',
      ellipsis: { showTitle: false },
      render: (id: string) => {
        const owner = resolveOwner(id);
        return (
          <div style={{ minWidth: 0 }}>
            <Text strong ellipsis={{ showTooltip: true }} style={{ display: 'block', maxWidth: '100%' }}>
              {owner.remoteName}
            </Text>
            <Text
              size="small"
              type="tertiary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%' }}
            >
              {owner.taskPath}
            </Text>
          </div>
        );
      },
    },
    {
      title: '触发',
      dataIndex: 'trigger_type',
      width: '13%',
      render: (val: string) => (
        <span title={TRIGGER_TYPE_TEXT[val] ?? val} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
            {TRIGGER_TYPE_TEXT[val] ?? val}
          </Tag>
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: '13%',
      render: (status: string) => {
        const meta = getRunStatusMeta(status);
        return <StatusTag label={meta.label} color={STATUS_TONE_TAG_COLOR[meta.tone]} />;
      },
    },
    {
      title: '耗时',
      dataIndex: 'finished_at',
      width: '8%',
      render: (_val, record) => {
        const sec = getRunDurationSeconds(record);
        return (
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)', whiteSpace: 'nowrap' }}>
            {sec === null ? '进行中' : formatDuration(sec)}
          </span>
        );
      },
    },
    {
      title: <span style={{ whiteSpace: 'nowrap' }}>变更统计</span>,
      dataIndex: 'files_scanned',
      width: '38%',
      ellipsis: { showTitle: false },
      render: (_val, r) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2, minWidth: 0, width: '100%' }}>
          <Text
            className="cs-mono"
            ellipsis={{ showTooltip: true }}
            style={{ display: 'block', maxWidth: '100%', whiteSpace: 'nowrap', color: 'var(--semi-color-text-1)' }}
          >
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
          </Text>
          <Text
            size="small"
            type="tertiary"
            className="cs-mono"
            ellipsis={{ showTooltip: true }}
            style={{ display: 'block', maxWidth: '100%', whiteSpace: 'nowrap' }}
          >
            扫描 {r.files_scanned} · ↑ {formatBytes(r.bytes_up)} · ↓ {formatBytes(r.bytes_down)}
          </Text>
          {r.error_summary &&
            renderErrorPopover(r.error_summary, '执行批次错误详情', {
              localPath: taskMap.get(r.task_id)?.local_path,
            })}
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
    <SideSheet
      visible={visible}
      title="全局历史记录与冲突中心"
      placement="right"
      width="100%"
      className="cs-global-history-drawer"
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
            aria-label="刷新"
          >
            {isCompact ? null : '刷新'}
          </Button>
        }
      >
        <TabPane itemKey="logs" tab={isCompact ? '历史' : '全部历史记录'}>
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
              <div className="cs-filter-controls">
                <Select
                  size="small"
                  className="cs-filter-select"
                  value={logRemoteFilter}
                  onChange={(v) => setLogRemoteFilter(String(v ?? 'all'))}
                  optionList={remoteOptions}
                />
                <Select
                  size="small"
                  className="cs-filter-select"
                  value={logTaskFilter}
                  onChange={(v) => setLogTaskFilter(String(v ?? 'all'))}
                  optionList={taskOptions}
                />
                <Select
                  size="small"
                  className="cs-filter-select-sm"
                  value={logActionFilter}
                  onChange={(v) => setLogActionFilter(String(v ?? 'all'))}
                  optionList={actionOptions}
                />
                <Select
                  size="small"
                  className="cs-filter-select-sm"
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
                  className="cs-filter-search"
                  prefix={<IconSearch />}
                  showClear
                  value={logKeyword}
                  onChange={setLogKeyword}
                  placeholder="搜索路径或错误关键词..."
                />
              </div>

              <Space spacing={8} wrap style={isMobile ? { width: '100%', justifyContent: 'flex-end' } : undefined}>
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
                <ClearHistoryButton
                  filters={{ kind: 'logs', ...logFilters }}
                  remoteName={logFilters.remote_id && (remoteMap.get(logFilters.remote_id)?.name ?? logFilters.remote_id)}
                  taskPath={logFilters.task_id && (taskMap.get(logFilters.task_id)?.local_path ?? logFilters.task_id)}
                  disabled={totalMatchedLogs === 0 || logKeyword.trim() !== debouncedLogKeyword}
                />
              </Space>
            </div>

            {logsLoading && visibleLogs.length === 0 ? (
              isMobile ? (
                <ListSkeleton rows={5} />
              ) : (
                <TableSkeleton rows={5} />
              )
            ) : isMobile ? (
              visibleLogs.length === 0 ? (
                <EmptyState
                  variant={hasLogFilters ? 'noResult' : 'noContent'}
                  title={hasLogFilters ? '暂无匹配的历史记录' : '暂无历史记录'}
                  description="调整筛选条件或触发同步任务后，单文件传输明细将显示在此"
                />
              ) : (
                <Card bodyStyle={{ padding: 0 }}>
                  <Spin spinning={logsFetching && !logsFetchingMore}>
                    <List
                      size="small"
                      split
                      dataSource={visibleLogs}
                      renderItem={(record) => {
                        const owner = resolveOwner(record.task_id);
                        const isFailed = record.status === 'failed' || record.status === 'error';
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
                                      label={
                                        isFailed
                                          ? '失败'
                                          : getStatusTagMeta(record.status).label
                                      }
                                      color={getStatusTagMeta(record.status).color}
                                    />
                                  </Space>
                                  <Text size="small" type="tertiary" className="cs-mono">
                                    {formatTimestamp(record.created_at)}
                                  </Text>
                                </div>

                                <div className="cs-mobile-card-path">{record.rel_path}</div>

                                {record.error_msg &&
                                  renderErrorPopover(record.error_msg, '传输错误详情', {
                                    localPath: taskMap.get(record.task_id)?.local_path,
                                    relPath: record.rel_path,
                                  })}

                                <div className="cs-mobile-card-row">
                                  <Text size="small" type="tertiary" ellipsis>
                                    {owner.remoteName} · {owner.taskPath}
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
                </Card>
              )
            ) : (
              <Table
                size="small"
                rowKey="id"
                loading={logsFetching && !logsFetchingMore}
                columns={logColumns}
                dataSource={visibleLogs}
                pagination={false}
                scroll={{ y: isWide ? 620 : 380 }}
                empty={
                  <EmptyState
                    variant={hasLogFilters ? 'noResult' : 'noContent'}
                    title={hasLogFilters ? '暂无匹配的历史记录' : '暂无历史记录'}
                    description="调整筛选条件或触发同步任务后，单文件传输明细将显示在此"
                  />
                }
              />
            )}

            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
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
            conflictCount > 0 ? (
              <Space spacing={6}>
                <span>{isCompact ? '冲突' : '同步冲突'}</span>
                <Badge count={conflictCount} type="danger" />
              </Space>
            ) : isCompact ? (
              '冲突'
            ) : (
              '同步冲突'
            )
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
              <div className="cs-filter-controls">
                <Select
                  size="small"
                  className="cs-filter-select cs-filter-span-full"
                  value={conflictRemoteFilter}
                  onChange={(v) => setConflictRemoteFilter(String(v ?? 'all'))}
                  optionList={remoteOptions}
                />
                <Input
                  size="small"
                  className="cs-filter-search"
                  prefix={<IconSearch />}
                  showClear
                  value={conflictKeyword}
                  onChange={setConflictKeyword}
                  placeholder="按文件路径或副本名搜索..."
                />
              </div>

              <Space spacing={10} wrap>
                <Space spacing={6}>
                  <Switch size="small" checked={unresolvedOnly} onChange={setUnresolvedOnly} />
                  <Text type="secondary">
                    仅显示待处理冲突
                  </Text>
                </Space>
                {(conflictCount > 0 || conflicts.some((c) => c.status === 'open')) && (
                  <Popconfirm
                    title={
                      conflictRemoteFilter !== 'all'
                        ? '确认该连接下的全部待处理冲突？'
                        : '确认全部待处理冲突？'
                    }
                    content="仅将待处理冲突记录标记为已确认已知，不会修改或删除任何本地或云端文件。"
                    okText="全部确认已知"
                    cancelText="取消"
                    onConfirm={() => ackAllMutation.mutate()}
                  >
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      icon={<IconTick />}
                      loading={ackAllMutation.isPending}
                    >
                      全部确认已知
                    </Button>
                  </Popconfirm>
                )}
              </Space>
            </div>

            {conflictsLoading && conflicts.length === 0 ? (
              isMobile ? (
                <ListSkeleton rows={5} />
              ) : (
                <TableSkeleton rows={5} />
              )
            ) : isMobile ? (
              conflicts.length === 0 ? (
                <EmptyState
                  variant={debouncedConflictKeyword ? 'noResult' : 'success'}
                  title={
                    debouncedConflictKeyword
                      ? '未找到匹配的冲突记录'
                      : unresolvedOnly
                        ? '无待处理同步冲突'
                        : '暂无同步冲突记录'
                  }
                  description="当本地与云端同时修改同一文件时，冲突副本与双端快照将汇总于此"
                />
              ) : (
                <Card bodyStyle={{ padding: 0 }}>
                  <Spin spinning={conflictsFetching && !conflictsFetchingMore}>
                    <List
                      size="small"
                      split
                      dataSource={conflicts}
                      renderItem={(record) => {
                        const owner = resolveOwner(record.task_id);
                        const ackLoading =
                          quickAckMutation.isPending && quickAckMutation.variables === record.id;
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
                                      {getStatusTagMeta(record.status).label}
                                    </Tag>
                                  </Space>
                                  <Text size="small" type="tertiary" className="cs-mono">
                                    {formatTimestamp(record.created_at)}
                                  </Text>
                                </div>

                                <div
                                  className="cs-mobile-card-path"
                                  style={{ fontWeight: 500, cursor: 'pointer' }}
                                  onClick={() => onInspectConflict(record)}
                                >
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

                                <Text size="small" type="tertiary">
                                  {owner.remoteName} · {owner.taskPath}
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
                                      loading={ackLoading}
                                      onClick={() => quickAckMutation.mutate(record.id)}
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
                </Card>
              )
            ) : (
              <Table
                size="small"
                rowKey="id"
                loading={conflictsFetching && !conflictsFetchingMore}
                columns={conflictColumns}
                dataSource={conflicts}
                pagination={false}
                scroll={{ y: isWide ? 620 : 380 }}
                empty={
                  <EmptyState
                    variant={debouncedConflictKeyword ? 'noResult' : 'success'}
                    title={
                      debouncedConflictKeyword
                        ? '未找到匹配的冲突记录'
                        : unresolvedOnly
                          ? '无待处理同步冲突'
                          : '暂无同步冲突记录'
                    }
                    description="当本地与云端同时修改同一文件时，冲突副本与双端快照将汇总于此"
                  />
                }
              />
            )}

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

        <TabPane itemKey="runs" tab={isCompact ? '批次' : '执行批次'}>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, paddingTop: 12 }}>
            <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
              <Select
                size="small"
                className="cs-filter-select"
                value={runRemoteFilter}
                onChange={(v) => setRunRemoteFilter(String(v ?? 'all'))}
                optionList={remoteOptions}
              />
              <Space spacing={8} wrap>
                <Text size="small" type="tertiary">
                  最近 <span className="cs-mono">{runs.length}</span> 次执行批次
                </Text>
                <ClearHistoryButton
                  filters={{ kind: 'runs', ...runFilters }}
                  remoteName={runFilters.remote_id && (remoteMap.get(runFilters.remote_id)?.name ?? runFilters.remote_id)}
                  disabled={runs.length === 0}
                />
              </Space>
            </div>

            {runsLoading && runs.length === 0 ? (
              isMobile ? (
                <ListSkeleton rows={5} />
              ) : (
                <TableSkeleton rows={5} />
              )
            ) : isMobile ? (
              runs.length === 0 ? (
                <EmptyState
                  variant="noContent"
                  title="暂无执行批次记录"
                  description="触发手动同步、定时校验或实时监听同步后，每次运行的统计将记录在此"
                />
              ) : (
                <Card bodyStyle={{ padding: 0 }}>
                  <Spin spinning={runsFetching}>
                    <List
                      size="small"
                      split
                      dataSource={runs}
                      renderItem={(record) => {
                        const owner = resolveOwner(record.task_id);
                        const meta = getRunStatusMeta(record.status);
                        const sec = getRunDurationSeconds(record);
                        return (
                          <List.Item
                            key={record.id}
                            className="cs-mobile-card-item"
                            main={
                              <div className="cs-mobile-card-body">
                                <div className="cs-mobile-card-row">
                                  <Space spacing={6} wrap>
                                    <StatusTag
                                      label={meta.label}
                                      color={STATUS_TONE_TAG_COLOR[meta.tone]}
                                    />
                                    <Tag size="small" color="grey" type="light">
                                      {TRIGGER_TYPE_TEXT[record.trigger_type] ?? record.trigger_type}
                                    </Tag>
                                  </Space>
                                  <Text size="small" type="tertiary" className="cs-mono">
                                    {sec === null ? '进行中' : formatDuration(sec)}
                                  </Text>
                                </div>

                                <div className="cs-mobile-card-row">
                                  <Text strong ellipsis>
                                    {owner.remoteName} · {owner.taskPath}
                                  </Text>
                                  <Text size="small" type="tertiary" className="cs-mono" style={{ flexShrink: 0 }}>
                                    {formatTimestamp(record.started_at)}
                                  </Text>
                                </div>

                                <Text size="small" type="secondary" className="cs-mono">
                                  ↑ {record.uploaded_cnt} · ↓ {record.downloaded_cnt} · 删 {record.deleted_cnt}
                                  {record.moved_cnt > 0 ? ` · 移 ${record.moved_cnt}` : ''}
                                  {record.conflict_cnt > 0 && (
                                    <span style={{ color: 'var(--semi-color-warning)', marginLeft: 6 }}>
                                      冲突 {record.conflict_cnt}
                                    </span>
                                  )}
                                  {record.failed_cnt > 0 && (
                                    <span style={{ color: 'var(--semi-color-danger)', marginLeft: 6 }}>
                                      失败 {record.failed_cnt}
                                    </span>
                                  )}
                                </Text>
                                <Text size="small" type="tertiary" className="cs-mono">
                                  扫描 {record.files_scanned} · ↑ {formatBytes(record.bytes_up)} · ↓{' '}
                                  {formatBytes(record.bytes_down)}
                                </Text>
                                {record.error_summary &&
                                  renderErrorPopover(record.error_summary, '执行批次错误详情', {
                                    localPath: taskMap.get(record.task_id)?.local_path,
                                  })}
                              </div>
                            }
                          />
                        );
                      }}
                    />
                  </Spin>
                </Card>
              )
            ) : (
              <Table
                size="small"
                rowKey="id"
                loading={runsFetching}
                columns={runColumns}
                dataSource={runs}
                pagination={false}
                scroll={{ y: isWide ? 620 : 380 }}
                empty={
                  <EmptyState
                    variant="noContent"
                    title="暂无执行批次记录"
                    description="触发手动同步、定时校验或实时监听同步后，每次运行的统计将记录在此"
                  />
                }
              />
            )}
          </div>
        </TabPane>
      </Tabs>
    </SideSheet>
  );
}
