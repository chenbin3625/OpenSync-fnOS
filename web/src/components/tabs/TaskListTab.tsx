import { useEffect, useMemo, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Dropdown,
  Empty,
  Modal,
  Popconfirm,
  Space,
  Switch,
  Table,
  Tag,
  Toast,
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
  IconRefresh,
  IconSync,
} from '@douyinfe/semi-icons';
import { api, type RemoteItem, type SyncTaskItem } from '../../lib/api';
import {
  SYNOLOGY_MODE_LABELS,
  decomposeIgnoreRules,
  formatSpeedLimitHint,
} from '../../lib/cloudsync';
import {
  CONFLICT_POLICY_LABELS,
  DELETE_POLICY_LABELS,
  formatTimestamp,
  getStatusTagMeta,
} from '../../lib/format';

const { Text } = Typography;

export interface TaskListTabProps {
  remote: RemoteItem;
  tasks: SyncTaskItem[];
  enableBetaBidiSync: boolean;
  onRefresh: () => void;
  onCreateTask: () => void;
  onEditTask: (task: SyncTaskItem) => void;
}

function formatMassDeleteThresholdPct(raw?: number): number {
  if (!raw || raw <= 0) return 50;
  return raw <= 1 ? Math.round(raw * 100) : Math.min(100, Math.round(raw));
}

