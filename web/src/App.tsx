import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Badge,
  Button,
  Card,
  Divider,
  Dropdown,
  Layout,
  List,
  Modal,
  Notification,
  Popconfirm,
  SideSheet,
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
  IconClose,
  IconHistory,
  IconLock,
  IconMenu,
  IconMoonStroked,
  IconMore,
  IconPause,
  IconPlay,
  IconPlus,
  IconRefresh,
  IconSetting,
  IconSunStroked,
  IconSync,
  IconUnlink,
} from '@douyinfe/semi-icons';
import {
  api,
  type ConflictItem,
  type RemoteItem,
  type SyncTaskItem,
} from './lib/api';
import { formatTimestamp, type DriverKey } from './lib/format';
import { isInFnOSIframe, openFnOSAppSettings, warmUpFnOSHostBridge } from './lib/fnosSdk';
import { notify } from './lib/notify';
import { operationsApi, type PendingItem } from './lib/operationsApi';
import { useViewport } from './lib/useViewport';
import { useWSStore } from './lib/ws';
import ActivityPopover from './components/ActivityPopover';
import ProviderIcon from './components/ProviderIcon';
import ScheduleGrid7x24 from './components/ScheduleGrid7x24';
import {
  AppShellSkeleton,
  EmptyState,
  getBadgeTypeForStatus,
  type StatusTone,
} from './components/SemiFeedback';

const CreateConnectionWizard = lazy(() => import('./components/wizard/CreateConnectionWizard'));
const ProviderPickerWall = lazy(() => import('./components/wizard/ProviderPickerWall'));
const CryptGuideModal = lazy(() => import('./components/modals/CryptGuideModal'));
const ConflictDiffModal = lazy(() => import('./components/modals/ConflictDiffModal'));
const GlobalHistoryModal = lazy(() => import('./components/modals/GlobalHistoryModal'));
const GlobalSettingsModal = lazy(() => import('./components/modals/GlobalSettingsModal'));
const OperationsCenter = lazy(() => import('./components/modals/OperationsCenter'));
const ReauthRemoteModal = lazy(() => import('./components/modals/ReauthRemoteModal'));
const TaskEditModal = lazy(() => import('./components/modals/TaskEditModal'));
const UpdateModal = lazy(() => import('./components/modals/UpdateModal'));
const ConnectionHistoryTab = lazy(() => import('./components/tabs/ConnectionHistoryTab'));
const ConnectionSettingsTab = lazy(() => import('./components/tabs/ConnectionSettingsTab'));
const OverviewTab = lazy(() => import('./components/tabs/OverviewTab'));
const TaskListTab = lazy(() => import('./components/tabs/TaskListTab'));

const { Text } = Typography;

const THEME_STORAGE_KEY = 'opensync-theme';
const SELECTED_REMOTE_KEY = 'opensync-selected-remote';
const DISMISSED_UPDATE_KEY = 'opensync-dismissed-update';

function TabLoading(): JSX.Element {
  return (
    <div className="cs-tab-pane" style={{ padding: 24, color: 'var(--semi-color-text-2)' }}>
      正在加载…
    </div>
  );
}

function ModalLoading(): JSX.Element {
  return (
    <div className="cs-modal-loading" role="status" aria-live="polite">
      <Spin size="large" />
      <span>正在加载…</span>
    </div>
  );
}

type ConnectionTabKey = 'overview' | 'tasks' | 'schedule' | 'settings' | 'history';
type GlobalHistoryTabKey = 'logs' | 'conflicts' | 'runs';

interface RemoteHealthSummary {
  tone: StatusTone;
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
  const hasSyncedBefore = remoteTasks.some((t) => Boolean(t.last_sync_at));
  const allPaused =
    remoteTasks.length > 0 &&
    remoteTasks.every((t) => !t.enabled || t.status === 'paused');

