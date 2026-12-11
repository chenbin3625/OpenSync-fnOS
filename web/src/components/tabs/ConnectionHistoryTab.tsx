import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Badge,
  Button,
  Card,
  Checkbox,
  Dropdown,
  Input,
  List,
  Modal,
  Popover,
  Radio,
  RadioGroup,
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
  IconCopy,
  IconDownload,
  IconEyeOpened,
  IconMore,
  IconRefresh,
  IconSearch,
  IconTick,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type FileVersionItem,
  type FileVersionSide,
  type RemoteItem,
  type SyncRunItem,
  type SyncTaskItem,
  type TransferLogItem,
  type VersionRestoreSide,
} from '../../lib/api';
import { isTrimAclPermissionError } from '../../lib/aclDiagnosis';
import { copyText } from '../../lib/clipboard';
import {
  ACTION_TYPE_TEXT,
  CONFLICT_TYPE_TEXT,
  TRIGGER_TYPE_TEXT,
} from '../../lib/cloudsync';
import {
  durationMsToSeconds,
  formatBytes,
  formatDuration,
  formatDurationMs,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import {
  EmptyState,
  ListSkeleton,
  STATUS_TONE_TAG_COLOR,
  StatusTag,
  TableSkeleton,
  type StatusTone,
} from '../SemiFeedback';
import TrimAclHint from '../TrimAclHint';
import LocalScanTag from '../LocalScanTag';

const { Text } = Typography;

export type HistorySubView = 'logs' | 'conflicts' | 'runs' | 'versions';

export interface ConnectionHistoryTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  initialSubView?: HistorySubView;
  onInspectConflict: (conflict: ConflictItem) => void;
  onConflictsChanged: () => void;
}

