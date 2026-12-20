import { useEffect, useMemo, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Banner, Button, Input, Select, SideSheet, Space, Spin, Typography } from '@douyinfe/semi-ui';
import { taskPlansApi, type DryRunResult } from '../../lib/taskPlansApi';
import { formatBytes, formatTimestamp } from '../../lib/format';
import { notify } from '../../lib/notify';
import { useDebouncedValue } from '../../lib/useDebouncedValue';

const { Text } = Typography;
const operations: Record<string, string> = {
  upload: '上传', download: '下载', mkdir_local: '新建本地目录', mkdir_remote: '新建云端目录',
  move_local: '本地移动', move_remote: '云端移动', delete_local: '删除本地', delete_remote: '删除云端',
  trash_local: '移至本地回收站', conflict_keep_both: '保留冲突副本', conflict: '冲突', skip: '跳过',
};
const directions: Record<string, string> = { to_local: '到本地', to_remote: '到云端', local: '本地', remote: '云端', both: '双端' };
const destinations: Record<string, string> = { permanent_local: '永久删除', local_trash: '本地回收站', provider_delete: '由云盘处理' };
const options = (labels: Record<string, string>, all: string) => [
  { value: '', label: all }, ...Object.entries(labels).map(([value, label]) => ({ value, label })),
];
const OPERATION_OPTIONS = options(operations, '全部操作');
const DIRECTION_OPTIONS = options(directions, '全部方向');

interface Props {
  taskId: string;
  planId?: string;
  title: string;
  paths?: string;
  reason?: string;
  dryRun?: boolean;
  approving?: boolean;
  onApprove?: () => void;
  onRecheck?: () => void;
  onClose: () => void;
  onDiscarded?: () => void;
}