  if (remote.status === 'auth_expired') {
    return { tone: 'error', label: '凭据已过期', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (remote.status === 'error') {
    return { tone: 'error', label: '连接异常', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (hasCircuitOpen) {
    return { tone: 'warn', label: '熔断待确认', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (hasActiveRun) {
    return { tone: 'syncing', label: '正在同步', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (conflictCount > 0) {
    return {
      tone: 'warn',
      label: `${conflictCount} 项冲突`,
      hasActiveRun,
      allPaused,
      hasCircuitOpen,
    };
  }
  if (remoteTasks.length === 0) {
    return { tone: 'paused', label: '暂无任务', hasActiveRun, allPaused, hasCircuitOpen };
  }
  if (allPaused) {
    return { tone: 'paused', label: '已暂停', hasActiveRun, allPaused, hasCircuitOpen };
  }
  return {
    tone: 'normal',
    label: hasSyncedBefore ? '已同步' : '就绪',
    hasActiveRun,
    allPaused,
    hasCircuitOpen,
  };
}

export default function App() {
  const queryClient = useQueryClient();
  const { isMobile, isCompact } = useViewport();

  const [darkMode, setDarkMode] = useState<boolean>(
    () => document.body.getAttribute('theme-mode') === 'dark',
  );
  const [mobileDrawerOpen, setMobileDrawerOpen] = useState(false);
  const [selectedRemoteId, setSelectedRemoteId] = useState<string | null>(() => {
    try {
      return window.sessionStorage.getItem(SELECTED_REMOTE_KEY);
    } catch {
      return null;
    }
  });
  const [activeTab, setActiveTab] = useState<ConnectionTabKey>('overview');
  const [historySubView, setHistorySubView] = useState<GlobalHistoryTabKey>('logs');
  const [settingsDirty, setSettingsDirty] = useState(false);
  const [scheduleDirty, setScheduleDirty] = useState(false);
  const [wsIssueVisible, setWsIssueVisible] = useState(false);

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
  const [operationsOpen, setOperationsOpen] = useState(false);
  const [openMaintenance, setOpenMaintenance] = useState(false);
  const [inspectingConflict, setInspectingConflict] = useState<ConflictItem | null>(null);
  const [updateModalOpen, setUpdateModalOpen] = useState(false);
  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [dismissedVersion, setDismissedVersion] = useState<string>(() => {
    try {
      return window.localStorage.getItem(DISMISSED_UPDATE_KEY) || '';
    } catch {
      return '';
    }
  });
  const notifiedUpdateVersionRef = useRef<string>('');

  // Busy states for quick connection operations
  const [unlinking, setUnlinking] = useState(false);
  const [bulkActionLoading, setBulkActionLoading] = useState(false);

  // WebSocket live store
  const wsStatus = useWSStore((s) => s.status);
  const connectWs = useWSStore((s) => s.connect);
  const transferSnapshot = useWSStore((s) => s.transferSnapshot);
  const speedHistory = useWSStore((s) => s.speedHistory);
  const lastAlert = useWSStore((s) => s.lastAlert);
  const taskStateRevision = useWSStore((s) => s.taskStateRevision);
  const conflictRevision = useWSStore((s) => s.conflictRevision);
  const auditRevision = useWSStore((s) => s.auditRevision);
  const clearAlert = useWSStore((s) => s.clearAlert);

  const hasConnectedOnceRef = useRef(false);
  const prevWsStatusRef = useRef(wsStatus);
  const warnedNoRootsRef = useRef(false);
  const conflictRefreshTimerRef = useRef<number | null>(null);

  // Core queries
  const {
    data: remotes = [],
    isLoading: remotesLoading,
    isFetching: remotesFetching,
    isError: remotesError,
    error: remotesErrorValue,
    dataUpdatedAt: remotesUpdatedAt,
    refetch: refetchRemotes,
  } = useQuery({
    queryKey: ['remotes'],
    queryFn: api.listRemotes,
    refetchInterval: 15_000,
  });

  const {
    data: tasks = [],
    isLoading: tasksLoading,
    isFetching: tasksFetching,
    isError: tasksError,
  } = useQuery({
    queryKey: ['tasks'],
    queryFn: api.listTasks,
    refetchInterval: 10_000,
  });

  const {
    data: stats = null,
    isLoading: statsLoading,
    isError: statsError,
  } = useQuery({
    queryKey: ['system-stats'],
    queryFn: api.getSystemStats,
    refetchInterval: 8_000,
  });

  const { data: sysInfo } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
    refetchInterval: 30_000,
  });

  const { data: pendingCenter } = useQuery({
    queryKey: ['pending-center'],
    queryFn: operationsApi.getPendingCenter,
    refetchInterval: 15_000,
  });

  const { data: openConflicts = [] } = useQuery({
    queryKey: ['conflicts', 'open-summary'],
    queryFn: () => api.listConflicts({ status: 'open' }),
    refetchInterval: 15_000,
  });

  const { data: updateInfo } = useQuery({
    queryKey: ['system-update'],
    queryFn: () => api.checkUpdate(false),
    staleTime: 0,
    gcTime: 0,
    refetchOnMount: 'always',
    refetchOnWindowFocus: false,
    retry: false,
  });
  const currentVersion = sysInfo?.version || updateInfo?.current_version;
  const versionLabel = currentVersion ? `v${currentVersion}` : '版本与更新';
  const versionButtonLabel = currentVersion ? `当前版本 ${versionLabel}，查看版本与更新` : '查看版本与更新';

  const handleDismissVersion = useCallback((version: string) => {
    setDismissedVersion(version);
    try {
      window.localStorage.setItem(DISMISSED_UPDATE_KEY, version);
    } catch {
      // ignore storage errors
    }
  }, []);

  const handleManualCheckUpdate = useCallback(async () => {
    setCheckingUpdate(true);
    try {
      const res = await api.checkUpdate(true);
      queryClient.setQueryData(['system-update'], res);
      if (res.error) {
        notify.warning(res.error);
      } else if (res.has_update && res.latest_version) {
        notify.success(`发现新版本 v${res.latest_version}`);
      } else if (!res.latest_version) {
        notify.info('未找到已发布的正式版本');
      } else {
        notify.info(`当前 v${res.current_version} 已是最新版本`);
      }
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '检查更新失败');
    } finally {
      setCheckingUpdate(false);
    }
  }, [queryClient]);

  const isUpdateDismissed = Boolean(
    updateInfo?.latest_version && dismissedVersion === updateInfo.latest_version,
  );
  const hasVisibleUpdate = Boolean(updateInfo?.has_update && !isUpdateDismissed);

  useEffect(() => {
    if (!updateInfo?.has_update || !updateInfo.latest_version) return;
    const latest = updateInfo.latest_version;
    if (dismissedVersion === latest || notifiedUpdateVersionRef.current === latest) {
      return;
    }
    notifiedUpdateVersionRef.current = latest;
    const noticeId = Notification.info({
      title: `发现新版本 v${latest}`,
      content: (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          <Text size="small" type="secondary">
            当前版本 v{updateInfo.current_version}，点击下方查看更新日志并下载安装包。
          </Text>
          <Space spacing={8}>
            <Button
              size="small"
              theme="solid"
              type="primary"
              onClick={() => {
                Notification.close(noticeId);
                setUpdateModalOpen(true);
              }}
            >
              查看更新
            </Button>
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              onClick={() => {
                handleDismissVersion(latest);
                Notification.close(noticeId);
              }}
            >
              忽略此版本
            </Button>
          </Space>
        </div>
      ),
      duration: 8,
      position: 'topRight',
    });
  }, [updateInfo, dismissedVersion, handleDismissVersion]);

  const refreshAll = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ['remotes'] });
    void queryClient.invalidateQueries({ queryKey: ['tasks'] });
    void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
    void queryClient.invalidateQueries({ queryKey: ['system-info'] });
    void queryClient.invalidateQueries({ queryKey: ['conflicts'] });
    void queryClient.invalidateQueries({ queryKey: ['runs'] });
    void queryClient.invalidateQueries({ queryKey: ['pending-center'] });
    void queryClient.invalidateQueries({ queryKey: ['health-report'] });
    void queryClient.invalidateQueries({ queryKey: ['credential-expiry'] });
  }, [queryClient]);

  const serviceUnavailable = Boolean(remotesError && remotes.length === 0);
  const staleDataError = Boolean(
    remotes.length > 0 && (remotesError || tasksError || statsError),
  );

  const openGlobalHistory = useCallback((tab: GlobalHistoryTabKey = 'logs') => {
    setGlobalHistoryTab(tab);
    setGlobalHistoryOpen(true);
  }, []);

  const openWizard = useCallback((initialDriver: DriverKey | null = null) => {
    setWizardDriver(initialDriver);
    setWizardOpen(true);
  }, []);

  const activeTabDirty =
    activeTab === 'settings' ? settingsDirty : activeTab === 'schedule' ? scheduleDirty : false;

  useEffect(() => {
    if (!activeTabDirty) return;
    const handleBeforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = '';
    };
    window.addEventListener('beforeunload', handleBeforeUnload);
    return () => window.removeEventListener('beforeunload', handleBeforeUnload);
  }, [activeTabDirty]);

