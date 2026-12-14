import { useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Banner, Button, Input, Modal, Select, Space, Spin, Typography } from '@douyinfe/semi-ui';
import type { SyncTaskItem, TransferLogItem } from '../lib/api';
import { ACTION_TYPE_TEXT } from '../lib/cloudsync';
import { formatBytes, formatTimestamp } from '../lib/format';
import { notify } from '../lib/notify';
import { taskPlansApi } from '../lib/taskPlansApi';

const { Text } = Typography;
const labels: Record<string, string> = {
  not_scanned: '无扫描记录', synced: '已同步', pending: '待处理', missing: '扫描记录中缺失（忽略删除）', ignored: '已过滤', failed: '失败', moved: '已移动', removed: '已删除',
};
const canRetry = (log: TransferLogItem) => (log.status === 'failed' || log.status === 'error') && (log.action_type === 'upload' || log.action_type === 'download');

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
  const candidates = useMemo(() => {
    const seen = new Set<string>();
    return logs.filter((log) => {
      const key = `${log.task_id}\0${log.rel_path}`;
      if (log.task_id !== taskId || seen.has(key)) return false;
      seen.add(key);
      return canRetry(log);
    });
  }, [logs, taskId]);
  const validChosen = chosen.filter((id) => candidates.some((log) => log.id === id));
  const options = tasks.map((task) => ({ value: task.id, label: `${task.local_path} → ${task.remote_path}` }));
  const status = useQuery({
    queryKey: ['file-history-status', search],
    queryFn: ({ signal }) => taskPlansApi.fileStatus(search!.task, search!.path, signal),
    enabled: view === 'status' && Boolean(search), retry: false, staleTime: 0,
  });
  const open = (next: 'status' | 'retry') => {
    const failed = logs.find((log) => canRetry(log) && tasks.some((task) => task.id === log.task_id));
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
      <Button size="small" onClick={() => open('retry')} disabled={!logs.some(canRetry)}>重试失败文件</Button>
    </Space>
    {view && <Modal visible title={view === 'status' ? '查询文件状态' : '重试失败文件'} width="min(600px, calc(100vw - 24px))"
      onCancel={() => setView(undefined)} maskClosable={false} footer={<Space>
        <Button onClick={() => setView(undefined)}>关闭</Button>
        {view === 'status' ? <Button theme="solid" disabled={!taskId || !path} onClick={() => {
          if (search?.task === taskId && search.path === path) void status.refetch();
          else setSearch({ task: taskId, path });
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
            <Button size="small" disabled={!chosen.length} onClick={() => setChosen([])}>清空选择</Button>
          </Space>
          <div style={{ display: 'grid', gap: 6, maxHeight: 300, overflow: 'auto' }}>
            {candidates.map((log) => <label key={log.id} style={{ overflowWrap: 'anywhere' }}>
              <input type="checkbox" checked={validChosen.includes(log.id)} disabled={validChosen.length >= 100 && !validChosen.includes(log.id)}
                onChange={(event) => setChosen(event.target.checked ? [...validChosen, log.id] : validChosen.filter((id) => id !== log.id))} />
              {' '}{log.rel_path} · {ACTION_TYPE_TEXT[log.action_type] ?? log.action_type} · {formatTimestamp(log.created_at)}
            </label>)}
            {!candidates.length && <Text type="secondary">当前列表没有此任务的可选失败传输。</Text>}
          </div>
        </>}
      </div>
    </Modal>}
  </>;
}