export default function TaskPlanModal({ taskId, planId, title, paths, reason, dryRun, approving, onApprove, onRecheck, onClose, onDiscarded }: Props) {
  const [preview, setPreview] = useState<DryRunResult>();
  const [scanning, setScanning] = useState(Boolean(dryRun));
  const [scanError, setScanError] = useState('');
  const [operation, setOperation] = useState('');
  const [direction, setDirection] = useState('');
  const [directory, setDirectory] = useState('');
  const [query, setQuery] = useState('');
  const debouncedQuery = useDebouncedValue(query.trim(), 300);
  const [offset, setOffset] = useState(0);
  const [discarding, setDiscarding] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const mountedRef = useRef(true);
  const previewAbortRef = useRef<AbortController | null>(null);
  const id = planId ?? preview?.plan_id;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      previewAbortRef.current?.abort();
    };
  }, []);

  useEffect(() => {
    if (!dryRun) return;
    const controller = new AbortController();
    previewAbortRef.current = controller;
    setScanning(true);
    setScanError('');
    taskPlansApi.preview(taskId, controller.signal).then((result) => {
      if (!controller.signal.aborted && mountedRef.current) setPreview(result);
    }).catch((error: Error) => {
      if (!controller.signal.aborted && mountedRef.current) setScanError(error.message);
    }).finally(() => {
      if (previewAbortRef.current === controller) previewAbortRef.current = null;
      if (!controller.signal.aborted && mountedRef.current) setScanning(false);
    });
    return () => {
      controller.abort();
      if (previewAbortRef.current === controller) previewAbortRef.current = null;
    };
  }, [dryRun, taskId]);

  useEffect(() => {
    setOffset(0);
  }, [debouncedQuery]);

  const filters = useMemo(
    () => new URLSearchParams({ operation, direction, directory, q: debouncedQuery }),
    [operation, direction, directory, debouncedQuery],
  );
  const plan = useQuery({
    queryKey: ['task-plan', taskId, id, filters.toString(), offset],
    queryFn: ({ signal }) => taskPlansApi.page(taskId, id!, new URLSearchParams({ ...Object.fromEntries(filters), offset: String(offset), limit: '50' }), signal),
    enabled: Boolean(id), retry: false,
  });
  const summary = plan.data?.summary ?? preview?.summary;
  const closePreview = () => {
    previewAbortRef.current?.abort();
    if (dryRun && id) void taskPlansApi.discard(taskId, id).catch(() => undefined);
    onClose();
  };
  const discard = async () => {
    if (!id) return;
    setDiscarding(true);
    try {
      await taskPlansApi.discard(taskId, id);
      if (!mountedRef.current) return;
      onDiscarded?.();
      onClose();
    } catch (error) {
      if (mountedRef.current) {
        notify.error(error instanceof Error ? error.message : '取消计划失败');
      }
    } finally {
      if (mountedRef.current) setDiscarding(false);
    }
  };
  return (
    <SideSheet
      visible
      title={title}
      placement="right"
      width="min(760px, 100vw)"
      className="cs-app-drawer"
      maskClosable={false}
      onCancel={closePreview}
      footer={
        <div className="cs-modal-footer">
          {confirming && onApprove ? (
            <>
              <Text type="danger">将执行完整计划，包括筛选隐藏的项目。清单变化时需重新批准。</Text>
              <Space>
                <Button type="danger" theme="solid" onClick={onApprove} loading={approving} disabled={!plan.data || plan.isError}>确认执行</Button>
                <Button onClick={() => setConfirming(false)} disabled={approving}>返回核对</Button>
              </Space>
            </>
          ) : (
            <>
              {onApprove && <Button theme="borderless" type="warning" onClick={() => void discard()} loading={discarding} disabled={approving}>废弃计划</Button>}
              <Space wrap>
                <Button onClick={closePreview}>{scanning ? '取消扫描' : '关闭'}</Button>
                {onRecheck && <Button theme={planId ? 'light' : 'solid'} onClick={onRecheck} loading={approving} disabled={discarding}>重新检查计划</Button>}
                {onApprove && <Button type="danger" theme="solid" onClick={() => setConfirming(true)} disabled={!plan.data || plan.isError || discarding || approving}>批准执行</Button>}
              </Space>
            </>
          )}
        </div>
      }
    >
      <div className="cs-stack">
        {paths && <Text strong style={{ overflowWrap: 'anywhere' }}>{paths}</Text>}
        {dryRun && <Text type="secondary">试运行只读取同步目录，镜像内容核对可能消耗远端流量。</Text>}
        {reason && <Text>{reason}</Text>}
        {onRecheck && !planId && <Banner type="warning" closeIcon={null}
          description="暂无可确认的计划。重新检查会再次运行任务，若仍需确认，请在任务列表查看新计划。" />}
        {scanning && <Spin tip="正在扫描两端目录" />}
        {scanError && <Banner type="danger" description={scanError} closeIcon={null} />}
        {preview && <Text>扫描 {preview.files_scanned} 个条目{preview.scan_complete ? '' : ' · 扫描不完整'}</Text>}
        {preview?.scan_warning && <Banner type="warning" description={preview.scan_warning} closeIcon={null} />}
        {preview?.circuit_reason && <Text>{preview.circuit_reason}</Text>}
        {summary && <Space wrap>
          <Text>传输 {summary.transfer_files} 项 · 覆盖 {summary.overwrite_files} 项 · {formatBytes(summary.transfer_bytes)} 已知{summary.unknown_transfers > 0 && `，另有 ${summary.unknown_transfers} 项大小未知`}</Text>
          <Text>清理 {summary.delete_files} 个文件、{summary.delete_dirs} 个目录 · {formatBytes(summary.cleanup_bytes)} 已知{summary.unknown_cleanup > 0 && `，另有 ${summary.unknown_cleanup} 项大小未知`}</Text>
        </Space>}
        {id && <>
          <Space wrap>
            <Input aria-label="搜索路径" placeholder="搜索路径" value={query} onChange={(value) => { setQuery(value); setOffset(0); }} />
            <Select aria-label="操作" value={operation} optionList={OPERATION_OPTIONS} onChange={(value) => { setOperation(String(value)); setOffset(0); }} />
            <Select aria-label="方向" value={direction} optionList={DIRECTION_OPTIONS} onChange={(value) => { setDirection(String(value)); setOffset(0); }} />
            <a
              href={taskPlansApi.csvURL(taskId, id, filters)}
              download
              className="semi-button semi-button-primary semi-button-light"
              style={{ textDecoration: 'none' }}
            >
              <span className="semi-button-content">导出 CSV</span>
            </a>
          </Space>
          {(directory || Boolean(plan.data?.directories?.length)) && <Space wrap>
            <Text>目录汇总</Text>
            {directory ? <Button size="small" onClick={() => { setDirectory(''); setOffset(0); }}>{directory} ×</Button> :
              plan.data?.directories?.slice(0, 12).map(({ path, count }) => <Button key={path} size="small" onClick={() => { setDirectory(path); setOffset(0); }}>{path} · {count}</Button>)}
          </Space>}
          {plan.isFetching && <Spin />}
          {plan.error && <Banner type="warning" description={plan.error.message} closeIcon={null} />}
          {plan.data && <>
            <Text type="secondary">{plan.data.total} 条匹配 · {formatTimestamp(plan.data.created_at)}</Text>
            <div>
              {plan.data.items.map((item, index) => <div key={`${item.path}:${index}`} style={{ padding: '6px 0', overflowWrap: 'anywhere' }}>
                <Text>{operations[item.operation] ?? item.operation}{item.overwrite ? '（覆盖）' : ''} · {directions[item.direction] ?? item.direction} · {item.path}{item.entry_type === 'dir' ? '/' : ''}</Text>
                {item.target_path && <Text> → {item.target_path}</Text>}
                {item.destination && <Text> · {destinations[item.destination] ?? item.destination}</Text>}
                {item.entry_type === 'file' && <Text> · {item.size_known ? formatBytes(item.size) : '大小未知'}</Text>}
                {item.reason && <div><Text type="tertiary">{item.reason}</Text></div>}
              </div>)}
            </div>
            <Space>
              <Button size="small" disabled={!offset} onClick={() => setOffset(Math.max(0, offset - 50))}>上一页</Button>
              <Button size="small" disabled={!plan.data.has_more} onClick={() => setOffset(plan.data?.next_offset ?? offset)}>下一页</Button>
            </Space>
          </>}
        </>}
      </div>
    </SideSheet>
  );
}