  const confirmDiscard = useCallback(
    (action: () => void) => {
      if (!activeTabDirty) {
        action();
        return;
      }
      Modal.confirm({
        title: '放弃未保存的更改？',
        content: '当前页面还有未应用的设置。离开后，这些修改将丢失。',
        okText: '放弃更改',
        okType: 'danger',
        cancelText: '继续编辑',
        onOk: action,
      });
    },
    [activeTabDirty],
  );

  const handleSwitchTab = useCallback(
    (tab: ConnectionTabKey, subView?: GlobalHistoryTabKey) => {
      if (tab === activeTab) {
        if (tab === 'history' && subView) {
          setHistorySubView(subView);
        }
        return;
      }
      confirmDiscard(() => {
        if (tab === 'history' && subView) {
          setHistorySubView(subView);
        }
        setSettingsDirty(false);
        setScheduleDirty(false);
        setActiveTab(tab);
      });
    },
    [activeTab, confirmDiscard],
  );

  const handlePendingItem = (item: PendingItem) => {
    confirmDiscard(() => {
      setOperationsOpen(false);
      if (item.kind === 'backup_failed') {
        setOpenMaintenance(true);
        setGlobalSettingsOpen(true);
        return;
      }
      const remote = remotes.find((entry) => entry.id === item.remote_id);
      if (!remote) return;
      if (item.kind === 'credential_expired' || item.kind === 'credential_expiring') {
        setReauthRemote(remote);
        return;
      }
      setSelectedRemoteId(remote.id);
      setSettingsDirty(false);
      setScheduleDirty(false);
      if (item.kind === 'remote_error') setActiveTab('settings');
      else if (item.kind === 'circuit_open' || item.kind === 'watch_degraded') setActiveTab('tasks');
      else {
        setActiveTab('history');
        setHistorySubView(item.kind === 'conflicts' ? 'conflicts' : 'runs');
      }
    });
  };

  // Connect WebSocket once on mount
  useEffect(() => {
    useWSStore.getState().connect();
  }, []);

  // Start fnOS host discovery early so picker/settings actions are ready on first use.
  useEffect(() => {
    warmUpFnOSHostBridge();
  }, []);

  // Close mobile navigation drawer when switching back to desktop layout
  useEffect(() => {
    if (!isMobile && mobileDrawerOpen) {
      setMobileDrawerOpen(false);
    }
  }, [isMobile, mobileDrawerOpen]);

  // Refresh task/remote state on live WS task.state frames
  useEffect(() => {
    if (taskStateRevision === 0) return;
    void queryClient.invalidateQueries({ queryKey: ['tasks'] });
    void queryClient.invalidateQueries({ queryKey: ['remotes'] });
    void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
    void queryClient.invalidateQueries({ queryKey: ['system-info'] });
  }, [taskStateRevision, queryClient]);

  useEffect(() => {
    if (auditRevision === 0) return;
    void queryClient.invalidateQueries({ queryKey: ['audits'] });
    void queryClient.invalidateQueries({ queryKey: ['tasks'] });
  }, [auditRevision, queryClient]);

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

  useEffect(() => {
    if (wsStatus === 'connected') {
      setWsIssueVisible(false);
      return;
    }
    const timer = window.setTimeout(() => setWsIssueVisible(true), 2500);
    return () => window.clearTimeout(timer);
  }, [wsStatus]);

  // Silently refresh conflict counters/lists when live conflict events arrive (no foreground toast spam)
  useEffect(() => {
    if (conflictRevision === 0) return;
    if (conflictRefreshTimerRef.current !== null) return;
    conflictRefreshTimerRef.current = window.setTimeout(() => {
      conflictRefreshTimerRef.current = null;
      void queryClient.invalidateQueries({ queryKey: ['conflicts'] });
      void queryClient.invalidateQueries({ queryKey: ['global-conflicts'] });
      void queryClient.invalidateQueries({ queryKey: ['system-info'] });
      void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
    }, 800);
  }, [conflictRevision, queryClient]);

  useEffect(() => {
    return () => {
      if (conflictRefreshTimerRef.current !== null) {
        window.clearTimeout(conflictRefreshTimerRef.current);
        conflictRefreshTimerRef.current = null;
      }
    };
  }, []);