function csvEscape(val: string | number): string {
  let str = String(val ?? '');
  if (/^[=+\-@]/.test(str)) str = `'${str}`;
  if (/[",\r\n]/.test(str)) {
    return `"${str.replace(/"/g, '""')}"`;
  }
  return str;
}

function computeRunDurationSec(run: SyncRunItem): number {
  if (!run.started_at || !run.finished_at) return -1;
  const startMs = run.started_at < 1e12 ? run.started_at * 1000 : run.started_at;
  const endMs = run.finished_at < 1e12 ? run.finished_at * 1000 : run.finished_at;
  if (endMs < startMs) return -1;
  return (endMs - startMs) / 1000;
}

export default function ConnectionHistoryTab({
  remote,
  tasks,
  initialSubView = 'logs',
  onInspectConflict,
  onConflictsChanged,
}: ConnectionHistoryTabProps) {
  const { isMobile, isCompact, isNarrow } = useViewport();
  const showCardLayout = isMobile || isNarrow;
  const [subView, setSubView] = useState<HistorySubView>(initialSubView);

  useEffect(() => {
    setSubView(initialSubView);
  }, [initialSubView]);

  // Logs state
  const [logTaskFilter, setLogTaskFilter] = useState<string>('all');
  const [logActionFilter, setLogActionFilter] = useState<string>('all');
  const [logStatusFilter, setLogStatusFilter] = useState<string>('all');
  const [logQuery, setLogQuery] = useState<string>('');
  const [debouncedQuery, setDebouncedQuery] = useState<string>('');
  const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false);
  const [logs, setLogs] = useState<TransferLogItem[]>([]);
  const [totalLogs, setTotalLogs] = useState<number>(0);
  const [hasMoreLogs, setHasMoreLogs] = useState<boolean>(false);
  const [nextBeforeId, setNextBeforeId] = useState<number>(0);
  const [logsLoading, setLogsLoading] = useState<boolean>(true);
  const [logsLoadingMore, setLogsLoadingMore] = useState<boolean>(false);
  const logsRequestSeq = useRef(0);
  const conflictsRequestSeq = useRef(0);
  const runsRequestSeq = useRef(0);
  const versionsRequestSeq = useRef(0);

  // Conflicts state
  const [onlyOpenConflicts, setOnlyOpenConflicts] = useState<boolean>(false);
  const [conflicts, setConflicts] = useState<ConflictItem[]>([]);
  const [conflictsLoading, setConflictsLoading] = useState<boolean>(true);
  const [resolvingId, setResolvingId] = useState<string | null>(null);

  // Runs state
  const [runTaskFilter, setRunTaskFilter] = useState<string>('all');
  const [runs, setRuns] = useState<SyncRunItem[]>([]);
  const [runsLoading, setRunsLoading] = useState<boolean>(true);

  // Version history state
  const [versionTaskFilter, setVersionTaskFilter] = useState<string>('all');
  const [versionSideFilter, setVersionSideFilter] = useState<FileVersionSide | 'all'>('all');
  const [versionQuery, setVersionQuery] = useState<string>('');
  const [debouncedVersionQuery, setDebouncedVersionQuery] = useState<string>('');
  const [versions, setVersions] = useState<FileVersionItem[]>([]);
  const [versionTotal, setVersionTotal] = useState<number>(0);
  const [versionHasMore, setVersionHasMore] = useState<boolean>(false);
  const [versionsLoading, setVersionsLoading] = useState<boolean>(false);
  const [versionsLoadingMore, setVersionsLoadingMore] = useState<boolean>(false);
  const [restoringVersionId, setRestoringVersionId] = useState<string | null>(null);

  // Reset filters when switching remote
  useEffect(() => {
    setLogTaskFilter('all');
    setLogActionFilter('all');
    setLogStatusFilter('all');
    setLogQuery('');
    setDebouncedQuery('');
    setMobileFiltersOpen(false);
    setRunTaskFilter('all');
    setVersionTaskFilter('all');
    setVersionSideFilter('all');
    setVersionQuery('');
    setDebouncedVersionQuery('');
  }, [remote.id]);

  // Debounce search query
  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedQuery(logQuery.trim());
    }, 300);
    return () => window.clearTimeout(timer);
  }, [logQuery]);

  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedVersionQuery(versionQuery.trim());
    }, 300);
    return () => window.clearTimeout(timer);
  }, [versionQuery]);

  const taskPathMap = useMemo(() => {
    const map = new Map<string, string>();
    tasks.forEach((t) => map.set(t.id, t.local_path));
    return map;
  }, [tasks]);

  const taskOptions = useMemo(
    () => [
      { value: 'all', label: '此连接全部任务' },
      ...tasks.map((t) => ({ value: t.id, label: t.local_path })),
    ],
    [tasks],
  );

  const actionOptions = useMemo(
    () => [
      { value: 'all', label: '全部动作' },
      ...Object.entries(ACTION_TYPE_TEXT).map(([k, v]) => ({ value: k, label: v })),
    ],
    [],
  );

  // Fetch logs (first page)
  const fetchLogsFirstPage = useCallback(async () => {
    const requestSeq = ++logsRequestSeq.current;
    setLogsLoading(true);
    try {
      const res = await api.searchLogs({
        remote_id: remote.id,
        task_id: logTaskFilter,
        action_type: logActionFilter,
        status: logStatusFilter,
        q: debouncedQuery || undefined,
        limit: 50,
      });
      if (requestSeq !== logsRequestSeq.current) return;
      setLogs(res.items ?? []);
      setTotalLogs(res.total ?? 0);
      setHasMoreLogs(Boolean(res.has_more));
      setNextBeforeId(res.next_before_id ?? 0);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '加载文件操作历史失败');
    } finally {
      if (requestSeq === logsRequestSeq.current) setLogsLoading(false);
    }
  }, [remote.id, logTaskFilter, logActionFilter, logStatusFilter, debouncedQuery]);

  const fetchMoreLogs = async () => {
    if (!hasMoreLogs || nextBeforeId <= 0 || logsLoadingMore) return;
    const requestSeq = logsRequestSeq.current;
    setLogsLoadingMore(true);
    try {
      const res = await api.searchLogs({
        remote_id: remote.id,
        task_id: logTaskFilter,
        action_type: logActionFilter,
        status: logStatusFilter,
        q: debouncedQuery || undefined,
        before_id: nextBeforeId,
        limit: 50,
      });
      if (requestSeq !== logsRequestSeq.current) return;
      setLogs((prev) => {
        const seen = new Set(prev.map((item) => item.id));
        const merged = [...prev];
        for (const item of res.items ?? []) {
          if (!seen.has(item.id)) {
            seen.add(item.id);
            merged.push(item);
          }
        }
        return merged;
      });
      setTotalLogs(res.total ?? totalLogs);
      setHasMoreLogs(Boolean(res.has_more));
      setNextBeforeId(res.next_before_id ?? 0);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '加载更多记录失败');
    } finally {
      if (requestSeq === logsRequestSeq.current) setLogsLoadingMore(false);
    }
  };

  // Fetch conflicts
  const fetchConflicts = useCallback(async () => {
    const requestSeq = ++conflictsRequestSeq.current;
    setConflictsLoading(true);
    try {
      const items = await api.listConflicts({
        remote_id: remote.id,
        status: onlyOpenConflicts ? 'open' : undefined,
      });
      if (requestSeq === conflictsRequestSeq.current) setConflicts(Array.isArray(items) ? items : []);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '加载同步冲突失败');
    } finally {
      if (requestSeq === conflictsRequestSeq.current) setConflictsLoading(false);
    }
  }, [remote.id, onlyOpenConflicts]);

  // Fetch runs
  const fetchRuns = useCallback(async () => {
    const requestSeq = ++runsRequestSeq.current;
    setRunsLoading(true);
    try {
      const items = await api.listRuns({
        remote_id: remote.id,
        task_id: runTaskFilter !== 'all' ? runTaskFilter : undefined,
        limit: 50,
      });
      if (requestSeq === runsRequestSeq.current) setRuns(Array.isArray(items) ? items : []);
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '加载执行批次失败');
    } finally {
      if (requestSeq === runsRequestSeq.current) setRunsLoading(false);
    }
  }, [remote.id, runTaskFilter]);

  const fetchVersionsFirstPage = useCallback(async () => {
    const requestSeq = ++versionsRequestSeq.current;
    setVersionsLoading(true);
    try {
      const res = await api.listFileVersions({
        remote_id: remote.id,
        task_id: versionTaskFilter,
        side: versionSideFilter,
        q: debouncedVersionQuery || undefined,
        limit: 50,
        offset: 0,
      });
      if (requestSeq !== versionsRequestSeq.current) return;
      setVersions(res.items ?? []);
      setVersionTotal(res.total ?? 0);
      setVersionHasMore(Boolean(res.has_more));
    } catch (err) {
      if (requestSeq === versionsRequestSeq.current) {
        notify.error(err instanceof Error ? err.message : '加载文件版本历史失败');
      }
    } finally {
      if (requestSeq === versionsRequestSeq.current) setVersionsLoading(false);
    }
  }, [remote.id, versionTaskFilter, versionSideFilter, debouncedVersionQuery]);

  const fetchMoreVersions = async () => {
    if (!versionHasMore || versionsLoadingMore) return;
    const requestSeq = versionsRequestSeq.current;
    setVersionsLoadingMore(true);
    try {
      const res = await api.listFileVersions({
        remote_id: remote.id,
        task_id: versionTaskFilter,
        side: versionSideFilter,
        q: debouncedVersionQuery || undefined,
        limit: 50,
        offset: versions.length,
      });
      if (requestSeq !== versionsRequestSeq.current) return;
      setVersions((prev) => {
        const seen = new Set(prev.map((item) => item.id));
        return [...prev, ...(res.items ?? []).filter((item) => !seen.has(item.id))];
      });
      setVersionTotal(res.total ?? versionTotal);
      setVersionHasMore(Boolean(res.has_more));
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '加载更多版本失败');
    } finally {
      if (requestSeq === versionsRequestSeq.current) setVersionsLoadingMore(false);
    }
  };

  const handleRestoreVersion = async (version: FileVersionItem, side: VersionRestoreSide) => {
    if (restoringVersionId) return;
    const sideLabel = side === 'both' ? '本地与云端' : side === 'local' ? '本地' : '云端';
    try {
      const targets = await api.getVersionTargets(version.task_id, version.rel_path, side);
      Modal.confirm({
        title: `恢复到${sideLabel}？`,
        content: (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            <Text>
              将把版本「{formatTimestamp(version.captured_at)}」恢复到 {sideLabel}：
            </Text>
            <Text className="cs-mono" style={{ wordBreak: 'break-all' }}>
              {version.rel_path}
            </Text>
            <Text size="small" type="tertiary">
              若目标已存在，将先归档当前内容再覆盖；若目标在确认后发生变化，恢复会中止并要求刷新。
            </Text>
          </div>
        ),
        okText: '确认恢复',
        cancelText: '取消',
        onOk: async () => {
          setRestoringVersionId(version.id);
          try {
            await api.restoreFileVersion(version.id, {
              side,
              confirm_overwrite: true,
              expected_local: targets.local?.present ? targets.local : undefined,
              expected_remote: targets.remote?.present ? targets.remote : undefined,
            });
            notify.success(`已恢复到${sideLabel}`);
            await fetchVersionsFirstPage();
            if (subView === 'runs') await fetchRuns();
          } catch (err) {
            notify.error(err instanceof Error ? err.message : '恢复版本失败');
          } finally {
            setRestoringVersionId(null);
          }
        },
      });
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '读取恢复目标失败');
    }
  };

  useEffect(() => {
    void fetchLogsFirstPage();
  }, [fetchLogsFirstPage]);

  useEffect(() => {
    void fetchConflicts();
  }, [fetchConflicts]);

  useEffect(() => {
    if (subView === 'runs') {
      void fetchRuns();
    }
  }, [subView, fetchRuns]);

  useEffect(() => {
    if (subView === 'versions') {
      void fetchVersionsFirstPage();
    }
  }, [subView, fetchVersionsFirstPage]);

  const visibleLogs = useMemo(() => {
    return logs;
  }, [logs]);

  const hasLogFilter =
    logTaskFilter !== 'all' ||
    logActionFilter !== 'all' ||
    logStatusFilter !== 'all' ||
    Boolean(debouncedQuery);

  const openConflictsCount = useMemo(
    () => conflicts.filter((c) => c.status === 'open').length,
    [conflicts],
  );

  const handleCopyError = async (text: string) => {
    const ok = await copyText(text);
    if (ok) {
      notify.success('已复制错误信息');
    } else {
      notify.warning('复制失败，请手动选中复制');
    }
  };

  const handleExportCsv = () => {
    if (visibleLogs.length === 0) {
      notify.warning('当前没有可导出的日志记录');
      return;
    }
    const headers = ['时间', '源目录', '动作', '文件路径', '大小(Bytes)', '耗时(s)', '状态', '错误信息'];
    const rows = visibleLogs.map((item) => [
      formatTimestamp(item.created_at),
      taskPathMap.get(item.task_id) ?? item.task_id,
      ACTION_TYPE_TEXT[item.action_type] ?? item.action_type,
      item.rel_path,
      item.bytes,
      durationMsToSeconds(item.duration_ms),
      getStatusTagMeta(item.status).label,
      item.error_msg || '',
    ]);
    const csvLines = [headers, ...rows].map((row) => row.map(csvEscape).join(',')).join('\r\n');
    const blob = new Blob([`\uFEFF${csvLines}`], { type: 'text/csv;charset=utf-8;' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    const safeName = remote.name.replace(/[^\w\u4e00-\u9fa5-]+/g, '_');
    a.download = `opensync-history-${safeName}.csv`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
    notify.success(`已导出 ${visibleLogs.length} 条历史记录 CSV`);
  };

  const [ackingAll, setAckingAll] = useState(false);

  const handleQuickAckConflict = async (conflict: ConflictItem) => {
    setResolvingId(conflict.id);
    try {
      await api.resolveConflict(conflict.id, 'acknowledge');
      notify.success('已将该冲突标记为确认已知');
      await fetchConflicts();
      onConflictsChanged();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '操作失败');
    } finally {
      setResolvingId((prev) => (prev === conflict.id ? null : prev));
    }
  };

  const handleAckAllConflicts = async () => {
    setAckingAll(true);
    try {
      const res = await api.acknowledgeAllConflicts({ remote_id: remote.id });
      notify.success(
        res.acknowledged > 0
          ? `已批量确认「${remote.name}」的 ${res.acknowledged} 条待处理冲突`
          : '当前无待处理冲突',
      );
      await fetchConflicts();
      onConflictsChanged();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '批量确认失败');
    } finally {
      setAckingAll(false);
    }
  };

  const renderErrorPopover = (
    title: string,
    msg: string,
    ctx?: { localPath?: string; relPath?: string },
  ) => {
    const isAclErr = isTrimAclPermissionError(msg);
    return (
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
            <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
              <Text strong type="danger" size="small">
                {title}
              </Text>
              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconCopy />}
                onClick={() => void handleCopyError(msg)}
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
              {msg}
            </div>
            {isAclErr && (
              <TrimAclHint
                error={msg}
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
                {msg}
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
              {msg}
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
      render: (path: string, record) => (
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
            {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
          </Text>
          {record.error_msg &&
            renderErrorPopover('传输错误详情', record.error_msg, {
              localPath: taskPathMap.get(record.task_id),
              relPath: record.rel_path,
            })}
        </div>
      ),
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
  ];

  const conflictColumns: ColumnProps<ConflictItem>[] = [
    {
      title: '冲突文件路径',
      dataIndex: 'rel_path',
      width: '41%',
      ellipsis: { showTitle: false },
      render: (path: string, record) => (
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
            {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
          </Text>
        </div>
      ),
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
                loading={resolvingId === record.id}
                onClick={() => void handleQuickAckConflict(record)}
              >
                确认
              </Button>
            </Tooltip>
          )}
        </Space>
      ),
    },
  ];

  const runColumns: ColumnProps<SyncRunItem>[] = [
    {
      title: '开始时间 / 任务',
      dataIndex: 'started_at',
      width: '22%',
      ellipsis: { showTitle: false },
      render: (ts: number, record) => (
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
            {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
          </Text>
        </div>
      ),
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
          renderErrorPopover('批次异常摘要', msg, {
            localPath: taskPathMap.get(record.task_id),
          })
        ) : (
          <Text size="small" type="tertiary">
            —
          </Text>
        ),
    },
  ];

  const cardHeader = (
    <div
      style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between',
        gap: 10,
        flexWrap: 'wrap',
      }}
    >
      <RadioGroup
        type="button"
        buttonSize="small"
        value={subView}
        onChange={(e) => setSubView(e.target.value as HistorySubView)}
      >
        <Radio value="logs">{isCompact ? '操作历史' : '文件操作历史'}</Radio>
        <Radio value="conflicts">
          <Space spacing={5}>
            <span>{isCompact ? '冲突' : '同步冲突'}</span>
            {openConflictsCount > 0 && <Badge count={openConflictsCount} type="danger" />}
          </Space>
        </Radio>
        <Radio value="runs">{isCompact ? '批次' : '执行批次'}</Radio>
        <Radio value="versions">{isCompact ? '版本' : '版本历史'}</Radio>
      </RadioGroup>

      <Button
        size="small"
        theme="borderless"
        type="tertiary"
        icon={<IconRefresh />}
        aria-label="刷新"
        loading={
          subView === 'logs'
            ? logsLoading
            : subView === 'conflicts'
              ? conflictsLoading
              : subView === 'runs'
                ? runsLoading
                : versionsLoading
        }
        onClick={() => {
          if (subView === 'logs') void fetchLogsFirstPage();
          else if (subView === 'conflicts') void fetchConflicts();
          else if (subView === 'runs') void fetchRuns();
          else void fetchVersionsFirstPage();
        }}
      >
        {isCompact ? null : '刷新'}
      </Button>
    </div>
  );

  return (
    <div className="cs-stack">
      <Card
        header={cardHeader}
        headerLine
        headerStyle={{ padding: '10px 14px' }}
        bodyStyle={{ padding: 0 }}
      >
        {/* Sub-view 1: File Action History */}
        {subView === 'logs' && (
          <>
            <div className="cs-filter-toolbar">
              <div className="cs-filter-controls">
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
                    <Select
                      size="small"
                      className="cs-filter-select cs-filter-span-full"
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
                      placeholder="搜索路径或错误信息..."
                      value={logQuery}
                      onChange={setLogQuery}
                      showClear
                    />
                  </>
                )}
              </div>

              <Space spacing={8} style={isMobile ? { width: '100%', justifyContent: 'space-between' } : undefined}>
                <Text size="small" type="tertiary" className="cs-mono">
                  {logActionFilter === 'all'
                    ? `已加载 ${logs.length} / ${totalLogs}`
                    : `匹配 ${visibleLogs.length} / 已加载 ${logs.length}`}
                </Text>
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
              </Space>
            </div>

            {logsLoading && visibleLogs.length === 0 ? (
              showCardLayout ? (
                <ListSkeleton rows={5} />
              ) : (
                <TableSkeleton rows={5} />
              )
            ) : showCardLayout ? (
              visibleLogs.length === 0 ? (
                <EmptyState
                  variant={hasLogFilter ? 'noResult' : 'noContent'}
                  title={hasLogFilter ? '无符合条件的文件操作记录' : '暂无文件操作历史'}
                  description={
                    hasLogFilter
                      ? '请尝试调整筛选条件或清空搜索关键词'
                      : '同步任务执行后，每个文件的上传、下载与变更记录将展示于此'
                  }
                />
              ) : (
                <Spin spinning={logsLoading}>
                  <List
                    size="small"
                    split
                    dataSource={visibleLogs}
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

                              {record.error_msg &&
                                renderErrorPopover('传输错误详情', record.error_msg, {
                                  localPath: taskPathMap.get(record.task_id),
                                  relPath: record.rel_path,
                                })}

                              <div className="cs-mobile-card-row">
                                <Text size="small" type="tertiary" className="cs-mono" ellipsis>
                                  {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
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
                dataSource={visibleLogs}
                empty={
                  <EmptyState
                    variant={hasLogFilter ? 'noResult' : 'noContent'}
                    title={hasLogFilter ? '无符合条件的文件操作记录' : '暂无文件操作历史'}
                    description={
                      hasLogFilter
                        ? '请尝试调整筛选条件或清空搜索关键词'
                        : '同步任务执行后，每个文件的上传、下载与变更记录将展示于此'
                    }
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
        )}

        {/* Sub-view 2: Conflicts */}
        {subView === 'conflicts' && (
          <>
            <div className="cs-filter-toolbar">
              <Checkbox
                checked={onlyOpenConflicts}
                onChange={(e) => setOnlyOpenConflicts(Boolean(e.target.checked))}
              >
                仅显示待处理冲突
              </Checkbox>
              <Space spacing={10} wrap>
                <Text size="small" type="tertiary" className="cs-mono">
                  共 {conflicts.length} 条记录（待处理 {openConflictsCount} 条）
                </Text>
                {openConflictsCount > 0 && (
                  <Dropdown
                    trigger="click"
                    position="bottomRight"
                    render={
                      <Dropdown.Menu>
                        <Dropdown.Item
                          icon={<IconTick />}
                          disabled={ackingAll}
                          onClick={() => {
                            Modal.confirm({
                              title: `确认「${remote.name}」下的全部待处理冲突？`,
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
                      theme="borderless"
                      type="tertiary"
                      icon={<IconMore />}
                      loading={ackingAll}
                    >
                      批量
                    </Button>
                  </Dropdown>
                )}
              </Space>
            </div>

            {conflictsLoading && conflicts.length === 0 ? (
              showCardLayout ? (
                <ListSkeleton rows={4} />
              ) : (
                <TableSkeleton rows={4} />
              )
            ) : showCardLayout ? (
              conflicts.length === 0 ? (
                <EmptyState
                  variant="success"
                  title="此连接无同步冲突"
                  description={`本地目录与「${remote.name}」双端文件保持一致`}
                />
              ) : (
                <Spin spinning={conflictsLoading}>
                  <List
                    size="small"
                    split
                    dataSource={conflicts}
                    renderItem={(record) => (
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
                              源目录：{taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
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
                                  loading={resolvingId === record.id}
                                  onClick={() => void handleQuickAckConflict(record)}
                                >
                                  确认已知
                                </Button>
                              )}
                            </div>
                          </div>
                        }
                      />
                    )}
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
                    variant="success"
                    title="此连接无同步冲突"
                    description={`本地目录与「${remote.name}」双端文件保持一致`}
                  />
                }
              />
            )}
          </>
        )}

        {/* Sub-view 3: Sync Runs */}
        {subView === 'runs' && (
          <>
            <div className="cs-filter-toolbar">
              <Select
                size="small"
                className="cs-filter-select"
                value={runTaskFilter}
                onChange={(v) => setRunTaskFilter(String(v ?? 'all'))}
                optionList={taskOptions}
              />
              <Text size="small" type="tertiary" className="cs-mono">
                最近 {runs.length} 个执行批次
              </Text>
            </div>

            {runsLoading && runs.length === 0 ? (
              showCardLayout ? (
                <ListSkeleton rows={4} />
              ) : (
                <TableSkeleton rows={4} />
              )
            ) : showCardLayout ? (
              runs.length === 0 ? (
                <EmptyState
                  variant="noContent"
                  title="暂无执行批次记录"
                  description="触发手动同步、定时校验或实时监听同步后，每次运行的统计将记录于此"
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
                                  {taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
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

                              {record.error_summary &&
                                renderErrorPopover('批次异常摘要', record.error_summary, {
                                  localPath: taskPathMap.get(record.task_id),
                                })}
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
                    description="触发手动同步、定时校验或实时监听同步后，每次运行的统计将记录于此"
                  />
                }
              />
            )}
          </>
        )}

        {/* Sub-view 4: File versions */}
        {subView === 'versions' && (
          <>
            <div className="cs-filter-toolbar">
              <div className="cs-filter-controls">
                <Select
                  size="small"
                  className="cs-filter-select"
                  value={versionTaskFilter}
                  onChange={(v) => setVersionTaskFilter(String(v ?? 'all'))}
                  optionList={taskOptions}
                />
                <Select
                  size="small"
                  className="cs-filter-select-sm"
                  value={versionSideFilter}
                  onChange={(v) => setVersionSideFilter(String(v ?? 'all') as FileVersionSide | 'all')}
                  optionList={[
                    { value: 'all', label: '双端版本' },
                    { value: 'local', label: '本地版本' },
                    { value: 'remote', label: '云端版本' },
                  ]}
                />
                <Input
                  size="small"
                  className="cs-filter-search"
                  prefix={<IconSearch />}
                  placeholder="搜索文件路径..."
                  value={versionQuery}
                  onChange={setVersionQuery}
                  showClear
                />
              </div>
              <Text size="small" type="tertiary" className="cs-mono">
                已加载 {versions.length} / {versionTotal}
              </Text>
            </div>

            {versionsLoading && versions.length === 0 ? (
              <ListSkeleton rows={4} />
            ) : versions.length === 0 ? (
              <EmptyState
                variant="noContent"
                title="暂无文件版本"
                description="同步覆盖、删除或恢复文件前，旧内容会自动归档并显示在这里"
              />
            ) : (
              <Spin spinning={versionsLoading}>
                <List
                  size="small"
                  split
                  dataSource={versions}
                  renderItem={(record) => (
                    <List.Item
                      key={record.id}
                      className="cs-mobile-card-item"
                      main={
                        <div className="cs-mobile-card-body">
                          <div className="cs-mobile-card-row">
                            <Space spacing={6} wrap>
                              <Tag size="small" color={record.side === 'local' ? 'blue' : 'green'} type="light">
                                {record.side === 'local' ? '本地版本' : '云端版本'}
                              </Tag>
                              <Tag size="small" color="grey" type="light">
                                {ACTION_TYPE_TEXT[record.source_action] ?? (record.source_action || '归档')}
                              </Tag>
                            </Space>
                            <Text size="small" type="tertiary" className="cs-mono">
                              {formatTimestamp(record.captured_at)}
                            </Text>
                          </div>
                          <div className="cs-mobile-card-path" style={{ fontWeight: 500 }}>
                            {record.rel_path}
                          </div>
                          <Text size="small" type="tertiary" className="cs-mono">
                            {formatBytes(record.size)} · {record.hash_algo?.toUpperCase() || 'HASH'}{' '}
                            {record.hash ? record.hash.slice(0, 16) : '—'}
                          </Text>
                          <Text size="small" type="tertiary" className="cs-mono">
                            源目录：{taskPathMap.get(record.task_id) ?? record.task_id.slice(0, 8)}
                          </Text>
                          <div className="cs-mobile-card-actions">
                            <Dropdown
                              trigger="click"
                              position="bottomRight"
                              render={
                                <Dropdown.Menu>
                                  <Dropdown.Item onClick={() => void handleRestoreVersion(record, 'local')}>
                                    恢复到本地
                                  </Dropdown.Item>
                                  <Dropdown.Item onClick={() => void handleRestoreVersion(record, 'remote')}>
                                    恢复到云端
                                  </Dropdown.Item>
                                  <Dropdown.Item onClick={() => void handleRestoreVersion(record, 'both')}>
                                    恢复到双端
                                  </Dropdown.Item>
                                </Dropdown.Menu>
                              }
                            >
                              <Button
                                size="small"
                                theme="light"
                                type="primary"
                                loading={restoringVersionId === record.id}
                              >
                                恢复版本
                              </Button>
                            </Dropdown>
                          </div>
                        </div>
                      }
                    />
                  )}
                />
              </Spin>
            )}
            {versionHasMore && (
              <div style={{ display: 'flex', justifyContent: 'center', padding: 12 }}>
                <Button size="small" loading={versionsLoadingMore} onClick={() => void fetchMoreVersions()}>
                  加载更多
                </Button>
              </div>
            )}
          </>
        )}
      </Card>
    </div>
  );
}
