import { createContext, useCallback, useContext, useEffect, useMemo, useState } from 'react';
import type { ComponentProps, ComponentPropsWithoutRef } from 'react';
import {
  DndContext,
  KeyboardSensor,
  PointerSensor,
  rectIntersection,
  useSensor,
  useSensors,
  type DragEndEvent,
} from '@dnd-kit/core';
import {
  arrayMove,
  SortableContext,
  sortableKeyboardCoordinates,
  useSortable,
  verticalListSortingStrategy,
} from '@dnd-kit/sortable';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Dropdown,
  List,
  Modal,
  Popconfirm,
  Popover,
  Progress,
  SideSheet,
  Space,
  Switch,
  Table,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconAlertTriangle,
  IconChevronDown,
  IconDelete,
  IconEdit,
  IconFolder,
  IconHandle,
  IconHistory,
  IconInfoCircle,
  IconLock,
  IconMore,
  IconPause,
  IconPlay,
  IconPlus,
  IconRedo,
  IconSync,
} from '@douyinfe/semi-icons';
import {
  api,
  type ActiveTransfer,
  type RemoteItem,
  type SyncTaskItem,
  type TaskTransferProgress,
} from '../../lib/api';
import { groupTargetsByLocalPath, normalizeLocalPath } from '../../lib/localFolders';
import { isTrimAclPermissionError } from '../../lib/aclDiagnosis';
import { SYNOLOGY_MODE_LABELS, getSyncDirectionArrow } from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DELETE_POLICY_LABELS,
  DRIVER_META,
  formatBytes,
  formatTimestamp,
  getStatusTagMeta,
  isMirrorMode,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import {
  EmptyState,
  ListSkeleton,
  STATUS_TONE_TAG_COLOR,
  StatusTag,
  TableSkeleton,
  type StatusTone,
} from '../SemiFeedback';
import TrimAclHint from '../TrimAclHint';
import LocalScanTag from '../LocalScanTag';
import AuditHistoryModal from '../modals/AuditHistoryModal';
import LocalFolderTargetsSheet from '../modals/LocalFolderTargetsSheet';

const { Text } = Typography;

export interface TaskListTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  loading?: boolean;
  activeTransfers?: ActiveTransfer[];
  /** Tasks of every connection, used to find other cloud targets of the same local folder. */
  allTasks?: SyncTaskItem[];
  remotes?: RemoteItem[];
  taskProgress?: TaskTransferProgress[];
  onRefresh: () => void;
  onCreateTask: () => void;
  onEditTask: (task: SyncTaskItem) => void;
}

type TaskConfirmAction = { kind: 'rescan' | 'delete'; task: SyncTaskItem } | null;

const priorityRank = { high: 0, medium: 1, low: 2 };
const TaskDragContext = createContext<ReturnType<typeof useSortable> | null>(null);

function taskDragStyle({ transform, transition, isDragging }: ReturnType<typeof useSortable>) {
  return {
    transform: transform ? `translateY(${transform.y}px)` : undefined,
    transition,
    position: isDragging ? 'relative' as const : undefined,
    zIndex: isDragging ? 1 : undefined,
    backgroundColor: isDragging ? 'var(--semi-color-bg-1)' : undefined,
  };
}

function TaskDragHandle({ task }: { task: SyncTaskItem }) {
  const sortable = useContext(TaskDragContext);
  if (!sortable) return null;
  return (
    <button
      {...sortable.attributes}
      {...sortable.listeners}
      ref={sortable.setActivatorNodeRef}
      type="button"
      className="cs-task-drag-handle"
      aria-label={`调整「${task.local_path}」的同步顺序`}
      title="拖动调整同步顺序"
      onClick={(event) => event.stopPropagation()}
    >
      <IconHandle aria-hidden="true" />
    </button>
  );
}

function SortableTaskRow({
  'data-row-key': id,
  style,
  ...props
}: ComponentPropsWithoutRef<'tr'> & { 'data-row-key': string }) {
  const sortable = useSortable({ id });
  return (
    <TaskDragContext.Provider value={sortable}>
      <tr {...props} data-row-key={id} ref={sortable.setNodeRef} style={{ ...style, ...taskDragStyle(sortable) }} />
    </TaskDragContext.Provider>
  );
}

function SortableTaskCard({ taskId, main, ...props }: ComponentProps<typeof List.Item> & { taskId: string }) {
  const sortable = useSortable({ id: taskId });
  const { setNodeRef } = sortable;
  // Semi List.Item owns the <li> and does not forward its DOM ref.
  const setCardRef = useCallback((node: HTMLDivElement | null) => {
    setNodeRef(node?.closest('li') ?? null);
  }, [setNodeRef]);
  return (
    <TaskDragContext.Provider value={sortable}>
      <List.Item
        {...props}
        style={taskDragStyle(sortable)}
        main={<div ref={setCardRef}>{main}</div>}
      />
    </TaskDragContext.Provider>
  );
}

