import { useState } from 'react';
import { Banner, Button, Input, InputNumber, Radio, RadioGroup, Select, Space, Typography } from '@douyinfe/semi-ui';
import { useQuery } from '@tanstack/react-query';
import { api, type PathPrecheckReport, type TaskFilterOptions } from '../lib/api';
import { SYNOLOGY_MODE_LABELS } from '../lib/cloudsync';
import { type SyncModeKey } from '../lib/format';
import { useDebouncedValue } from '../lib/useDebouncedValue';

const { Text } = Typography;

export const BACKUP_POLICY = { mode: 'upload_only', delete_policy: 'ignore_delete', conflict_policy: 'skip' } as const;
export type TaskStartMode = 'immediate' | 'scheduled' | 'paused';

export function TaskStartOptions({ value, onChange }: { value: TaskStartMode; onChange: (value: TaskStartMode) => void }) {
  return (
    <div className="cs-field">
      <label className="cs-field-label">保存后如何运行</label>
      <RadioGroup value={value} onChange={(e) => onChange(e.target.value as TaskStartMode)}>
        <Radio value="immediate">立即启动</Radio>
        <Radio value="scheduled">按计划运行</Radio>
        <Radio value="paused">保存并暂停</Radio>
      </RadioGroup>
      {value === 'paused' && <Text size="small" type="tertiary">任务会保持暂停，直到你手动恢复。</Text>}
    </div>
  );
}

export function TaskPolicyExamples({ mode, deletion, conflict }: { mode: SyncModeKey; deletion: string; conflict: string }) {
  const localDelete = {
    upload_only: deletion === 'ignore_delete' ? '保留云端文件。' : '同步删除云端文件。',
    download_only: '保留云端文件，源端未变更时通常保持本地删除。',
    bidirectional: deletion === 'ignore_delete' ? '保留云端文件。' : '同步删除云端文件。',
    mirror_upload: '镜像将清理同名云端文件。',
    mirror_download: '镜像将从云端恢复本地文件。',
  }[mode];
  const remoteDelete = {
    upload_only: '保留 NAS 文件，源端未变更时通常保持云端删除。',
    download_only: deletion === 'ignore_delete' ? '保留 NAS 文件。' : deletion === 'trash_local' ? '移入 NAS 回收站。' : '删除 NAS 文件。',
    bidirectional: deletion === 'ignore_delete' ? '保留 NAS 文件。' : deletion === 'trash_local' ? '移入 NAS 回收站。' : '删除 NAS 文件。',
    mirror_upload: '镜像将从 NAS 恢复云端文件。',
    mirror_download: deletion === 'trash_local' ? '镜像将同名 NAS 文件移入回收站。' : '镜像将清理同名 NAS 文件。',
  }[mode];
  const sameName = mode === 'mirror_upload' || mode === 'mirror_download'
    ? '用源目录内容覆盖目标文件。'
    : `同步方向内的单边修改会更新目标。同名冲突${conflict === 'skip' ? '会跳过并记录' : '按所选冲突策略处理'}。历史版本取决于存储服务。`;
  return (
    <div className="cs-field">
      <Text size="small">删除 NAS 文件 · {localDelete}</Text>
      <Text size="small">删除云端文件 · {remoteDelete}</Text>
      <Text size="small">修改同名文件 · {sameName}</Text>
      {mode === 'bidirectional' && deletion === 'trash_local' && <Text size="small">回收站只保护 NAS 上由任务执行的删除。</Text>}
    </div>
  );
}

export function useTaskPrecheck(payload: Parameters<typeof api.precheckTask>[0], active: boolean) {
  const debouncedPayload = useDebouncedValue(payload, 300);
  return useQuery({
    queryKey: ['task-path-precheck', debouncedPayload],
    queryFn: ({ signal }) => api.precheckTask(debouncedPayload, signal),
    enabled: active,
    retry: false,
    gcTime: 0,
  });
}

export function TaskPrecheckResult({ query }: { query: ReturnType<typeof useTaskPrecheck> }) {
  const report: PathPrecheckReport | undefined = query.data;
  return (
    <div className="cs-field">
      <Text strong>路径预检</Text>
      {query.isFetching && <Text size="small">正在检查任务路径…</Text>}
      {query.error && <Banner type="danger" fullMode={false} closeIcon={null} description={query.error.message} />}
      {report && !query.isFetching && <>
        <Text size="small">{report.applicable
          ? `已按当前过滤条件检查 ${report.checked_paths} 个路径，${report.incompatible_count} 个路径不符合 ${report.driver_name} 命名规则。同步时会跳过这些路径。`
          : '下载方向检查任务目录重叠。上传文件名检查适用于向云端写入的任务。'}</Text>
        {Boolean(report.unreadable_count) && <Text type="warning" size="small">{report.unreadable_count} 个路径无法读取，预检结果不完整。</Text>}
        {report.items.length > 0 && <div style={{ maxHeight: 200, overflow: 'auto', overflowWrap: 'anywhere' }}>
          {report.items.map((item) => <div key={item.rel_path}><Text code>{item.rel_path}</Text> <Text size="small">{item.reason}</Text></div>)}
        </div>}
        {report.remote_path_issues?.map((issue) => (
          <Banner key={issue.existing_task_id} type={issue.severity === 'blocked' ? 'danger' : 'warning'} fullMode={false} closeIcon={null}
            description={`${issue.candidate_path} 与任务 ${issue.existing_task_id} 的 ${issue.existing_path}（${SYNOLOGY_MODE_LABELS[issue.existing_mode]?.short ?? issue.existing_mode}）重叠。${issue.suggestion}`} />
        ))}
      </>}
      <div><Button size="small" loading={query.isFetching} onClick={() => void query.refetch()}>重新预检</Button></div>
    </div>
  );
}

export function TaskFilterTester({ options }: { options: TaskFilterOptions }) {
  const [path, setPath] = useState('');
  const [type, setType] = useState<'file' | 'dir'>('file');
  const [size, setSize] = useState(0);
  const trimmedPath = path.trim();
  const payload = { ...options, path: trimmedPath, type, size };
  const query = useQuery({
    queryKey: ['task-filter-preview', payload],
    queryFn: ({ signal }) => api.filterPreviewTask(payload, signal),
    enabled: false,
    retry: false,
    gcTime: 0,
  });
  return (
    <div className="cs-field">
      <Text strong>测试过滤规则</Text>
      <Input value={path} onChange={setPath} placeholder="相对路径，如 photos/示例.jpg" aria-label="测试相对路径" />
      <Space wrap>
        <Select value={type} onChange={(value) => setType(value === 'dir' ? 'dir' : 'file')} aria-label="测试路径类型"
          optionList={[{ label: '文件', value: 'file' }, { label: '目录', value: 'dir' }]} />
        {type === 'file' && <InputNumber min={0} precision={0} value={size} onChange={(value) => setSize(Number(value) || 0)} suffix="字节" aria-label="测试文件大小" />}
        <Button disabled={!trimmedPath} loading={query.isFetching} onClick={() => void query.refetch()}>测试</Button>
      </Space>
      {query.error && <Text type="danger" size="small">{query.error.message}</Text>}
      {query.data && <Text size="small">
        {query.data.excluded ? '排除' : '保留'} · {query.data.path} · {query.data.reason}
        {query.data.rule && `（${query.data.rule_source}，第 ${query.data.rule_order} 条 ${query.data.rule}，匹配 ${query.data.matched_path}）`}
      </Text>}
    </div>
  );
}
