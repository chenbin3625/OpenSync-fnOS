import { useEffect, useMemo, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Checkbox,
  CheckboxGroup,
  Dropdown,
  Empty,
  Input,
  InputNumber,
  Modal,
  Radio,
  RadioGroup,
  Select,
  SideSheet,
  Spin,
  Switch,
  Table,
  Tag,
  TextArea,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconAlertTriangle,
  IconChevronLeft,
  IconChevronRight,
  IconCloud,
  IconDelete,
  IconEdit,
  IconFile,
  IconFolder,
  IconFolderOpen,
  IconHistory,
  IconInfoCircle,
  IconLock,
  IconMore,
  IconPause,
  IconPlay,
  IconPlus,
  IconRedo,
  IconRefresh,
  IconSetting,
  IconSync,
} from '@douyinfe/semi-icons';
import {
  api,
  type FolderEntry,
  type RemoteItem,
  type SyncRunItem,
  type SyncTaskItem,
} from '../lib/api';
import { notify } from '../lib/notify';
import { useWSStore } from '../lib/ws';
import {
  hasPickSharedFileSupport,
  invokePickSharedFile,
  isInFnOSIframe,
  openFnOSAppSettings,
} from '../lib/fnosSdk';
import {
  CONFLICT_POLICY_LABELS,
  DELETE_POLICY_LABELS,
  DRIVER_META,
  MODE_META,
  PRESET_IGNORE_RULES,
  formatBytes,
  formatDuration,
  formatTimestamp,
  getStatusTagMeta,
  type SyncModeKey,
} from '../lib/format';

const { Text } = Typography;

const TRIGGER_TYPE_LABELS: Record<
  string,
  { label: string; color: 'blue' | 'cyan' | 'purple' | 'orange' | 'grey' }
> = {
  manual: { label: '手动触发', color: 'blue' },
  schedule: { label: '定时校验', color: 'cyan' },
  watch: { label: '实时监听', color: 'purple' },
  rescan: { label: '全量重扫', color: 'orange' },
  delta: { label: '增量游标', color: 'cyan' },
  circuit_approve: { label: '熔断放行', color: 'orange' },
};

function getParentDir(p: string): string {
  if (!p) return '';
  const cleaned = p.replace(/\/+$/, '');
  const idx = cleaned.lastIndexOf('/');
  if (idx <= 0) return '';
  return cleaned.slice(0, idx);
}

function getParentRelPath(p: string): string {
  const cleaned = p.replace(/^\/+|\/+$/g, '');
  if (!cleaned) return '';
  const idx = cleaned.lastIndexOf('/');
  if (idx < 0) return '';
  return cleaned.slice(0, idx);
}

function normalizeRemoteDisplayPath(relPath: string): string {
  const cleaned = relPath.replace(/^\/+|\/+$/g, '');
  return cleaned ? `/${cleaned}` : '/';
}

function getDistinctDisplayPath(entry: Pick<FolderEntry, 'path' | 'display_path'>): string {
  const dp = entry.display_path?.trim() ?? '';
  return dp && dp !== entry.path ? dp : '';
}

function resolveFriendlyLocalPath(
  realPath: string,
  roots: FolderEntry[],
  currentEntries: FolderEntry[],
): string | null {
  const target = realPath.trim().replace(/\/+$/, '');
  if (!target) return null;

  for (const entry of currentEntries) {
    if (entry.path.replace(/\/+$/, '') === target) {
      const dp = getDistinctDisplayPath(entry);
      if (dp) return dp;
    }
  }

  let bestRoot: FolderEntry | null = null;
  let bestLen = -1;
  for (const root of roots) {
    const dp = getDistinctDisplayPath(root);
    if (!dp) continue;
    const rootPath = root.path.replace(/\/+$/, '');
    if (target === rootPath || target.startsWith(`${rootPath}/`)) {
      if (rootPath.length > bestLen) {
        bestLen = rootPath.length;
        bestRoot = root;
      }
    }
  }
  if (!bestRoot) return null;

  const rootPath = bestRoot.path.replace(/\/+$/, '');
  const rootDisplay = (bestRoot.display_path ?? '').trim().replace(/\/+$/, '');
  if (target === rootPath) {
    return rootDisplay || null;
  }
  return `${rootDisplay}${target.slice(rootPath.length)}`;
}

