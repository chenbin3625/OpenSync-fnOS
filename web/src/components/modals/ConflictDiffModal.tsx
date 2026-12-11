import { useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Col,
  Descriptions,
  Popconfirm,
  Row,
  SideSheet,
  Space,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCloud,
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
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import {
  CONFLICT_POLICY_LABELS,
  formatBytes,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import { EmptyState } from '../SemiFeedback';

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
type SnapshotSide = 'local' | 'remote';

interface SnapshotFreshness {
  side: SnapshotSide | null;
  description: string;
}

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

function getValidSnapshotMtime(mtimeNs?: number): number | null {
  if (typeof mtimeNs !== 'number' || !Number.isFinite(mtimeNs) || mtimeNs <= 0) {
    return null;
  }
  return mtimeNs;
}

function formatMtimeDifference(diffMs: number): string {
  const seconds = Math.max(1, Math.round(diffMs / 1000));
  if (seconds < 60) return `${seconds} 秒`;
  const minutes = Math.max(1, Math.round(seconds / 60));
  if (minutes < 60) return `${minutes} 分钟`;
  const hours = Math.max(1, Math.round(minutes / 60));
  if (hours < 24) return `${hours} 小时`;
  return `${Math.max(1, Math.round(hours / 24))} 天`;
}

function getSnapshotFreshness(
  local?: ConflictEntrySnapshot | null,
  remote?: ConflictEntrySnapshot | null,
): SnapshotFreshness {
  const localMtime = getValidSnapshotMtime(local?.mtime_ns);
  const remoteMtime = getValidSnapshotMtime(remote?.mtime_ns);
  if (!local?.present || !remote?.present || localMtime === null || remoteMtime === null) {
    return { side: null, description: '双端修改时间不可用，无法判断较新版本' };
  }

  const diffMs = Math.abs(localMtime - remoteMtime) / 1e6;
  if (diffMs <= 1000) {
    return { side: null, description: '双端修改时间差异较小，无法可靠判断较新版本' };
  }

  const side: SnapshotSide = localMtime > remoteMtime ? 'local' : 'remote';
  return {
    side,
    description: `${side === 'local' ? '本地比远端' : '远端比本地'}新 ${formatMtimeDifference(diffMs)}`,
  };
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
  const { isMobile } = useViewport();
  const [pendingAction, setPendingAction] = useState<ConflictResolveAction | null>(null);

  const cachedTasks = queryClient.getQueryData<SyncTaskItem[]>(['tasks']);
  const taskPath = useMemo(() => {
    if (!conflict) return '';
    return cachedTasks?.find((t) => t.id === conflict.task_id)?.local_path ?? conflict.task_id;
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
      freshness: getSnapshotFreshness(l, r),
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
  const freshness = parsedDiff?.freshness ?? null;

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

  const renderCopyableCode = (value: string, label: string, maxWidth = 172) => (
    <Text
      code
      size="small"
      ellipsis={{ showTooltip: true }}
      copyable={{
        content: value,
        onCopy: () => notify.success(`已复制${label}`),
      }}
      style={{
        maxWidth: isMobile ? 'min(260px, 72vw)' : `min(${maxWidth}px, 46vw)`,
        display: 'inline-block',
        verticalAlign: 'middle',
      }}
    >
      {value}
    </Text>
  );

  const renderSnapshotCard = (
    side: SnapshotSide,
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
        title={
          <Space spacing={6}>
            {isLocal ? (
              <IconServer style={{ color: 'var(--semi-color-primary)' }} />
            ) : (
              <IconCloud style={{ color: 'var(--semi-color-text-1)' }} />
            )}
            <span>{isLocal ? '本地 NAS 版本' : '远端云盘版本'}</span>
            {freshness?.side === side && (
              <Tag size="small" color="green" type="light">
                较新
              </Tag>
            )}
          </Space>
        }
        headerExtraContent={
          snap ? (
            <Tag size="small" color={snap.present ? 'grey' : 'red'} type="light">
              {snap.present ? '存在' : '不存在 / 已删除'}
            </Tag>
          ) : (
            <Tag size="small" color="grey" type="light">
              无快照
            </Tag>
          )
        }
        headerLine
        headerStyle={{ padding: '10px 14px' }}
        bodyStyle={{ padding: '10px 14px' }}
        style={{ backgroundColor: 'var(--semi-color-bg-1)', height: '100%' }}
      >
        {parsed.parseError ? (
          <EmptyState
            variant="failure"
            compact
            title="快照元数据解析失败"
            description="无法解析此侧保存的 JSON 快照内容"
          />
        ) : !snap ? (
          <EmptyState
            variant="noContent"
            compact
            title="无文件快照"
            description={`该冲突记录未保存${isLocal ? '本地' : '远端'}文件元数据快照`}
          />
        ) : (
          <Descriptions
            className="cs-conflict-desc"
            align={isMobile ? 'left' : 'justify'}
            size="small"
            data={[
              {
                key: (
                  <Space spacing={6}>
                    <span>存在状态</span>
                    {renderCompareTag(states.present)}
                  </Space>
                ),
                value: (
                  <Text strong type={snap.present ? 'primary' : 'danger'}>
                    {snap.present ? '文件存在' : '不存在 / 已删除'}
                  </Text>
                ),
              },
              {
                key: (
                  <Space spacing={6}>
                    <span>条目类型</span>
                    {renderCompareTag(states.entryType)}
                  </Space>
                ),
                value: (
                  <span className="cs-mono">
                    {snap.present ? formatEntryType(snap.entry_type) : '—'}
                  </span>
                ),
              },
              {
                key: (
                  <Space spacing={6}>
                    <span>文件大小</span>
                    {renderCompareTag(states.size)}
                  </Space>
                ),
                value:
                  snap.present && typeof snap.size === 'number' ? (
                    <span className="cs-mono">
                      <strong>{formatBytes(snap.size)}</strong>
                      {snap.size > 0 && (
                        <Text type="tertiary" size="small" style={{ marginLeft: 4 }}>
                          ({snap.size.toLocaleString()} B)
                        </Text>
                      )}
                    </span>
                  ) : (
                    '—'
                  ),
              },
              {
                key: (
                  <Space spacing={6}>
                    <span>修改时间</span>
                    {renderCompareTag(states.mtime)}
                  </Space>
                ),
                value: (
                  <span className="cs-mono">
                    {snap.present ? formatNanoTimestamp(snap.mtime_ns) : '—'}
                  </span>
                ),
              },
              {
                key: (
                  <Space spacing={6}>
                    <span>内容校验</span>
                    {renderCompareTag(states.hash)}
                  </Space>
                ),
                value: snap.hash ? (
                  <Space spacing={4} align="center" wrap>
                    {snap.hash_algo && (
                      <Tag size="small" color="grey" type="light">
                        {snap.hash_algo.toUpperCase()}
                      </Tag>
                    )}
                    {renderCopyableCode(snap.hash, `${isLocal ? '本地' : '远端'}哈希值`, 144)}
                  </Space>
                ) : (
                  <Text type="tertiary">
                    {snap.hash_algo ? `${snap.hash_algo.toUpperCase()} (未计算)` : '—'}
                  </Text>
                ),
              },
              {
                key: (
                  <Space spacing={6}>
                    <span>Remote ID</span>
                    {renderCompareTag(states.remoteId)}
                  </Space>
                ),
                value: snap.remote_id ? (
                  renderCopyableCode(snap.remote_id, 'Remote ID')
                ) : (
                  <Text type="tertiary">
                    —
                  </Text>
                ),
              },
              {
                key: (
                  <Space spacing={6}>
                    <span>ETag</span>
                    {renderCompareTag(states.etag)}
                  </Space>
                ),
                value: snap.etag ? (
                  renderCopyableCode(snap.etag, 'ETag')
                ) : (
                  <Text type="tertiary">
                    —
                  </Text>
                ),
              },
            ]}
          />
        )}
      </Card>
    );
  };

  const busy = pendingAction !== null;
  const isOpenConflict = conflict?.status === 'open';
  const isPathQuarantine = conflict?.conflict_type === 'path_quarantine';
  const hasCopy = Boolean(conflict?.conflict_copy_path);
  const statusMeta = conflict ? getStatusTagMeta(conflict.status) : null;
  const recommendedSide = freshness?.side ?? null;
  const recommendedSideLabel =
    recommendedSide === 'local' ? '本地' : recommendedSide === 'remote' ? '远端' : '';
  const orderedKeepSides: SnapshotSide[] =
    recommendedSide === 'remote' ? ['remote', 'local'] : ['local', 'remote'];

  const renderKeepVersionButton = (side: SnapshotSide) => {
    const isLocal = side === 'local';
    const action: ConflictResolveAction = isLocal ? 'keep_local' : 'keep_remote';
    const preferred = recommendedSide === side;

    return (
      <Popconfirm
        key={side}
        position="top"
        title={isLocal ? '确认保留本地 NAS 版本并覆盖远端？' : '确认保留远端云盘版本？'}
        content={
          isLocal
            ? hasCopy
              ? `将使用冲突副本「${conflict?.conflict_copy_path}」恢复本地主文件并上传覆盖云端，同时清理冲突副本。`
              : '将使用当前本地主文件上传覆盖云端文件，并标记冲突已解决。'
            : hasCopy
              ? `将保留当前同步主文件（远端版本），并删除本地与云端的冲突副本「${conflict?.conflict_copy_path}」。`
              : '将确认远端版本为最终版本并标记冲突已解决。'
        }
        okType="warning"
        okText={isLocal ? '确认覆盖远端' : '确认保留远端'}
        cancelText="取消"
        onConfirm={async () => {
          await handleResolve(action);
        }}
      >
        <Button
          theme={preferred ? 'solid' : 'light'}
          type={preferred ? 'primary' : 'tertiary'}
          disabled={busy && pendingAction !== action}
          loading={pendingAction === action}
        >
          {isLocal ? '保留本地覆盖远端' : '保留远端覆盖本地'}
        </Button>
      </Popconfirm>
    );
  };

  return (
    <SideSheet
      title="冲突双端快照对比"
      visible={visible && Boolean(conflict)}
      onCancel={busy ? undefined : onCancel}
      placement="right"
      width="min(1100px, 100vw)"
      className="cs-app-drawer"
      zIndex={1006}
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
                  {isPathQuarantine ? '该路径已隔离本轮同步，请按处理建议操作' : '选择处理方式后将更新同步基准树'}
                </Text>
              )}
            </div>

            <Space wrap spacing={8}>
              <Button theme="borderless" type="tertiary" disabled={busy} onClick={onCancel}>
                关闭
              </Button>
              {isOpenConflict && (
                <>
                  {!isPathQuarantine && orderedKeepSides.map((side) => renderKeepVersionButton(side))}

                  {!isPathQuarantine && hasCopy && (
                    <Popconfirm
                      position="top"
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

                  <Tooltip content="不会修改或删除文件">
                    <Button
                      theme="borderless"
                      type="tertiary"
                      icon={<IconTick />}
                      disabled={busy && pendingAction !== 'acknowledge'}
                      loading={pendingAction === 'acknowledge'}
                      onClick={() => void handleResolve('acknowledge')}
                    >
                      仅标记已知
                    </Button>
                  </Tooltip>
                </>
              )}
            </Space>
          </div>
        ) : null
      }
    >
      {conflict && parsedDiff && (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          <Card
            style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
            bodyStyle={{ padding: '10px 14px', display: 'flex', flexDirection: 'column', gap: 8 }}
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
                <Text type="secondary" size="small" className="cs-mono" style={{ wordBreak: 'break-all' }}>
                  源目录：{taskPath}
                </Text>
              </Space>
              <Text type="tertiary" size="small" className="cs-mono">
                发现时间：{formatTimestamp(conflict.created_at)}
              </Text>
            </div>

            <Descriptions
              size="small"
              align="left"
              data={[
                {
                  key: '冲突路径',
                  value: (
                    <Text
                      code
                      size="small"
                      copyable={{
                        content: conflict.rel_path,
                        onCopy: () => notify.success('已复制冲突路径'),
                      }}
                    >
                      {conflict.rel_path}
                    </Text>
                  ),
                },
                ...(conflict.reason
                  ? [
                      {
                        key: '隔离原因',
                        value: <Text size="small">{conflict.reason}</Text>,
                      },
                    ]
                  : []),
                ...(conflict.suggestion
                  ? [
                      {
                        key: '处理建议',
                        value: <Text size="small">{conflict.suggestion}</Text>,
                      },
                    ]
                  : []),
                ...(conflict.conflict_copy_path
                  ? [
                      {
                        key: '冲突副本',
                        value: (
                          <Text
                            code
                            size="small"
                            copyable={{
                              content: conflict.conflict_copy_path,
                              onCopy: () => notify.success('已复制冲突副本路径'),
                            }}
                          >
                            {conflict.conflict_copy_path}
                          </Text>
                        ),
                      },
                    ]
                  : []),
                {
                  key: '已应用策略',
                  value:
                    CONFLICT_POLICY_LABELS[conflict.resolution_applied] ??
                    conflict.resolution_applied,
                },
              ]}
            />
          </Card>

          {isOpenConflict && !isPathQuarantine && recommendedSide && freshness && (
            <Banner
              fullMode={false}
              type="warning"
              bordered
              closeIcon={null}
              title="推荐保留较新版本"
              description={
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 8,
                    flexWrap: 'wrap',
                  }}
                >
                  <Text size="small">
                    {freshness.description}，建议保留{recommendedSideLabel}版本。
                  </Text>
                  <Popconfirm
                    position="top"
                    title={`确认保留较新的${recommendedSide === 'local' ? '本地 NAS' : '远端云盘'}版本？`}
                    content={
                      recommendedSide === 'local'
                        ? hasCopy
                          ? `将使用冲突副本「${conflict.conflict_copy_path}」恢复本地主文件并上传覆盖云端，同时清理冲突副本。`
                          : '将使用当前本地主文件上传覆盖云端文件，并标记冲突已解决。'
                        : hasCopy
                          ? `将保留当前同步主文件（远端版本），并删除本地与云端的冲突副本「${conflict.conflict_copy_path}」。`
                          : '将确认远端版本为最终版本并标记冲突已解决。'
                    }
                    okType="warning"
                    okText={recommendedSide === 'local' ? '确认覆盖远端' : '确认保留远端'}
                    cancelText="取消"
                    onConfirm={async () => {
                      await handleResolve(
                        recommendedSide === 'local' ? 'keep_local' : 'keep_remote',
                      );
                    }}
                  >
                    <Button
                      size="small"
                      theme="solid"
                      type="primary"
                      disabled={
                        busy &&
                        pendingAction !==
                          (recommendedSide === 'local' ? 'keep_local' : 'keep_remote')
                      }
                      loading={
                        pendingAction ===
                        (recommendedSide === 'local' ? 'keep_local' : 'keep_remote')
                      }
                    >
                      保留较新（{recommendedSideLabel}）
                    </Button>
                  </Popconfirm>
                </div>
              }
            />
          )}

          <Row gutter={[12, 12]}>
            <Col xs={24} md={12}>
              {renderSnapshotCard('local', parsedDiff.local, parsedDiff.states)}
            </Col>
            <Col xs={24} md={12}>
              {renderSnapshotCard('remote', parsedDiff.remote, parsedDiff.states)}
            </Col>
          </Row>
        </div>
      )}
    </SideSheet>
  );
}