export default function TaskListTab({
  remote,
  tasks,
  loading = false,
  activeTransfers = [],
  allTasks = [],
  remotes = [],
  taskProgress = [],
  onRefresh,
  onCreateTask,
  onEditTask,
}: TaskListTabProps) {
  const { isMobile, isNarrow } = useViewport();
  const showCardLayout = isMobile || isNarrow;
  const queryClient = useQueryClient();
  const { mutate: saveTaskOrder, isPending: savingTaskOrder } = useMutation({
    mutationFn: ({ remoteId, taskIds }: { remoteId: string; taskIds: string[] }) =>
      api.reorderTasks(remoteId, taskIds),
    onSuccess: async ({ task_ids }) => {
      await queryClient.cancelQueries({ queryKey: ['tasks'] });
      const ranks = new Map(task_ids.map((id, index) => [id, index + 1]));
      queryClient.setQueryData<SyncTaskItem[]>(['tasks'], (current) => current?.map((task) => {
        const order = ranks.get(task.id);
        return order === undefined ? task : { ...task, sort_order: order };
      }));
      notify.success('已保存同步顺序');
    },
    onError: (err) => notify.error(err instanceof Error ? err.message : '保存同步顺序失败'),
    onSettled: () => queryClient.invalidateQueries({ queryKey: ['tasks'] }),
  });
  const orderedTasks = useMemo(() => [...tasks].sort((a, b) => {
    const aOrder = a.sort_order || Infinity;
    const bOrder = b.sort_order || Infinity;
    if (aOrder !== bOrder) return aOrder - bOrder;
    return priorityRank[a.priority ?? 'medium'] - priorityRank[b.priority ?? 'medium'];
  }), [tasks]);
  const showDragHandles = tasks.length > 1;
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 6 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates }),
  );

  const [selectedId, setSelectedId] = useState<string | null>(() => orderedTasks[0]?.id ?? null);
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [togglingId, setTogglingId] = useState<string | null>(null);
  const [confirmAction, setConfirmAction] = useState<TaskConfirmAction>(null);
  const [mirrorPreviewTaskId, setMirrorPreviewTaskId] = useState<string | null>(null);
  const [auditTask, setAuditTask] = useState<SyncTaskItem | null>(null);
  const [folderTargetsPath, setFolderTargetsPath] = useState<string | null>(null);

  const targetsByLocalPath = useMemo(() => groupTargetsByLocalPath(allTasks), [allTasks]);

  const renderTargetsTag = (task: SyncTaskItem) => {
    const key = normalizeLocalPath(task.local_path);
    const targets = targetsByLocalPath.get(key);
    if (!targets) return null;
    const failing = targets.some((t) => ['error', 'auth_expired', 'circuit_open'].includes(t.status));
    return (
      <Tooltip content="此本地目录同时同步到多个云盘，点击查看各目标的进度和错误">
        <Tag
          size="small"
          color={failing ? 'red' : 'blue'}
          type="light"
          style={{ cursor: 'pointer', flexShrink: 0 }}
          onClick={(e) => {
            e.stopPropagation();
            setFolderTargetsPath(key);
          }}
        >
          {targets.length} 个目标
        </Tag>
      </Tooltip>
    );
  };

  useEffect(() => {
    if (orderedTasks.length === 0) {
      setSelectedId(null);
      return;
    }
    setSelectedId((prev) => (prev && orderedTasks.some((t) => t.id === prev) ? prev : orderedTasks[0].id));
  }, [remote.id, orderedTasks]);

  const handleTaskDragEnd = ({ active, over }: DragEndEvent) => {
    if (!over || active.id === over.id || savingTaskOrder) return;
    const from = orderedTasks.findIndex((task) => task.id === active.id);
    const to = orderedTasks.findIndex((task) => task.id === over.id);
    if (from === -1 || to === -1) return;
    saveTaskOrder({ remoteId: remote.id, taskIds: arrayMove(orderedTasks, from, to).map((task) => task.id) });
  };

  const selectedTask = useMemo(
    () => tasks.find((t) => t.id === selectedId) ?? null,
    [tasks, selectedId],
  );

  const circuitTasks = useMemo(
    () => tasks.filter((t) => t.status === 'circuit_open'),
    [tasks],
  );
  const mirrorPreviewTask = circuitTasks.find((task) => task.id === mirrorPreviewTaskId && task.mirror_plan && task.delete_plan_id);
  const mirrorPlan = mirrorPreviewTask?.mirror_plan;

  const activeAclErrorTask = useMemo(() => {
    if (selectedTask && isTrimAclPermissionError(selectedTask.last_error)) {
      return selectedTask;
    }
    return tasks.find((t) => isTrimAclPermissionError(t.last_error)) ?? null;
  }, [selectedTask, tasks]);

  const isSelectedPaused = selectedTask
    ? selectedTask.status === 'paused' || !selectedTask.enabled
    : false;
  const isSelectedBusy = selectedTask
    ? ['queued', 'running', 'scanning', 'diffing'].includes(selectedTask.status)
    : false;
  // Connections whose driver exposes no content hash cannot rely on
  // size+mtime alone; surface the blind spot on the task page.
  const hashlessRemote = remote.hash_available === false;
  const driverLabel = DRIVER_META[remote.driver]?.label ?? remote.driver;

  const activeTransferByTask = useMemo(() => {
    const map = new Map<string, ActiveTransfer>();
    for (const transfer of activeTransfers) {
      if (!map.has(transfer.task_id)) map.set(transfer.task_id, transfer);
    }
    return map;
  }, [activeTransfers]);

  const renderTaskActivity = (task: SyncTaskItem) => {
    const isRunning = ['running', 'scanning', 'diffing'].includes(task.status);
    if (!isRunning) return null;
    const transfer = activeTransferByTask.get(task.id);
    if (!transfer) {
      const label =
        task.status === 'scanning'
          ? '正在扫描本地与云端目录…'
          : task.status === 'diffing'
            ? '正在比对变更…'
            : '正在准备同步…';
      return (
        <Text size="small" type="tertiary">
          {label}
        </Text>
      );
    }
    const percent =
      transfer.bytes_total > 0
        ? Math.min(100, Math.round((transfer.bytes_done / transfer.bytes_total) * 100))
        : 0;
    return (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 2, minWidth: 0, width: '100%' }}>
        <Progress percent={percent} showInfo={false} size="small" />
        <Text
          size="small"
          type="tertiary"
          className="cs-mono"
          ellipsis={{ showTooltip: true }}
          style={{ display: 'block', maxWidth: '100%' }}
        >
          {transfer.rel_path}
        </Text>
      </div>
    );
  };

  const renderLocalScan = (task: SyncTaskItem) =>
    task.last_local_scan ? (
      <LocalScanTag
        type={task.last_local_scan.type}
        reason={task.last_local_scan.reason}
        scannedAt={task.last_local_scan.scanned_at}
        withPrefix
      />
    ) : null;

  const renderEnabledSwitch = (task: SyncTaskItem) => (
    <Tooltip content="启用后参与自动同步与计划；关闭后任务停用">
      <span onClick={(e) => e.stopPropagation()} style={{ display: 'inline-flex' }}>
        <Switch
          size="small"
          checked={Boolean(task.enabled)}
          loading={togglingId === task.id}
          onChange={(next) => void handleToggleEnabled(task, next)}
        />
      </span>
    </Tooltip>
  );

  const renderStatusTag = (task: SyncTaskItem, label: string, tone: StatusTone) => {
    const tag = <StatusTag label={label} color={STATUS_TONE_TAG_COLOR[tone]} />;
    if (task.status !== 'paused' || !task.enabled) return tag;
    return (
      <Tooltip
        content={
          task.restore_pending
            ? '该任务从配置备份导入，确认本地目录无误后点击恢复；首次同步会全量扫描重建基线，计划删除文件时需先确认'
            : '任务已启用，但当前处于暂停状态；点击恢复继续调度'
        }
      >
        <span style={{ display: 'inline-flex' }}>{tag}</span>
      </Tooltip>
    );
  };

  const handleDeleteTask = async (target: SyncTaskItem) => {
    setBusyKey(`delete:${target.id}`);
    try {
      await api.deleteTask(target.id);
      notify.success(`已删除任务「${target.local_path}」`);
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '删除任务失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleConfirmDeleteTask = (target: SyncTaskItem) => {
    setConfirmAction({ kind: 'delete', task: target });
  };

  const handleTogglePauseTask = async (target: SyncTaskItem) => {
    const paused = target.status === 'paused' || !target.enabled;
    const action = paused ? 'resume' : 'pause';
    setBusyKey(`${action}:${target.id}`);
    try {
      if (paused) {
        if (!target.enabled) {
          await api.updateTask(target.id, { enabled: true });
        }
        if (target.status === 'paused') {
          await api.resumeTask(target.id);
        }
        notify.success(`已恢复任务「${target.local_path}」`);
      } else {
        await api.pauseTask(target.id);
        notify.info(`已暂停任务「${target.local_path}」`);
      }
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '切换任务运行状态失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleTriggerSync = async (task: SyncTaskItem) => {
    setBusyKey(`run:${task.id}`);
    try {
      const result = await api.runTask(task.id);
      notify.success(result.status === 'queued'
        ? `任务「${task.local_path}」已排队等待同步`
        : `已触发任务「${task.local_path}」立即同步`);
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleTriggerSamplingAudit = (task: SyncTaskItem) => {
    Modal.confirm({
      title: `开始「${task.local_path}」的抽样内容审计？`,
      content:
        '抽样审计会从容积未变化的基准文件中抽取一部分，下载云端内容并与本地逐字节比对，用于发现同大小同修改时间的替换。发现不一致只会生成冲突记录，不会自动覆盖任何一侧。',
      okText: '开始抽样审计',
      cancelText: '取消',
      onOk: async () => {
        setBusyKey(`sample-audit:${task.id}`);
        try {
          await api.startTaskAudit(task.id, { mode: 'sample' });
          notify.success(`已开始「${task.local_path}」的抽样内容审计`);
          setSelectedId(task.id);
          setAuditTask(task);
          onRefresh();
        } catch (err) {
          notify.error(err instanceof Error ? err.message : '启动抽样审计失败');
        } finally {
          setBusyKey(null);
        }
      },
    });
  };

  const handleTriggerRescan = (task: SyncTaskItem) => {
    setConfirmAction({ kind: 'rescan', task });
  };

  const handleOpenAuditHistory = (task: SyncTaskItem) => {
    setSelectedId(task.id);
    setAuditTask(task);
  };

  const handleTriggerAudit = (task: SyncTaskItem) => {
    Modal.confirm({
      title: `开始「${task.local_path}」的哈希校验？`,
      content:
        '全量哈希校验会完整读取本地文件内容，并只读取远端哈希/ETag 元数据；任务较大时可能持续较久、占用较多磁盘 IO 与 CPU。校验期间该任务会暂停普通同步。',
      okText: '开始校验',
      cancelText: '取消',
      onOk: async () => {
        setBusyKey(`audit:${task.id}`);
        try {
          await api.startTaskAudit(task.id);
          notify.success(`已开始「${task.local_path}」的哈希校验`);
          setSelectedId(task.id);
          setAuditTask(task);
          onRefresh();
        } catch (err) {
          notify.error(err instanceof Error ? err.message : '启动哈希校验失败');
        } finally {
          setBusyKey(null);
        }
      },
    });
  };

  const handleConfirmAction = async () => {
    if (!confirmAction) return;
    if (confirmAction.kind === 'delete') {
      await handleDeleteTask(confirmAction.task);
      setConfirmAction(null);
      return;
    }
    setBusyKey(`rescan:${confirmAction.task.id}`);
    try {
      const result = await api.rescanTask(confirmAction.task.id);
      notify.success(result.status === 'queued'
        ? `任务「${confirmAction.task.local_path}」已排队等待全量重扫`
        : `已触发任务「${confirmAction.task.local_path}」全量重扫`);
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '触发全量重扫失败');
    } finally {
      setBusyKey(null);
      setConfirmAction(null);
    }
  };

  const handleApproveCircuit = async (task: SyncTaskItem, recheck = false) => {
    setBusyKey(`approve:${task.id}`);
    try {
      if (task.delete_plan_id && !recheck) {
        const result = await api.approveTaskCircuit(task.id, task.delete_plan_id);
        const planLabel = isMirrorMode(task.mode) ? '镜像计划' : '删除计划';
        notify.success(result.status === 'queued' ? `已提交${planLabel}，任务已排队` : `已提交${planLabel}，正在重新核对`);
      } else {
        await api.runTask(task.id);
        notify.info(isMirrorMode(task.mode) ? '正在重新检查镜像计划' : '正在重新检查删除计划');
      }
      setMirrorPreviewTaskId(null);
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '提交执行计划失败');
      onRefresh();
    } finally {
      setBusyKey(null);
    }
  };

  const handleToggleEnabled = async (task: SyncTaskItem, next: boolean) => {
    setTogglingId(task.id);
    try {
      const isBusy = ['queued', 'running', 'scanning', 'diffing'].includes(task.status);
      if (!next && isBusy) {
        await api.pauseTask(task.id);
      }
      await api.updateTask(task.id, { enabled: next });
      if (next && task.status === 'paused') {
        await api.resumeTask(task.id);
      }
      notify.success(
        next ? `已启用任务「${task.local_path}」` : `已停用任务「${task.local_path}」`,
      );
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '切换启用状态失败');
    } finally {
      setTogglingId((prev) => (prev === task.id ? null : prev));
    }
  };

  const columns: ColumnProps<SyncTaskItem>[] = [
    {
      title: '同步目录',
      dataIndex: 'local_path',
      ellipsis: { showTitle: false },
      render: (_val, record) => (
        <div style={{ display: 'flex', alignItems: 'flex-start', gap: 8, minWidth: 0, width: '100%' }}>
          {showDragHandles && <TaskDragHandle task={record} />}
          <IconFolder style={{ color: 'var(--semi-color-text-2)', marginTop: 2, flexShrink: 0 }} />
          <div style={{ minWidth: 0, flex: 1 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0 }}>
              <Text
                strong
                className="cs-mono"
                ellipsis={{ showTooltip: true }}
                style={{ minWidth: 0, flex: '0 1 auto', maxWidth: '100%' }}
              >
                {record.local_path}
              </Text>
              {renderTargetsTag(record)}
              {remote.crypt_enabled && (
                <Tooltip content="继承此连接的 rclone crypt 端到端加密">
                  <IconLock size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                </Tooltip>
              )}
              {hashlessRemote && (
                <Tooltip content="此云盘不提供文件内容哈希；同大小同修改时间的内容替换可能被漏检，建议开启无哈希云盘抽样审计。">
                  <Tag size="small" color="amber" type="light" style={{ flexShrink: 0 }}>
                    无内容哈希
                  </Tag>
                </Tooltip>
              )}
            </div>
            <Text
              size="small"
              type="secondary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%', marginTop: 2 }}
            >
              {getSyncDirectionArrow(record.mode)} {record.remote_path}
            </Text>
          </div>
        </div>
      ),
    },
    {
      title: '同步方向',
      dataIndex: 'mode',
      width: 104,
      render: (mode: SyncTaskItem['mode']) => (
        <span title={SYNOLOGY_MODE_LABELS[mode]?.short ?? mode} style={{ display: 'inline-flex', maxWidth: '100%', minWidth: 0 }}>
          <Tag size="small" color={isMirrorMode(mode) ? 'orange' : 'grey'} type="light" style={{ whiteSpace: 'nowrap' }}>
            {SYNOLOGY_MODE_LABELS[mode]?.short ?? mode}
          </Tag>
        </span>
      ),
    },
    {
      title: '运行状态',
      dataIndex: 'status',
      width: 320,
      render: (status: string, record) => {
        const isRun = ['running', 'scanning', 'diffing'].includes(status);
        const isErr = status === 'circuit_open' || status === 'error' || status === 'auth_expired';
        const isPaused = status === 'paused' || !record.enabled;
        const tone: StatusTone = isErr
          ? 'error'
          : isRun
            ? 'syncing'
            : isPaused
              ? 'paused'
              : 'normal';
        const statusLabel =
          status === 'paused' && record.enabled
            ? '已暂停（已启用）'
            : getStatusTagMeta(status).label;
        const hasError = Boolean(record.last_error && record.last_error.trim());
        const isAclError = hasError && isTrimAclPermissionError(record.last_error);

        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
            <Space spacing={5}>
              {renderStatusTag(record, statusLabel, tone)}
              {record.audit_running && (
                <Tag size="small" color="blue" type="light">
                  哈希校验中
                </Tag>
              )}
              {isAclError ? (
                <Popover
                  trigger="click"
                  position="bottomLeft"
                  stopPropagation
                  content={
                    <div
                      style={{
                        maxWidth: 'min(480px, calc(100vw - 32px))',
                        padding: '10px 12px',
                        display: 'flex',
                        flexDirection: 'column',
                        gap: 8,
                      }}
                    >
                      <Text strong type="danger" size="small">
                        任务权限异常（{record.local_path}）
                      </Text>
                      <div
                        className="cs-code"
                        style={{
                          maxHeight: 160,
                          overflowY: 'auto',
                          whiteSpace: 'pre-wrap',
                          wordBreak: 'break-all',
                          color: 'var(--semi-color-danger)',
                        }}
                      >
                        {record.last_error}
                      </div>
                      <TrimAclHint
                        error={record.last_error}
                        localPath={record.local_path}
                        compact
                      />
                    </div>
                  }
                >
                  <Tag
                    size="small"
                    color="amber"
                    type="light"
                    style={{ cursor: 'pointer', flexShrink: 0 }}
                  >
                    权限排查
                  </Tag>
                </Popover>
              ) : (
                hasError && (
                  <Tooltip
                    content={
                      <div style={{ maxWidth: 340, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
                        {record.last_error}
                      </div>
                    }
                  >
                    <IconInfoCircle
                      size="small"
                      style={{
                        color: isErr ? 'var(--semi-color-danger)' : 'var(--semi-color-text-2)',
                        cursor: 'help',
                      }}
                    />
                  </Tooltip>
                )
              )}
            </Space>
            {renderTaskActivity(record)}
            <Space spacing={5} style={{ minWidth: 0, maxWidth: '100%' }}>
              <Text
                size="small"
                type="tertiary"
                className="cs-mono"
                ellipsis={{ showTooltip: true }}
                style={{ display: 'block', minWidth: 0 }}
              >
                {record.last_sync_at ? formatTimestamp(record.last_sync_at) : '尚未同步'}
              </Text>
              {renderLocalScan(record)}
            </Space>
          </div>
        );
      },
    },
    {
      title: '启用',
      dataIndex: 'enabled',
      width: 76,
      align: 'center',
      render: (_enabled: boolean, record) => renderEnabledSwitch(record),
    },
    {
      title: '操作',
      dataIndex: 'id',
      width: 116,
      align: 'right',
      render: (_id: string, record) => {
        const isBusy = ['queued', 'running', 'scanning', 'diffing'].includes(record.status);
        const isPaused = record.status === 'paused' || !record.enabled;
        return (
          <div
            onClick={(e) => e.stopPropagation()}
            style={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-end', gap: 2 }}
          >
            <Tooltip content="编辑任务">
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconEdit />}
                aria-label="编辑任务"
                onClick={() => {
                  setSelectedId(record.id);
                  onEditTask(record);
                }}
              />
            </Tooltip>
            <Dropdown
              trigger="click"
              position="bottomRight"
              render={
                <Dropdown.Menu>
                  <Dropdown.Item
                    icon={<IconSync />}
                    disabled={isBusy}
                    onClick={() => {
                      setSelectedId(record.id);
                      void handleTriggerSync(record);
                    }}
                  >
                    立即同步
                  </Dropdown.Item>
                  <Dropdown.Item
                    icon={<IconRedo />}
                    disabled={isBusy}
                    onClick={() => {
                      setSelectedId(record.id);
                      handleTriggerRescan(record);
                    }}
                  >
                    全量重扫
                  </Dropdown.Item>
                  <Dropdown.Item
                    icon={<IconHistory />}
                    disabled={isBusy || Boolean(record.audit_running)}
                    onClick={() => {
                      setSelectedId(record.id);
                      handleTriggerAudit(record);
                    }}
                  >
                    哈希校验
                  </Dropdown.Item>
                  {hashlessRemote && (
                    <Dropdown.Item
                      icon={<IconRedo />}
                      disabled={isBusy || Boolean(record.audit_running)}
                      onClick={() => {
                        setSelectedId(record.id);
                        handleTriggerSamplingAudit(record);
                      }}
                    >
                      抽样审计
                    </Dropdown.Item>
                  )}
                  <Dropdown.Item
                    icon={<IconHistory />}
                    onClick={() => {
                      setSelectedId(record.id);
                      handleOpenAuditHistory(record);
                    }}
                  >
                    校验历史
                  </Dropdown.Item>
                  <Dropdown.Item
                    icon={isPaused ? <IconPlay /> : <IconPause />}
                    onClick={() => {
                      setSelectedId(record.id);
                      void handleTogglePauseTask(record);
                    }}
                  >
                    {isPaused ? '恢复' : '暂停'}
                  </Dropdown.Item>
                  <Dropdown.Divider />
                  <Dropdown.Item
                    type="danger"
                    icon={<IconDelete />}
                    onClick={() => {
                      setSelectedId(record.id);
                      handleConfirmDeleteTask(record);
                    }}
                  >
                    删除
                  </Dropdown.Item>
                </Dropdown.Menu>
              }
            >
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconMore />}
                loading={
                  busyKey === `run:${record.id}` ||
                  busyKey === `rescan:${record.id}` ||
                  busyKey === `pause:${record.id}` ||
                  busyKey === `resume:${record.id}` ||
                  busyKey === `delete:${record.id}`
                }
              >
                更多
              </Button>
            </Dropdown>
          </div>
        );
      },
    },
  ];

  const toolbarHeader = isMobile ? (
    <div
      style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between',
        gap: 8,
      }}
    >
      <Space spacing={6} align="center">
        <Text strong>同步任务</Text>
        <Tag size="small" color="grey" type="light">
          {tasks.length}
        </Tag>
      </Space>
      <Button
        size="small"
        theme="solid"
        type="primary"
        icon={<IconPlus />}
        onClick={onCreateTask}
      >
        创建任务
      </Button>
    </div>
  ) : (
    <div
      style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between',
        gap: 8,
        flexWrap: 'wrap',
      }}
    >
      <Space wrap spacing={8}>
        <Button
          size="small"
          theme="solid"
          type="primary"
          icon={<IconPlus />}
          onClick={onCreateTask}
        >
          创建
        </Button>

        <Button
          size="small"
          theme="light"
          type="tertiary"
          icon={<IconEdit />}
          disabled={!selectedTask}
          onClick={() => selectedTask && onEditTask(selectedTask)}
        >
          编辑
        </Button>

        {selectedTask ? (
          <Popconfirm
            title={`确认删除同步任务「${selectedTask.local_path}」？`}
            content="仅移除任务配置与同步状态记录，不会删除本地 NAS 及云端已有文件。"
            okType="danger"
            okText="确认删除"
            cancelText="取消"
            onConfirm={async () => {
              await handleDeleteTask(selectedTask);
            }}
          >
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconDelete />}
              loading={busyKey === `delete:${selectedTask.id}`}
            >
              删除
            </Button>
          </Popconfirm>
        ) : (
          <Button size="small" theme="light" type="tertiary" icon={<IconDelete />} disabled>
            删除
          </Button>
        )}

        <Button
          size="small"
          theme="light"
          type="tertiary"
          icon={isSelectedPaused ? <IconPlay /> : <IconPause />}
          disabled={!selectedTask}
          loading={
            Boolean(selectedTask) &&
            (busyKey === `pause:${selectedTask?.id}` || busyKey === `resume:${selectedTask?.id}`)
          }
          onClick={() => selectedTask && void handleTogglePauseTask(selectedTask)}
        >
          {isSelectedPaused ? '恢复' : '暂停'}
        </Button>

        <Dropdown
          trigger="click"
          position="bottomLeft"
          render={
            <Dropdown.Menu>
              <Dropdown.Item
                icon={<IconSync />}
                disabled={!selectedTask || isSelectedBusy}
                onClick={() => selectedTask && void handleTriggerSync(selectedTask)}
              >
                立即同步此任务
              </Dropdown.Item>
              <Dropdown.Item
                icon={<IconRedo />}
                disabled={!selectedTask || isSelectedBusy}
                onClick={() => selectedTask && handleTriggerRescan(selectedTask)}
              >
                全量重扫
              </Dropdown.Item>
              <Dropdown.Item
                icon={<IconHistory />}
                disabled={!selectedTask || isSelectedBusy || Boolean(selectedTask?.audit_running)}
                onClick={() => selectedTask && handleTriggerAudit(selectedTask)}
              >
                哈希校验
              </Dropdown.Item>
              <Dropdown.Item
                icon={<IconHistory />}
                disabled={!selectedTask}
                onClick={() => selectedTask && handleOpenAuditHistory(selectedTask)}
              >
                校验历史
              </Dropdown.Item>
            </Dropdown.Menu>
          }
        >
          <Button
            size="small"
            theme="light"
            type="tertiary"
            disabled={!selectedTask}
            loading={
              Boolean(selectedTask) &&
              (busyKey === `run:${selectedTask?.id}` || busyKey === `rescan:${selectedTask?.id}`)
            }
            icon={<IconChevronDown />}
            iconPosition="right"
          >
            操作
          </Button>
        </Dropdown>
      </Space>

    </div>
  );

  const content = (
    <div className="cs-stack">
      {/* Circuit Breaker Alert Banners */}
      {circuitTasks.map((ct) => (
        <Banner
          key={ct.id}
          fullMode={false}
          type="warning"
          bordered
          closeIcon={null}
          description={
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 12,
                flexWrap: 'wrap',
              }}
            >
              <span>
                <strong>{isMirrorMode(ct.mode) ? '镜像执行待确认' : '防误删熔断'}（{ct.local_path}）</strong>{' '}
                {ct.last_error || '本次同步计划删除文件数超过安全阈值，已暂停执行。'}
              </span>
              {ct.mirror_plan && ct.delete_plan_id ? (
                <Button
                  size="small"
                  theme="solid"
                  type="danger"
                  icon={<IconAlertTriangle />}
                  loading={busyKey === `approve:${ct.id}`}
                  onClick={() => setMirrorPreviewTaskId(ct.id)}
                >
                  查看镜像执行计划
                </Button>
              ) : ct.delete_plan_id ? (
                <Popconfirm
                  title={`批准「${ct.local_path}」的本次删除计划？`}
                  content={
                    ct.last_error ||
                    '请确认这些删除操作符合预期，批准后引擎将重新核对并继续执行。'
                  }
                  okType="danger"
                  okText="批准执行"
                  cancelText="取消"
                  onConfirm={async () => {
                    await handleApproveCircuit(ct);
                  }}
                >
                  <Button
                    size="small"
                    theme="solid"
                    type="danger"
                    icon={<IconAlertTriangle />}
                    loading={busyKey === `approve:${ct.id}`}
                  >
                    批准本次删除计划
                  </Button>
                </Popconfirm>
              ) : (
                <Button
                  size="small"
                  theme="light"
                  type="warning"
                  icon={<IconSync />}
                  loading={busyKey === `approve:${ct.id}`}
                  onClick={() => void handleApproveCircuit(ct)}
                >
                  {isMirrorMode(ct.mode) ? '重新检查镜像计划' : '重新检查删除计划'}
                </Button>
              )}
            </div>
          }
        />
      ))}

      {mirrorPreviewTask && mirrorPlan && (
        <Modal
          visible
          title="确认镜像同步"
          width="min(560px, calc(100vw - 32px))"
          maskClosable={false}
          onCancel={() => setMirrorPreviewTaskId(null)}
          footer={
            <Space wrap>
              <Button onClick={() => setMirrorPreviewTaskId(null)}>取消</Button>
              <Button
                disabled={busyKey === `approve:${mirrorPreviewTask.id}`}
                onClick={() => void handleApproveCircuit(mirrorPreviewTask, true)}
              >
                重新扫描
              </Button>
              <Button
                theme="solid"
                type="danger"
                loading={busyKey === `approve:${mirrorPreviewTask.id}`}
                onClick={() => void handleApproveCircuit(mirrorPreviewTask)}
              >
                确认执行镜像同步
              </Button>
            </Space>
          }
        >
          <div className="cs-stack">
            <Text style={{ overflowWrap: 'anywhere' }}>
              NAS {mirrorPreviewTask.local_path} {getSyncDirectionArrow(mirrorPreviewTask.mode)} 云盘 {mirrorPreviewTask.remote_path}
            </Text>
            <Text>{mirrorPreviewTask.last_error}</Text>
            <div className="cs-grid-2">
              <Text>新增文件 {mirrorPlan.added_files}</Text>
              <Text>覆盖文件 {mirrorPlan.overwritten_files}</Text>
              <Text>清理文件 {mirrorPlan.deleted_files}</Text>
              <Text>清理目录 {mirrorPlan.deleted_dirs}</Text>
              <Text>预计清理容量 {formatBytes(mirrorPlan.deleted_bytes)}</Text>
            </div>
            {mirrorPlan.deletions.length > 0 && (
              <div>
                <Text strong>目标端待清理路径</Text>
                <ul className="cs-mono" style={{ maxHeight: 220, overflow: 'auto', overflowWrap: 'anywhere' }}>
                  {mirrorPlan.deletions.map((entry) => <li key={entry.path}>{entry.path}{entry.is_directory ? '/' : ''}</li>)}
                </ul>
                {mirrorPlan.deletions.length < mirrorPlan.deleted_files + mirrorPlan.deleted_dirs && (
                  <Text type="tertiary">显示前 {mirrorPlan.deletions.length} 项</Text>
                )}
              </div>
            )}
          </div>
        </Modal>
      )}

      {hashlessRemote && (
        <Banner
          fullMode={false}
          type="info"
          bordered
          closeIcon={null}
          description={
            <span>
              <strong>{driverLabel} 不提供文件内容哈希：</strong>
              仅靠大小和修改时间判断时，同大小同修改时间的内容替换可能被漏检。可在「全局设置 → 同步与校验」开启无哈希云盘抽样审计，或点击任务的「抽样审计」手动检查；发现不一致会生成冲突记录，不会自动覆盖任何一侧。
            </span>
          }
        />
      )}

      {!isMobile && activeAclErrorTask && (
        <TrimAclHint
          error={activeAclErrorTask.last_error}
          localPath={activeAclErrorTask.local_path}
        />
      )}

      <Card
        header={toolbarHeader}
        headerLine
        headerStyle={{ padding: '10px 14px' }}
        bodyStyle={{ padding: 0 }}
      >
        {showDragHandles && (
          <Text size="small" type="tertiary" style={{ display: 'block', padding: '8px 14px' }}>
            拖动把手调整同步顺序，越靠前越优先。
          </Text>
        )}
        {loading && tasks.length === 0 ? (
          showCardLayout ? (
            <ListSkeleton rows={4} />
          ) : (
            <TableSkeleton rows={4} />
          )
        ) : showCardLayout ? (
          tasks.length === 0 ? (
            <EmptyState
              variant="noContent"
              title="该连接下尚无同步任务"
              description="点击上方「创建」按钮，绑定本地 NAS 目录与云端路径"
            />
          ) : (
              <List
                size="small"
                split
                dataSource={orderedTasks}
                renderItem={(record) => {
                  const isSelected = selectedTask?.id === record.id;
                  const isRun = ['running', 'scanning', 'diffing'].includes(record.status);
                  const isBusy = isRun || record.status === 'queued';
                  const isErr =
                    record.status === 'circuit_open' ||
                    record.status === 'error' ||
                    record.status === 'auth_expired';
                  const isPaused = record.status === 'paused' || !record.enabled;
                  const tone: StatusTone = isErr
                    ? 'error'
                    : isRun
                      ? 'syncing'
                      : isPaused
                        ? 'paused'
                        : 'normal';
                  const hasError = Boolean(record.last_error && record.last_error.trim());

                  return (
                    <SortableTaskCard
                      key={record.id}
                      taskId={record.id}
                      className={`cs-mobile-card-item ${isSelected ? 'cs-mobile-card-item-selected' : ''}`}
                      onClick={() => setSelectedId(record.id)}
                      main={
                        <div className="cs-mobile-card-body">
                          <div className="cs-mobile-card-row">
                            <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                              {showDragHandles && <TaskDragHandle task={record} />}
                              <IconFolder style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                              <Text
                                strong
                                className="cs-mono"
                                ellipsis={{ showTooltip: false }}
                                style={{ minWidth: 0 }}
                              >
                                {record.local_path}
                              </Text>
                              {renderTargetsTag(record)}
                              {remote.crypt_enabled && (
                                <IconLock size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                              )}
                            </div>
                            <span style={{ flexShrink: 0 }}>{renderEnabledSwitch(record)}</span>
                          </div>

                          <Text
                            size="small"
                            type="secondary"
                            className="cs-mono"
                            style={{ wordBreak: 'break-all' }}
                          >
                            {getSyncDirectionArrow(record.mode)} {record.remote_path}
                          </Text>

                          <Space spacing={6} wrap>
                            <Tag size="small" color={isMirrorMode(record.mode) ? 'orange' : 'grey'} type="light">
                              {SYNOLOGY_MODE_LABELS[record.mode]?.short ?? record.mode}
                            </Tag>
                            {renderStatusTag(
                              record,
                              record.status === 'paused' && record.enabled
                                ? '已暂停（已启用）'
                                : getStatusTagMeta(record.status).label,
                              tone,
                            )}
                            {record.audit_running && (
                              <Tag size="small" color="blue" type="light">
                                哈希校验中
                              </Tag>
                            )}
                            {hashlessRemote && (
                              <Tooltip content="此云盘不提供文件内容哈希；同大小同修改时间的内容替换可能被漏检。">
                                <Tag size="small" color="amber" type="light">
                                  无内容哈希
                                </Tag>
                              </Tooltip>
                            )}
                            <Text size="small" type="tertiary" className="cs-mono">
                              {record.last_sync_at ? formatTimestamp(record.last_sync_at) : '尚未同步'}
                            </Text>
                            {renderLocalScan(record)}
                          </Space>

                          {record.last_local_scan?.reason && (
                            <Text size="small" type="tertiary" style={{ wordBreak: 'break-word' }}>
                              扫描原因：{record.last_local_scan.reason}
                            </Text>
                          )}

                          {renderTaskActivity(record)}

                          <Text size="small" type="tertiary">
                            删除：{DELETE_POLICY_LABELS[record.delete_policy] ?? record.delete_policy} · 冲突：
                            {CONFLICT_POLICY_LABELS[record.conflict_policy] ?? record.conflict_policy}
                          </Text>

                          {hasError && (
                            <>
                              <Text size="small" type="danger" style={{ wordBreak: 'break-word' }}>
                                {record.last_error}
                              </Text>
                              <TrimAclHint
                                error={record.last_error}
                                localPath={record.local_path}
                                compact
                              />
                            </>
                          )}

                          <div
                            className="cs-mobile-card-actions"
                            onClick={(e) => e.stopPropagation()}
                          >
                            <Button
                              size="small"
                              theme="light"
                              type="primary"
                              icon={<IconSync />}
                              disabled={isBusy}
                              loading={busyKey === `run:${record.id}`}
                              onClick={() => {
                                setSelectedId(record.id);
                                void handleTriggerSync(record);
                              }}
                            >
                              同步
                            </Button>
                            <Button
                              size="small"
                              theme="light"
                              type="tertiary"
                              icon={<IconEdit />}
                              onClick={() => {
                                setSelectedId(record.id);
                                onEditTask(record);
                              }}
                            >
                              编辑
                            </Button>
                            <Button
                              size="small"
                              theme="light"
                              type="tertiary"
                              icon={isPaused ? <IconPlay /> : <IconPause />}
                              loading={
                                busyKey === `pause:${record.id}` ||
                                busyKey === `resume:${record.id}`
                              }
                              onClick={() => {
                                setSelectedId(record.id);
                                void handleTogglePauseTask(record);
                              }}
                            >
                              {isPaused ? '恢复' : '暂停'}
                            </Button>
                            <Dropdown
                              trigger="click"
                              position="bottomRight"
                              render={
                                <Dropdown.Menu>
                                  <Dropdown.Item
                                    icon={<IconRedo />}
                                    disabled={isBusy}
                                    onClick={() => {
                                      setSelectedId(record.id);
                                      handleTriggerRescan(record);
                                    }}
                                  >
                                    全量重扫
                                  </Dropdown.Item>
                                  <Dropdown.Item
                                    icon={<IconHistory />}
                                    disabled={isBusy || Boolean(record.audit_running)}
                                    onClick={() => {
                                      setSelectedId(record.id);
                                      handleTriggerAudit(record);
                                    }}
                                  >
                                    哈希校验
                                  </Dropdown.Item>
                                  {hashlessRemote && (
                                    <Dropdown.Item
                                      icon={<IconRedo />}
                                      disabled={isBusy || Boolean(record.audit_running)}
                                      onClick={() => {
                                        setSelectedId(record.id);
                                        handleTriggerSamplingAudit(record);
                                      }}
                                    >
                                      抽样审计
                                    </Dropdown.Item>
                                  )}
                                  <Dropdown.Item
                                    icon={<IconHistory />}
                                    onClick={() => {
                                      setSelectedId(record.id);
                                      handleOpenAuditHistory(record);
                                    }}
                                  >
                                    校验历史
                                  </Dropdown.Item>
                                  <Dropdown.Divider />
                                  <Dropdown.Item
                                    type="danger"
                                    icon={<IconDelete />}
                                    onClick={() => {
                                      setSelectedId(record.id);
                                      handleConfirmDeleteTask(record);
                                    }}
                                  >
                                    删除任务
                                  </Dropdown.Item>
                                </Dropdown.Menu>
                              }
                            >
                              <Button
                                size="small"
                                theme="light"
                                type="tertiary"
                                loading={
                                  busyKey === `rescan:${record.id}` ||
                                  busyKey === `delete:${record.id}`
                                }
                                icon={<IconChevronDown />}
                                iconPosition="right"
                              >
                                更多
                              </Button>
                            </Dropdown>
                          </div>
                        </div>
                      }
                    />
                  );
                }}
              />
          )
        ) : (
          <Table
            size="small"
            rowKey="id"
            columns={columns}
            dataSource={orderedTasks}
            components={{ body: { row: SortableTaskRow } }}
            pagination={false}
            scroll={{ x: 'max(100%, 680px)' }}
            empty={
              <EmptyState
                variant="noContent"
                title="该连接下尚无同步任务"
                description="点击左上角「创建」按钮，绑定本地 NAS 目录与云端路径"
              />
            }
            onRow={(record) => ({
              className: selectedTask?.id === record?.id ? 'cs-row-selected' : '',
              style: { cursor: 'pointer' },
              onClick: () => {
                if (record) setSelectedId(record.id);
              },
            })}
          />
        )}
      </Card>

      <SideSheet
        visible={Boolean(confirmAction)}
        title={confirmAction?.kind === 'delete' ? '确认删除同步任务' : '确认全量重扫'}
        placement="right"
        width="min(520px, 100vw)"
        className="cs-app-drawer"
        onCancel={
          confirmAction && busyKey === `${confirmAction.kind}:${confirmAction.task.id}`
            ? undefined
            : () => setConfirmAction(null)
        }
        footer={
          <div className="cs-modal-footer">
            <Text size="small" type="tertiary">
              {confirmAction?.kind === 'delete'
                ? '只删除任务配置，不会删除已有文件'
                : '全量重扫期间任务将暂停增量同步'}
            </Text>
            <Space spacing={8}>
              <Button theme="borderless" type="tertiary" onClick={() => setConfirmAction(null)}>
                取消
              </Button>
              <Button
                theme="solid"
                type={confirmAction?.kind === 'delete' ? 'danger' : 'primary'}
                loading={
                  Boolean(confirmAction) &&
                  busyKey === `${confirmAction?.kind}:${confirmAction?.task.id}`
                }
                onClick={() => void handleConfirmAction()}
              >
                {confirmAction?.kind === 'delete' ? '确认删除' : '确认重扫'}
              </Button>
            </Space>
          </div>
        }
      >
        {confirmAction && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            <Text>
              {confirmAction.kind === 'delete'
                ? `确认删除同步任务「${confirmAction.task.local_path}」？`
                : `确认对「${confirmAction.task.local_path}」执行全量重扫？`}
            </Text>
            <Banner
              fullMode={false}
              type="warning"
              bordered
              closeIcon={null}
              description={
                confirmAction.kind === 'delete'
                  ? '仅移除任务配置与同步状态记录，不会删除本地 NAS 及云端已有文件。'
                  : '将重置该任务的增量游标并全量比对本地与云端目录树，可能耗时较长。'
              }
            />
          </div>
        )}
      </SideSheet>

      <LocalFolderTargetsSheet
        visible={Boolean(folderTargetsPath)}
        localPath={folderTargetsPath}
        targets={folderTargetsPath ? targetsByLocalPath.get(folderTargetsPath) ?? [] : []}
        remotes={remotes}
        taskProgress={taskProgress}
        activeTransfers={activeTransfers}
        onClose={() => setFolderTargetsPath(null)}
      />

      <AuditHistoryModal
        visible={Boolean(auditTask)}
        task={auditTask}
        onClose={() => setAuditTask(null)}
        onChanged={onRefresh}
      />
    </div>
  );

  return (
    <DndContext
      sensors={sensors}
      collisionDetection={rectIntersection}
      onDragEnd={handleTaskDragEnd}
      accessibility={{
        screenReaderInstructions: {
          draggable: '按空格键拾取任务，使用上下方向键移动，再按空格键保存顺序。按 Escape 取消拖动。',
        },
      }}
    >
      <SortableContext items={orderedTasks} strategy={verticalListSortingStrategy} disabled={savingTaskOrder}>
        {content}
      </SortableContext>
    </DndContext>
  );
}
