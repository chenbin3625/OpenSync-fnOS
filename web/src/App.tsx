import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Badge,
  Button,
  Card,
  Dropdown,
  Popconfirm,
  Space,
  Spin,
  TabPane,
  Tabs,
  Tag,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconAlertTriangle,
  IconChevronDown,
  IconCloud,
  IconHistory,
  IconKey,
  IconLock,
  IconMoon,
  IconPause,
  IconPlay,
  IconPlus,
  IconRefresh,
  IconSetting,
  IconSun,
  IconSync,
  IconUnlink,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type RemoteItem,
  type SyncTaskItem,
} from './lib/api';
import {
  formatDriverStatusText,
  getRemoteAccountSummary,
} from './lib/cloudsync';
import { DRIVER_META, type DriverKey } from './lib/format';
import { isInFnOSIframe, openFnOSAppSettings } from './lib/fnosSdk';
import { notify } from './lib/notify';
import { useWSStore } from './lib/ws';
import ActivityPopover from './components/ActivityPopover';
import ProviderIcon from './components/ProviderIcon';
import ScheduleGrid7x24 from './components/ScheduleGrid7x24';
import CryptGuideModal from './components/modals/CryptGuideModal';
import ConflictDiffModal from './components/modals/ConflictDiffModal';
import GlobalHistoryModal from './components/modals/GlobalHistoryModal';
import GlobalSettingsModal from './components/modals/GlobalSettingsModal';
import ReauthRemoteModal from './components/modals/ReauthRemoteModal';
import TaskEditModal from './components/modals/TaskEditModal';
import ConnectionHistoryTab from './components/tabs/ConnectionHistoryTab';
import ConnectionSettingsTab from './components/tabs/ConnectionSettingsTab';
import OverviewTab from './components/tabs/OverviewTab';
import TaskListTab from './components/tabs/TaskListTab';
import CreateConnectionWizard, {
  ProviderPickerWall,
} from './components/wizard/CreateConnectionWizard';

const { Text } = Typography;

const THEME_STORAGE_KEY = 'fn-cloudsync-theme';
const SELECTED_REMOTE_KEY = 'fn-cloudsync-selected-remote';

type ConnectionTabKey = 'overview' | 'tasks' | 'schedule' | 'settings' | 'history';
type GlobalHistoryTabKey = 'logs' | 'conflicts' | 'runs';

interface RemoteHealthSummary {
  dotClass: 'normal' | 'syncing' | 'warn' | 'error' | 'paused';
  label: string;
  hasActiveRun: boolean;
  allPaused: boolean;
  hasCircuitOpen: boolean;
}

