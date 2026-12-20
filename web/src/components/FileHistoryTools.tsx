import { useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Banner, Button, Checkbox, Input, Modal, Select, Space, Spin, Typography } from '@douyinfe/semi-ui';
import type { SyncTaskItem, TransferLogItem } from '../lib/api';
import { ACTION_TYPE_TEXT } from '../lib/cloudsync';
import { formatBytes, formatTimestamp } from '../lib/format';
import { notify } from '../lib/notify';
import { taskPlansApi } from '../lib/taskPlansApi';

const { Text } = Typography;
const labels: Record<string, string> = {
  not_scanned: '无扫描记录', synced: '已同步', pending: '待处理', missing: '扫描记录中缺失（忽略删除）', ignored: '已过滤', failed: '失败', moved: '已移动', removed: '已删除',
};
const isTransferLog = (log: TransferLogItem) => log.action_type === 'upload' || log.action_type === 'download';
const canRetry = (log: TransferLogItem) => (log.status === 'failed' || log.status === 'error') && isTransferLog(log);

interface Props {
  tasks: SyncTaskItem[];
  logs: TransferLogItem[];
  onRetried: () => void;
}

export default function FileHistoryTools({ tasks, logs, onRetried }: Props) {
  const [view, setView] = useState<'status' | 'retry'>();
  const [taskId, setTaskId] = useState('');
  const [path, setPath] = useState('');
  const [search, setSearch] = useState<{ task: string; path: string }>();
  const [chosen, setChosen] = useState<number[]>([]);
  const [sending, setSending] = useState(false);

  const taskIdSet = useMemo(() => new Set(tasks.map((task) => task.id)), [tasks]);

  // Only newer upload/download logs supersede prior failures for the same task+path.
  const retryableLogs = useMemo(() => {
    const latestByKey = new Map<string, TransferLogItem>();
    for (const log of logs) {
      if (!taskIdSet.has(log.task_id) || !isTransferLog(log)) continue;
      const key = `${log.task_id}\0${log.rel_path}`;
      const prev = latestByKey.get(key);
      if (
        !prev ||
        log.created_at > prev.created_at ||
        (log.created_at === prev.created_at && log.id > prev.id)
      ) {
        latestByKey.set(key, log);
      }
    }
    return Array.from(latestByKey.values())
      .filter(canRetry)
      .sort((a, b) => b.created_at - a.created_at || b.id - a.id);
  }, [logs, taskIdSet]);

  const candidates = useMemo(
    () => retryableLogs.filter((log) => log.task_id === taskId),
    [retryableLogs, taskId],
  );
  const candidateIdSet = useMemo(() => new Set(candidates.map((log) => log.id)), [candidates]);
  const validChosenSet = useMemo(() => {
    const set = new Set<number>();
    for (const id of chosen) {
      if (candidateIdSet.has(id)) set.add(id);
    }
    return set;
  }, [chosen, candidateIdSet]);
  const validChosen = useMemo(() => Array.from(validChosenSet), [validChosenSet]);

  const options = useMemo(
    () => tasks.map((task) => ({ value: task.id, label: `${task.local_path} → ${task.remote_path}` })),
    [tasks],
  );

  const trimmedPath = path.trim();
  const status = useQuery({
    queryKey: ['file-history-status', search],
    queryFn: ({ signal }) => taskPlansApi.fileStatus(search!.task, search!.path, signal),
    enabled: view === 'status' && Boolean(search), retry: false, staleTime: 0,
  });
  const open = (next: 'status' | 'retry') => {
    const failed = retryableLogs[0];
    setTaskId(next === 'retry' ? failed?.task_id ?? tasks[0]?.id ?? '' : tasks.length === 1 ? tasks[0].id : '');
    setChosen([]);
    setSearch(undefined);
    setPath('');
    setView(next);
  };
  const retry = async () => {
    setSending(true);
    try {
      const result = await taskPlansApi.retry(taskId, validChosen);
      notify.success(result.status === 'queued' ? '文件重试已排队' : '正在复核所选文件');
      onRetried();
      setView(undefined);
    } catch (error) {
      notify.error(error instanceof Error ? error.message : '文件重试失败');
    } finally {
      setSending(false);
    }
  };
  const result = status.data;
  return <>
    <Space wrap style={{ padding: '8px 14px' }}>
      <Button size="small" onClick={() => open('status')} disabled={!tasks.length}>按路径查询</Button>
      <Button size="small" onClick={() => open('retry')} disabled={!retryableLogs.length}>重试失败文件</Button>
    </Space>
    {view && <Modal visible title={view === 'status' ? '查询文件状态' : '重试失败文件'} width="min(600px, calc(100vw - 24px))"
      onCancel={() => setView(undefined)} maskClosable={false} footer={<Space>
        <Button onClick={() => setView(undefined)}>关闭</Button>
        {view === 'status' ? <Button theme="solid" disabled={!taskId || !trimmedPath} onClick={() => {
          if (search?.task === taskId && search.path === trimmedPath) void status.refetch();
          else setSearch({ task: taskId, path: trimmedPath });
        }}>查询</Button> : <Button theme="solid" disabled={!validChosen.length} loading={sending} onClick={() => void retry()}>
          重试 {validChosen.length} 项
        </Button>}
      </Space>}>
      <div className="cs-stack">
        <Select aria-label="同步任务" placeholder="选择同步任务" value={taskId} optionList={options} onChange={(value) => {
          setTaskId(String(value)); setChosen([]); setSearch(undefined);
        }} />
        {view === 'status' ? <>
          <Input aria-label="任务内相对路径" placeholder="例如 照片/旅行.jpg" value={path} onChange={(value) => { setPath(value); setSearch(undefined); }} />
          {status.isFetching && <Spin />}
          {status.error && <Banner type="warning" description={status.error.message} closeIcon={null} />}
          {result && <div className="cs-stack" style={{ overflowWrap: 'anywhere' }}>
            <Text strong>{result.path} · {labels[result.status] ?? result.status}</Text>
            <Text type="secondary">依据已保存的扫描与历史 · {result.fresh_at ? formatTimestamp(result.fresh_at) : '暂无记录时间'}</Text>
            {result.baseline && <Text>基线 {formatTimestamp(result.baseline.synced_at)} · 本地 {formatBytes(result.baseline.size)} · 云端 {formatBytes(result.baseline.remote_size)}</Text>}
            {result.last_action && <Text>最近动作 {ACTION_TYPE_TEXT[result.last_action.action_type] ?? result.last_action.action_type} · {formatTimestamp(result.last_action.updated_at)}{result.last_action.target_path && ` → ${result.last_action.target_path}`}</Text>}
            {result.last_log && <Text>最近日志 {ACTION_TYPE_TEXT[result.last_log.action_type] ?? result.last_log.action_type} · {formatTimestamp(result.last_log.created_at)}{result.last_log.target_path && ` → ${result.last_log.target_path}`}</Text>}
            {result.filter_reason && <Text>{result.filter_reason}</Text>}
            {result.error && <Text type="danger">{result.error}</Text>}
            {!result.last_log && !result.last_action && <Text type="secondary">没有保留的操作历史，旧记录可能已清理。</Text>}
          </div>}
        </> : <>
          <Text type="secondary">选择当前列表中的文件。每批限同一任务的 100 项，执行前会重新核对源、目标和过滤规则。</Text>
          <Space wrap>
            <Button size="small" disabled={!candidates.length} onClick={() => setChosen(candidates.slice(0, 100).map((log) => log.id))}>选择当前失败项</Button>
            <Button size="small" disabled={!validChosen.length} onClick={() => setChosen([])}>清空选择</Button>
          </Space>
          <div style={{ display: 'grid', gap: 6, maxHeight: 300, overflow: 'auto' }}>
            {candidates.map((log) => {
              const checked = validChosenSet.has(log.id);
              return (
                <Checkbox
                  key={log.id}
                  checked={checked}
                  disabled={validChosenSet.size >= 100 && !checked}
                  style={{ overflowWrap: 'anywhere' }}
                  onChange={(event) => {
                    const nextChecked = Boolean(event.target.checked);
                    setChosen((prev) => {
                      if (nextChecked) {
                        return prev.includes(log.id) ? prev : [...prev, log.id];
                      }
                      return prev.filter((id) => id !== log.id);
                    });
                  }}
                >
                  {log.rel_path} · {ACTION_TYPE_TEXT[log.action_type] ?? log.action_type} · {formatTimestamp(log.created_at)}
                </Checkbox>
              );
            })}
            {!candidates.length && <Text type="secondary">当前列表没有此任务的可选失败传输。</Text>}
          </div>
        </>}
      </div>
    </Modal>}
  </>;
}
