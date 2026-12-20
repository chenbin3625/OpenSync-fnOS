import { useMemo } from 'react';
import { Banner, Progress, SideSheet, Space, Typography } from '@douyinfe/semi-ui';
import type {
  ActiveTransfer,
  RemoteItem,
  SyncTaskItem,
  TaskTransferProgress,
} from '../../lib/api';
import { getSyncDirectionArrow } from '../../lib/cloudsync';
import { formatBytes, formatTimestamp, getStatusTagMeta } from '../../lib/format';
import ProviderIcon from '../ProviderIcon';
import { STATUS_TONE_TAG_COLOR, StatusTag, type StatusTone } from '../SemiFeedback';

const { Text } = Typography;

export interface LocalFolderTargetsSheetProps {
  visible: boolean;
  localPath: string | null;
  /** Every target task syncing this local folder, across all connections. */
  targets: SyncTaskItem[];
  remotes: RemoteItem[];
  taskProgress: TaskTransferProgress[];
  activeTransfers: ActiveTransfer[];
  onClose: () => void;
}

function taskTone(task: SyncTaskItem): StatusTone {
  if (['circuit_open', 'error', 'auth_expired'].includes(task.status)) return 'error';
  if (['running', 'scanning', 'diffing'].includes(task.status)) return 'syncing';
  if (task.status === 'paused' || !task.enabled) return 'paused';
  return 'normal';
}

function percentOf(p: TaskTransferProgress): number {
  if (p.bytes_total > 0) return Math.min(100, Math.round((p.bytes_done / p.bytes_total) * 100));
  if (p.files_total > 0) return Math.min(100, Math.round((p.files_done / p.files_total) * 100));
  return 0;
}

/** Shows each cloud target of one local folder with its own status, progress and error. */
export default function LocalFolderTargetsSheet({
  visible,
  localPath,
  targets,
  remotes,
  taskProgress,
  activeTransfers,
  onClose,
}: LocalFolderTargetsSheetProps) {
  const remoteById = useMemo(() => new Map(remotes.map((r) => [r.id, r])), [remotes]);
  const progressByTaskId = useMemo(() => {
    const map = new Map<string, TaskTransferProgress[]>();
    for (const p of taskProgress) {
      const list = map.get(p.task_id);
      if (list) list.push(p);
      else map.set(p.task_id, [p]);
    }
    return map;
  }, [taskProgress]);
  const transfersByTaskId = useMemo(() => {
    const map = new Map<string, ActiveTransfer[]>();
    for (const tr of activeTransfers) {
      const list = map.get(tr.task_id);
      if (list) list.push(tr);
      else map.set(tr.task_id, [tr]);
    }
    return map;
  }, [activeTransfers]);

  const errorCount = targets.filter((t) => taskTone(t) === 'error').length;
  const syncingCount = targets.filter((t) => taskTone(t) === 'syncing').length;

  return (
    <SideSheet
      visible={visible}
      title="本地目录的同步目标"
      placement="right"
      width="min(560px, 100vw)"
      className="cs-app-drawer"
      onCancel={onClose}
    >
      {localPath && (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          <div>
            <Text type="tertiary" size="small">
              本地目录
            </Text>
            <Text strong className="cs-mono" style={{ display: 'block', wordBreak: 'break-all' }}>
              {localPath}
            </Text>
            <Text type="tertiary" size="small">
              共 {targets.length} 个目标
              {syncingCount > 0 ? ` · ${syncingCount} 个同步中` : ''}
              {errorCount > 0 ? ` · ${errorCount} 个异常` : ''}
            </Text>
          </div>
          <Banner
            fullMode={false}
            type="info"
            bordered
            closeIcon={null}
            description="同一本地目录的仅上传目标可复用文件哈希。过滤规则一致且目录监听完整时，首次同步及后续完整本地扫描可共用已完成的目录扫描（强制全量重扫除外）；应用重启后的短期复用会自动补一次全量校验。本地变更或监听重建后会自动重新扫描。各目标独立上传并记录错误。"
          />
          {targets.map((task) => {
            const remote = remoteById.get(task.remote_id);
            const tone = taskTone(task);
            const progress = progressByTaskId.get(task.id) ?? [];
            const transfers = transfersByTaskId.get(task.id) ?? [];
            const hasError = Boolean(task.last_error && task.last_error.trim());
            return (
              <div
                key={task.id}
                data-testid={`folder-target-${task.id}`}
                style={{
                  border: '1px solid var(--semi-color-border)',
                  borderRadius: 8,
                  padding: '10px 12px',
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 6,
                }}
              >
                <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0 }}>
                  {remote && <ProviderIcon driver={remote.driver} vendor={remote.config?.vendor} size="xs" />}
                  <Text strong ellipsis={{ showTooltip: true }} style={{ flex: 1, minWidth: 0 }}>
                    {remote?.name ?? task.remote_id}
                  </Text>
                  <StatusTag
                    label={getStatusTagMeta(task.status).label}
                    color={STATUS_TONE_TAG_COLOR[tone]}
                  />
                </div>
                <Text size="small" type="secondary" className="cs-mono" ellipsis={{ showTooltip: true }}>
                  {getSyncDirectionArrow(task.mode)} {task.remote_path || '/'}
                </Text>
                {progress.map((p) => {
                  const pct = percentOf(p);
                  return (
                    <div key={p.direction} style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                      <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8 }}>
                        <Text size="small" type="tertiary">
                          {p.direction === 'upload' ? '上传' : '下载'} {p.files_done}/{p.files_total} · {pct}%
                        </Text>
                        <Text size="small" type="tertiary" className="cs-mono">
                          {formatBytes(p.bytes_done)} / {formatBytes(p.bytes_total)}
                        </Text>
                      </div>
                      <Progress percent={pct} size="small" showInfo={false} />
                    </div>
                  );
                })}
                {transfers.map((transfer, idx) => (
                  <Text
                    key={`${transfer.direction}:${transfer.rel_path}:${idx}`}
                    size="small"
                    type="tertiary"
                    className="cs-mono"
                    ellipsis={{ showTooltip: true }}
                  >
                    正在传输：{transfer.rel_path}
                  </Text>
                ))}
                {hasError && (
                  <div
                    className="cs-code"
                    style={{
                      maxHeight: 120,
                      overflowY: 'auto',
                      whiteSpace: 'pre-wrap',
                      wordBreak: 'break-all',
                      color: tone === 'error' ? 'var(--semi-color-danger)' : 'var(--semi-color-text-2)',
                    }}
                  >
                    {task.last_error}
                  </div>
                )}
                <Space spacing={8}>
                  <Text size="small" type="tertiary">
                    {task.last_sync_at ? `上次同步 ${formatTimestamp(task.last_sync_at)}` : '尚未同步'}
                  </Text>
                  {!task.enabled && (
                    <Text size="small" type="tertiary">
                      · 已停用
                    </Text>
                  )}
                </Space>
              </div>
            );
          })}
        </div>
      )}
    </SideSheet>
  );
}