function summarizeRemoteHealth(
  remote: RemoteItem,
  remoteTasks: SyncTaskItem[],
  activeTaskIds: Set<string>,
  conflictCount: number,
): RemoteHealthSummary {
  const hasCircuitOpen = remoteTasks.some((t) => t.status === 'circuit_open');
  const hasActiveRun = remoteTasks.some(
    (t) => t.status === 'running' || activeTaskIds.has(t.id),
  );
  const allPaused =
    remoteTasks.length > 0 &&
    remoteTasks.every((t) => !t.enabled || t.status === 'paused');

  if (remote.status === 'auth_expired') {
    return { dotClass: 'error', label: '凭据已过期', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (remote.status === 'error') {
    return { dotClass: 'error', label: '连接异常', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (hasCircuitOpen) {
    return { dotClass: 'warn', label: '熔断待确认', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (hasActiveRun) {
    return { dotClass: 'syncing', label: '正在同步', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (conflictCount > 0) {
    return {
      dotClass: 'warn',
      label: `${conflictCount} 项冲突`,
      hasActiveRun,
      allPaused,
      hasCircuitOpen,
    };
  }
  if (remoteTasks.length === 0) {
    return { dotClass: 'paused', label: '暂无任务', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (allPaused) {
    return { dotClass: 'paused', label: '已暂停', hasActiveRun, allPaused, hasCircuitOpen };
  }
  return { dotClass: 'normal', label: '已同步', hasActiveRun, allPaused, hasCircuitOpen };
}

export default function App() {
  const queryClient = useQueryClient();

  const [darkMode, setDarkMode] = useState<boolean>(
    () => document.body.getAttribute('theme-mode') === 'dark',
  );
  const [selectedRemoteId, setSelectedRemoteId] = useState<string | null>(() => {
    try {
      return window.sessionStorage.getItem(SELECTED_REMOTE_KEY);
    } catch {
      return null;
    }
  });
  const [activeTab, setActiveTab] = useState<ConnectionTabKey>('overview');

  // Modals state
  const [wizardOpen, setWizardOpen] = useState(false);
  const [wizardDriver, setWizardDriver] = useState<DriverKey | null>(null);
  const [taskModalOpen, setTaskModalOpen] = useState(false);
  const [editingTask, setEditingTask] = useState<SyncTaskItem | null>(null);
  const [reauthRemote, setReauthRemote] = useState<RemoteItem | null>(null);
  const [cryptGuideRemote, setCryptGuideRemote] = useState<RemoteItem | null>(null);
  const [globalHistoryOpen, setGlobalHistoryOpen] = useState(false);
  const [globalHistoryTab, setGlobalHistoryTab] = useState<GlobalHistoryTabKey>('logs');
  const [globalSettingsOpen, setGlobalSettingsOpen] = useState(false);
  const [inspectingConflict, setInspectingConflict] = useState<ConflictItem | null>(null);

  // Busy states for quick connection operations
  const [unlinking, setUnlinking] = useState(false);
  const [bulkActionLoading, setBulkActionLoading] = useState(false);

  // WebSocket live store
  const wsStatus = useWSStore((s) => s.status);
  const transferSnapshot = useWSStore((s) => s.transferSnapshot);
  const speedHistory = useWSStore((s) => s.speedHistory);
  const lastAlert = useWSStore((s) => s.lastAlert);
  const taskStateRevision = useWSStore((s) => s.taskStateRevision);
  const clearAlert = useWSStore((s) => s.clearAlert);

  const hasConnectedOnceRef = useRef(false);
  const prevWsStatusRef = useRef(wsStatus);
  const warnedNoRootsRef = useRef(false);

  // Core queries
  const {
    data: remotes = [],
    isLoading: remotesLoading,
    isFetching: remotesFetching,
  } = useQuery({
    queryKey: ['remotes'],
    queryFn: api.listRemotes,
    refetchInterval: 15_000,
  });

  const { data: tasks = [] } = useQuery({
    queryKey: ['tasks'],
    queryFn: api.listTasks,
    refetchInterval: 10_000,
  });

  const { data: stats = null } = useQuery({
    queryKey: ['system-stats'],
    queryFn: api.getSystemStats,
    refetchInterval: 8_000,
  });

  const { data: sysInfo } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
    refetchInterval: 30_000,
  });

  const { data: settings } = useQuery({
    queryKey: ['app-settings'],
    queryFn: api.getSettings,
    staleTime: 30_000,
  });

  const { data: openConflicts = [] } = useQuery({
    queryKey: ['conflicts', 'open-summary'],
    queryFn: () => api.listConflicts({ status: 'open' }),
    refetchInterval: 15_000,
  });

  const refreshAll = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ['remotes'] });
    void queryClient.invalidateQueries({ queryKey: ['tasks'] });
    void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
    void queryClient.invalidateQueries({ queryKey: ['system-info'] });
    void queryClient.invalidateQueries({ queryKey: ['conflicts'] });
    void queryClient.invalidateQueries({ queryKey: ['runs'] });
  }, [queryClient]);

  const openGlobalHistory = useCallback((tab: GlobalHistoryTabKey = 'logs') => {
    setGlobalHistoryTab(tab);
    setGlobalHistoryOpen(true);
  }, []);

  const openWizard = useCallback((initialDriver: DriverKey | null = null) => {
    setWizardDriver(initialDriver);
    setWizardOpen(true);
  }, []);

  // Connect WebSocket once on mount
  useEffect(() => {
    useWSStore.getState().connect();
  }, []);

  // Refresh task/remote state on live WS task.state frames
  useEffect(() => {
    if (taskStateRevision === 0) return;
    void queryClient.invalidateQueries({ queryKey: ['tasks'] });
    void queryClient.invalidateQueries({ queryKey: ['remotes'] });
    void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
    void queryClient.invalidateQueries({ queryKey: ['system-info'] });
  }, [taskStateRevision, queryClient]);

  // Keep selectedRemoteId valid and persisted in sessionStorage
  useEffect(() => {
    if (remotes.length === 0) {
      if (selectedRemoteId !== null) {
        setSelectedRemoteId(null);
      }
      return;
    }
    const exists = selectedRemoteId && remotes.some((r) => r.id === selectedRemoteId);
    if (!exists) {
      setSelectedRemoteId(remotes[0].id);
    }
  }, [remotes, selectedRemoteId]);

  useEffect(() => {
    try {
      if (selectedRemoteId) {
        window.sessionStorage.setItem(SELECTED_REMOTE_KEY, selectedRemoteId);
      } else {
        window.sessionStorage.removeItem(SELECTED_REMOTE_KEY);
      }
    } catch {
      // ignore storage errors
    }
  }, [selectedRemoteId]);

  // Global Toast notifications for WebSocket transitions
  useEffect(() => {
    const prev = prevWsStatusRef.current;
    prevWsStatusRef.current = wsStatus;

    if (wsStatus === 'connected') {
      if (hasConnectedOnceRef.current && prev !== 'connected') {
        notify.success('实时推送连接已恢复', { id: 'ws-status', duration: 2.5 });
      }
      hasConnectedOnceRef.current = true;
    } else if (wsStatus === 'disconnected' && hasConnectedOnceRef.current && prev === 'connected') {
      notify.warning('实时推送连接已断开，正在自动重连…', { id: 'ws-status', duration: 4 });
    }
  }, [wsStatus]);

  // Global Toast notifications for live WebSocket alerts
  useEffect(() => {
    if (!lastAlert) return;

    const alert = lastAlert;
    clearAlert();

    if (alert.type === 'conflict.new') {
      void queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      void queryClient.invalidateQueries({ queryKey: ['system-info'] });
      notify.warning(
        <span>
          {alert.message}{' '}
          <Text link size="small" onClick={() => openGlobalHistory('conflicts')}>
            查看冲突
          </Text>
        </span>,
        { duration: 5 },
      );
      return;
    }

    if (alert.type === 'remote.alert') {
      void queryClient.invalidateQueries({ queryKey: ['remotes'] });
      void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      notify.error(
        <span>
          {alert.message}{' '}
          <Text link size="small" onClick={() => setActiveTab('settings')}>
            前往检查
          </Text>
        </span>,
        { duration: 6 },
      );
      return;
    }

    notify.error(alert.message, { duration: 5 });
  }, [lastAlert, clearAlert, openGlobalHistory, queryClient]);

  // One-time Toast reminder when no shared folders are authorized in fnOS
  useEffect(() => {
    if (!sysInfo || warnedNoRootsRef.current) return;
    const roots = sysInfo.fnos?.authorized_roots ?? [];
    if (roots.length === 0) {
      warnedNoRootsRef.current = true;
      const inIframe = isInFnOSIframe();
      notify.warning(
        <span>
          尚未授权本地共享目录，请先在 fnOS 应用设置中添加目录
          {inIframe && (
            <>
              {' '}
              <Text
                link
                size="small"
                onClick={async () => {
                  const ok = await openFnOSAppSettings();
                  if (!ok) {
                    notify.warning(
                      '未能唤起应用设置，请从桌面「应用中心 → 云盘同步 → 应用设置」手动打开',
                    );
                  }
                }}
              >
                打开设置
              </Text>
            </>
          )}
        </span>,
        { id: 'fnos-no-roots', duration: 6 },
      );
    }
  }, [sysInfo]);

  const toggleTheme = () => {
    const next = !darkMode;
    setDarkMode(next);
    if (next) {
      document.body.setAttribute('theme-mode', 'dark');
    } else {
      document.body.removeAttribute('theme-mode');
    }
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, next ? 'dark' : 'light');
    } catch {
      // ignore storage failure
    }
  };

  // Derived maps
  const tasksByRemote = useMemo(() => {
    const map = new Map<string, SyncTaskItem[]>();
    for (const r of remotes) {
      map.set(r.id, []);
    }
    for (const t of tasks) {
      const list = map.get(t.remote_id);
      if (list) {
        list.push(t);
      } else {
        map.set(t.remote_id, [t]);
      }
    }
    return map;
  }, [remotes, tasks]);

  const taskRemoteMap = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tasks) {
      map.set(t.id, t.remote_id);
    }
    return map;
  }, [tasks]);

  const conflictCountByRemote = useMemo(() => {
    const counts = new Map<string, number>();
    for (const c of openConflicts) {
      if (c.status !== 'open') continue;
      const rid = taskRemoteMap.get(c.task_id);
      if (rid) {
        counts.set(rid, (counts.get(rid) ?? 0) + 1);
      }
    }
    return counts;
  }, [openConflicts, taskRemoteMap]);

  const totalOpenConflicts = useMemo(() => {
    const fromList = openConflicts.filter((c) => c.status === 'open').length;
    const fromSysInfo = sysInfo?.db?.open_conflicts ?? 0;
    return Math.max(fromList, fromSysInfo);
  }, [openConflicts, sysInfo]);

  const activeTaskIds = useMemo(() => {
    const set = new Set<string>();
    for (const tr of transferSnapshot.transfers) {
      if (tr.task_id) set.add(tr.task_id);
    }
    return set;
  }, [transferSnapshot.transfers]);

  const selectedRemote = useMemo(() => {
    if (!selectedRemoteId) return remotes[0] ?? null;
    return remotes.find((r) => r.id === selectedRemoteId) ?? remotes[0] ?? null;
  }, [remotes, selectedRemoteId]);

  const selectedTasks = useMemo(() => {
    if (!selectedRemote) return [];
    return tasksByRemote.get(selectedRemote.id) ?? [];
  }, [selectedRemote, tasksByRemote]);

  const selectedConflictCount = selectedRemote
    ? conflictCountByRemote.get(selectedRemote.id) ?? 0
    : 0;

  const selectedHealth = useMemo(() => {
    if (!selectedRemote) return null;
    return summarizeRemoteHealth(
      selectedRemote,
      selectedTasks,
      activeTaskIds,
      selectedConflictCount,
    );
  }, [selectedRemote, selectedTasks, activeTaskIds, selectedConflictCount]);

  const enableBetaBidiSync = Boolean(settings?.enable_beta_bidi_sync);

  // Connection-level actions
  const handleUnlinkSelected = async () => {
    if (!selectedRemote) return;
    setUnlinking(true);
    try {
      await api.deleteRemote(selectedRemote.id, true);
      notify.success(`已取消链接「${selectedRemote.name}」并移除关联同步任务`);
      setSelectedRemoteId(null);
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '取消链接失败');
    } finally {
      setUnlinking(false);
    }
  };

  const handleRunRemote = async (remote: RemoteItem) => {
    setBulkActionLoading(true);
    try {
      const res = await api.runRemote(remote.id);
      if (res.triggered > 0) {
        notify.success(`已触发「${remote.name}」的 ${res.triggered} 个同步任务`);
      } else {
        notify.info(`「${remote.name}」当前无可触发的启用任务`);
      }
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '触发同步失败');
    } finally {
      setBulkActionLoading(false);
    }
  };

  const handlePauseRemote = async (remote: RemoteItem) => {
    setBulkActionLoading(true);
    try {
      const res = await api.pauseRemote(remote.id);
      notify.success(`已暂停「${remote.name}」（影响 ${res.affected} 个任务）`);
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '暂停连接失败');
    } finally {
      setBulkActionLoading(false);
    }
  };

  const handleResumeRemote = async (remote: RemoteItem) => {
    setBulkActionLoading(true);
    try {
      const res = await api.resumeRemote(remote.id);
      notify.success(`已恢复「${remote.name}」（影响 ${res.affected} 个任务）`);
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '恢复连接失败');
    } finally {
      setBulkActionLoading(false);
    }
  };

  const handlePauseAllRemotes = async () => {
    if (remotes.length === 0) return;
    setBulkActionLoading(true);
    try {
      await Promise.all(remotes.map((r) => api.pauseRemote(r.id)));
      notify.success(`已暂停全部 ${remotes.length} 个云端连接`);
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '批量暂停失败');
    } finally {
      setBulkActionLoading(false);
    }
  };

  const handleResumeAllRemotes = async () => {
    if (remotes.length === 0) return;
    setBulkActionLoading(true);
    try {
      await Promise.all(remotes.map((r) => api.resumeRemote(r.id)));
      notify.success(`已恢复全部 ${remotes.length} 个云端连接`);
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '批量恢复失败');
    } finally {
      setBulkActionLoading(false);
    }
  };

  const wsMeta = useMemo(() => {
    if (wsStatus === 'connected') {
      return { dotClass: 'cs-status-dot-ok', label: '在线', tip: '实时推送已连接' };
    }
    if (wsStatus === 'connecting') {
      return { dotClass: 'cs-status-dot-warn', label: '连接中', tip: '正在连接实时事件通道…' };
    }
    return { dotClass: 'cs-status-dot-error', label: '已断开', tip: '实时推送已断开，正在重连' };
  }, [wsStatus]);

  return (
    <div className="cs-shell">
      {/* Top Global Header Bar */}
      <header className="cs-header">
        <div style={{ display: 'flex', alignItems: 'center', gap: 10, minWidth: 0 }}>
          <div
            aria-hidden="true"
            style={{
              width: 28,
              height: 28,
              borderRadius: 6,
              border: '1px solid var(--semi-color-border)',
              backgroundColor: 'var(--semi-color-fill-0)',
              color: 'var(--semi-color-primary)',
              display: 'inline-flex',
              alignItems: 'center',
              justifyContent: 'center',
              flexShrink: 0,
            }}
          >
            <IconCloud size="default" />
          </div>
          <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, minWidth: 0 }}>
            <Text strong style={{ fontSize: 15, letterSpacing: '-0.01em' }}>
              Cloud Sync
            </Text>
            <Text size="small" type="tertiary" className="cs-mono">
              v{sysInfo?.version ?? '0.6.0'}
            </Text>
          </div>
        </div>

        <Space spacing={6}>
          <ActivityPopover
            stats={stats}
            speedHistory={speedHistory}
            activeTransfers={transferSnapshot.transfers}
            remotes={remotes}
            tasks={tasks}
            conflictCount={totalOpenConflicts}
            onOpenGlobalHistory={openGlobalHistory}
          />

          {totalOpenConflicts > 0 && (
            <Button
              size="small"
              theme="light"
              type="warning"
              icon={<IconAlertTriangle />}
              onClick={() => openGlobalHistory('conflicts')}
            >
              冲突 ({totalOpenConflicts})
            </Button>
          )}

          <Tooltip content={wsMeta.tip} position="bottomRight">
            <span
              style={{
                display: 'inline-flex',
                alignItems: 'center',
                gap: 6,
                padding: '3px 8px',
                borderRadius: 6,
                border: '1px solid var(--semi-color-border)',
                backgroundColor: 'var(--semi-color-bg-0)',
                fontSize: 12,
                color: 'var(--semi-color-text-2)',
                cursor: 'default',
              }}
            >
              <span className={`cs-status-dot ${wsMeta.dotClass}`} />
              <span>{wsMeta.label}</span>
            </span>
          </Tooltip>

          <Tooltip content={darkMode ? '切换亮色模式' : '切换暗色模式'} position="bottomRight">
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={darkMode ? <IconSun /> : <IconMoon />}
              onClick={toggleTheme}
              aria-label="切换主题"
            />
          </Tooltip>
        </Space>
      </header>

      {/* Main Workspace Area */}
      <div className="cs-body">
        {remotesLoading ? (
          <div
            style={{
              flex: 1,
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'center',
              gap: 10,
            }}
          >
            <Spin size="middle" />
            <Text type="tertiary" size="small">
              正在加载云端连接…
            </Text>
          </div>
        ) : remotes.length === 0 ? (
          /* 0-Connection Cold Start: Provider Picker Wall */
          <div
            style={{
              flex: 1,
              overflowY: 'auto',
              padding: '28px 24px 36px',
              display: 'flex',
              justifyContent: 'center',
              alignItems: 'flex-start',
            }}
          >
            <div style={{ width: '100%', maxWidth: 920, display: 'flex', flexDirection: 'column', gap: 16 }}>
              <Card
                bodyStyle={{ padding: '24px 28px' }}
                style={{ borderColor: 'var(--semi-color-border)' }}
              >
                <ProviderPickerWall
                  title="选择云提供商以创建第一个同步连接"
                  subtitle="支持 9 种主流云盘与通用协议。点选任意提供商即可启动 4 步向导，完成账号认证、目录映射与加密配置。"
                  onSelectDriver={(driver) => openWizard(driver)}
                />
              </Card>

              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                <Text size="small" type="tertiary">
                  本地 NAS 共享目录与网络代理可在全局设置中预先配置
                </Text>
                <Space spacing={8}>
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    icon={<IconHistory />}
                    onClick={() => openGlobalHistory('logs')}
                  >
                    全局历史记录
                  </Button>
                  <Button
                    size="small"
                    theme="light"
                    type="tertiary"
                    icon={<IconSetting />}
                    onClick={() => setGlobalSettingsOpen(true)}
                  >
                    全局设置
                  </Button>
                </Space>
              </div>
            </div>
          </div>
        ) : (
          <>
            {/* Left Connection Sidebar (Synology Master List) */}
            <aside className="cs-sidebar">
              <div className="cs-sidebar-head">
                <Space spacing={6}>
                  <Text strong size="small">
                    云端连接
                  </Text>
                  <Tag size="small" color="grey" type="light">
                    {remotes.length}
                  </Tag>
                </Space>
                <Tooltip content="刷新连接与任务状态" position="right">
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    icon={<IconRefresh />}
                    loading={remotesFetching}
                    onClick={refreshAll}
                    aria-label="刷新"
                  />
                </Tooltip>
              </div>

              <div className="cs-sidebar-list" role="listbox" aria-label="云端连接列表">
                {remotes.map((remote) => {
                  const rTasks = tasksByRemote.get(remote.id) ?? [];
                  const rConflicts = conflictCountByRemote.get(remote.id) ?? 0;
                  const health = summarizeRemoteHealth(remote, rTasks, activeTaskIds, rConflicts);
                  const isActive = selectedRemote?.id === remote.id;
                  const alertCount = rConflicts + (health.hasCircuitOpen ? 1 : 0);

                  return (
                    <div
                      key={remote.id}
                      role="option"
                      aria-selected={isActive}
                      tabIndex={0}
                      className={`cs-conn-item ${isActive ? 'cs-conn-item-active' : ''}`}
                      onClick={() => setSelectedRemoteId(remote.id)}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault();
                          setSelectedRemoteId(remote.id);
                        }
                      }}
                    >
                      <ProviderIcon driver={remote.driver} size="sm" framed />

                      <div style={{ flex: 1, minWidth: 0 }}>
                        <div
                          style={{
                            display: 'flex',
                            alignItems: 'center',
                            justifyContent: 'space-between',
                            gap: 6,
                          }}
                        >
                          <Text
                            strong={isActive}
                            size="small"
                            ellipsis={{ showTooltip: false }}
                            style={{ color: 'var(--semi-color-text-0)' }}
                          >
                            {remote.name}
                          </Text>
                          <div style={{ display: 'inline-flex', alignItems: 'center', gap: 4, flexShrink: 0 }}>
                            {remote.crypt_enabled && (
                              <Tooltip content="已启用 rclone crypt 数据加密" position="top">
                                <IconLock
                                  size="extra-small"
                                  style={{ color: 'var(--semi-color-text-2)' }}
                                />
                              </Tooltip>
                            )}
                            {alertCount > 0 && (
                              <Badge count={alertCount} type="danger" />
                            )}
                          </div>
                        </div>

                        <div
                          style={{
                            display: 'flex',
                            alignItems: 'center',
                            gap: 6,
                            marginTop: 2,
                            fontSize: 12,
                            color: 'var(--semi-color-text-2)',
                          }}
                        >
                          <span className={`cs-dot ${health.dotClass}`} />
                          <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                            {health.label}
                          </span>
                          <span style={{ color: 'var(--semi-color-text-3)' }}>·</span>
                          <span style={{ color: 'var(--semi-color-text-3)', flexShrink: 0 }}>
                            {rTasks.length} 任务
                          </span>
                        </div>
                      </div>
                    </div>
                  );
                })}
              </div>

              {/* Bottom-Left Synology 5-Button Action Footer */}
              <div className="cs-sidebar-footer">
                <Space spacing={2}>
                  <Tooltip content="创建新云端连接" position="topLeft">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconPlus />}
                      onClick={() => openWizard(null)}
                      aria-label="创建新连接"
                    />
                  </Tooltip>

                  <Popconfirm
                    title={`取消链接「${selectedRemote?.name ?? ''}」？`}
                    content="将移除此云端连接及其全部同步任务（不会删除 NAS 本地或云端已有文件）。"
                    okText="确认取消链接"
                    okType="danger"
                    cancelText="保留"
                    disabled={!selectedRemote || unlinking}
                    onConfirm={async () => {
                      await handleUnlinkSelected();
                    }}
                  >
                    <span>
                      <Tooltip content="取消链接选中网盘" position="top">
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          icon={<IconUnlink />}
                          disabled={!selectedRemote}
                          loading={unlinking}
                          aria-label="取消链接"
                        />
                      </Tooltip>
                    </span>
                  </Popconfirm>

                  <Dropdown
                    trigger="click"
                    position="topLeft"
                    render={
                      <Dropdown.Menu>
                        <Dropdown.Item
                          icon={<IconSync />}
                          disabled={!selectedRemote || bulkActionLoading}
                          onClick={() => {
                            if (selectedRemote) void handleRunRemote(selectedRemote);
                          }}
                        >
                          立即同步此连接
                        </Dropdown.Item>
                        <Dropdown.Item
                          icon={<IconPause />}
                          disabled={!selectedRemote || bulkActionLoading}
                          onClick={() => {
                            if (selectedRemote) void handlePauseRemote(selectedRemote);
                          }}
                        >
                          暂停此连接
                        </Dropdown.Item>
                        <Dropdown.Item
                          icon={<IconPlay />}
                          disabled={!selectedRemote || bulkActionLoading}
                          onClick={() => {
                            if (selectedRemote) void handleResumeRemote(selectedRemote);
                          }}
                        >
                          恢复此连接
                        </Dropdown.Item>
                        <Dropdown.Divider />
                        <Dropdown.Item
                          icon={<IconPause />}
                          disabled={remotes.length === 0 || bulkActionLoading}
                          onClick={() => {
                            void handlePauseAllRemotes();
                          }}
                        >
                          暂停全部连接
                        </Dropdown.Item>
                        <Dropdown.Item
                          icon={<IconPlay />}
                          disabled={remotes.length === 0 || bulkActionLoading}
                          onClick={() => {
                            void handleResumeAllRemotes();
                          }}
                        >
                          恢复全部连接
                        </Dropdown.Item>
                        <Dropdown.Divider />
                        <Dropdown.Item
                          icon={<IconKey />}
                          disabled={!selectedRemote}
                          onClick={() => {
                            if (selectedRemote) setReauthRemote(selectedRemote);
                          }}
                        >
                          更新凭据 / 重新认证
                        </Dropdown.Item>
                        {selectedRemote?.crypt_enabled && (
                          <Dropdown.Item
                            icon={<IconLock />}
                            onClick={() => {
                              if (selectedRemote) setCryptGuideRemote(selectedRemote);
                            }}
                          >
                            查看 rclone 解密指南
                          </Dropdown.Item>
                        )}
                      </Dropdown.Menu>
                    }
                  >
                    <span>
                      <Tooltip content="管理当前或全部连接" position="top">
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          icon={<IconChevronDown />}
                          loading={bulkActionLoading}
                          aria-label="管理连接"
                        >
                          管理
                        </Button>
                      </Tooltip>
                    </span>
                  </Dropdown>
                </Space>

                <Space spacing={2}>
                  <Tooltip content="全局历史记录与同步冲突" position="top">
                    <Badge
                      count={totalOpenConflicts > 0 ? totalOpenConflicts : undefined}
                      type="danger"
                      overflowCount={99}
                    >
                      <Button
                        size="small"
                        theme="borderless"
                        type="tertiary"
                        icon={<IconHistory />}
                        onClick={() => openGlobalHistory('logs')}
                        aria-label="全局历史记录"
                      />
                    </Badge>
                  </Tooltip>

                  <Tooltip content="全局设置" position="topRight">
                    <Button
                      size="small"
                      theme="borderless"
                      type="tertiary"
                      icon={<IconSetting />}
                      onClick={() => setGlobalSettingsOpen(true)}
                      aria-label="全局设置"
                    />
                  </Tooltip>
                </Space>
              </div>
            </aside>

            {/* Right Connection Detail Pane */}
            {selectedRemote && selectedHealth && (
              <main className="cs-main">
                {/* Connection Header Strip */}
                <div className="cs-conn-header">
                  <div style={{ display: 'flex', alignItems: 'center', gap: 12, minWidth: 0 }}>
                    <ProviderIcon driver={selectedRemote.driver} size="md" framed />
                    <div style={{ minWidth: 0 }}>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                        <Text strong style={{ fontSize: 15 }}>
                          {selectedRemote.name}
                        </Text>
                        <Tag size="small" color="grey" type="light">
                          {DRIVER_META[selectedRemote.driver]?.label ?? selectedRemote.driver}
                        </Tag>
                        {selectedRemote.crypt_enabled && (
                          <Tag
                            size="small"
                            color="grey"
                            type="light"
                            prefixIcon={<IconLock size="extra-small" />}
                            style={{ cursor: 'pointer' }}
                            onClick={() => setCryptGuideRemote(selectedRemote)}
                          >
                            已加密
                          </Tag>
                        )}
                        {selectedRemote.schedule_enabled && (
                          <Tag size="small" color="grey" type="light">
                            计划同步已启用
                          </Tag>
                        )}
                      </div>

                      <div
                        style={{
                          display: 'flex',
                          alignItems: 'center',
                          gap: 8,
                          marginTop: 2,
                          flexWrap: 'wrap',
                        }}
                      >
                        <Space spacing={5}>
                          <span className={`cs-dot ${selectedHealth.dotClass}`} />
                          <Text
                            size="small"
                            type={
                              selectedHealth.dotClass === 'error'
                                ? 'danger'
                                : selectedHealth.dotClass === 'warn'
                                  ? 'warning'
                                  : 'secondary'
                            }
                          >
                            {selectedHealth.label}
                          </Text>
                        </Space>
                        <Text size="small" type="tertiary">
                          ·
                        </Text>
                        <Text
                          size="small"
                          type="tertiary"
                          className="cs-mono"
                          ellipsis={{ showTooltip: true }}
                          style={{ maxWidth: 420 }}
                        >
                          {getRemoteAccountSummary(selectedRemote)}
                        </Text>
                        {selectedRemote.status !== 'ready' && (
                          <>
                            <Text size="small" type="tertiary">
                              ·
                            </Text>
                            <Text size="small" type="danger">
                              {formatDriverStatusText(selectedRemote.status)}
                            </Text>
                          </>
                        )}
                      </div>
                    </div>
                  </div>

                  <Space spacing={8} wrap>
                    <Button
                      size="small"
                      theme="light"
                      type="tertiary"
                      icon={<IconSync />}
                      loading={bulkActionLoading}
                      onClick={() => void handleRunRemote(selectedRemote)}
                    >
                      立即同步
                    </Button>
                    {selectedHealth.allPaused ? (
                      <Button
                        size="small"
                        theme="light"
                        type="tertiary"
                        icon={<IconPlay />}
                        loading={bulkActionLoading}
                        onClick={() => void handleResumeRemote(selectedRemote)}
                      >
                        恢复连接
                      </Button>
                    ) : (
                      <Button
                        size="small"
                        theme="light"
                        type="tertiary"
                        icon={<IconPause />}
                        loading={bulkActionLoading}
                        disabled={selectedTasks.length === 0}
                        onClick={() => void handlePauseRemote(selectedRemote)}
                      >
                        暂停连接
                      </Button>
                    )}
                    <Button
                      size="small"
                      theme="solid"
                      type="primary"
                      icon={<IconPlus />}
                      onClick={() => {
                        setEditingTask(null);
                        setTaskModalOpen(true);
                      }}
                    >
                      创建任务
                    </Button>
                  </Space>
                </div>

                {/* 5 Connection-Level Synology Tabs */}
                <div className="cs-tabs-wrap">
                  <Tabs
                    type="line"
                    activeKey={activeTab}
                    onChange={(k) => setActiveTab(k as ConnectionTabKey)}
                    keepDOM={false}
                  >
                    <TabPane tab="总览" itemKey="overview">
                      <div className="cs-tab-pane">
                        <OverviewTab
                          remote={selectedRemote}
                          tasks={selectedTasks}
                          stats={stats}
                          speedHistory={speedHistory}
                          activeTransfers={transferSnapshot.transfers}
                          conflictCount={selectedConflictCount}
                          onRefreshAll={refreshAll}
                          onOpenReauth={(r) => setReauthRemote(r)}
                          onOpenCryptGuide={(r) => setCryptGuideRemote(r)}
                          onSwitchTab={(tab) => setActiveTab(tab)}
                          onCreateTask={() => {
                            setEditingTask(null);
                            setTaskModalOpen(true);
                          }}
                          onEditTask={(task) => {
                            setEditingTask(task);
                            setTaskModalOpen(true);
                          }}
                        />
                      </div>
                    </TabPane>

                    <TabPane
                      tab={
                        <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                          任务列表
                          <Tag size="small" color="grey" type="light">
                            {selectedTasks.length}
                          </Tag>
                          {selectedHealth.hasCircuitOpen && (
                            <span className="cs-dot warn" title="存在待确认熔断任务" />
                          )}
                        </span>
                      }
                      itemKey="tasks"
                    >
                      <div className="cs-tab-pane">
                        <TaskListTab
                          remote={selectedRemote}
                          tasks={selectedTasks}
                          enableBetaBidiSync={enableBetaBidiSync}
                          onRefresh={refreshAll}
                          onCreateTask={() => {
                            setEditingTask(null);
                            setTaskModalOpen(true);
                          }}
                          onEditTask={(task) => {
                            setEditingTask(task);
                            setTaskModalOpen(true);
                          }}
                        />
                      </div>
                    </TabPane>

                    <TabPane tab="计划" itemKey="schedule">
                      <div className="cs-tab-pane">
                        <ScheduleGrid7x24
                          remote={selectedRemote}
                          onSaved={refreshAll}
                        />
                      </div>
                    </TabPane>

                    <TabPane tab="设置" itemKey="settings">
                      <div className="cs-tab-pane">
                        <ConnectionSettingsTab
                          remote={selectedRemote}
                          onSaved={refreshAll}
                          onOpenReauth={(r) => setReauthRemote(r)}
                          onOpenCryptGuide={(r) => setCryptGuideRemote(r)}
                        />
                      </div>
                    </TabPane>

                    <TabPane
                      tab={
                        <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                          历史记录
                          {selectedConflictCount > 0 && (
                            <Badge count={selectedConflictCount} type="danger" />
                          )}
                        </span>
                      }
                      itemKey="history"
                    >
                      <div className="cs-tab-pane">
                        <ConnectionHistoryTab
                          remote={selectedRemote}
                          tasks={selectedTasks}
                          onInspectConflict={(c) => setInspectingConflict(c)}
                          onConflictsChanged={refreshAll}
                        />
                      </div>
                    </TabPane>
                  </Tabs>
                </div>
              </main>
            )}
          </>
        )}
      </div>

      {/* Modals Mounted at Root */}
      <CreateConnectionWizard
        visible={wizardOpen}
        initialDriver={wizardDriver}
        existingRemoteCount={remotes.length}
        enableBetaBidiSync={enableBetaBidiSync}
        onCancel={() => {
          setWizardOpen(false);
          setWizardDriver(null);
        }}
        onCreated={({ remote }) => {
          setWizardOpen(false);
          setWizardDriver(null);
          setSelectedRemoteId(remote.id);
          setActiveTab('overview');
          refreshAll();
        }}
      />

      <TaskEditModal
        visible={taskModalOpen}
        remote={selectedRemote}
        task={editingTask}
        enableBetaBidiSync={enableBetaBidiSync}
        onCancel={() => {
          setTaskModalOpen(false);
          setEditingTask(null);
        }}
        onSaved={() => {
          setTaskModalOpen(false);
          setEditingTask(null);
          refreshAll();
        }}
      />

      <ReauthRemoteModal
        visible={Boolean(reauthRemote)}
        remote={reauthRemote}
        onCancel={() => setReauthRemote(null)}
        onSaved={() => {
          setReauthRemote(null);
          refreshAll();
        }}
      />

      <CryptGuideModal
        visible={Boolean(cryptGuideRemote)}
        remote={cryptGuideRemote}
        onCancel={() => setCryptGuideRemote(null)}
      />

      <GlobalHistoryModal
        visible={globalHistoryOpen}
        initialTab={globalHistoryTab}
        remotes={remotes}
        tasks={tasks}
        conflictCount={totalOpenConflicts}
        onCancel={() => setGlobalHistoryOpen(false)}
        onInspectConflict={(c) => setInspectingConflict(c)}
        onConflictsChanged={refreshAll}
      />

      <GlobalSettingsModal
        visible={globalSettingsOpen}
        onCancel={() => setGlobalSettingsOpen(false)}
        onSaved={() => {
          setGlobalSettingsOpen(false);
          void queryClient.invalidateQueries({ queryKey: ['app-settings'] });
          refreshAll();
        }}
      />

      <ConflictDiffModal
        visible={Boolean(inspectingConflict)}
        conflict={inspectingConflict}
        onCancel={() => setInspectingConflict(null)}
        onResolved={() => {
          setInspectingConflict(null);
          refreshAll();
        }}
      />
    </div>
  );
}
