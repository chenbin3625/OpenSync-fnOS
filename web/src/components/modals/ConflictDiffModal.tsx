import { useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Modal,
  Popconfirm,
  Space,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCloud,
  IconCopy,
  IconDelete,
  IconServer,
  IconTick,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type ConflictResolveAction,
  type SyncTaskItem,
} from '../../lib/api';
import { CONFLICT_TYPE_TEXT } from '../../lib/cloudsync';
import { copyText } from '../../lib/clipboard';
import { notify } from '../../lib/notify';
import {
  CONFLICT_POLICY_LABELS,
  formatBytes,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';

const { Text } = Typography;

export interface ConflictDiffModalProps {
  visible: boolean;
  conflict: ConflictItem | null;
  onCancel: () => void;
  onResolved: () => void;
}

interface ConflictEntrySnapshot {
  present?: boolean;
  entry_type?: string;
  size?: number;
  mtime_ns?: number;
  hash_algo?: string;
  hash?: string;
  remote_id?: string;
  etag?: string;
}

type FieldCompareState = 'diff' | 'same' | 'none';

function parseEntrySnapshot(raw?: string): {
  data: ConflictEntrySnapshot | null;
  parseError: boolean;
} {
  if (!raw || !raw.trim()) {
    return { data: null, parseError: false };
  }
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return { data: parsed as ConflictEntrySnapshot, parseError: false };
    }
    return { data: null, parseError: true };
  } catch {
    return { data: null, parseError: true };
  }
}

