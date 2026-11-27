import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Badge,
  Button,
  Card,
  Checkbox,
  Empty,
  Input,
  Popover,
  Radio,
  RadioGroup,
  Select,
  Space,
  Table,
  Tag,
  Toast,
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
import { copyText } from '../../lib/clipboard';
import {
  ACTION_TYPE_TEXT,
  CONFLICT_TYPE_TEXT,
  TRIGGER_TYPE_TEXT,
} from '../../lib/cloudsync';
import {
  formatBytes,
  formatDuration,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';

const { Text } = Typography;

export interface ConnectionHistoryTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  onInspectConflict: (conflict: ConflictItem) => void;
  onConflictsChanged: () => void;
}

type HistorySubView = 'logs' | 'conflicts' | 'runs';

function csvEscape(val: string | number): string {
  const str = String(val ?? '');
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
  onInspectConflict,
  onConflictsChanged,
}: ConnectionHistoryTabProps) {
  const [subView, setSubView] = useState<HistorySubView>('logs');

  // Logs state
  const [logTaskFilter, setLogTaskFilter] = useState<string>('all');
  const [logActionFilter, setLogActionFilter] = useState<string>('all');
  const [logStatusFilter, setLogStatusFilter] = useState<string>('all');
  const [logQuery, setLogQuery] = useState<string>('');
  const [debouncedQuery, setDebouncedQuery] = useState<string>('');
  const [logs, setLogs] = useState<TransferLogItem[]>([]);
  const [totalLogs, setTotalLogs] = useState<number>(0);
  const [hasMoreLogs, setHasMoreLogs] = useState<boolean>(false);
  const [nextBeforeId, setNextBeforeId] = useState<number>(0);
  const [logsLoading, setLogsLoading] = useState<boolean>(false);
  const [logsLoadingMore, setLogsLoadingMore] = useState<boolean>(false);

  // Conflicts state
  const [onlyOpenConflicts, setOnlyOpenConflicts] = useState<boolean>(false);
  const [conflicts, setConflicts] = useState<ConflictItem[]>([]);
  const [conflictsLoading, setConflictsLoading] = useState<boolean>(false);
  const [resolvingId, setResolvingId] = useState<string | null>(null);

  // Runs state
  const [runTaskFilter, setRunTaskFilter] = useState<string>('all');
  const [runs, setRuns] = useState<SyncRunItem[]>([]);
  const [runsLoading, setRunsLoading] = useState<boolean>(false);

  // Reset filters when switching remote
  useEffect(() => {
    setLogTaskFilter('all');
    setLogActionFilter('all');
    setLogStatusFilter('all');
    setLogQuery('');
    setDebouncedQuery('');
    setRunTaskFilter('all');
  }, [remote.id]);

  // Debounce search query
  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedQuery(logQuery.trim());
    }, 300);
    return () => window.clearTimeout(timer);
  }, [logQuery]);

  const taskNameMap = useMemo(() => {
    const map = new Map<string, string>();
    tasks.forEach((t) => map.set(t.id, t.name));
    return map;
  }, [tasks]);

  const taskOptions = useMemo(
    () => [
      { value: 'all', label: '此连接全部任务' },
      ...tasks.map((t) => ({ value: t.id, label: t.name })),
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
    setLogsLoading(true);
    try {
      const res = await api.searchLogs({
        remote_id: remote.id,
        task_id: logTaskFilter,
        status: logStatusFilter,
        q: debouncedQuery || undefined,
        limit: 50,
      });
      setLogs(res.items ?? []);
      setTotalLogs(res.total ?? 0);
      setHasMoreLogs(Boolean(res.has_more));
      setNextBeforeId(res.next_before_id ?? 0);
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '加载文件操作历史失败');
    } finally {
      setLogsLoading(false);
    }
  }, [remote.id, logTaskFilter, logStatusFilter, debouncedQuery]);

  const fetchMoreLogs = async () => {
    if (!hasMoreLogs || nextBeforeId <= 0 || logsLoadingMore) return;
    setLogsLoadingMore(true);
    try {
      const res = await api.searchLogs({
        remote_id: remote.id,
        task_id: logTaskFilter,
        status: logStatusFilter,
        q: debouncedQuery || undefined,
        before_id: nextBeforeId,
        limit: 50,
      });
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
      Toast.error(err instanceof Error ? err.message : '加载更多记录失败');
    } finally {
      setLogsLoadingMore(false);
    }
  };

  // Fetch conflicts
  const fetchConflicts = useCallback(async () => {
    setConflictsLoading(true);
    try {
      const items = await api.listConflicts({
        remote_id: remote.id,
        status: onlyOpenConflicts ? 'open' : undefined,
      });
      setConflicts(Array.isArray(items) ? items : []);
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '加载同步冲突失败');
    } finally {
      setConflictsLoading(false);
    }
  }, [remote.id, onlyOpenConflicts]);

  // Fetch runs
  const fetchRuns = useCallback(async () => {
    setRunsLoading(true);
    try {
      const items = await api.listRuns({
        remote_id: remote.id,
        task_id: runTaskFilter !== 'all' ? runTaskFilter : undefined,
        limit: 50,
      });
      setRuns(Array.isArray(items) ? items : []);
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '加载执行批次失败');
    } finally {
      setRunsLoading(false);
    }
  }, [remote.id, runTaskFilter]);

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

  const visibleLogs = useMemo(() => {
    if (logActionFilter === 'all') return logs;
    return logs.filter((l) => l.action_type === logActionFilter);
  }, [logs, logActionFilter]);

  const openConflictsCount = useMemo(
    () => conflicts.filter((c) => c.status === 'open').length,
    [conflicts],
  );

  const handleCopyError = async (text: string) => {
    const ok = await copyText(text);
    if (ok) {
      Toast.success('已复制错误信息');
    } else {
      Toast.warning('复制失败，请手动选中复制');
    }
  };

  const handleExportCsv = () => {
    if (visibleLogs.length === 0) {
      Toast.warning('当前没有可导出的日志记录');
      return;
    }
    const headers = ['时间', '任务', '动作', '文件路径', '大小(Bytes)', '耗时(ms)', '状态', '错误信息'];
    const rows = visibleLogs.map((item) => [
      formatTimestamp(item.created_at),
      taskNameMap.get(item.task_id) ?? item.task_id,
      ACTION_TYPE_TEXT[item.action_type] ?? item.action_type,
      item.rel_path,
      item.bytes,
      item.duration_ms,
      getStatusTagMeta(item.status).label,
      item.error_msg || '',
    ]);
    const csvLines = [headers, ...rows].map((row) => row.map(csvEscape).join(',')).join('\r\n');
    const blob = new Blob([`\uFEFF${csvLines}`], { type: 'text/csv;charset=utf-8;' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    const safeName = remote.name.replace(/[^\w\u4e00-\u9fa5-]+/g, '_');
    a.download = `cloudsync-history-${safeName}.csv`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
    Toast.success(`已导出 ${visibleLogs.length} 条历史记录 CSV`);
  };

  const handleQuickAckConflict = async (conflict: ConflictItem) => {
    setResolvingId(conflict.id);
    try {
      await api.resolveConflict(conflict.id, 'acknowledge');
      Toast.success('已将该冲突标记为确认已知');
      await fetchConflicts();
      onConflictsChanged();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '操作失败');
    } finally {
      setResolvingId((prev) => (prev === conflict.id ? null : prev));
    }
  };

  const renderErrorPopover = (title: string, msg: string) => (
    <Popover
      trigger="click"
      position="bottomLeft"
      content={
        <div
          style={{
            maxWidth: 460,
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
        <Tooltip content="点击查看完整错误信息">
          <Text
            type="danger"
            size="small"
            ellipsis={{ showTooltip: false }}
            style={{ maxWidth: 320, textDecoration: 'underline', textDecorationStyle: 'dotted' }}
          >
            {msg}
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
      title: '任务',
      dataIndex: 'task_id',
      width: 132,
      render: (id: string) => (
        <Text size="small" ellipsis={{ showTooltip: true }} style={{ maxWidth: 120 }}>
          {taskNameMap.get(id) ?? id.slice(0, 8)}
        </Text>
      ),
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
      title: '文件路径',
      dataIndex: 'rel_path',
      render: (path: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
          <span className="cs-mono" style={{ wordBreak: 'break-all' }}>
            {path}
          </span>
          {record.error_msg && renderErrorPopover('传输错误详情', record.error_msg)}
        </div>
      ),
    },
    {
      title: '大小 / 耗时',
      dataIndex: 'bytes',
      width: 124,
      render: (bytes: number, record) => (
        <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
          {formatBytes(bytes)} · {record.duration_ms}ms
        </span>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 78,
      render: (status: string) => {
        if (status === 'ok' || status === 'success') {
          return (
            <Text size="small" type="secondary">
              成功
            </Text>
          );
        }
        if (status === 'failed' || status === 'error') {
          return (
            <Tag size="small" color="red" type="light">
              失败
            </Tag>
          );
        }
        return (
          <Tag size="small" color="grey" type="light">
            {getStatusTagMeta(status).label}
          </Tag>
        );
      },
    },
  ];

  const conflictColumns: ColumnProps<ConflictItem>[] = [
    {
      title: '冲突文件路径',
      dataIndex: 'rel_path',
      render: (path: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <span className="cs-mono" style={{ fontWeight: 500, wordBreak: 'break-all' }}>
            {path}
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
      title: '所属任务',
      dataIndex: 'task_id',
      width: 132,
      render: (id: string) => taskNameMap.get(id) ?? <span className="cs-mono">{id.slice(0, 8)}</span>,
    },
    {
      title: '冲突类型',
      dataIndex: 'conflict_type',
      width: 126,
      render: (type: string) => (
        <Tag size="small" color="grey" type="light">
          {CONFLICT_TYPE_TEXT[type] ?? type}
        </Tag>
      ),
    },
    {
      title: '发现时间',
      dataIndex: 'created_at',
      width: 150,
      render: (ts: number) => <span className="cs-mono">{formatTimestamp(ts)}</span>,
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 82,
      render: (status: string) => (
        <Tag size="small" color={status === 'open' ? 'amber' : 'grey'} type="light">
          {status === 'open' ? '待处理' : getStatusTagMeta(status).label}
        </Tag>
      ),
    },
    {
      title: '操作',
      dataIndex: 'id',
      width: 196,
      align: 'right',
      render: (_id: string, record) => (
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
              loading={resolvingId === record.id}
              onClick={() => void handleQuickAckConflict(record)}
            >
              确认已知
            </Button>
          )}
        </Space>
      ),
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
      title: '任务名称',
      dataIndex: 'task_id',
      width: 136,
      render: (id: string) => taskNameMap.get(id) ?? <span className="cs-mono">{id.slice(0, 8)}</span>,
    },
    {
      title: '触发方式',
      dataIndex: 'trigger_type',
      width: 96,
      render: (trigger: string) => (
        <Tag size="small" color="grey" type="light">
          {TRIGGER_TYPE_TEXT[trigger] ?? trigger}
        </Tag>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 96,
      render: (status: string) => {
        const isErr = status === 'failed' || status === 'error' || status === 'circuit_open';
        const isRun = status === 'running';
        const isWarn = status === 'partial';
        const dotClass = isErr ? 'error' : isRun ? 'syncing' : isWarn ? 'warn' : 'normal';
        return (
          <Space spacing={5}>
            <span className={`cs-dot ${dotClass}`} />
            <Text size="small" type={isErr ? 'danger' : 'secondary'}>
              {getStatusTagMeta(status).label}
            </Text>
          </Space>
        );
      },
    },
    {
      title: '耗时',
      dataIndex: 'finished_at',
      width: 84,
      render: (_val, record) => {
        const sec = computeRunDurationSec(record);
        return (
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
            {sec >= 0 ? formatDuration(sec) : '进行中'}
          </span>
        );
      },
    },
    {
      title: '变更统计',
      dataIndex: 'uploaded_cnt',
      render: (_val, r) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <Text size="small" className="cs-mono" type="secondary">
            ↑ {r.uploaded_cnt} · ↓ {r.downloaded_cnt} · 删 {r.deleted_cnt}
            {r.moved_cnt > 0 ? ` · 移 ${r.moved_cnt}` : ''}
            {r.conflict_cnt > 0 ? ` · 冲突 ${r.conflict_cnt}` : ''}
            {r.failed_cnt > 0 ? (
              <Text size="small" type="danger" className="cs-mono">
                {' '}
                · 错误 {r.failed_cnt}
              </Text>
            ) : null}
          </Text>
          {(r.bytes_up > 0 || r.bytes_down > 0) && (
            <Text size="small" type="tertiary" className="cs-mono">
              流量 ↑ {formatBytes(r.bytes_up)} / ↓ {formatBytes(r.bytes_down)}
            </Text>
          )}
        </div>
      ),
    },
    {
      title: '异常信息',
      dataIndex: 'error_summary',
      width: 210,
      render: (msg: string) =>
        msg ? (
          renderErrorPopover('批次异常摘要', msg)
        ) : (
          <Text size="small" type="tertiary">
            —
          </Text>
        ),
    },
  ];

  return (
    <div className="cs-stack">
      <Card bodyStyle={{ padding: 0 }}>
        {/* Sub-view Switcher Header */}
        <div
          style={{
            padding: '10px 14px',
            borderBottom: '1px solid var(--semi-color-border)',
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
            <Radio value="logs">文件操作历史</Radio>
            <Radio value="conflicts">
              <Space spacing={5}>
                <span>同步冲突</span>
                {openConflictsCount > 0 && <Badge count={openConflictsCount} type="danger" />}
              </Space>
            </Radio>
            <Radio value="runs">执行批次</Radio>
          </RadioGroup>

          <Button
            size="small"
            theme="borderless"
            type="tertiary"
            icon={<IconRefresh />}
            loading={
              subView === 'logs'
                ? logsLoading
                : subView === 'conflicts'
                  ? conflictsLoading
                  : runsLoading
            }
            onClick={() => {
              if (subView === 'logs') void fetchLogsFirstPage();
              else if (subView === 'conflicts') void fetchConflicts();
              else void fetchRuns();
            }}
          >
            刷新
          </Button>
        </div>

        {/* Sub-view 1: File Action History */}
        {subView === 'logs' && (
          <>
            <div
              style={{
                padding: '8px 14px',
                borderBottom: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-fill-0)',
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
                  style={{ width: 164 }}
                  value={logTaskFilter}
                  onChange={(v) => setLogTaskFilter(String(v ?? 'all'))}
                  optionList={taskOptions}
                />
                <Select
                  size="small"
                  style={{ width: 118 }}
                  value={logActionFilter}
                  onChange={(v) => setLogActionFilter(String(v ?? 'all'))}
                  optionList={actionOptions}
                />
                <Select
                  size="small"
                  style={{ width: 110 }}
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
                  prefix={<IconSearch />}
                  placeholder="搜索路径或错误信息..."
                  value={logQuery}
                  onChange={setLogQuery}
                  showClear
                  style={{ width: 220 }}
                />
              </Space>

              <Space spacing={8}>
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
                  onClick={handleExportCsv}
                >
                  导出 CSV
                </Button>
              </Space>
            </div>

            <Table
              size="small"
              rowKey="id"
              loading={logsLoading}
              pagination={false}
              columns={logColumns}
              dataSource={visibleLogs}
              empty={<Empty style={{ padding: '30px 0' }} description="无符合条件的文件操作记录" />}
            />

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
            <div
              style={{
                padding: '8px 14px',
                borderBottom: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-fill-0)',
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Checkbox
                checked={onlyOpenConflicts}
                onChange={(e) => setOnlyOpenConflicts(Boolean(e.target.checked))}
              >
                <Text size="small">仅显示待处理冲突</Text>
              </Checkbox>
              <Text size="small" type="tertiary" className="cs-mono">
                共 {conflicts.length} 条记录（待处理 {openConflictsCount} 条）
              </Text>
            </div>

            <Table
              size="small"
              rowKey="id"
              loading={conflictsLoading}
              pagination={false}
              columns={conflictColumns}
              dataSource={conflicts}
              empty={
                <Empty
                  style={{ padding: '36px 0' }}
                  title="此连接无同步冲突"
                  description={`本地目录与「${remote.name}」双端文件保持一致`}
                />
              }
            />
          </>
        )}

        {/* Sub-view 3: Sync Runs */}
        {subView === 'runs' && (
          <>
            <div
              style={{
                padding: '8px 14px',
                borderBottom: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-fill-0)',
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Select
                size="small"
                style={{ width: 170 }}
                value={runTaskFilter}
                onChange={(v) => setRunTaskFilter(String(v ?? 'all'))}
                optionList={taskOptions}
              />
              <Text size="small" type="tertiary" className="cs-mono">
                最近 {runs.length} 个执行批次
              </Text>
            </div>

            <Table
              size="small"
              rowKey="id"
              loading={runsLoading}
              pagination={false}
              columns={runColumns}
              dataSource={runs}
              empty={<Empty style={{ padding: '36px 0' }} description="此连接尚无执行批次记录" />}
            />
          </>
        )}
      </Card>
    </div>
  );
}