export default function TasksPage() {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const taskStateRevision = useWSStore((s) => s.taskStateRevision);

  const [sheetOpen, setSheetOpen] = useState(false);
  const [editingTask, setEditingTask] = useState<SyncTaskItem | null>(null);
  const [runsTask, setRunsTask] = useState<SyncTaskItem | null>(null);
  const [actionBusyKey, setActionBusyKey] = useState<string | null>(null);
  const [togglingTaskId, setTogglingTaskId] = useState<string | null>(null);

  // Create / Edit form state
  const [name, setName] = useState('');
  const [remoteId, setRemoteId] = useState('');
  const [localPath, setLocalPath] = useState('');
  const [browsePath, setBrowsePath] = useState('');
  const [remotePath, setRemotePath] = useState('/fn-cloudsync');
  const [remoteBrowserOpen, setRemoteBrowserOpen] = useState(false);
  const [remoteBrowsePath, setRemoteBrowsePath] = useState('');
  const [mode, setMode] = useState<SyncModeKey>('upload_only');
  const [conflictPolicy, setConflictPolicy] = useState('keep_both_rename_local');
  const [deletePolicy, setDeletePolicy] = useState('trash_local');
  const [presetIgnores, setPresetIgnores] = useState<string[]>([...PRESET_IGNORE_RULES]);
  const [customIgnoresText, setCustomIgnoresText] = useState('');
  const [watchEnabled, setWatchEnabled] = useState(true);
  const [concurrency, setConcurrency] = useState(3);
  const [scanIntervalSec, setScanIntervalSec] = useState(1800);
  const [deltaIntervalSec, setDeltaIntervalSec] = useState(120);
  const [bwUpKbps, setBwUpKbps] = useState(0);
  const [bwDownKbps, setBwDownKbps] = useState(0);
  const [enabled, setEnabled] = useState(true);

  const sdkSupported = hasPickSharedFileSupport();
  const inIframe = isInFnOSIframe();

  const {
    data: tasks = [],
    isLoading: tasksLoading,
    isFetching: tasksFetching,
    refetch: refetchTasks,
  } = useQuery({
    queryKey: ['tasks'],
    queryFn: api.listTasks,
  });

  const { data: remotes = [] } = useQuery({
    queryKey: ['remotes'],
    queryFn: api.listRemotes,
  });

  const { data: settings } = useQuery({
    queryKey: ['settings'],
    queryFn: api.getSettings,
  });

  const { data: rootFoldersResp } = useQuery({
    queryKey: ['folders', ''],
    queryFn: () => api.listFolders(''),
    staleTime: 60_000,
  });
  const rootEntries = rootFoldersResp?.entries ?? [];

  const {
    data: folderResp,
    isLoading: foldersLoading,
    error: foldersError,
    refetch: refetchFolders,
  } = useQuery({
    queryKey: ['folders', browsePath],
    queryFn: () => api.listFolders(browsePath),
    enabled: sheetOpen,
  });

  const {
    data: remoteBrowseResp,
    isLoading: remoteBrowseLoading,
    isFetching: remoteBrowseFetching,
    error: remoteBrowseError,
    refetch: refetchRemoteBrowse,
  } = useQuery({
    queryKey: ['remote-browse', remoteId, remoteBrowsePath],
    queryFn: () => api.browseRemote(remoteId, remoteBrowsePath),
    enabled: sheetOpen && remoteBrowserOpen && Boolean(remoteId),
  });

  const {
    data: taskRuns = [],
    isLoading: runsLoading,
    isFetching: runsFetching,
    refetch: refetchRuns,
  } = useQuery({
    queryKey: ['task-runs', runsTask?.id],
    queryFn: () => api.listTaskRuns(runsTask!.id, 20),
    enabled: Boolean(runsTask?.id),
  });

  useEffect(() => {
    if (taskStateRevision <= 0) return;
    queryClient.invalidateQueries({ queryKey: ['tasks'] });
    queryClient.invalidateQueries({ queryKey: ['system-info'] });
    if (runsTask?.id) {
      queryClient.invalidateQueries({ queryKey: ['task-runs', runsTask.id] });
    }
  }, [taskStateRevision, queryClient, runsTask?.id]);

  const remoteMap = useMemo(() => {
    const map = new Map<string, RemoteItem>();
    remotes.forEach((r) => map.set(r.id, r));
    return map;
  }, [remotes]);

  const resetForm = () => {
    setName('');
    setRemoteId(remotes[0]?.id ?? '');
    setLocalPath('');
    setBrowsePath('');
    setRemotePath('/fn-cloudsync');
    setRemoteBrowserOpen(false);
    setRemoteBrowsePath('');
    setMode('upload_only');
    setConflictPolicy('keep_both_rename_local');
    setDeletePolicy('trash_local');
    setPresetIgnores([...PRESET_IGNORE_RULES]);
    setCustomIgnoresText('');
    setWatchEnabled(true);
    setConcurrency(3);
    setScanIntervalSec(1800);
    setDeltaIntervalSec(120);
    setBwUpKbps(0);
    setBwDownKbps(0);
    setEnabled(true);
  };

  const closeSheet = () => {
    setSheetOpen(false);
    setEditingTask(null);
  };

  const openCreateSheet = () => {
    if (remotes.length === 0) {
      notify.warning(
        <span>
          请先添加至少一个云端网盘，再创建同步任务。{' '}
          <Text link size="small" onClick={() => navigate('/remotes')}>
            前往网盘管理
          </Text>
        </span>,
      );
      return;
    }
    setEditingTask(null);
    resetForm();
    setRemoteId(remotes[0].id);
    setSheetOpen(true);
  };

  const openEditSheet = (task: SyncTaskItem) => {
    setEditingTask(task);
    setName(task.name);
    setRemoteId(task.remote_id);
    setLocalPath(task.local_path);
    setBrowsePath('');
    setRemotePath(task.remote_path || '/');
    setRemoteBrowserOpen(false);
    setRemoteBrowsePath('');
    setMode((task.mode as SyncModeKey) || 'upload_only');
    setConflictPolicy(task.conflict_policy || 'keep_both_rename_local');
    setDeletePolicy(task.delete_policy || 'trash_local');

    const rules = Array.isArray(task.ignore_rules) ? task.ignore_rules : [];
    const presetSet = new Set<string>(PRESET_IGNORE_RULES);
    setPresetIgnores(rules.filter((r) => presetSet.has(r)));
    setCustomIgnoresText(rules.filter((r) => !presetSet.has(r)).join('\n'));

    setWatchEnabled(Boolean(task.watch_enabled));
    setConcurrency(task.concurrency > 0 ? task.concurrency : 3);
    setScanIntervalSec(task.scan_interval_sec > 0 ? task.scan_interval_sec : 1800);
    setDeltaIntervalSec(task.delta_interval_sec > 0 ? task.delta_interval_sec : 120);
    setBwUpKbps(task.bandwidth_up_kbps > 0 ? task.bandwidth_up_kbps : 0);
    setBwDownKbps(task.bandwidth_down_kbps > 0 ? task.bandwidth_down_kbps : 0);
    setEnabled(task.enabled ?? true);
    setSheetOpen(true);
  };

  const createMutation = useMutation({
    mutationFn: api.createTask,
    onSuccess: () => {
      notify.success('同步任务创建成功');
      closeSheet();
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '创建任务失败');
    },
  });

  const updateMutation = useMutation({
    mutationFn: ({ id, payload }: { id: string; payload: Partial<SyncTaskItem> }) =>
      api.updateTask(id, payload),
    onSuccess: () => {
      notify.success('同步任务配置已保存');
      closeSheet();
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '更新同步任务失败');
    },
  });

  const deleteMutation = useMutation({
    mutationFn: api.deleteTask,
    onSuccess: () => {
      notify.success('同步任务已删除');
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '删除任务失败');
    },
  });

  const handleToggleEnabled = async (task: SyncTaskItem, next: boolean) => {
    setTogglingTaskId(task.id);
    try {
      await api.updateTask(task.id, { enabled: next });
      notify.success(next ? `已启用任务「${task.name}」` : `已停用任务「${task.name}」`);
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '切换任务启用状态失败');
    } finally {
      setTogglingTaskId((prev) => (prev === task.id ? null : prev));
    }
  };

  const handleTaskAction = async (
    taskId: string,
    action: 'run' | 'pause' | 'resume' | 'rescan' | 'approve_circuit',
    successMsg: string,
    planId?: string,
  ) => {
    const key = `${action}:${taskId}`;
    setActionBusyKey(key);
    try {
      if (action === 'run') {
        await api.runTask(taskId);
      } else if (action === 'pause') {
        await api.pauseTask(taskId);
      } else if (action === 'resume') {
        await api.resumeTask(taskId);
      } else if (action === 'rescan') {
        await api.rescanTask(taskId);
      } else if (planId) {
        await api.approveTaskCircuit(taskId, planId);
      }
      notify.success(successMsg);
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      if (runsTask?.id === taskId) {
        queryClient.invalidateQueries({ queryKey: ['task-runs', taskId] });
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '任务操作失败');
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
    } finally {
      setActionBusyKey((prev) => (prev === key ? null : prev));
    }
  };

  const handlePickWithSdk = async () => {
    try {
      const picked = await invokePickSharedFile();
      if (picked) {
        setLocalPath(picked);
        setBrowsePath('');
        void refetchFolders();
        queryClient.invalidateQueries({ queryKey: ['folders'] });
        queryClient.invalidateQueries({ queryKey: ['system-info'] });
        notify.success(`已授权并选择目录：${picked}`);
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '调用 fnOS 文件选择器失败');
    }
  };

  const handleOpenFnOSAppSettings = async () => {
    const ok = await openFnOSAppSettings();
    if (!ok) {
      notify.warning('未能唤起 fnOS 应用设置，请从桌面「应用中心 → 云盘同步 → 应用设置」手动打开');
    }
  };

  const confirmRescan = (record: SyncTaskItem) => {
    Modal.confirm({
      title: '确认触发全量重扫？',
      content: `将重置任务「${record.name}」的增量游标并全量比对本地与云端目录，可能耗时较长。`,
      okText: '确认重扫',
      cancelText: '取消',
      onOk: () => handleTaskAction(record.id, 'rescan', `已触发任务「${record.name}」全量重扫`),
    });
  };

  const confirmDelete = (record: SyncTaskItem) => {
    Modal.confirm({
      title: '确认删除该同步任务？',
      content: `将删除任务「${record.name}」及其同步状态记录（不会删除本地和远端已有文件）。`,
      okType: 'danger',
      okText: '确认删除',
      cancelText: '取消',
      onOk: () => deleteMutation.mutateAsync(record.id),
    });
  };

  const confirmDeletePlan = (record: SyncTaskItem) => {
    const planId = record.delete_plan_id;
    if (!planId) {
      void handleTaskAction(record.id, 'run', `已请求重新检查「${record.name}」的删除计划`);
      return;
    }
    Modal.confirm({
      title: '确认当前删除计划？',
      content: record.last_error,
      okType: 'danger',
      okText: '确认并重新核对',
      cancelText: '取消',
      onOk: () => handleTaskAction(record.id, 'approve_circuit', '已提交审批，正在核对删除计划', planId),
    });
  };

  const handleSubmit = () => {
    const trimmedName = name.trim();

    if (!trimmedName) {
      notify.warning('请填写任务名称');
      return;
    }
    if (!editingTask && !remoteId) {
      notify.warning('请选择关联的目标网盘');
      return;
    }
    if (!localPath) {
      notify.warning('请先选择一个本地授权目录');
      return;
    }
    if (!remotePath) {
      notify.warning('请填写远端同步路径');
      return;
    }
    if (
      mode === 'bidirectional' &&
      settings?.enable_beta_bidi_sync === false &&
      editingTask?.mode !== 'bidirectional'
    ) {
      notify.warning('已在「系统设置」中关闭创建双向同步任务，请先开启或选择单向模式');
      return;
    }

    const customRules = customIgnoresText
      .split('\n')
      .map((line) => line.trim())
      .filter(Boolean);
    const ignoreRules = Array.from(new Set([...presetIgnores, ...customRules]));

    const basePayload: Partial<SyncTaskItem> = {
      name: trimmedName,
      local_path: localPath,
      remote_path: remotePath.startsWith('/') ? remotePath : `/${remotePath}`,
      mode,
      conflict_policy: conflictPolicy,
      delete_policy: deletePolicy,
      ignore_rules: ignoreRules,
      watch_enabled: watchEnabled,
      concurrency: Math.max(1, Math.min(16, concurrency)),
      scan_interval_sec: Math.max(60, scanIntervalSec),
      delta_interval_sec: Math.max(30, deltaIntervalSec),
      bandwidth_up_kbps: Math.max(0, bwUpKbps),
      bandwidth_down_kbps: Math.max(0, bwDownKbps),
    };

    if (editingTask) {
      updateMutation.mutate({
        id: editingTask.id,
        payload: {
          ...basePayload,
          enabled,
        },
      });
    } else {
      createMutation.mutate({
        ...basePayload,
        remote_id: remoteId,
      });
    }
  };

  const columns: ColumnProps<SyncTaskItem>[] = [
    {
      title: '任务名称',
      dataIndex: 'name',
      width: 144,
      render: (_text, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <Text strong ellipsis={{ showTooltip: true }}>
            {record.name}
          </Text>
          <Text type="tertiary" size="small" style={{ whiteSpace: 'nowrap' }}>
            {record.watch_enabled ? '实时 · ' : ''}
            {Math.round(record.scan_interval_sec / 60)}m · 并发{record.concurrency}
          </Text>
        </div>
      ),
    },
    {
      title: '模式',
      dataIndex: 'mode',
      width: 82,
      render: (value: SyncModeKey) => {
        const meta = MODE_META[value] ?? MODE_META.upload_only;
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
    {
      title: '关联网盘',
      dataIndex: 'remote_id',
      width: 112,
      render: (id: string) => {
        const rm = remoteMap.get(id);
        if (!rm) {
          return <span className="fn-mono">{id.slice(0, 10)}...</span>;
        }
        const drv = DRIVER_META[rm.driver];
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
              <Tag size="small" color={drv.color} type="light">
                {drv.shortLabel}
              </Tag>
              {rm.crypt_enabled && (
                <Tooltip content="已开启 rclone crypt 客户端加密">
                  <IconLock size="small" style={{ color: 'var(--semi-color-success)' }} />
                </Tooltip>
              )}
            </div>
            <Text size="small" ellipsis={{ showTooltip: true }}>
              {rm.name}
            </Text>
          </div>
        );
      },
    },
    {
      title: '同步路径',
      dataIndex: 'local_path',
      render: (_val, record) => {
        const friendlyLocal = resolveFriendlyLocalPath(record.local_path, rootEntries, []);
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 3, minWidth: 160 }}>
            {friendlyLocal ? (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 1 }}>
                <div className="fn-task-path-friendly">
                  <Text type="tertiary" size="small">
                    本地:{' '}
                  </Text>
                  {friendlyLocal}
                </div>
                <div className="fn-task-path-real">{record.local_path}</div>
              </div>
            ) : (
              <div className="fn-mono" style={{ wordBreak: 'break-all' }}>
                <Text type="tertiary" size="small">
                  本地:{' '}
                </Text>
                {record.local_path}
              </div>
            )}
            <div className="fn-mono" style={{ wordBreak: 'break-all' }}>
              <Text type="tertiary" size="small">
                远端:{' '}
              </Text>
              {record.remote_path}
            </div>
          </div>
        );
      },
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 116,
      render: (status: string, record) => {
        const meta = getStatusTagMeta(status);
        const hasError = Boolean(record.last_error && record.last_error.trim());
        const statusTag = (
          <Tag
            size="small"
            color={meta.color}
            type="light"
            suffixIcon={hasError ? <IconInfoCircle size="small" /> : undefined}
            style={hasError ? { cursor: 'help' } : undefined}
          >
            {meta.label}
          </Tag>
        );
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 3 }}>
            <div>
              {hasError ? (
                <Tooltip
                  content={
                    <div style={{ maxWidth: 340, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
                      {record.last_error}
                    </div>
                  }
                >
                  <span>{statusTag}</span>
                </Tooltip>
              ) : (
                statusTag
              )}
            </div>
            <Text type="tertiary" size="small" className="fn-mono">
              {record.last_sync_at ? formatTimestamp(record.last_sync_at) : '尚未同步'}
            </Text>
          </div>
        );
      },
    },
    {
      title: '启用',
      dataIndex: 'enabled',
      width: 56,
      align: 'center',
      render: (isEnabled: boolean, record) => (
        <Tooltip content={isEnabled ? '已启用自动调度，点击停用' : '已停用，点击启用'}>
          <span>
            <Switch
              size="small"
              checked={Boolean(isEnabled)}
              loading={togglingTaskId === record.id}
              onChange={(next) => handleToggleEnabled(record, next)}
            />
          </span>
        </Tooltip>
      ),
    },
    {
      title: '操作',
      dataIndex: 'id',
      width: 256,
      align: 'right',
      render: (id: string, record) => {
        const isActiveRun = ['running', 'scanning', 'diffing'].includes(record.status);
        const isPaused = record.status === 'paused' || !record.enabled;
        const isCircuitOpen = record.status === 'circuit_open';

        return (
          <div className="fn-inline-actions-end">
            {isCircuitOpen ? (
              <Button
                size="small"
                theme="solid"
                type="danger"
                icon={<IconAlertTriangle />}
                loading={actionBusyKey === `approve_circuit:${id}` || actionBusyKey === `run:${id}`}
                onClick={() => confirmDeletePlan(record)}
              >
                {record.delete_plan_id ? '确认删除' : '重新检查'}
              </Button>
            ) : (
              <Button
                size="small"
                theme="light"
                type="primary"
                icon={<IconPlay />}
                disabled={isActiveRun}
                loading={actionBusyKey === `run:${id}`}
                onClick={() => handleTaskAction(id, 'run', `已触发任务「${record.name}」立即同步`)}
              >
                同步
              </Button>
            )}

            {isPaused ? (
              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconPlay />}
                loading={actionBusyKey === `resume:${id}`}
                onClick={() => handleTaskAction(id, 'resume', `已恢复任务「${record.name}」`)}
              >
                恢复
              </Button>
            ) : (
              <Button
                size="small"
                theme="light"
                type="tertiary"
                icon={<IconPause />}
                loading={actionBusyKey === `pause:${id}`}
                onClick={() => handleTaskAction(id, 'pause', `已暂停任务「${record.name}」`)}
              >
                暂停
              </Button>
            )}

            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<IconEdit />}
              onClick={() => openEditSheet(record)}
            >
              编辑
            </Button>

            <Dropdown
              trigger="click"
              position="bottomRight"
              render={
                <Dropdown.Menu>
                  <Dropdown.Item icon={<IconHistory />} onClick={() => setRunsTask(record)}>
                    执行记录
                  </Dropdown.Item>
                  <Dropdown.Item icon={<IconRedo />} onClick={() => confirmRescan(record)}>
                    全量重扫
                  </Dropdown.Item>
                  <Dropdown.Divider />
                  <Dropdown.Item
                    type="danger"
                    icon={<IconDelete />}
                    onClick={() => confirmDelete(record)}
                  >
                    删除任务
                  </Dropdown.Item>
                </Dropdown.Menu>
              }
            >
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconMore />}
                aria-label="更多操作"
              />
            </Dropdown>
          </div>
        );
      },
    },
  ];

  const runColumns: ColumnProps<SyncRunItem>[] = [
    {
      title: '触发方式',
      dataIndex: 'trigger_type',
      width: 96,
      render: (val: string) => {
        const meta = TRIGGER_TYPE_LABELS[val] ?? { label: val || '未知', color: 'grey' as const };
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 88,
      render: (status: string) => {
        const meta = getStatusTagMeta(status);
        return (
          <Tag size="small" color={meta.color} type="light">
            {meta.label}
          </Tag>
        );
      },
    },
    {
      title: '变更统计',
      dataIndex: 'files_scanned',
      render: (_val, r) => (
        <div className="fn-inline-actions">
          <Tag size="small" color="grey" type="light">
            扫描 {r.files_scanned}
          </Tag>
          {r.uploaded_cnt > 0 && (
            <Tag size="small" color="blue" type="light">
              ↑ {r.uploaded_cnt}
            </Tag>
          )}
          {r.downloaded_cnt > 0 && (
            <Tag size="small" color="cyan" type="light">
              ↓ {r.downloaded_cnt}
            </Tag>
          )}
          {r.moved_cnt > 0 && (
            <Tag size="small" color="purple" type="light">
              移动 {r.moved_cnt}
            </Tag>
          )}
          {r.deleted_cnt > 0 && (
            <Tag size="small" color="orange" type="light">
              删除 {r.deleted_cnt}
            </Tag>
          )}
          {r.conflict_cnt > 0 && (
            <Tag size="small" color="amber" type="solid">
              冲突 {r.conflict_cnt}
            </Tag>
          )}
          {r.failed_cnt > 0 && (
            <Tag size="small" color="red" type="solid">
              失败 {r.failed_cnt}
            </Tag>
          )}
        </div>
      ),
    },
    {
      title: '传输流量',
      dataIndex: 'bytes_up',
      width: 126,
      render: (_val, r) => (
        <div className="fn-mono" style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <span>↑ {formatBytes(r.bytes_up)}</span>
          <span>↓ {formatBytes(r.bytes_down)}</span>
        </div>
      ),
    },
    {
      title: '时间 / 耗时',
      dataIndex: 'started_at',
      width: 158,
      render: (_val, r) => {
        const startMs = r.started_at < 1e12 ? r.started_at * 1000 : r.started_at;
        const endMs = r.finished_at
          ? r.finished_at < 1e12
            ? r.finished_at * 1000
            : r.finished_at
          : 0;
        const durationSec = r.finished_at && endMs >= startMs ? (endMs - startMs) / 1000 : -1;
        return (
          <div className="fn-mono" style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
            <span>{formatTimestamp(r.started_at)}</span>
            <Text type="tertiary" size="small">
              耗时: {durationSec >= 0 ? formatDuration(durationSec) : '进行中'}
            </Text>
          </div>
        );
      },
    },
    {
      title: '异常摘要',
      dataIndex: 'error_summary',
      width: 164,
      render: (msg: string) =>
        msg ? (
          <Tooltip content={msg}>
            <Text type="danger" size="small" ellipsis={{ showTooltip: false }} style={{ maxWidth: 150 }}>
              {msg}
            </Text>
          </Tooltip>
        ) : (
          <Text type="tertiary" size="small">
            —
          </Text>
        ),
    },
  ];

  const entries = folderResp?.entries ?? [];
  const isAtRoot = browsePath === '';
  const browseDisplayPath = browsePath
    ? resolveFriendlyLocalPath(browsePath, rootEntries, entries)
    : null;
  const selectedDisplayPath = localPath
    ? resolveFriendlyLocalPath(localPath, rootEntries, entries)
    : null;

  const remoteEntries = useMemo(() => {
    const raw = remoteBrowseResp?.entries ?? [];
    return [...raw].sort((a, b) => {
      if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
  }, [remoteBrowseResp]);
  const isAtRemoteRoot = remoteBrowsePath.replace(/^\/+|\/+$/g, '') === '';

  return (
    <div className="fn-page">
      <div className="fn-page-toolbar">
        <span className="fn-toolbar-desc">
          管理本地目录与云端网盘之间的单向或双向文件同步任务。
        </span>
        <div className="fn-toolbar-actions">
          <Button
            theme="light"
            type="tertiary"
            icon={<IconRefresh />}
            loading={tasksFetching}
            onClick={() => refetchTasks()}
          >
            刷新
          </Button>
          <Button type="primary" theme="solid" icon={<IconPlus />} onClick={openCreateSheet}>
            新建同步任务
          </Button>
        </div>
      </div>

      <Card bodyStyle={{ padding: '12px 14px' }}>
        <Table
          size="small"
          rowKey="id"
          loading={tasksLoading}
          columns={columns}
          dataSource={tasks}
          scroll={{ x: 920 }}
          pagination={tasks.length > 10 ? { pageSize: 10 } : false}
          empty={
            <Empty
              className="fn-empty"
              image={<IconSync className="fn-empty-icon" />}
              title={remotes.length === 0 ? '尚未添加云端网盘' : '暂无同步任务'}
              description={
                remotes.length === 0
                  ? '创建同步任务前，请先在「网盘管理」添加至少一个网盘连接。'
                  : '选择本地授权目录与云端目标路径，即可开始自动同步文件。'
              }
            >
              {remotes.length === 0 ? (
                <Button
                  type="primary"
                  theme="solid"
                  icon={<IconCloud />}
                  onClick={() => navigate('/remotes')}
                >
                  前往添加网盘
                </Button>
              ) : (
                <Button type="primary" theme="solid" icon={<IconPlus />} onClick={openCreateSheet}>
                  新建同步任务
                </Button>
              )}
            </Empty>
          }
        />
      </Card>

      {/* Create / Edit Sync Task SideSheet */}
      <SideSheet
        title={editingTask ? `编辑同步任务 — ${editingTask.name}` : '新建同步任务'}
        visible={sheetOpen}
        onCancel={closeSheet}
        width="min(580px, 94vw)"
        footer={
          <div className="fn-modal-footer-end">
            <Button theme="light" type="tertiary" onClick={closeSheet}>
              取消
            </Button>
            <Button
              type="primary"
              theme="solid"
              loading={createMutation.isPending || updateMutation.isPending}
              disabled={!editingTask && remotes.length === 0}
              onClick={handleSubmit}
            >
              {editingTask ? '保存修改' : '创建任务'}
            </Button>
          </div>
        }
      >
        <div className="fn-form-section" style={{ paddingBottom: 16 }}>
          {/* Task Name */}
          <div className="fn-field">
            <label className="fn-field-label">任务名称 *</label>
            <Input
              value={name}
              onChange={setName}
              placeholder="例如：家庭相册备份到 OneDrive"
              maxLength={64}
            />
          </div>

          {/* Remote Selector (Read-only when editing) */}
          <div className="fn-field">
            <label className="fn-field-label">关联网盘 *</label>
            {editingTask ? (
              (() => {
                const boundRemote = remoteMap.get(remoteId);
                const drv = boundRemote ? DRIVER_META[boundRemote.driver] : null;
                return (
                  <>
                    <div
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        gap: 8,
                        padding: '7px 12px',
                        borderRadius: 'var(--fn-radius-sm)',
                        border: '1px solid var(--semi-color-border)',
                        backgroundColor: 'var(--semi-color-fill-0)',
                      }}
                    >
                      <div className="fn-inline-actions">
                        {drv && (
                          <Tag size="small" color={drv.color} type="light">
                            {drv.label}
                          </Tag>
                        )}
                        <Text strong>{boundRemote ? boundRemote.name : remoteId}</Text>
                        {boundRemote?.crypt_enabled && (
                          <Tag size="small" color="green" type="light" prefixIcon={<IconLock size="small" />}>
                            Crypt 加密
                          </Tag>
                        )}
                      </div>
                      <Tag size="small" color="grey" type="light">
                        已绑定
                      </Tag>
                    </div>
                    <span className="fn-field-hint">
                      任务创建后关联网盘不可变更；如需更换目标网盘，请新建同步任务。
                    </span>
                  </>
                );
              })()
            ) : (
              <Select
                style={{ width: '100%' }}
                placeholder="请选择已配置的网盘"
                value={remoteId || undefined}
                onChange={(val) => {
                  setRemoteId(String(val ?? ''));
                  setRemoteBrowsePath('');
                }}
                optionList={remotes.map((r) => {
                  const drv = DRIVER_META[r.driver];
                  return {
                    value: r.id,
                    label: `${r.name} (${drv.label}${r.crypt_enabled ? ' · Crypt加密' : ''})`,
                  };
                })}
              />
            )}
          </div>

          {/* Local Authorized Folder Picker */}
          <div className="fn-field">
            <div className="fn-field-header">
              <label className="fn-field-label">本地授权目录 *</label>
              <div className="fn-inline-actions">
                {sdkSupported && (
                  <Button
                    size="small"
                    type="primary"
                    theme="light"
                    icon={<IconFolderOpen />}
                    onClick={handlePickWithSdk}
                  >
                    授权新目录
                  </Button>
                )}
                <Button
                  size="small"
                  theme="borderless"
                  type="tertiary"
                  icon={<IconRefresh />}
                  loading={foldersLoading}
                  onClick={() => refetchFolders()}
                >
                  刷新
                </Button>
              </div>
            </div>

            <Input
              value={localPath}
              onChange={setLocalPath}
              placeholder="从下方目录列表选择，或输入授权根目录下的路径"
              prefix={<IconFolder />}
            />

            {selectedDisplayPath && (
              <span className="fn-field-hint">
                fnOS 显示路径：<Text strong size="small">{selectedDisplayPath}</Text>（实际目录：
                <code>{localPath}</code>）
              </span>
            )}

            <div className="fn-folder-browser">
              <div className="fn-folder-browser-bar">
                <div style={{ display: 'flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    disabled={isAtRoot}
                    icon={<IconChevronLeft />}
                    onClick={() => setBrowsePath(getParentDir(browsePath))}
                  >
                    上级
                  </Button>
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    disabled={isAtRoot}
                    onClick={() => setBrowsePath('')}
                  >
                    根目录
                  </Button>
                  <span
                    className={browseDisplayPath ? 'fn-folder-primary' : 'fn-mono'}
                    style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                    title={browseDisplayPath ? `${browseDisplayPath} (${browsePath})` : browsePath || '已授权根目录'}
                  >
                    {browseDisplayPath || browsePath || '已授权根目录'}
                  </span>
                </div>
                {browsePath && (
                  <Button
                    size="small"
                    type="primary"
                    theme="light"
                    onClick={() => setLocalPath(browsePath)}
                  >
                    选定当前
                  </Button>
                )}
              </div>

              <div className="fn-folder-list">
                {foldersLoading ? (
                  <div style={{ padding: 18, textAlign: 'center' }}>
                    <Spin size="small" />
                  </div>
                ) : foldersError ? (
                  <div style={{ padding: 12, display: 'flex', flexDirection: 'column', gap: 8 }}>
                    <Text type="danger" size="small">
                      加载失败：{foldersError instanceof Error ? foldersError.message : '请返回根目录重试'}
                    </Text>
                    <div>
                      <Button size="small" theme="light" type="tertiary" onClick={() => setBrowsePath('')}>
                        返回根目录
                      </Button>
                    </div>
                  </div>
                ) : entries.length === 0 ? (
                  <div
                    style={{
                      padding: '16px 12px',
                      display: 'flex',
                      flexDirection: 'column',
                      alignItems: 'center',
                      gap: 8,
                    }}
                  >
                    <Text type="tertiary" size="small">
                      {isAtRoot ? '暂无已授权根目录' : '当前目录下无子文件夹'}
                    </Text>
                    {isAtRoot && inIframe && (
                      <Button
                        size="small"
                        theme="light"
                        type="primary"
                        icon={<IconSetting />}
                        onClick={handleOpenFnOSAppSettings}
                      >
                        打开 fnOS 应用设置授权目录
                      </Button>
                    )}
                  </div>
                ) : (
                  entries.map((entry) => {
                    const isSelected = localPath === entry.path;
                    const friendlyDisplay = getDistinctDisplayPath(entry);
                    return (
                      <div
                        key={entry.path}
                        className={`fn-folder-row ${isSelected ? 'selected' : ''}`}
                        onClick={() => setLocalPath(entry.path)}
                      >
                        <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: 1 }}>
                          <IconFolder style={{ color: 'var(--semi-color-primary)', flexShrink: 0 }} />
                          {friendlyDisplay ? (
                            <div className="fn-folder-label-wrap">
                              <span className="fn-folder-primary" title={friendlyDisplay}>
                                {friendlyDisplay}
                              </span>
                              <span className="fn-folder-secondary" title={entry.path}>
                                {entry.path}
                              </span>
                            </div>
                          ) : (
                            <span
                              className="fn-mono"
                              style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                              title={entry.path}
                            >
                              {entry.is_root ? entry.path : entry.name}
                            </span>
                          )}
                          {!entry.readable && (
                            <Tag size="small" color="red" type="light">
                              不可读
                            </Tag>
                          )}
                        </div>
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          icon={<IconChevronRight />}
                          onClick={(e) => {
                            e.stopPropagation();
                            setBrowsePath(entry.path);
                          }}
                        >
                          进入
                        </Button>
                      </div>
                    );
                  })
                )}
              </div>
            </div>

            {!sdkSupported && (
              <span className="fn-field-hint">
                如需新增授权目录，请在 fnOS「应用中心 → 云盘同步 → 应用设置」配置后点击上方「刷新」。
              </span>
            )}
          </div>

          {/* Remote Path + Interactive Cloud Directory Browser */}
          <div className="fn-field">
            <div className="fn-field-header">
              <label className="fn-field-label">远端目标路径 *</label>
              <Button
                size="small"
                type="tertiary"
                theme="light"
                icon={<IconCloud />}
                disabled={!remoteId}
                onClick={() => setRemoteBrowserOpen((prev) => !prev)}
              >
                {remoteBrowserOpen ? '收起远端目录' : '浏览远端目录'}
              </Button>
            </div>
            <Input
              value={remotePath}
              onChange={setRemotePath}
              placeholder="例如：/NAS-Sync/Photos"
              prefix={<IconCloud />}
            />

            {remoteBrowserOpen && remoteId && (
              <div className="fn-folder-browser">
                <div className="fn-folder-browser-bar">
                  <div style={{ display: 'flex', alignItems: 'center', gap: 4, minWidth: 0 }}>
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      disabled={isAtRemoteRoot}
                      icon={<IconChevronLeft />}
                      onClick={() => setRemoteBrowsePath(getParentRelPath(remoteBrowsePath))}
                    >
                      上级
                    </Button>
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      disabled={isAtRemoteRoot}
                      onClick={() => setRemoteBrowsePath('')}
                    >
                      根目录
                    </Button>
                    <span
                      className="fn-mono"
                      style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                    >
                      {normalizeRemoteDisplayPath(remoteBrowsePath)}
                    </span>
                  </div>
                  <div className="fn-inline-actions" style={{ flexShrink: 0 }}>
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconRefresh />}
                      loading={remoteBrowseFetching}
                      onClick={() => refetchRemoteBrowse()}
                      aria-label="刷新远端目录"
                    />
                    <Button
                      size="small"
                      type="primary"
                      theme="light"
                      onClick={() => setRemotePath(normalizeRemoteDisplayPath(remoteBrowsePath))}
                    >
                      选定当前
                    </Button>
                  </div>
                </div>

                <div className="fn-folder-list">
                  {remoteBrowseLoading ? (
                    <div style={{ padding: 18, textAlign: 'center' }}>
                      <Spin size="small" tip="正在读取云端目录..." />
                    </div>
                  ) : remoteBrowseError ? (
                    <div style={{ padding: 12, display: 'flex', flexDirection: 'column', gap: 8 }}>
                      <Text type="danger" size="small">
                        读取失败：{remoteBrowseError instanceof Error ? remoteBrowseError.message : '请检查网盘连通性'}
                      </Text>
                      <div className="fn-inline-actions">
                        <Button size="small" theme="light" type="tertiary" onClick={() => refetchRemoteBrowse()}>
                          重试
                        </Button>
                        {!isAtRemoteRoot && (
                          <Button size="small" theme="light" type="tertiary" onClick={() => setRemoteBrowsePath('')}>
                            返回根目录
                          </Button>
                        )}
                      </div>
                    </div>
                  ) : remoteEntries.length === 0 ? (
                    <div style={{ padding: '14px 12px', textAlign: 'center' }}>
                      <Text type="tertiary" size="small">
                        当前云端目录为空（也可直接在上方输入新目录名）
                      </Text>
                    </div>
                  ) : (
                    remoteEntries.map((entry) => {
                      const normalized = normalizeRemoteDisplayPath(entry.rel_path || entry.name);
                      const isSelected =
                        entry.is_dir && remotePath.replace(/\/+$/, '') === normalized.replace(/\/+$/, '');
                      if (entry.is_dir) {
                        return (
                          <div
                            key={entry.rel_path || entry.name}
                            className={`fn-folder-row ${isSelected ? 'selected' : ''}`}
                            onClick={() => setRemotePath(normalized)}
                          >
                            <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: 1 }}>
                              <IconFolder style={{ color: 'var(--semi-color-primary)', flexShrink: 0 }} />
                              <span
                                className="fn-mono"
                                style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                              >
                                {entry.name}
                              </span>
                            </div>
                            <Button
                              size="small"
                              theme="borderless"
                              type="tertiary"
                              icon={<IconChevronRight />}
                              onClick={(e) => {
                                e.stopPropagation();
                                setRemoteBrowsePath((entry.rel_path || entry.name).replace(/^\/+/, ''));
                              }}
                            >
                              进入
                            </Button>
                          </div>
                        );
                      }
                      return (
                        <div
                          key={entry.rel_path || entry.name}
                          className="fn-folder-row"
                          style={{ cursor: 'default', opacity: 0.65 }}
                        >
                          <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flex: 1 }}>
                            <IconFile style={{ color: 'var(--semi-color-text-3)', flexShrink: 0 }} />
                            <span
                              className="fn-mono"
                              style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                            >
                              {entry.name}
                            </span>
                          </div>
                          <Text type="tertiary" size="small" className="fn-mono">
                            {formatBytes(entry.size)}
                          </Text>
                        </div>
                      );
                    })
                  )}
                </div>
              </div>
            )}

            <span className="fn-field-hint">
              以 <code>/</code> 开头的云端目录路径；不存在的目录将在首次同步时自动创建。
            </span>
          </div>

          {/* Sync Mode */}
          <div className="fn-field">
            <label className="fn-field-label">同步模式 *</label>
            {(() => {
              const bidiDisabledBySettings = settings?.enable_beta_bidi_sync === false;
              const bidiOptionDisabled =
                bidiDisabledBySettings && editingTask?.mode !== 'bidirectional';
              return (
                <>
                  <RadioGroup
                    type="pureCard"
                    direction="vertical"
                    value={mode}
                    onChange={(e) => setMode(e.target.value as SyncModeKey)}
                  >
                    <Radio value="upload_only" extra={MODE_META.upload_only.desc}>
                      仅上传（NAS → 云盘）
                    </Radio>
                    <Radio value="download_only" extra={MODE_META.download_only.desc}>
                      仅下载（云盘 → NAS）
                    </Radio>
                    <Radio
                      value="bidirectional"
                      disabled={bidiOptionDisabled}
                      extra={MODE_META.bidirectional.desc}
                    >
                      <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                        双向同步（NAS ⇄ 云盘）
                        {bidiOptionDisabled && (
                          <Tag size="small" color="grey" type="light">
                            已在系统设置中关闭
                          </Tag>
                        )}
                      </span>
                    </Radio>
                  </RadioGroup>
                  {bidiDisabledBySettings && (
                    <span className="fn-field-hint-warn">
                      当前已在「系统设置」中关闭新建双向同步任务。{' '}
                      <Text
                        link
                        size="small"
                        onClick={() => {
                          closeSheet();
                          navigate('/settings');
                        }}
                      >
                        前往开启
                      </Text>
                    </span>
                  )}
                </>
              );
            })()}
          </div>

          {/* Conflict & Delete Policies */}
          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">冲突处理策略</label>
              <Select
                style={{ width: '100%' }}
                value={conflictPolicy}
                onChange={(val) => setConflictPolicy(String(val ?? 'keep_both_rename_local'))}
                optionList={Object.entries(CONFLICT_POLICY_LABELS).map(([k, v]) => ({
                  value: k,
                  label: v,
                }))}
              />
            </div>

            <div className="fn-field">
              <label className="fn-field-label">删除传播策略</label>
              <Select
                style={{ width: '100%' }}
                value={deletePolicy}
                onChange={(val) => setDeletePolicy(String(val ?? 'trash_local'))}
                optionList={Object.entries(DELETE_POLICY_LABELS).map(([k, v]) => ({
                  value: k,
                  label: v,
                }))}
              />
            </div>
          </div>

          {/* Ignore Rules */}
          <div className="fn-field">
            <label className="fn-field-label">排除规则（gitignore 风格）</label>
            <CheckboxGroup
              direction="horizontal"
              value={presetIgnores}
              onChange={(vals) => setPresetIgnores(vals as string[])}
            >
              {PRESET_IGNORE_RULES.map((rule) => (
                <Checkbox key={rule} value={rule}>
                  <span className="fn-mono">{rule}</span>
                </Checkbox>
              ))}
            </CheckboxGroup>
            <TextArea
              rows={2}
              value={customIgnoresText}
              onChange={setCustomIgnoresText}
              placeholder={'自定义排除规则，每行一条，例如：\n*.part\nnode_modules/'}
            />
          </div>

          {/* Concurrency & Schedule */}
          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">并发传输数</label>
              <InputNumber
                style={{ width: '100%' }}
                min={1}
                max={16}
                value={concurrency}
                onChange={(val) => setConcurrency(Number(val) || 1)}
              />
            </div>

            <div className="fn-field">
              <label className="fn-field-label">全量校验间隔（秒）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={60}
                max={86400}
                step={60}
                value={scanIntervalSec}
                onChange={(val) => setScanIntervalSec(Number(val) || 1800)}
              />
              <span className="fn-field-hint">约 {Math.round(scanIntervalSec / 60)} 分钟校验一次</span>
            </div>
          </div>

          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">增量轮询间隔（秒）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={30}
                max={3600}
                step={30}
                value={deltaIntervalSec}
                onChange={(val) => setDeltaIntervalSec(Number(val) || 120)}
              />
              <span className="fn-field-hint">适用于 OneDrive / Google Drive 增量同步</span>
            </div>

            <div className="fn-field">
              <label className="fn-field-label">实时目录监听</label>
              <div style={{ display: 'flex', alignItems: 'center', gap: 10, paddingTop: 4 }}>
                <Switch checked={watchEnabled} onChange={setWatchEnabled} />
                <Text size="small" type="secondary">
                  {watchEnabled ? '开启（本地文件变更自动触发同步）' : '关闭（仅按定时周期扫描）'}
                </Text>
              </div>
            </div>
          </div>

          <div className="fn-two-col">
            <div className="fn-field">
              <label className="fn-field-label">上传限速（KB/s）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={0}
                step={128}
                value={bwUpKbps}
                onChange={(val) => setBwUpKbps(Number(val) || 0)}
              />
              <span className="fn-field-hint">0 表示不限（服从全局限速）</span>
            </div>

            <div className="fn-field">
              <label className="fn-field-label">下载限速（KB/s）</label>
              <InputNumber
                style={{ width: '100%' }}
                min={0}
                step={128}
                value={bwDownKbps}
                onChange={(val) => setBwDownKbps(Number(val) || 0)}
              />
              <span className="fn-field-hint">0 表示不限（服从全局限速）</span>
            </div>
          </div>

          {editingTask && (
            <div className="fn-field">
              <label className="fn-field-label">任务启用状态</label>
              <div style={{ display: 'flex', alignItems: 'center', gap: 10, paddingTop: 2 }}>
                <Switch checked={enabled} onChange={setEnabled} />
                <Text size="small" type="secondary">
                  {enabled ? '已启用（参与定时调度与实时监听）' : '已停用（暂停自动调度）'}
                </Text>
              </div>
            </div>
          )}
        </div>
      </SideSheet>

      {/* Task Execution Runs History SideSheet */}
      <SideSheet
        title={runsTask ? `执行记录 — ${runsTask.name}` : '执行记录'}
        visible={Boolean(runsTask)}
        onCancel={() => setRunsTask(null)}
        width="min(860px, 95vw)"
      >
        <div className="fn-form-section">
          <div className="fn-field-header">
            {runsTask && (
              <Text type="secondary" size="small" className="fn-mono">
                {runsTask.local_path} ⇄ {runsTask.remote_path}
              </Text>
            )}
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconRefresh />}
              loading={runsFetching}
              onClick={() => refetchRuns()}
            >
              刷新记录
            </Button>
          </div>

          <Table
            size="small"
            rowKey="id"
            loading={runsLoading}
            columns={runColumns}
            dataSource={taskRuns}
            pagination={taskRuns.length > 10 ? { pageSize: 10 } : false}
            empty={
              <Empty
                className="fn-empty"
                image={<IconHistory className="fn-empty-icon" />}
                title="暂无执行记录"
                description="触发同步任务后，每次执行的扫描与传输统计将展示在此。"
              />
            }
          />
        </div>
      </SideSheet>
    </div>
  );
}