function formatNanoTimestamp(mtimeNs?: number): string {
  if (typeof mtimeNs !== 'number' || !Number.isFinite(mtimeNs) || mtimeNs <= 0) {
    return '—';
  }
  const ms = Math.floor(mtimeNs / 1e6);
  const d = new Date(ms);
  if (Number.isNaN(d.getTime())) {
    return '—';
  }
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(
    d.getMinutes(),
  )}:${pad(d.getSeconds())}`;
}

function formatEntryType(entryType?: string): string {
  if (entryType === 'file') return '文件 (file)';
  if (entryType === 'dir') return '目录 (dir)';
  return entryType || '—';
}

function resolveActionSuccessText(action: ConflictResolveAction): string {
  switch (action) {
    case 'keep_local':
      return '已保留本地 NAS 版本并覆盖远端，冲突副本已清理';
    case 'keep_remote':
      return '已保留远端云盘版本并清理本地冲突副本';
    case 'delete_copy':
      return '已删除本地和云端的冲突副本并标记解决';
    case 'acknowledge':
    default:
      return '已确认该冲突并标记为已处理';
  }
}

export default function ConflictDiffModal({
  visible,
  conflict,
  onCancel,
  onResolved,
}: ConflictDiffModalProps) {
  const queryClient = useQueryClient();
  const [pendingAction, setPendingAction] = useState<ConflictResolveAction | null>(null);

  const cachedTasks = queryClient.getQueryData<SyncTaskItem[]>(['tasks']);
  const taskName = useMemo(() => {
    if (!conflict) return '';
    return cachedTasks?.find((t) => t.id === conflict.task_id)?.name ?? conflict.task_id;
  }, [cachedTasks, conflict]);

  const parsedDiff = useMemo(() => {
    if (!conflict) return null;
    const local = parseEntrySnapshot(conflict.local_meta_json);
    const remote = parseEntrySnapshot(conflict.remote_meta_json);
    const l = local.data;
    const r = remote.data;
    const bothSnap = Boolean(l && r);
    const bothPresent = Boolean(l?.present && r?.present);

    const cmp = (comparable: boolean, isDiff: boolean): FieldCompareState => {
      if (!comparable) return 'none';
      return isDiff ? 'diff' : 'same';
    };

    return {
      local,
      remote,
      states: {
        present: cmp(bothSnap, Boolean(l?.present) !== Boolean(r?.present)),
        entryType: cmp(bothPresent, l?.entry_type !== r?.entry_type),
        size: cmp(bothPresent, (l?.size ?? 0) !== (r?.size ?? 0)),
        mtime: cmp(bothPresent, (l?.mtime_ns ?? 0) !== (r?.mtime_ns ?? 0)),
        hash: cmp(
          bothPresent && Boolean(l?.hash && r?.hash),
          l?.hash !== r?.hash || l?.hash_algo !== r?.hash_algo,
        ),
        remoteId: cmp(
          bothPresent && Boolean(l?.remote_id && r?.remote_id),
          l?.remote_id !== r?.remote_id,
        ),
        etag: cmp(bothPresent && Boolean(l?.etag && r?.etag), l?.etag !== r?.etag),
      },
    };
  }, [conflict]);

  const handleCopy = async (text: string, label: string) => {
    const ok = await copyText(text);
    if (ok) {
      notify.success(`已复制${label}`);
    } else {
      notify.warning('复制失败，请手动选中复制');
    }
  };

  const handleResolve = async (action: ConflictResolveAction): Promise<void> => {
    if (!conflict) return;
    setPendingAction(action);
    try {
      await api.resolveConflict(conflict.id, action);
      notify.success(resolveActionSuccessText(action));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['conflicts'] }),
        queryClient.invalidateQueries({ queryKey: ['global-conflicts'] }),
        queryClient.invalidateQueries({ queryKey: ['system-info'] }),
        queryClient.invalidateQueries({ queryKey: ['tasks'] }),
      ]);
      onResolved();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '冲突处理失败');
    } finally {
      setPendingAction(null);
    }
  };

  const renderCompareTag = (state: FieldCompareState) => {
    if (state === 'diff') {
      return (
        <Tag size="small" color="amber" type="light">
          差异
        </Tag>
      );
    }
    if (state === 'same') {
      return (
        <Tag size="small" color="grey" type="light">
          一致
        </Tag>
      );
    }
    return null;
  };

  const renderSnapshotCard = (
    side: 'local' | 'remote',
    parsed: { data: ConflictEntrySnapshot | null; parseError: boolean },
    states: {
      present: FieldCompareState;
      entryType: FieldCompareState;
      size: FieldCompareState;
      mtime: FieldCompareState;
      hash: FieldCompareState;
      remoteId: FieldCompareState;
      etag: FieldCompareState;
    },
  ) => {
    const isLocal = side === 'local';
    const snap = parsed.data;

    return (
      <Card
        bodyStyle={{ padding: '12px 14px' }}
        style={{ backgroundColor: 'var(--semi-color-bg-1)' }}
      >
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            gap: 8,
            marginBottom: 10,
            paddingBottom: 8,
            borderBottom: '1px solid var(--semi-color-border)',
          }}
        >
          <Space spacing={6}>
            {isLocal ? (
              <IconServer style={{ color: 'var(--semi-color-primary)' }} />
            ) : (
              <IconCloud style={{ color: 'var(--semi-color-text-1)' }} />
            )}
            <Text strong>{isLocal ? '本地 NAS 版本' : '远端云盘版本'}</Text>
          </Space>
          {snap ? (
            <Tag size="small" color={snap.present ? 'grey' : 'red'} type="light">
              {snap.present ? '存在' : '不存在 / 已删除'}
            </Tag>
          ) : (
            <Tag size="small" color="grey" type="light">
              无快照
            </Tag>
          )}
        </div>

        {parsed.parseError ? (
          <Text type="danger" size="small">
            快照元数据解析失败
          </Text>
        ) : !snap ? (
          <Text type="tertiary" size="small">
            该冲突记录未保存{isLocal ? '本地' : '远端'}文件元数据快照。
          </Text>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column' }}>
            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  存在状态
                </Text>
                {renderCompareTag(states.present)}
              </Space>
              <Text strong size="small" type={snap.present ? 'primary' : 'danger'}>
                {snap.present ? '文件存在' : '不存在 / 已删除'}
              </Text>
            </div>

            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  条目类型
                </Text>
                {renderCompareTag(states.entryType)}
              </Space>
              <span className="cs-mono">
                {snap.present ? formatEntryType(snap.entry_type) : '—'}
              </span>
            </div>

            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  文件大小
                </Text>
                {renderCompareTag(states.size)}
              </Space>
              <span className="cs-mono" style={{ textAlign: 'right' }}>
                {snap.present && typeof snap.size === 'number' ? (
                  <>
                    <strong>{formatBytes(snap.size)}</strong>
                    {snap.size > 0 && (
                      <Text type="tertiary" size="small" style={{ marginLeft: 4 }}>
                        ({snap.size.toLocaleString()} B)
                      </Text>
                    )}
                  </>
                ) : (
                  '—'
                )}
              </span>
            </div>

            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  修改时间
                </Text>
                {renderCompareTag(states.mtime)}
              </Space>
              <span className="cs-mono">
                {snap.present ? formatNanoTimestamp(snap.mtime_ns) : '—'}
              </span>
            </div>

            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  内容校验
                </Text>
                {renderCompareTag(states.hash)}
              </Space>
              {snap.hash ? (
                <div style={{ display: 'inline-flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                  {snap.hash_algo && (
                    <Tag size="small" color="grey" type="light">
                      {snap.hash_algo.toUpperCase()}
                    </Tag>
                  )}
                  <Tooltip content={snap.hash}>
                    <span
                      className="cs-code-pill"
                      style={{
                        maxWidth: 148,
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap',
                      }}
                    >
                      {snap.hash}
                    </span>
                  </Tooltip>
                  <Tooltip content="复制哈希值">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => void handleCopy(snap.hash!, `${isLocal ? '本地' : '远端'}哈希值`)}
                    />
                  </Tooltip>
                </div>
              ) : (
                <Text type="tertiary" size="small">
                  {snap.hash_algo ? `${snap.hash_algo.toUpperCase()} (未计算)` : '—'}
                </Text>
              )}
            </div>

            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  Remote ID
                </Text>
                {renderCompareTag(states.remoteId)}
              </Space>
              {snap.remote_id ? (
                <div style={{ display: 'inline-flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                  <Tooltip content={snap.remote_id}>
                    <span
                      className="cs-code-pill"
                      style={{
                        maxWidth: 168,
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap',
                      }}
                    >
                      {snap.remote_id}
                    </span>
                  </Tooltip>
                  <Tooltip content="复制 Remote ID">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => void handleCopy(snap.remote_id!, 'Remote ID')}
                    />
                  </Tooltip>
                </div>
              ) : (
                <Text type="tertiary" size="small">
                  —
                </Text>
              )}
            </div>

            <div className="cs-kv-row">
              <Space spacing={6}>
                <Text type="secondary" size="small">
                  ETag
                </Text>
                {renderCompareTag(states.etag)}
              </Space>
              {snap.etag ? (
                <div style={{ display: 'inline-flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                  <Tooltip content={snap.etag}>
                    <span
                      className="cs-code-pill"
                      style={{
                        maxWidth: 168,
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap',
                      }}
                    >
                      {snap.etag}
                    </span>
                  </Tooltip>
                  <Tooltip content="复制 ETag">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconCopy />}
                      onClick={() => void handleCopy(snap.etag!, 'ETag')}
                    />
                  </Tooltip>
                </div>
              ) : (
                <Text type="tertiary" size="small">
                  —
                </Text>
              )}
            </div>
          </div>
        )}
      </Card>
    );
  };

  const busy = pendingAction !== null;
  const isOpenConflict = conflict?.status === 'open';
  const hasCopy = Boolean(conflict?.conflict_copy_path);
  const statusMeta = conflict ? getStatusTagMeta(conflict.status) : null;

  return (
    <Modal
      title="冲突双端快照对比"
      visible={visible && Boolean(conflict)}
      onCancel={busy ? undefined : onCancel}
      width="min(860px, 94vw)"
      zIndex={1060}
      centered
      footer={
        conflict ? (
          <div className="cs-modal-footer">
            <div>
              {!isOpenConflict ? (
                <Text type="tertiary" size="small">
                  该冲突已处理
                  {conflict.resolved_at ? `（${formatTimestamp(conflict.resolved_at)}）` : ''}
                </Text>
              ) : (
                <Text type="tertiary" size="small">
                  选择处理方式后将更新同步基准树
                </Text>
              )}
            </div>

            <Space wrap spacing={8}>
              <Button theme="borderless" type="tertiary" disabled={busy} onClick={onCancel}>
                关闭
              </Button>
              {isOpenConflict && (
                <>
                  <Popconfirm
                    title="确认保留本地 NAS 版本并覆盖远端？"
                    content={
                      hasCopy
                        ? `将使用冲突副本「${conflict.conflict_copy_path}」恢复本地主文件并上传覆盖云端，同时清理冲突副本。`
                        : '将使用当前本地主文件上传覆盖云端文件，并标记冲突已解决。'
                    }
                    okType="warning"
                    okText="确认覆盖远端"
                    cancelText="取消"
                    onConfirm={async () => {
                      await handleResolve('keep_local');
                    }}
                  >
                    <Button
                      theme="light"
                      type="tertiary"
                      disabled={busy && pendingAction !== 'keep_local'}
                      loading={pendingAction === 'keep_local'}
                    >
                      保留本地覆盖远端
                    </Button>
                  </Popconfirm>

                  <Popconfirm
                    title="确认保留远端云盘版本？"
                    content={
                      hasCopy
                        ? `将保留当前同步主文件（远端版本），并删除本地与云端的冲突副本「${conflict.conflict_copy_path}」。`
                        : '将确认远端版本为最终版本并标记冲突已解决。'
                    }
                    okType="warning"
                    okText="确认保留远端"
                    cancelText="取消"
                    onConfirm={async () => {
                      await handleResolve('keep_remote');
                    }}
                  >
                    <Button
                      theme="light"
                      type="tertiary"
                      disabled={busy && pendingAction !== 'keep_remote'}
                      loading={pendingAction === 'keep_remote'}
                    >
                      保留远端覆盖本地
                    </Button>
                  </Popconfirm>

                  {hasCopy && (
                    <Popconfirm
                      title="确认删除冲突副本？"
                      content={`本地与云端上的冲突副本「${conflict.conflict_copy_path}」将被永久删除。`}
                      okType="danger"
                      okText="确认删除"
                      cancelText="取消"
                      onConfirm={async () => {
                        await handleResolve('delete_copy');
                      }}
                    >
                      <Button
                        theme="light"
                        type="danger"
                        icon={<IconDelete />}
                        disabled={busy && pendingAction !== 'delete_copy'}
                        loading={pendingAction === 'delete_copy'}
                      >
                        删除冲突副本
                      </Button>
                    </Popconfirm>
                  )}

                  <Button
                    theme="solid"
                    type="primary"
                    icon={<IconTick />}
                    disabled={busy && pendingAction !== 'acknowledge'}
                    loading={pendingAction === 'acknowledge'}
                    onClick={() => void handleResolve('acknowledge')}
                  >
                    确认已知
                  </Button>
                </>
              )}
            </Space>
          </div>
        ) : null
      }
    >
      {conflict && parsedDiff && (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          <div
            style={{
              padding: '10px 12px',
              borderRadius: 6,
              border: '1px solid var(--semi-color-border)',
              backgroundColor: 'var(--semi-color-fill-0)',
              display: 'flex',
              flexDirection: 'column',
              gap: 6,
            }}
          >
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 8,
                flexWrap: 'wrap',
              }}
            >
              <Space wrap spacing={6}>
                <Tag size="small" color={isOpenConflict ? 'amber' : 'grey'} type="light">
                  {CONFLICT_TYPE_TEXT[conflict.conflict_type] ?? conflict.conflict_type}
                </Tag>
                {statusMeta && (
                  <Tag
                    size="small"
                    color={conflict.status === 'open' ? 'amber' : 'grey'}
                    type="light"
                  >
                    {statusMeta.label}
                  </Tag>
                )}
                <Text type="secondary" size="small">
                  任务：{taskName}
                </Text>
              </Space>
              <Text type="tertiary" size="small" className="cs-mono">
                发现时间：{formatTimestamp(conflict.created_at)}
              </Text>
            </div>

            <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
              <Text type="secondary" size="small" style={{ flexShrink: 0 }}>
                冲突路径：
              </Text>
              <span className="cs-code-pill">{conflict.rel_path}</span>
              <Tooltip content="复制相对路径">
                <Button
                  size="small"
                  theme="borderless"
                  type="tertiary"
                  icon={<IconCopy />}
                  onClick={() => void handleCopy(conflict.rel_path, '冲突路径')}
                />
              </Tooltip>
            </div>

            {conflict.conflict_copy_path && (
              <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                <Text type="secondary" size="small" style={{ flexShrink: 0 }}>
                  冲突副本：
                </Text>
                <span className="cs-code-pill">{conflict.conflict_copy_path}</span>
                <Tooltip content="复制副本路径">
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    icon={<IconCopy />}
                    onClick={() => void handleCopy(conflict.conflict_copy_path, '冲突副本路径')}
                  />
                </Tooltip>
              </div>
            )}

            <Text type="tertiary" size="small">
              已应用策略：
              {CONFLICT_POLICY_LABELS[conflict.resolution_applied] ?? conflict.resolution_applied}
            </Text>
          </div>

          <div className="cs-two-col">
            {renderSnapshotCard('local', parsedDiff.local, parsedDiff.states)}
            {renderSnapshotCard('remote', parsedDiff.remote, parsedDiff.states)}
          </div>
        </div>
      )}
    </Modal>
  );
}
