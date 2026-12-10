import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Button, Modal } from '@douyinfe/semi-ui';
import { IconDelete } from '@douyinfe/semi-icons';
import { api, type ClearHistoryRequest } from '../lib/api';
import { notify } from '../lib/notify';

interface ClearHistoryButtonProps {
  filters: ClearHistoryRequest;
  remoteName?: string;
  taskPath?: string;
  disabled?: boolean;
}

export default function ClearHistoryButton({ filters, remoteName, taskPath, disabled }: ClearHistoryButtonProps) {
  const queryClient = useQueryClient();
  const isLogs = filters.kind === 'logs';
  const label = isLogs ? '传输日志' : '执行批次';
  const scope = [remoteName && `连接「${remoteName}」`, taskPath && `任务「${taskPath}」`]
    .filter(Boolean)
    .join(' · ') || '全局历史';

  const clearMutation = useMutation({
    mutationFn: api.clearHistory,
    onSuccess: async ({ deleted }, { kind }) => {
      const refresh = queryClient.resetQueries({ queryKey: [kind === 'logs' ? 'transfer-logs' : 'sync-runs'] });
      if (kind === 'logs') void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      notify.success(deleted > 0 ? `已清除 ${deleted} 条${label}` : `没有可清除的${label}`);
      await refresh;
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '清除历史记录失败');
    },
  });

  return (
    <Button
      size="small"
      theme="light"
      type="danger"
      icon={<IconDelete />}
      disabled={disabled}
      loading={clearMutation.isPending}
      onClick={() => Modal.confirm({
        title: `清除${label}？`,
        content: `将清除${scope}中符合当前筛选条件的${label}，包括尚未加载的记录。操作不可撤销。${
          isLogs ? '正在运行的批次日志会保留，传输统计会随日志更新。' : '正在运行的批次会保留。'
        }`,
        okText: '确认清除',
        cancelText: '取消',
        okType: 'danger',
        onOk: () => clearMutation.mutateAsync(filters),
      })}
    >
      清除{label}
    </Button>
  );
}
