import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Input,
  List,
  Select,
  SideSheet,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import { IconPlay, IconRefresh, IconSearch } from '@douyinfe/semi-icons';
import {
  api,
  type AuditFileItem,
  type AuditItemStatus,
  type SyncTaskItem,
} from '../../lib/api';
import { formatBytes, formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import { EmptyState, ListSkeleton, TableSkeleton } from '../SemiFeedback';

const { Text } = Typography;
const PAGE_SIZE = 50;

const STATUS_META: Record<AuditItemStatus, { label: string; color: 'green' | 'red' | 'amber' | 'grey' }> = {
  match: { label: '一致', color: 'green' },
  mismatch: { label: '不一致', color: 'red' },
  unverifiable: { label: '无法校验', color: 'amber' },
  skipped: { label: '已跳过', color: 'grey' },
  error: { label: '校验失败', color: 'red' },
};

const RUN_STATUS_LABELS: Record<string, string> = {
  running: '校验中',
  success: '已完成',
  partial: '部分异常',
  failed: '失败',
  cancelled: '已取消',
};

const RUN_MODE_LABELS: Record<string, string> = {
  full: '全量哈希校验',
  hashless_sample: '无哈希抽样审计',
};

function shortHash(value: string): string {
  if (!value) return '—';
  return value.length <= 16 ? value : `${value.slice(0, 12)}…`;
}

function HashCell({ algo, hash }: { algo?: string; hash?: string }) {
  if (!hash) return <Text type="tertiary">—</Text>;
  return (
    <Tooltip content={`${algo || 'hash'}: ${hash}`}>
      <span className="cs-mono" style={{ fontSize: 12 }}>
        {shortHash(hash)}
      </span>
    </Tooltip>
  );
}

export interface AuditHistoryModalProps {
  visible: boolean;
  task: SyncTaskItem | null;
  onClose: () => void;
  onChanged?: () => void;
}

export default function AuditHistoryModal({
  visible,
  task,
  onClose,
  onChanged,
}: AuditHistoryModalProps) {
  const { isMobile } = useViewport();
  const queryClient = useQueryClient();
  const [selectedRunId, setSelectedRunId] = useState<string>('');
  const [statusFilter, setStatusFilter] = useState<AuditItemStatus | 'all'>('all');
  const [queryInput, setQueryInput] = useState('');
  const [appliedQuery, setAppliedQuery] = useState('');
  const [offset, setOffset] = useState(0);

  const currentTaskIdRef = useRef<string | null>(visible ? (task?.id ?? null) : null);
  currentTaskIdRef.current = visible ? (task?.id ?? null) : null;
  const prevRunSnapshotRef = useRef<{ id?: string; status?: string; processed?: number }>({});

  const runsQuery = useQuery({
    queryKey: ['audits', task?.id],
    queryFn: () => api.listTaskAudits(task!.id, 50),
    enabled: visible && Boolean(task?.id),
    refetchInterval: visible ? 3000 : false,
  });
  const runs = runsQuery.data ?? [];

  useEffect(() => {
    if (!visible) return;
    setSelectedRunId('');
    setOffset(0);
    setStatusFilter('all');
    setQueryInput('');
    setAppliedQuery('');
  }, [visible, task?.id]);

  useEffect(() => {
    if (runs.length === 0) {
      setSelectedRunId('');
      return;
    }
    setSelectedRunId((prev) => (prev && runs.some((run) => run.id === prev) ? prev : runs[0].id));
  }, [runs]);

  const selectedRun = useMemo(
    () => runs.find((run) => run.id === selectedRunId) ?? runs[0] ?? null,
    [runs, selectedRunId],
  );
  const selectedRunIdValue = selectedRun?.id;
  const selectedRunStatus = selectedRun?.status;
  const selectedRunProcessed = selectedRun?.processed_files;

  useEffect(() => {
    setOffset(0);
  }, [selectedRunId, statusFilter, appliedQuery]);

  const itemsQuery = useQuery({
    queryKey: ['audit-items', selectedRun?.id, statusFilter, appliedQuery, offset],
    queryFn: () =>
      api.listAuditItems(selectedRun!.id, {
        status: statusFilter,
        q: appliedQuery,
        limit: PAGE_SIZE,
        offset,
      }),
    enabled: visible && Boolean(selectedRun?.id),
    refetchInterval: visible && selectedRunStatus === 'running' ? 3000 : false,
  });

  useEffect(() => {
    const prev = prevRunSnapshotRef.current;
    prevRunSnapshotRef.current = {
      id: selectedRunIdValue,
      status: selectedRunStatus,
      processed: selectedRunProcessed,
    };
    if (!visible || !selectedRunIdValue) return;
    if (
      prev.id === selectedRunIdValue &&
      (prev.status !== selectedRunStatus || prev.processed !== selectedRunProcessed)
    ) {
      void queryClient.invalidateQueries({ queryKey: ['audit-items', selectedRunIdValue] });
    }
  }, [visible, selectedRunIdValue, selectedRunStatus, selectedRunProcessed, queryClient]);

  const startMutation = useMutation({
    mutationFn: ({ taskId }: { taskId: string; localPath: string }) => api.startTaskAudit(taskId),
    onSuccess: (run, variables) => {
      notify.success(`已开始哈希校验：${variables.localPath}`);
      if (currentTaskIdRef.current === variables.taskId) {
        setSelectedRunId(run.id);
      }
      void queryClient.invalidateQueries({ queryKey: ['audits', variables.taskId] });
      void queryClient.invalidateQueries({ queryKey: ['tasks'] });
      onChanged?.();
    },
    onError: (err) => notify.error(err instanceof Error ? err.message : '启动哈希校验失败'),
  });

  const cancelMutation = useMutation({
    mutationFn: ({ taskId }: { taskId: string; localPath: string }) => api.cancelTaskAudit(taskId),
    onSuccess: (_data, variables) => {
      notify.info('已请求取消哈希校验');
      void queryClient.invalidateQueries({ queryKey: ['audits', variables.taskId] });
      void queryClient.invalidateQueries({ queryKey: ['tasks'] });
      onChanged?.();
    },
    onError: (err) => notify.error(err instanceof Error ? err.message : '取消哈希校验失败'),
  });

  const runOptions = runs.map((run) => ({
    value: run.id,
    label: `${formatTimestamp(run.started_at)} · ${
      RUN_MODE_LABELS[run.audit_mode] ?? run.audit_mode ?? '全量哈希校验'
    } · ${RUN_STATUS_LABELS[run.status] ?? run.status} · ${run.mismatch_files} 个不一致`,
  }));

  const page = itemsQuery.data;
  const items = page?.items ?? [];
  const total = page?.total ?? 0;
  const canPrev = offset > 0;
  const canNext = offset + PAGE_SIZE < total;

  const columns: ColumnProps<AuditFileItem>[] = [
    {
      title: '文件',
      dataIndex: 'rel_path',
      render: (_value, record) => (
        <Text className="cs-mono" size="small" ellipsis={{ showTooltip: true }} style={{ maxWidth: 280 }}>
          {record.rel_path}
        </Text>
      ),
    },
    {
      title: '结果',
      dataIndex: 'status',
      width: 100,
      render: (status: AuditItemStatus) => {
        const meta = STATUS_META[status] ?? { label: status, color: 'grey' as const };
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
    {
      title: '本地哈希',
      dataIndex: 'local_hash',
      width: 140,
      render: (_value, record) => <HashCell algo={record.local_hash_algo} hash={record.local_hash} />,
    },
    {
      title: '远端哈希 / ETag',
      dataIndex: 'remote_hash',
      width: 150,
      render: (_value, record) =>
        record.remote_hash ? (
          <HashCell algo={record.remote_hash_algo} hash={record.remote_hash} />
        ) : (
          <HashCell algo="etag" hash={record.remote_etag} />
        ),
    },
    {
      title: '说明',
      dataIndex: 'reason',
      render: (reason: string) => (
        <Text size="small" type={reason ? 'secondary' : 'tertiary'} ellipsis={{ showTooltip: true }} style={{ maxWidth: 260 }}>
          {reason || '—'}
        </Text>
      ),
    },
  ];

  const renderMobileItem = (item: AuditFileItem) => {
    const meta = STATUS_META[item.status] ?? { label: item.status, color: 'grey' as const };
    return (
      <List.Item
        key={item.id}
        main={
          <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0 }}>
            <Text className="cs-mono" size="small" ellipsis={{ showTooltip: true }} style={{ display: 'block' }}>
              {item.rel_path}
            </Text>
            <Space spacing={6} wrap>
              <Tag size="small" color={meta.color} type="light">
                {meta.label}
              </Tag>
              <Text size="small" type="tertiary">
                {formatBytes(item.size)}
              </Text>
            </Space>
            {item.reason && (
              <Text size="small" type="secondary">
                {item.reason}
              </Text>
            )}
          </div>
        }
      />
    );
  };

  const summary = selectedRun;
  const mismatchTone = summary && summary.mismatch_files > 0 ? 'danger' : 'info';

  return (
    <SideSheet
      title="哈希校验历史"
      visible={visible}
      width={isMobile ? '100%' : 760}
      onCancel={onClose}
      footer={null}
    >
      <div style={{ display: 'flex', flexDirection: 'column', gap: 12, paddingBottom: 24 }}>
        <Space wrap spacing={8}>
          <Button
            theme="solid"
            type="primary"
            icon={<IconPlay />}
            loading={startMutation.isPending}
            disabled={!task || startMutation.isPending || selectedRun?.status === 'running' || Boolean(task?.audit_running)}
            onClick={() => {
              if (!task) return;
              startMutation.mutate({ taskId: task.id, localPath: task.local_path });
            }}
          >
            开始哈希校验
          </Button>
          <Button
            theme="light"
            type="warning"
            loading={cancelMutation.isPending}
            disabled={!task || cancelMutation.isPending || selectedRun?.status !== 'running'}
            onClick={() => {
              if (!task) return;
              cancelMutation.mutate({ taskId: task.id, localPath: task.local_path });
            }}
          >
            取消校验
          </Button>
          <Button
            icon={<IconRefresh />}
            loading={runsQuery.isFetching || itemsQuery.isFetching}
            onClick={() => {
              void runsQuery.refetch();
              if (selectedRun?.id) void itemsQuery.refetch();
            }}
          >
            刷新
          </Button>
        </Space>

        {runs.length > 0 ? (
          <Select
            aria-label="选择校验批次"
            style={{ width: '100%' }}
            value={selectedRun?.id}
            optionList={runOptions}
            onChange={(value) => setSelectedRunId(String(value))}
          />
        ) : (
          <Banner
            type="info"
            closeIcon={null}
            description="尚未执行哈希校验。全量哈希会读取本地所有文件内容，耗时较长，建议在空闲时段运行。"
          />
        )}

        {summary && (
          <div
            style={{
              border: '1px solid var(--semi-color-border)',
              borderRadius: 8,
              padding: 12,
              display: 'flex',
              flexDirection: 'column',
              gap: 8,
            }}
          >
            <Space wrap spacing={6}>
              <Tag size="small" color={summary.status === 'success' ? 'green' : summary.status === 'running' ? 'blue' : 'amber'} type="light">
                {RUN_STATUS_LABELS[summary.status] ?? summary.status}
              </Tag>
              <Tag size="small" color="blue" type="light">
                {RUN_MODE_LABELS[summary.audit_mode] ?? summary.audit_mode ?? '全量哈希校验'}
              </Tag>
              <Text size="small" type="tertiary">
                {formatTimestamp(summary.started_at)} 开始
                {summary.finished_at ? ` · ${formatTimestamp(summary.finished_at)} 结束` : ''}
              </Text>
            </Space>
            <Space wrap spacing={6}>
              <Tag size="small" color="grey" type="light">
                共 {summary.total_files}
              </Tag>
              <Tag size="small" color="green" type="light">
                一致 {summary.matched_files}
              </Tag>
              <Tag size="small" color="red" type="light">
                不一致 {summary.mismatch_files}
              </Tag>
              <Tag size="small" color="amber" type="light">
                无法校验 {summary.unverifiable_files}
              </Tag>
              <Tag size="small" color="grey" type="light">
                跳过 {summary.skipped_files}
              </Tag>
              <Tag size="small" color="red" type="light">
                失败 {summary.error_files}
              </Tag>
              {summary.audit_mode === 'hashless_sample' && (
                <>
                  <Tag size="small" color="grey" type="light">
                    候选 {summary.candidate_files ?? 0} · 抽样 {summary.sample_percent ?? 0}%
                  </Tag>
                  <Tag size="small" color="red" type="light">
                    冲突 {summary.conflict_files ?? 0}
                  </Tag>
                  <Tag size="small" color="blue" type="light">
                    回读 {formatBytes(summary.read_bytes ?? 0)} / {formatBytes(summary.read_budget_bytes ?? 0)}
                  </Tag>
                  {Boolean(summary.budget_skipped_files) && (
                    <Tag size="small" color="amber" type="light">预算不足 · {summary.budget_skipped_files} 项未检查</Tag>
                  )}
                </>
              )}
            </Space>
            {summary.local_hash_algo && (
              <Text size="small" type="tertiary">
                本地哈希算法：{summary.local_hash_algo}
              </Text>
            )}
            {summary.error_summary && (
              <Banner type={mismatchTone} closeIcon={null} description={summary.error_summary} />
            )}
            {summary.incomplete && !summary.error_summary && (
              <Banner type="warning" closeIcon={null} description="审计记录写入失败，结果不完整" />
            )}
          </div>
        )}

        {summary && (
          <>
            <Space wrap spacing={8}>
              <Select
                aria-label="按校验结果筛选"
                style={{ width: isMobile ? '100%' : 160 }}
                value={statusFilter}
                optionList={[
                  { value: 'all', label: '全部结果' },
                  { value: 'mismatch', label: '不一致' },
                  { value: 'unverifiable', label: '无法校验' },
                  { value: 'skipped', label: '已跳过' },
                  { value: 'error', label: '校验失败' },
                  { value: 'match', label: '一致' },
                ]}
                onChange={(value) => setStatusFilter(value as AuditItemStatus | 'all')}
              />
              <Input
                aria-label="按路径筛选"
                style={{ width: isMobile ? '100%' : 260 }}
                value={queryInput}
                prefix={<IconSearch />}
                placeholder="按文件路径筛选"
                onChange={setQueryInput}
                onEnterPress={() => {
                  setAppliedQuery(queryInput.trim());
                  setOffset(0);
                }}
                showClear
              />
              <Button
                onClick={() => {
                  setAppliedQuery(queryInput.trim());
                  setOffset(0);
                }}
              >
                查询
              </Button>
            </Space>

            {itemsQuery.isLoading ? (
              isMobile ? <ListSkeleton rows={4} /> : <TableSkeleton rows={5} />
            ) : items.length === 0 ? (
              <EmptyState title="没有匹配的校验结果" description="可以调整结果类型或路径筛选条件。" />
            ) : isMobile ? (
              <List dataSource={items} renderItem={renderMobileItem} />
            ) : (
              <Table
                rowKey="id"
                columns={columns}
                dataSource={items}
                pagination={false}
                size="small"
                scroll={{ x: 760 }}
              />
            )}

            <Space spacing={8} style={{ justifyContent: 'flex-end' }}>
              <Text size="small" type="tertiary">
                {total === 0 ? '0 项' : `${offset + 1}-${Math.min(offset + PAGE_SIZE, total)} / ${total}`}
              </Text>
              <Button size="small" disabled={!canPrev} onClick={() => setOffset((prev) => Math.max(0, prev - PAGE_SIZE))}>
                上一页
              </Button>
              <Button size="small" disabled={!canNext} onClick={() => setOffset((prev) => prev + PAGE_SIZE)}>
                下一页
              </Button>
            </Space>
          </>
        )}
      </div>
    </SideSheet>
  );
}