export default function TaskListTab({
  remote,
  tasks,
  enableBetaBidiSync,
  onRefresh,
  onCreateTask,
  onEditTask,
}: TaskListTabProps) {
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

  const isSelectedPaused = selectedTask
    ? selectedTask.status === 'paused' || !selectedTask.enabled
    : false;
  const isSelectedRunning = selectedTask
    ? ['running', 'scanning', 'diffing'].includes(selectedTask.status)
    : false;

  const selectedIgnoreSummary = useMemo(() => {
    if (!selectedTask) return null;
    return decomposeIgnoreRules(selectedTask.ignore_rules);
  }, [selectedTask]);

  const handleDeleteSelected = async () => {
    if (!selectedTask) return;
    setBusyKey(`delete:${selectedTask.id}`);
    try {
      await api.deleteTask(selectedTask.id);
      Toast.success(`已删除任务「${selectedTask.name}」`);
      onRefresh();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '删除任务失败');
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
        Toast.success(`已恢复任务「${selectedTask.name}」`);
      } else {
        await api.pauseTask(selectedTask.id);
        Toast.info(`已暂停任务「${selectedTask.name}」`);
      }
      onRefresh();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '切换任务运行状态失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleTriggerSync = async (task: SyncTaskItem) => {
    setBusyKey(`run:${task.id}`);
    try {
      await api.runTask(task.id);
      Toast.success(`已触发任务「${task.name}」立即同步`);
      onRefresh();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setBusyKey(null);
    }
  };

  const handleTriggerRescan = (task: SyncTaskItem) => {
    Modal.confirm({
      title: `确认对「${task.name}」执行全量重扫？`,
      content: '将重置该任务的增量游标并全量比对本地与云端目录树，可能耗时较长。',
      okText: '确认重扫',
      cancelText: '取消',
      onOk: async () => {
        setBusyKey(`rescan:${task.id}`);
        try {
          await api.rescanTask(task.id);
          Toast.success(`已触发任务「${task.name}」全量重扫`);
          onRefresh();
        } catch (err) {
          Toast.error(err instanceof Error ? err.message : '触发全量重扫失败');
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
        Toast.success(`已批准「${task.name}」的本次删除计划，正在恢复同步`);
      } else {
        await api.runTask(task.id);
        Toast.info(`已重新检查「${task.name}」的删除计划`);
      }
      onRefresh();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '批准删除计划失败');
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
      Toast.success(next ? `已启用任务「${task.name}」` : `已停用任务「${task.name}」`);
      onRefresh();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '切换启用状态失败');
    } finally {
      setTogglingId((prev) => (prev === task.id ? null : prev));
    }
  };

  const columns: ColumnProps<SyncTaskItem>[] = [
    {
      title: '任务名称与路径',
      dataIndex: 'name',
      render: (_val, record) => (
        <div style={{ display: 'flex', alignItems: 'flex-start', gap: 8, minWidth: 200 }}>
          <IconFolder style={{ color: 'var(--semi-color-text-2)', marginTop: 2, flexShrink: 0 }} />
          <div style={{ minWidth: 0, flex: 1 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
              <Text strong ellipsis={{ showTooltip: true }} style={{ maxWidth: 220 }}>
                {record.name}
              </Text>
              {remote.crypt_enabled && (
                <Tooltip content="继承此连接的 rclone crypt 端到端加密">
                  <IconLock size="small" style={{ color: 'var(--semi-color-text-2)' }} />
                </Tooltip>
              )}
            </div>
            <div
              className="cs-mono"
              style={{ color: 'var(--semi-color-text-2)', wordBreak: 'break-all', marginTop: 2 }}
            >
              {record.local_path} ↔ {record.remote_path}
            </div>
          </div>
        </div>
      ),
    },
    {
      title: '同步方向',
      dataIndex: 'mode',
      width: 112,
      render: (mode: SyncTaskItem['mode']) => (
        <Tag size="small" color="grey" type="light">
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
        const dotClass = isErr ? 'error' : isRun ? 'syncing' : isPaused ? 'paused' : 'normal';
        const statusLabel = getStatusTagMeta(status).label;
        const hasError = Boolean(record.last_error && record.last_error.trim());

        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
            <Space spacing={5}>
              <span className={`cs-dot ${dotClass}`} />
              <Text size="small" type={isErr ? 'danger' : isPaused ? 'tertiary' : 'secondary'}>
                {statusLabel}
              </Text>
              {hasError && (
                <Tooltip
                  content={
                    <div style={{ maxWidth: 340, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
                      {record.last_error}
                    </div>
                  }
                >
                  <IconInfoCircle
                    size="small"
                    style={{ color: isErr ? 'var(--semi-color-danger)' : 'var(--semi-color-text-2)', cursor: 'help' }}
                  />
                </Tooltip>
              )}
            </Space>
            <Text size="small" type="tertiary" className="cs-mono">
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
                <strong>防误删熔断（{ct.name}）：</strong>
                {ct.last_error || '本次同步计划删除文件数超过安全阈值，已暂停执行。'}
              </span>
              {ct.delete_plan_id ? (
                <Popconfirm
                  title={`批准「${ct.name}」的本次删除计划？`}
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

      <Card bodyStyle={{ padding: 0 }}>
        {/* Synology-style Top Toolbar */}
        <div
          style={{
            padding: '10px 14px',
            borderBottom: '1px solid var(--semi-color-border)',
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
                title={`确认删除同步任务「${selectedTask.name}」？`}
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
                    立即同步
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
                icon={<IconChevronDown />}
                iconPosition="right"
              >
                操作
              </Button>
            </Dropdown>
          </Space>

          <Space spacing={8}>
            <Text size="small" type="tertiary">
              双击行可编辑
            </Text>
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<IconRefresh />}
              onClick={onRefresh}
            >
              刷新
            </Button>
          </Space>
        </div>

        {/* Task Table */}
        <Table
          size="small"
          rowKey="id"
          columns={columns}
          dataSource={tasks}
          pagination={false}
          empty={
            <Empty
              style={{ padding: '36px 0' }}
              title="该连接下尚无同步任务"
              description="点击上方「创建」绑定本地 NAS 目录与云端路径"
            >
              <Button
                size="small"
                theme="solid"
                type="primary"
                icon={<IconPlus />}
                onClick={onCreateTask}
              >
                创建同步任务
              </Button>
            </Empty>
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

        {/* Selected Task Detail Strip */}
        {selectedTask && selectedIgnoreSummary && (
          <div
            style={{
              padding: '12px 16px',
              borderTop: '1px solid var(--semi-color-border)',
              backgroundColor: 'var(--semi-color-fill-0)',
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              gap: 12,
              flexWrap: 'wrap',
            }}
          >
            <div style={{ display: 'flex', flexDirection: 'column', gap: 6, minWidth: 0, flex: 1 }}>
              <Space wrap spacing={14}>
                <Text size="small" type="tertiary">
                  过滤规则：
                  <Text size="small">
                    排除 {selectedIgnoreSummary.excludedFolders.length} 目录 /{' '}
                    {selectedIgnoreSummary.excludedTypes.length} 类型 /{' '}
                    {selectedIgnoreSummary.customIgnores.length} 自定义
                  </Text>
                </Text>
                <Text size="small" type="tertiary">
                  单文件上限：
                  <Text size="small" className="cs-mono">
                    {selectedTask.max_file_size_mb && selectedTask.max_file_size_mb > 0
                      ? `${selectedTask.max_file_size_mb} MB`
                      : '不限制'}
                  </Text>
                </Text>
                <Text size="small" type="tertiary">
                  防误删熔断：
                  <Text size="small" className="cs-mono">
                    {formatMassDeleteThresholdPct(selectedTask.mass_delete_threshold)}%
                  </Text>
                </Text>
                {selectedTask.mode === 'bidirectional' && !enableBetaBidiSync && (
                  <Tag size="small" color="grey" type="light">
                    已有双向任务（新建已关闭）
                  </Tag>
                )}
              </Space>

              <Space wrap spacing={14}>
                <Text size="small" type="tertiary">
                  全量扫描 / 增量轮询：
                  <Text size="small" className="cs-mono">
                    {Math.round((selectedTask.scan_interval_sec || 1800) / 60)}m /{' '}
                    {selectedTask.delta_interval_sec || 120}s
                  </Text>
                </Text>
                <Text size="small" type="tertiary">
                  实时监控 (fsnotify)：
                  <Text size="small">{selectedTask.watch_enabled ? '已开启' : '已关闭'}</Text>
                </Text>
                <Text size="small" type="tertiary">
                  并发数：
                  <Text size="small" className="cs-mono">
                    {selectedTask.concurrency || 3}
                  </Text>
                </Text>
                <Text size="small" type="tertiary">
                  任务限速：
                  <Text size="small" className="cs-mono">
                    ↑ {formatSpeedLimitHint(selectedTask.bandwidth_up_kbps)} · ↓{' '}
                    {formatSpeedLimitHint(selectedTask.bandwidth_down_kbps)}
                  </Text>
                </Text>
              </Space>
            </div>

            <Space spacing={6} style={{ flexShrink: 0 }}>
              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconSync />}
                disabled={isSelectedRunning}
                loading={busyKey === `run:${selectedTask.id}`}
                onClick={() => void handleTriggerSync(selectedTask)}
              >
                立即同步
              </Button>
              <Button
                size="small"
                theme="borderless"
                type="primary"
                icon={<IconEdit />}
                onClick={() => onEditTask(selectedTask)}
              >
                编辑设置
              </Button>
            </Space>
          </div>
        )}
      </Card>
    </div>
  );
}