  // Global Toast notifications for live WebSocket critical alerts (auth/circuit errors only)
  useEffect(() => {
    if (!lastAlert) return;

    const alert = lastAlert;
    clearAlert();

    if (alert.type === 'remote.alert') {
      void queryClient.invalidateQueries({ queryKey: ['remotes'] });
      void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      notify.error(
        <span>
          {alert.message}{' '}
          <Text link size="small" onClick={() => handleSwitchTab('settings')}>
            前往检查
          </Text>
        </span>,
        { id: alert.key, duration: 6 },
      );
      return;
    }

    notify.error(alert.message, { id: alert.key, duration: 5 });
  }, [lastAlert, clearAlert, queryClient, handleSwitchTab]);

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
                      '未能唤起应用设置，请从桌面「应用中心 → OpenSync → 应用设置」手动打开',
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
    document.documentElement.setAttribute('data-theme', next ? 'dark' : 'light');
    document.documentElement.style.colorScheme = next ? 'dark' : 'light';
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
    if (stats?.open_conflicts_by_remote) {
      for (const [rid, count] of Object.entries(stats.open_conflicts_by_remote)) {
        if (count > 0) {
          counts.set(rid, count);
        }
      }
      return counts;
    }
    for (const c of openConflicts) {
      if (c.status !== 'open') continue;
      const rid = taskRemoteMap.get(c.task_id);
      if (rid) {
        counts.set(rid, (counts.get(rid) ?? 0) + 1);
      }
    }
    return counts;
  }, [stats?.open_conflicts_by_remote, openConflicts, taskRemoteMap]);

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

  const otherRemoteHasAlert = useMemo(() => {
    return remotes.some((remote) => {
      if (remote.id === selectedRemote?.id) return false;
      const rTasks = tasksByRemote.get(remote.id) ?? [];
      const rConflicts = conflictCountByRemote.get(remote.id) ?? 0;
      const health = summarizeRemoteHealth(remote, rTasks, activeTaskIds, rConflicts);
      return health.tone === 'error' || health.tone === 'warn';
    });
  }, [remotes, selectedRemote?.id, tasksByRemote, conflictCountByRemote, activeTaskIds]);

  // Connection-level actions
  const handleUnlinkSelected = async () => {
    if (!selectedRemote) return;
    setUnlinking(true);
    try {
      await api.deleteRemote(selectedRemote.id, true);
      notify.success(`已移除连接「${selectedRemote.name}」及关联同步任务`);
      setSelectedRemoteId(null);
      refreshAll();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '移除连接失败');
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
      notify.success(`已暂停「${remote.name}」的 ${res.affected} 个任务`);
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
      notify.success(`已恢复「${remote.name}」的 ${res.affected} 个任务`);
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

  const renderSidebarContent = (inDrawer: boolean) => (
    <>
      {/* Top-Left Primary Connection Actions (Synology Cloud Sync Layout) */}
      <div className="cs-sidebar-top-actions">
        {inDrawer && (
          <div className="cs-sidebar-utility-row">
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              icon={<IconClose />}
              onClick={() => setMobileDrawerOpen(false)}
              aria-label="关闭连接抽屉"
            />
          </div>
        )}
        <div className="cs-sidebar-primary-actions">
          <Tooltip content="创建新云端连接" position="bottomLeft">
            <span className="cs-sidebar-action-wrap">
              <Button
                block
                size="default"
                theme="solid"
                type="primary"
                className="cs-sidebar-btn-add"
                icon={<IconPlus />}
                onClick={() => {
                  if (inDrawer) setMobileDrawerOpen(false);
                  openWizard(null);
                }}
                aria-label="创建新连接"
              >
                添加
              </Button>
            </span>
          </Tooltip>

          <Popconfirm
            title={`移除连接「${selectedRemote?.name ?? ''}」？`}
            content="将移除此云端连接及其全部同步任务（不会删除 NAS 本地或云端已有文件）。"
            okText="确认移除连接"
            okType="danger"
            cancelText="保留"
            disabled={!selectedRemote || unlinking}
            onConfirm={async () => {
              await handleUnlinkSelected();
              if (inDrawer) setMobileDrawerOpen(false);
            }}
          >
            <span className="cs-sidebar-action-wrap">
              <Tooltip content="移除选中的云端连接" position="bottom">
                <span className="cs-sidebar-action-wrap">
                  <Button
                    block
                    size="default"
                    theme="light"
                    type="danger"
                    className="cs-sidebar-btn-unlink"
                    icon={<IconUnlink />}
                    disabled={!selectedRemote}
                    loading={unlinking}
                    aria-label="移除连接"
                  >
                    移除
                  </Button>
                </span>
              </Tooltip>
            </span>
          </Popconfirm>
        </div>
      </div>

      <div className="cs-sidebar-list" role="listbox" aria-label="云端连接列表">
        <List
          size="small"
          split={false}
          dataSource={remotes}
          renderItem={(remote) => {
            const rTasks = tasksByRemote.get(remote.id) ?? [];
            const rConflicts = conflictCountByRemote.get(remote.id) ?? 0;
            const health = summarizeRemoteHealth(remote, rTasks, activeTaskIds, rConflicts);
            const isActive = selectedRemote?.id === remote.id;
            const alertCount = rConflicts + (health.hasCircuitOpen ? 1 : 0);

            return (
              <List.Item
                key={remote.id}
                className={`cs-conn-item ${isActive ? 'cs-conn-item-active' : ''}`}
                onClick={() => {
                  if (remote.id !== selectedRemote?.id) {
                    confirmDiscard(() => {
                      setSettingsDirty(false);
                      setScheduleDirty(false);
                      setSelectedRemoteId(remote.id);
                    });
                  }
                  if (inDrawer) setMobileDrawerOpen(false);
                }}
                header={
                  <ProviderIcon
                    driver={remote.driver}
                    vendor={remote.config?.vendor}
                    size="sm"
                    framed
                  />
                }
                main={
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
                        ellipsis={{ showTooltip: false }}
                        style={{ color: 'var(--semi-color-text-0)' }}
                      >
                        {remote.name}
                      </Text>
                      <Space spacing={4} style={{ flexShrink: 0 }}>
                        {remote.crypt_enabled && (
                          <Tooltip content="已启用 rclone crypt 数据加密" position="top">
                            <IconLock
                              size="extra-small"
                              style={{ color: 'var(--semi-color-text-2)' }}
                            />
                          </Tooltip>
                        )}
                        {alertCount > 0 && (
                          <Tooltip
                            content={[
                              rConflicts > 0 ? `${rConflicts} 条冲突` : '',
                              health.hasCircuitOpen ? '1 个熔断待确认' : '',
                            ]
                              .filter(Boolean)
                              .join(' · ')}
                            position="top"
                          >
                            <Badge count={alertCount} type="danger" />
                          </Tooltip>
                        )}
                      </Space>
                    </div>

                    <div
                      style={{
                        display: 'flex',
                        alignItems: 'center',
                        gap: 6,
                        marginTop: 2,
                        fontSize: 'var(--fn-font-xs)',
                        color: 'var(--semi-color-text-2)',
                      }}
                    >
                      <Badge dot type={getBadgeTypeForStatus(health.tone)} />
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                        {health.label}
                      </span>
                      <span style={{ color: 'var(--semi-color-text-3)' }}>·</span>
                      <span style={{ color: 'var(--semi-color-text-3)', flexShrink: 0 }}>
                        {rTasks.length} 任务
                      </span>
                    </div>
                  </div>
                }
              />
            );
          }}
        />
      </div>

      {/* Bottom-Left Connection Utility Footer */}
      <div className="cs-sidebar-footer cs-sidebar-footer-v2">
        <Button block theme="borderless" type="tertiary" className="cs-sidebar-nav-btn" icon={<IconAlertTriangle />}
          onClick={() => { if (inDrawer) setMobileDrawerOpen(false); setOperationsOpen(true); }}>
          <span className="cs-sidebar-nav-btn-inner"><span>待处理中心</span>
            {Boolean(pendingCenter?.count) && <Tag size="small" color="orange" type="light">{pendingCenter?.count}</Tag>}
          </span>
        </Button>
        <Button
          block
          theme="borderless"
          type="tertiary"
          className="cs-sidebar-nav-btn"
          icon={<IconHistory />}
          onClick={() => {
            if (inDrawer) setMobileDrawerOpen(false);
            openGlobalHistory('logs');
          }}
        >
          <span className="cs-sidebar-nav-btn-inner">
            <span>全局历史</span>
            {totalOpenConflicts > 0 && (
              <Tag size="small" color="orange" type="light">
                {totalOpenConflicts}
              </Tag>
            )}
          </span>
        </Button>

        <Button
          block
          theme="borderless"
          type="tertiary"
          className="cs-sidebar-nav-btn"
          icon={<IconSetting />}
          onClick={() => {
            if (inDrawer) setMobileDrawerOpen(false);
            setGlobalSettingsOpen(true);
          }}
        >
          全局设置
        </Button>

        <Divider margin="6px" />

        <div className="cs-sidebar-footer-util">
          <Tooltip
            content={
              hasVisibleUpdate && updateInfo?.latest_version
                ? `发现新版本 v${updateInfo.latest_version}，点击查看更新日志并下载`
                : '查看版本与更新'
            }
            position="topLeft"
          >
            <Button
              size="small"
              theme="borderless"
              type="tertiary"
              className={`cs-sidebar-version cs-mono${hasVisibleUpdate ? ' has-update' : ''}`}
              onClick={() => {
                if (inDrawer) setMobileDrawerOpen(false);
                setUpdateModalOpen(true);
              }}
              aria-label={versionButtonLabel}
            >
              <span>{versionLabel}</span>
              {hasVisibleUpdate && <Badge dot type="primary" />}
            </Button>
          </Tooltip>

          <Space spacing={2} style={{ flexShrink: 0 }}>
            <Dropdown
              trigger="click"
              position="topRight"
              render={
                <Dropdown.Menu>
                  <Dropdown.Item
                    icon={<IconPause />}
                    disabled={remotes.length === 0 || bulkActionLoading}
                    onClick={() => {
                      if (inDrawer) setMobileDrawerOpen(false);
                      void handlePauseAllRemotes();
                    }}
                  >
                    暂停全部连接
                  </Dropdown.Item>
                  <Dropdown.Item
                    icon={<IconPlay />}
                    disabled={remotes.length === 0 || bulkActionLoading}
                    onClick={() => {
                      if (inDrawer) setMobileDrawerOpen(false);
                      void handleResumeAllRemotes();
                    }}
                  >
                    恢复全部连接
                  </Dropdown.Item>
                  <Dropdown.Item
                    icon={<IconAlertTriangle />}
                    onClick={() => {
                      if (inDrawer) setMobileDrawerOpen(false);
                      openGlobalHistory('conflicts');
                    }}
                  >
                    同步冲突中心
                  </Dropdown.Item>
                  {selectedRemote?.crypt_enabled && (
                    <Dropdown.Item
                      icon={<IconLock />}
                      onClick={() => {
                        if (inDrawer) setMobileDrawerOpen(false);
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
                <Tooltip content="全局操作" position="top">
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    icon={<IconMore />}
                    loading={bulkActionLoading}
                    aria-label="全局操作"
                  />
                </Tooltip>
              </span>
            </Dropdown>

            <Tooltip content={darkMode ? '切换亮色模式' : '切换暗色模式'} position="topRight">
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={darkMode ? <IconSunStroked /> : <IconMoonStroked />}
                onClick={toggleTheme}
                aria-label="切换主题"
              />
            </Tooltip>
          </Space>
        </div>
      </div>
    </>
  );

  return (
    <Layout className="cs-shell">
      {/* Main Workspace Area */}
      {remotesLoading && !serviceUnavailable ? (
        <AppShellSkeleton />
      ) : serviceUnavailable ? (
        <Layout.Content className="cs-cold-start cs-service-error">
          <div className="cs-service-error-inner">
            <Card className="cs-service-error-card">
              <EmptyState
                variant="failure"
                title="无法连接 OpenSync 服务"
                description="服务可能正在重启，或当前网络无法访问管理接口。已有同步任务不会被删除。"
              >
                <Space spacing={8} wrap style={{ justifyContent: 'center' }}>
                  <Button
                    theme="solid"
                    type="primary"
                    icon={<IconRefresh />}
                    loading={remotesFetching}
                    onClick={() => void refetchRemotes()}
                  >
                    重试
                  </Button>
                  <Button theme="light" type="tertiary" onClick={refreshAll}>
                    刷新全部数据
                  </Button>
                </Space>
                <div className="cs-service-error-meta">
                  {remotesUpdatedAt > 0 ? (
                    <Text size="small" type="tertiary">
                      上次成功读取：{formatTimestamp(remotesUpdatedAt)}
                    </Text>
                  ) : (
                    <Text size="small" type="tertiary">
                      尚未成功读取到服务数据
                    </Text>
                  )}
                  {remotesErrorValue instanceof Error && (
                    <Text size="small" type="tertiary" className="cs-mono cs-service-error-detail">
                      {remotesErrorValue.message}
                    </Text>
                  )}
                </div>
              </EmptyState>
            </Card>
          </div>
        </Layout.Content>
      ) : remotes.length === 0 ? (
        /* 0-Connection Cold Start: Provider Picker Wall */
        <Layout.Content className="cs-cold-start">
          <div className="cs-cold-start-inner">
            <Card
              className="cs-cold-start-card"
              style={{ borderColor: 'var(--semi-color-border)' }}
            >
              <Suspense fallback={<TabLoading />}>
                <ProviderPickerWall
                  title="选择云提供商以创建第一个同步连接"
                  subtitle="选择提供商后，可在向导中填写账号凭据、选择同步目录和配置加密。"
                  onSelectDriver={(driver) => openWizard(driver)}
                />
              </Suspense>
            </Card>

            <div className="cs-cold-start-footer">
              <Space spacing={8} align="center" wrap>
                <Tooltip
                  content={
                    hasVisibleUpdate && updateInfo?.latest_version
                      ? `发现新版本 v${updateInfo.latest_version}，点击查看更新日志并下载`
                      : '查看版本与更新'
                  }
                  position="top"
                >
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    className={`cs-sidebar-version cs-mono${hasVisibleUpdate ? ' has-update' : ''}`}
                    onClick={() => setUpdateModalOpen(true)}
                    aria-label={versionButtonLabel}
                  >
                    <span>{versionLabel}</span>
                    {hasVisibleUpdate && <Badge dot type="primary" />}
                  </Button>
                </Tooltip>
                <Tooltip content={darkMode ? '切换亮色模式' : '切换暗色模式'} position="top">
                  <Button
                    size="small"
                    theme="borderless"
                    type="tertiary"
                    icon={darkMode ? <IconSunStroked /> : <IconMoonStroked />}
                    onClick={toggleTheme}
                    aria-label="切换主题"
                  />
                </Tooltip>
                <Text size="small" type="tertiary">
                  本地 NAS 共享目录与网络代理可在全局设置中预先配置
                </Text>
              </Space>
              <Space spacing={8} wrap>
                <Button size="small" theme="light" type="tertiary" icon={<IconAlertTriangle />} onClick={() => setOperationsOpen(true)}>待处理中心</Button>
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
        </Layout.Content>
      ) : (
        <Layout hasSider={!isMobile} className="cs-body">
          {/* Desktop Left Connection Sidebar (Synology Master List) */}
          {!isMobile && (
            <Layout.Sider className="cs-sidebar" style={{ width: 'var(--cs-sidebar-width)' }}>
              {renderSidebarContent(false)}
            </Layout.Sider>
          )}

          {/* Mobile Slide-Over Connection Drawer */}
          {isMobile && (
            <SideSheet
              placement="left"
              visible={mobileDrawerOpen}
              onCancel={() => setMobileDrawerOpen(false)}
              width="min(300px, 86vw)"
              headerStyle={{ display: 'none' }}
              className="cs-mobile-drawer"
            >
              <div className="cs-mobile-drawer-inner">
                {renderSidebarContent(true)}
              </div>
            </SideSheet>
          )}

          {/* Right Connection Detail Pane */}
          {selectedRemote && selectedHealth && (
            <Layout.Content className="cs-main">
              {isMobile && (
                <div className="cs-mobile-header">
                  <div className="cs-mobile-topbar">
                    <Button
                      theme="borderless"
                      type="tertiary"
                      className="cs-mobile-conn-btn"
                      onClick={() => setMobileDrawerOpen(true)}
                      aria-label={`切换云端连接，当前选中 ${selectedRemote.name}`}
                    >
                      <span className="cs-mobile-menu-trigger">
                        <IconMenu size="small" />
                        {otherRemoteHasAlert && <span className="cs-mobile-menu-dot" />}
                      </span>
                      <ProviderIcon
                        driver={selectedRemote.driver}
                        vendor={selectedRemote.config?.vendor}
                        size="xs"
                        framed
                      />
                      <span className="cs-mobile-conn-meta">
                        <span className="cs-mobile-conn-name">{selectedRemote.name}</span>
                        <span className="cs-mobile-conn-sub">
                          <Badge dot type={getBadgeTypeForStatus(selectedHealth.tone)} />
                          <span>{selectedHealth.label}</span>
                          <span>·</span>
                          <span>{selectedTasks.length} 任务</span>
                        </span>
                      </span>
                      <IconChevronDown
                        size="small"
                        style={{ color: 'var(--semi-color-text-2)', flexShrink: 0 }}
                      />
                    </Button>

                    <div className="cs-mobile-topbar-right">
                      <ActivityPopover
                        stats={stats}
                        speedHistory={speedHistory}
                        activeTransfers={transferSnapshot.transfers}
                        remotes={remotes}
                        tasks={tasks}
                        conflictCount={totalOpenConflicts}
                        onOpenGlobalHistory={openGlobalHistory}
                      />
                      {!isCompact && (
                        <>
                          <Button
                            size="small"
                            theme="solid"
                            type="primary"
                            icon={<IconSync />}
                            loading={bulkActionLoading}
                            disabled={
                              selectedTasks.length === 0 || selectedRemote.status === 'auth_expired'
                            }
                            onClick={() => void handleRunRemote(selectedRemote)}
                          >
                            启动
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
                              恢复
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
                              暂停
                            </Button>
                          )}
                        </>
                      )}
                      <Tooltip content="刷新连接与任务状态" position="bottomRight">
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          icon={<IconRefresh />}
                          loading={remotesFetching || tasksFetching}
                          onClick={refreshAll}
                          aria-label="刷新"
                        />
                      </Tooltip>
                    </div>
                  </div>

                  {isCompact && (
                    <div className="cs-mobile-quickbar">
                      <Button
                        size="small"
                        theme="solid"
                        type="primary"
                        icon={<IconSync />}
                        loading={bulkActionLoading}
                        disabled={
                          selectedTasks.length === 0 || selectedRemote.status === 'auth_expired'
                        }
                        onClick={() => void handleRunRemote(selectedRemote)}
                      >
                        启动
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
                          恢复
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
                          暂停
                        </Button>
                      )}
                    </div>
                  )}
                </div>
              )}

              {wsIssueVisible && wsStatus !== 'connected' && (
                <div className="cs-runtime-strip cs-runtime-strip-warn" role="status">
                  <IconAlertTriangle size="small" />
                  <span className="cs-runtime-strip-text">
                    实时连接已断开，正在自动重连；当前传输数据可能停在上一次快照。
                  </span>
                  <Button
                    size="small"
                    theme="borderless"
                    type="primary"
                    icon={<IconRefresh />}
                    onClick={() => connectWs()}
                  >
                    立即重连
                  </Button>
                </div>
              )}

              {staleDataError && (
                <div className="cs-runtime-strip cs-runtime-strip-danger" role="status">
                  <IconAlertTriangle size="small" />
                  <span className="cs-runtime-strip-text">
                    状态数据刷新失败，当前显示上次成功数据
                    {remotesUpdatedAt > 0 ? `（${formatTimestamp(remotesUpdatedAt)}）` : ''}。
                  </span>
                  <Button
                    size="small"
                    theme="borderless"
                    type="primary"
                    icon={<IconRefresh />}
                    onClick={refreshAll}
                  >
                    重试
                  </Button>
                </div>
              )}

              {/* 5 Connection-Level Synology Tabs */}
              <div className="cs-tabs-wrap">
                <Tabs
                  type="line"
                  activeKey={activeTab}
                  onChange={(k) => handleSwitchTab(k as ConnectionTabKey)}
                  keepDOM={false}
                  tabBarExtraContent={
                    isMobile ? undefined : (
                      <div className="cs-tab-bar-actions">
                        <ActivityPopover
                          stats={stats}
                          speedHistory={speedHistory}
                          activeTransfers={transferSnapshot.transfers}
                          remotes={remotes}
                          tasks={tasks}
                          conflictCount={totalOpenConflicts}
                          onOpenGlobalHistory={openGlobalHistory}
                        />
                        <Button
                          size="small"
                          theme="solid"
                          type="primary"
                          icon={<IconSync />}
                          loading={bulkActionLoading}
                          disabled={
                            selectedTasks.length === 0 || selectedRemote.status === 'auth_expired'
                          }
                          onClick={() => void handleRunRemote(selectedRemote)}
                        >
                          启动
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
                            恢复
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
                            暂停
                          </Button>
                        )}
                        <Tooltip content="刷新连接与任务状态" position="bottomRight">
                          <Button
                            size="small"
                            theme="borderless"
                            type="tertiary"
                            icon={<IconRefresh />}
                            loading={remotesFetching || tasksFetching}
                            onClick={refreshAll}
                            aria-label="刷新"
                          />
                        </Tooltip>
                      </div>
                    )
                  }
                >
                  <TabPane tab="总览" itemKey="overview">
                    <div className="cs-tab-pane">
                      <Suspense fallback={<TabLoading />}>
                        <OverviewTab
                          remote={selectedRemote}
                          tasks={selectedTasks}
                          tasksLoading={tasksLoading}
                          stats={stats}
                          statsLoading={statsLoading}
                          activeTransfers={transferSnapshot.transfers}
                          taskProgress={transferSnapshot.task_progress ?? []}
                          conflictCount={selectedConflictCount}
                          onRefreshAll={refreshAll}
                          onOpenReauth={(r) => setReauthRemote(r)}
                          onSwitchTab={handleSwitchTab}
                          onCreateTask={() => {
                            setEditingTask(null);
                            setTaskModalOpen(true);
                          }}
                          onEditTask={(task) => {
                            setEditingTask(task);
                            setTaskModalOpen(true);
                          }}
                        />
                      </Suspense>
                    </div>
                  </TabPane>

                  <TabPane
                    tab={
                      <Space spacing={5} align="center">
                        <span>{isCompact ? '任务' : '任务列表'}</span>
                        <Tag size="small" color="grey" type="light">
                          {selectedTasks.length}
                        </Tag>
                        {selectedHealth.hasCircuitOpen && (
                          <Tooltip content="存在待确认熔断任务">
                            <Badge dot type="warning" />
                          </Tooltip>
                        )}
                      </Space>
                    }
                    itemKey="tasks"
                  >
                    <div className="cs-tab-pane">
                      <Suspense fallback={<TabLoading />}>
                        <TaskListTab
                          remote={selectedRemote}
                          tasks={selectedTasks}
                          loading={tasksLoading}
                          activeTransfers={transferSnapshot.transfers}
                          allTasks={tasks}
                          remotes={remotes}
                          taskProgress={transferSnapshot.task_progress ?? []}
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
                      </Suspense>
                    </div>
                  </TabPane>

                  <TabPane tab="计划" itemKey="schedule">
                    <div className="cs-tab-pane">
                      <ScheduleGrid7x24
                        remote={selectedRemote}
                        onSaved={refreshAll}
                        onDirtyChange={setScheduleDirty}
                      />
                    </div>
                  </TabPane>

                  <TabPane tab="设置" itemKey="settings">
                    <div className="cs-tab-pane">
                      <Suspense fallback={<TabLoading />}>
                        <ConnectionSettingsTab
                          remote={selectedRemote}
                          onSaved={refreshAll}
                          onDirtyChange={setSettingsDirty}
                          onOpenReauth={(r) => setReauthRemote(r)}
                          onOpenCryptGuide={(r) => setCryptGuideRemote(r)}
                        />
                      </Suspense>
                    </div>
                  </TabPane>

                  <TabPane
                    tab={
                      <Space spacing={5} align="center">
                        <span>{isCompact ? '历史' : '历史记录'}</span>
                        {selectedConflictCount > 0 && (
                          <Badge count={selectedConflictCount} type="danger" />
                        )}
                      </Space>
                    }
                    itemKey="history"
                  >
                    <div className="cs-tab-pane">
                      <Suspense fallback={<TabLoading />}>
                        <ConnectionHistoryTab
                          remote={selectedRemote}
                          tasks={selectedTasks}
                          initialSubView={historySubView}
                          onInspectConflict={(c) => setInspectingConflict(c)}
                          onConflictsChanged={refreshAll}
                        />
                      </Suspense>
                    </div>
                  </TabPane>
                </Tabs>
              </div>
            </Layout.Content>
          )}
        </Layout>
      )}

      {/* Modals Mounted at Root */}
      {wizardOpen && (
        <Suspense fallback={<ModalLoading />}>
          <CreateConnectionWizard
            visible={wizardOpen}
            initialDriver={wizardDriver}
            existingRemoteCount={remotes.length}
            existingTasks={tasks}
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
        </Suspense>
      )}

      {taskModalOpen && (
        <Suspense fallback={<ModalLoading />}>
          <TaskEditModal
            visible={taskModalOpen}
            remote={selectedRemote}
            task={editingTask}
            allTasks={tasks}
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
        </Suspense>
      )}

      {reauthRemote && (
        <Suspense fallback={<ModalLoading />}>
          <ReauthRemoteModal
            visible
            remote={reauthRemote}
            onCancel={() => setReauthRemote(null)}
            onSaved={() => {
              setReauthRemote(null);
              refreshAll();
            }}
          />
        </Suspense>
      )}

      {cryptGuideRemote && (
        <Suspense fallback={<ModalLoading />}>
          <CryptGuideModal
            visible
            remote={cryptGuideRemote}
            onCancel={() => setCryptGuideRemote(null)}
          />
        </Suspense>
      )}

      {globalHistoryOpen && (
        <Suspense fallback={<ModalLoading />}>
          <GlobalHistoryModal
            visible
            initialTab={globalHistoryTab}
            remotes={remotes}
            tasks={tasks}
            conflictCount={totalOpenConflicts}
            onCancel={() => setGlobalHistoryOpen(false)}
            onInspectConflict={(c) => setInspectingConflict(c)}
            onConflictsChanged={refreshAll}
          />
        </Suspense>
      )}

      {globalSettingsOpen && (
        <Suspense fallback={<ModalLoading />}>
          <GlobalSettingsModal
            visible
            initialTab={openMaintenance ? 'system' : undefined}
            onCancel={() => { setGlobalSettingsOpen(false); setOpenMaintenance(false); }}
            onSaved={() => {
              setGlobalSettingsOpen(false);
              setOpenMaintenance(false);
              void queryClient.invalidateQueries({ queryKey: ['app-settings'] });
              void queryClient.invalidateQueries({ queryKey: ['system-update'] });
              refreshAll();
            }}
          />
        </Suspense>
      )}

      {operationsOpen && (
        <Suspense fallback={<ModalLoading />}>
          <OperationsCenter remotes={remotes} tasks={tasks} onCancel={() => setOperationsOpen(false)} onOpen={handlePendingItem} />
        </Suspense>
      )}

      {updateModalOpen && (
        <Suspense fallback={<ModalLoading />}>
          <UpdateModal
            visible
            currentVersion={currentVersion}
            githubRepo={sysInfo?.github_repo || updateInfo?.repo}
            updateInfo={updateInfo}
            checking={checkingUpdate}
            isDismissed={isUpdateDismissed}
            onCancel={() => setUpdateModalOpen(false)}
            onRecheck={() => void handleManualCheckUpdate()}
            onDismissVersion={handleDismissVersion}
          />
        </Suspense>
      )}

      {inspectingConflict && (
        <Suspense fallback={<ModalLoading />}>
          <ConflictDiffModal
            visible
            conflict={inspectingConflict}
            onCancel={() => setInspectingConflict(null)}
            onResolved={() => {
              setInspectingConflict(null);
              refreshAll();
            }}
          />
        </Suspense>
      )}
    </Layout>
  );
}
