import { useEffect, useMemo, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Dropdown,
  List,
  Modal,
  Popconfirm,
  Popover,
  Space,
  Spin,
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
  IconInfoCircle,
  IconLock,
  IconPause,
  IconPlay,
  IconPlus,
  IconRedo,
  IconSync,
} from '@douyinfe/semi-icons';
import { api, type RemoteItem, type SyncTaskItem } from '../../lib/api';
import { isTrimAclPermissionError } from '../../lib/aclDiagnosis';
import { SYNOLOGY_MODE_LABELS, getSyncDirectionArrow } from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DELETE_POLICY_LABELS,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { useViewport } from '../../lib/useViewport';
import { EmptyState, ListSkeleton, StatusBadge, TableSkeleton, type StatusTone } from '../SemiFeedback';
import TrimAclHint from '../TrimAclHint';

const { Text } = Typography;

export interface TaskListTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  loading?: boolean;
  fetching?: boolean;
  onRefresh: () => void;
  onCreateTask: () => void;
  onEditTask: (task: SyncTaskItem) => void;
}

export default function TaskListTab({
  remote,
  tasks,
  loading = false,
  fetching = false,
  onRefresh,
  onCreateTask,
  onEditTask,
}: TaskListTabProps) {
  const { isMobile } = useViewport();
  const [selectedId, setSelectedId] = useState<string | null>(() => tasks[0]?.id ?? null);
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [togglingId, setTogglingId] = useState<string | null>(null);

  useEffect(() => {
    if (tasks.length === 0) {
      setSelectedId(null);
      return;
    }
    setSelectedId((prev) => (prev && tasks.some((t) => t.id === prev) ? prev : tasks[0].id));
  }, [remote.id, tasks]);

  const selectedTask = useMemo(
    () => tasks.find((t) => t.id === selectedId) ?? null,
    [tasks, selectedId],
  );

  const circuitTasks = useMemo(
    () => tasks.filter((t) => t.status === 'circuit_open'),
    [tasks],
  );

  const activeAclErrorTask = useMemo(() => {
    if (selectedTask && isTrimAclPermissionError(selectedTask.last_error)) {
      return selectedTask;
    }
    return tasks.find((t) => isTrimAclPermissionError(t.last_error)) ?? null;
  }, [selectedTask, tasks]);

  const isSelectedPaused = selectedTask
    ? selectedTask.status === 'paused' || !selectedTask.enabled
    : false;
  const isSelectedRunning = selectedTask
    ? ['running', 'scanning', 'diffing'].includes(selectedTask.status)
    : false;

  const handleDeleteSelected = async () => {
    if (!selectedTask) return;
    setBusyKey(`delete:${selectedTask.id}`);
    try {
      await api.deleteTask(selectedTask.id);
      notify.success(`已删除任务「${selectedTask.local_path}」`);
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '删除任务失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleTogglePauseSelected = async () => {
    if (!selectedTask) return;
    const action = isSelectedPaused ? 'resume' : 'pause';
    setBusyKey(`${action}:${selectedTask.id}`);
    try {
      if (isSelectedPaused) {
        if (!selectedTask.enabled) {
          await api.updateTask(selectedTask.id, { enabled: true });
        }
        if (selectedTask.status === 'paused') {
          await api.resumeTask(selectedTask.id);
        }
        notify.success(`已恢复任务「${selectedTask.local_path}」`);
      } else {
        await api.pauseTask(selectedTask.id);
        notify.info(`已暂停任务「${selectedTask.local_path}」`);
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
      await api.runTask(task.id);
      notify.success(`已触发任务「${task.local_path}」立即同步`);
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleTriggerRescan = (task: SyncTaskItem) => {
    Modal.confirm({
      title: `确认对「${task.local_path}」执行全量重扫？`,
      content: '将重置该任务的增量游标并全量比对本地与云端目录树，可能耗时较长。',
      okText: '确认重扫',
      cancelText: '取消',
      onOk: async () => {
        setBusyKey(`rescan:${task.id}`);
        try {
          await api.rescanTask(task.id);
          notify.success(`已触发任务「${task.local_path}」全量重扫`);
          onRefresh();
        } catch (err) {
          notify.error(err instanceof Error ? err.message : '触发全量重扫失败');
        } finally {
          setBusyKey(null);
        }
      },
    });
  };

  const handleApproveCircuit = async (task: SyncTaskItem) => {
    setBusyKey(`approve:${task.id}`);
    try {
      if (task.delete_plan_id) {
        await api.approveTaskCircuit(task.id, task.delete_plan_id);
        notify.success(`已批准「${task.local_path}」的本次删除计划，正在恢复同步`);
      } else {
        await api.runTask(task.id);
        notify.info(`已重新检查「${task.local_path}」的删除计划`);
      }
      onRefresh();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '批准删除计划失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleToggleEnabled = async (task: SyncTaskItem, next: boolean) => {
    setTogglingId(task.id);
    try {
      const isRunning = ['running', 'scanning', 'diffing'].includes(task.status);
      if (!next && isRunning) {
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
              {remote.crypt_enabled && (
                <Tooltip content="继承此连接的 rclone crypt 端到端加密">
                  <IconLock size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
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
      width: 112,
      render: (mode: SyncTaskItem['mode']) => (
        <Tag size="small" color="grey" type="light" style={{ whiteSpace: 'nowrap' }}>
          {SYNOLOGY_MODE_LABELS[mode]?.short ?? mode}
        </Tag>
      ),
    },
    {
      title: '删除 / 冲突策略',
      dataIndex: 'delete_policy',
      width: 186,
      render: (_val, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <Text size="small" type="secondary">
            删除：{DELETE_POLICY_LABELS[record.delete_policy] ?? record.delete_policy}
          </Text>
          <Text size="small" type="tertiary">
            冲突：{CONFLICT_POLICY_LABELS[record.conflict_policy] ?? record.conflict_policy}
          </Text>
        </div>
      ),
    },
    {
      title: '运行状态',
      dataIndex: 'status',
      width: 184,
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
        const statusLabel = getStatusTagMeta(status).label;
        const hasError = Boolean(record.last_error && record.last_error.trim());
        const isAclError = hasError && isTrimAclPermissionError(record.last_error);

        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
            <Space spacing={5}>
              <StatusBadge
                tone={tone}
                label={statusLabel}
                textType={isErr ? 'danger' : isPaused ? 'tertiary' : 'secondary'}
              />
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
            <Text size="small" type="tertiary" className="cs-mono" style={{ whiteSpace: 'nowrap' }}>
              {record.last_sync_at ? formatTimestamp(record.last_sync_at) : '尚未同步'}
            </Text>
          </div>
        );
      },
    },
    {
      title: '启用',
      dataIndex: 'enabled',
      width: 68,
      align: 'center',
      render: (enabled: boolean, record) => (
        <span onClick={(e) => e.stopPropagation()}>
          <Switch
            size="small"
            checked={Boolean(enabled)}
            loading={togglingId === record.id}
            onChange={(next) => void handleToggleEnabled(record, next)}
          />
        </span>
      ),
    },
  ];

  const toolbarHeader = (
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
              await handleDeleteSelected();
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
          onClick={() => void handleTogglePauseSelected()}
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
                disabled={!selectedTask || isSelectedRunning}
                onClick={() => selectedTask && void handleTriggerSync(selectedTask)}
              >
                立即同步此任务
              </Dropdown.Item>
              <Dropdown.Item
                icon={<IconRedo />}
                disabled={!selectedTask || isSelectedRunning}
                onClick={() => selectedTask && handleTriggerRescan(selectedTask)}
              >
                全量重扫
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

      {tasks.length > 0 && !isMobile && (
        <Text size="small" type="tertiary">
          双击行可快速编辑
        </Text>
      )}
    </div>
  );

  return (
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
                <strong>防误删熔断（{ct.local_path}）：</strong>
                {ct.last_error || '本次同步计划删除文件数超过安全阈值，已暂停执行。'}
              </span>
              {ct.delete_plan_id ? (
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
                  重新检查删除计划
                </Button>
              )}
            </div>
          }
        />
      ))}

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
        {loading && tasks.length === 0 ? (
          isMobile ? (
            <ListSkeleton rows={4} />
          ) : (
            <TableSkeleton rows={4} />
          )
        ) : isMobile ? (
          tasks.length === 0 ? (
            <EmptyState
              variant="noContent"
              title="该连接下尚无同步任务"
              description="点击上方「创建」按钮，绑定本地 NAS 目录与云端路径"
            />
          ) : (
            <Spin spinning={fetching && tasks.length > 0}>
              <List
                size="small"
                split
                dataSource={tasks}
                renderItem={(record) => {
                  const isSelected = selectedTask?.id === record.id;
                  const isRun = ['running', 'scanning', 'diffing'].includes(record.status);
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
                    <List.Item
                      key={record.id}
                      className={`cs-mobile-card-item ${isSelected ? 'cs-mobile-card-item-selected' : ''}`}
                      onClick={() => setSelectedId(record.id)}
                      main={
                        <div className="cs-mobile-card-body">
                          <div className="cs-mobile-card-row">
                            <div style={{ display: 'flex', alignItems: 'center', gap: 6, minWidth: 0, flex: 1 }}>
                              <IconFolder style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                              <Text
                                strong
                                className="cs-mono"
                                ellipsis={{ showTooltip: false }}
                                style={{ minWidth: 0 }}
                              >
                                {record.local_path}
                              </Text>
                              {remote.crypt_enabled && (
                                <IconLock size="small" style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }} />
                              )}
                            </div>
                            <span onClick={(e) => e.stopPropagation()} style={{ flexShrink: 0 }}>
                              <Switch
                                size="small"
                                checked={Boolean(record.enabled)}
                                loading={togglingId === record.id}
                                onChange={(next) => void handleToggleEnabled(record, next)}
                              />
                            </span>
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
                            <Tag size="small" color="grey" type="light">
                              {SYNOLOGY_MODE_LABELS[record.mode]?.short ?? record.mode}
                            </Tag>
                            <StatusBadge
                              tone={tone}
                              label={getStatusTagMeta(record.status).label}
                              textType={isErr ? 'danger' : isPaused ? 'tertiary' : 'secondary'}
                            />
                            <Text size="small" type="tertiary" className="cs-mono">
                              {record.last_sync_at ? formatTimestamp(record.last_sync_at) : '尚未同步'}
                            </Text>
                          </Space>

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
                              disabled={isRun}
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
                          </div>
                        </div>
                      }
                    />
                  );
                }}
              />
            </Spin>
          )
        ) : (
          <Table
            size="small"
            rowKey="id"
            loading={fetching && tasks.length > 0}
            columns={columns}
            dataSource={tasks}
            pagination={false}
            scroll={{ x: 'max(100%, 780px)' }}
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
              onDoubleClick: () => {
                if (!record) return;
                setSelectedId(record.id);
                onEditTask(record);
              },
            })}
          />
        )}
      </Card>
    </div>
  );
}
