import { useCallback, useEffect, useMemo, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Checkbox,
  Col,
  Descriptions,
  Input,
  InputNumber,
  List,
  Modal,
  Popconfirm,
  Progress,
  Row,
  Select,
  SideSheet,
  Space,
  Switch,
  TabPane,
  Tabs,
  Table,
  Tag,
  TagInput,
  Tooltip,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconBolt,
  IconClock,
  IconDelete,
  IconDownload,
  IconExternalOpen,
  IconFolder,
  IconPlus,
  IconRefresh,
  IconTickCircle,
  IconUpload,
} from '@douyinfe/semi-icons';
import {
  api,
  type AppSettings,
  type BandwidthSchedule,
  type CleanupResult,
  type ProxyTargetResult,
} from '../../lib/api';
import { FILE_CATEGORY_IDS, formatSpeedLimitHint, makeScheduleGrid, normalizeCategoryExtension } from '../../lib/cloudsync';
import { useFileCategories } from '../FileCategoryCheckboxes';
import { DRIVER_META, formatBytes, formatDuration, type DriverKey } from '../../lib/format';
import {
  hasPickSharedFileSupport,
  invokePickSharedFile,
  isInFnOSIframe,
  openFnOSAppSettings,
} from '../../lib/fnosSdk';
import { notify } from '../../lib/notify';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import ConfigBackupModal, { type ConfigBackupMode } from './ConfigBackupModal';
import NotificationSettingsPanel, { type NotificationSettingsState } from './NotificationSettingsPanel';
import { operationsApi } from '../../lib/operationsApi';
import { useViewport } from '../../lib/useViewport';
import ScheduleGrid7x24 from '../ScheduleGrid7x24';
import {
  EmptyState,
  FormSkeleton,
  ListSkeleton,
  StatusTag,
  TableSkeleton,
} from '../SemiFeedback';

const { Text } = Typography;

export interface GlobalSettingsModalProps {
  visible: boolean;
  onCancel: () => void;
  onSaved: () => void;
  initialTab?: SettingsTabKey;
}

const DEFAULT_SCHEDULE: BandwidthSchedule = {
  enabled: false,
  start_hour: 9,
  end_hour: 22,
  up_kbps: 2048,
  down_kbps: 4096,
};

const DEFAULT_SETTINGS: AppSettings = {
  proxy_url: '',
  bandwidth_up_kbps: 0,
  bandwidth_down_kbps: 0,
  bandwidth_schedule: DEFAULT_SCHEDULE,
  local_space_reserve_mib: 0,
  cloud_space_reserve_mib: 0,
  audit_read_budget_mib: 1024,
  log_retention_days: 30,
  log_retention_max_entries: 100000,
  trash_retention_days: 14,
  full_rescan_interval_days: 3,
  sync_folders_per_remote: 1,
  transfer_memory_mb: 0,
  remote_batch_size: 100,
  audit_interval_days: 0,
  hashless_audit_interval_days: 0,
  hashless_audit_sample_percent: 20,
  strict_hash_verification: false,
  enable_beta_bidi_sync: true,
  auto_check_updates: true,
  watch_dirty_path_limit: 0,
  watch_dirty_dir_limit: 0,
  watch_quota_percent: 0,
  category_extensions: {},
};

function normalizeCategoryExtensions(raw?: Record<string, string[]>): Record<string, string[]> {
  const out: Record<string, string[]> = {};
  for (const id of FILE_CATEGORY_IDS) {
    const exts = Array.from(new Set((raw?.[id] ?? []).map(normalizeCategoryExtension).filter(Boolean))).sort();
    if (exts.length > 0) out[id] = exts;
  }
  return out;
}


/** 0 表示自动；其他值限制在 [lo, hi] 之间，与后端 ClampWatchThreshold 一致 */
function clampWatchThreshold(val: unknown, lo: number, hi: number): number {
  const n = Math.round(Number(val) || 0);
  if (n <= 0) return 0;
  return Math.max(lo, Math.min(hi, n));
}

function normalizeSettings(raw?: AppSettings): AppSettings {
  if (!raw) {
    return {
      ...DEFAULT_SETTINGS,
      bandwidth_schedule: { ...DEFAULT_SCHEDULE },
      category_extensions: {},
    };
  }
  return {
    proxy_url: raw.proxy_url ?? '',
    bandwidth_up_kbps: raw.bandwidth_up_kbps ?? 0,
    bandwidth_down_kbps: raw.bandwidth_down_kbps ?? 0,
    bandwidth_schedule: raw.bandwidth_schedule
      ? {
          enabled: Boolean(raw.bandwidth_schedule.enabled),
          start_hour: raw.bandwidth_schedule.start_hour ?? 9,
          end_hour: raw.bandwidth_schedule.end_hour ?? 22,
          up_kbps: raw.bandwidth_schedule.up_kbps ?? 0,
          down_kbps: raw.bandwidth_schedule.down_kbps ?? 0,
          time_zone: raw.bandwidth_schedule.time_zone,
          grid: raw.bandwidth_schedule.grid,
        }
      : { ...DEFAULT_SCHEDULE },
    local_space_reserve_mib: raw.local_space_reserve_mib ?? 0,
    cloud_space_reserve_mib: raw.cloud_space_reserve_mib ?? 0,
    audit_read_budget_mib: raw.audit_read_budget_mib ?? 1024,
    log_retention_days: raw.log_retention_days ?? 30,
    log_retention_max_entries:
      raw.log_retention_max_entries === undefined
        ? 100000
        : Math.max(5, Math.min(100000, raw.log_retention_max_entries)),
    trash_retention_days: raw.trash_retention_days ?? 14,
    full_rescan_interval_days:
      raw.full_rescan_interval_days && raw.full_rescan_interval_days >= 1
        ? raw.full_rescan_interval_days
        : 3,
    sync_folders_per_remote: raw.sync_folders_per_remote ?? DEFAULT_SETTINGS.sync_folders_per_remote,
    transfer_memory_mb:
      raw.transfer_memory_mb === undefined ? 0 : Math.max(0, raw.transfer_memory_mb),
    remote_batch_size:
      raw.remote_batch_size === undefined
        ? 100
        : Math.max(1, Math.min(1000, raw.remote_batch_size)),
    audit_interval_days:
      raw.audit_interval_days === undefined
        ? 0
        : Math.max(0, Math.min(365, raw.audit_interval_days)),
    hashless_audit_interval_days:
      raw.hashless_audit_interval_days === undefined
        ? 0
        : Math.max(0, Math.min(365, raw.hashless_audit_interval_days)),
    hashless_audit_sample_percent:
      raw.hashless_audit_sample_percent === undefined
        ? 20
        : Math.max(1, Math.min(100, raw.hashless_audit_sample_percent)),
    strict_hash_verification: Boolean(raw.strict_hash_verification),
    enable_beta_bidi_sync: true,
    auto_check_updates: raw.auto_check_updates ?? true,
    watch_dirty_path_limit: clampWatchThreshold(raw.watch_dirty_path_limit, 16, 100000),
    watch_dirty_dir_limit: clampWatchThreshold(raw.watch_dirty_dir_limit, 1, 10000),
    watch_quota_percent: clampWatchThreshold(raw.watch_quota_percent, 10, 100),
    category_extensions: normalizeCategoryExtensions(raw.category_extensions),
  };
}

type SettingsTabKey = 'bandwidth' | 'sync' | 'retention' | 'network' | 'system' | 'notifications';

export default function GlobalSettingsModal({
  visible,
  onCancel,
  onSaved,
  initialTab = 'bandwidth',
}: GlobalSettingsModalProps) {
  const queryClient = useQueryClient();
  const { isMobile } = useViewport();
  const [activeTab, setActiveTab] = useState<SettingsTabKey>(initialTab);
  const [notificationsVisited, setNotificationsVisited] = useState<boolean>(
    initialTab === 'notifications',
  );
  const [notificationState, setNotificationState] = useState<NotificationSettingsState>({
    dirty: false,
    saving: false,
  });
  const [draft, setDraft] = useState<AppSettings | null>(null);
  const [lastCleanup, setLastCleanup] = useState<CleanupResult | null>(null);
  const [downloadingDiag, setDownloadingDiag] = useState(false);
  const [includeDiagnosticDetails, setIncludeDiagnosticDetails] = useState(false);
  const [backupMode, setBackupMode] = useState<ConfigBackupMode | null>(null);
  const [authorizingRoot, setAuthorizingRoot] = useState(false);
  const [openingSettings, setOpeningSettings] = useState(false);

  const { data: savedSettings, isLoading: settingsLoading } = useQuery({
    queryKey: ['settings'],
    queryFn: api.getSettings,
    enabled: visible,
  });

  const normalizedSaved = useMemo(() => normalizeSettings(savedSettings), [savedSettings]);
  const normalizedSavedJson = useMemo(() => JSON.stringify(normalizedSaved), [normalizedSaved]);
  const form = draft ?? normalizedSaved;

  const { result: proxyTest, testing: testingProxy, run: runProxyTest } = useConnectivityTest<
    Awaited<ReturnType<typeof api.testProxy>>
  >(visible && activeTab === 'network' ? form.proxy_url.trim() : null);
  const proxyResults = proxyTest?.results ?? null;
  const testedProxyUrl = proxyTest?.proxy_url ?? '';

  const {
    data: sysInfo,
    isLoading: sysInfoLoading,
    isFetching: sysInfoFetching,
    refetch: refetchSysInfo,
  } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
    enabled: visible,
  });

  const {
    data: sysStats,
    isLoading: sysStatsLoading,
    isFetching: sysStatsFetching,
    refetch: refetchSysStats,
  } = useQuery({
    queryKey: ['system-stats'],
    queryFn: api.getSystemStats,
    enabled: visible,
    // The system tab shows live transfer memory usage.
    refetchInterval: visible && activeTab === 'system' ? 3000 : false,
  });

  useEffect(() => {
    if (!visible) {
      setDraft(null);
      setNotificationsVisited(false);
      setNotificationState({ dirty: false, saving: false });
      return;
    }
    setActiveTab(initialTab);
    if (initialTab === 'notifications') {
      setNotificationsVisited(true);
    }
  }, [visible, initialTab]);

  useEffect(() => {
    if (visible && activeTab === 'notifications') {
      setNotificationsVisited(true);
    }
  }, [visible, activeTab]);

  const isDirty = useMemo(
    () => Boolean(savedSettings && draft !== null && JSON.stringify(draft) !== normalizedSavedJson),
    [savedSettings, draft, normalizedSavedJson],
  );

  useEffect(() => {
    if (savedSettings && draft !== null && !isDirty) {
      setDraft(null);
    }
  }, [savedSettings, draft, isDirty]);

  const setForm = useCallback(
    (updater: (prev: AppSettings) => AppSettings) => {
      setDraft((prev) => {
        const next = updater(prev ?? normalizedSaved);
        return JSON.stringify(next) === normalizedSavedJson ? null : next;
      });
    },
    [normalizedSaved, normalizedSavedJson],
  );

  const schedule = form.bandwidth_schedule ?? DEFAULT_SCHEDULE;
  const { categories: fileCategories } = useFileCategories(visible);

  const updateCategoryExtensions = (id: string, values: string[]) => {
    const defaults = fileCategories.find((c) => c.id === id)?.default_extensions ?? [];
    const invalid = values.filter((v) => !normalizeCategoryExtension(v));
    if (invalid.length > 0) {
      notify.warning(`已忽略无效扩展名：${invalid.join('、')}（不能包含空格、/、*、? 等字符）`);
    }
    const exts = Array.from(new Set(values.map(normalizeCategoryExtension).filter(Boolean)))
      .filter((e) => !defaults.includes(e))
      .sort();
    setForm((prev) => {
      const next = { ...(prev.category_extensions ?? {}) };
      if (exts.length > 0) next[id] = exts;
      else delete next[id];
      return { ...prev, category_extensions: next };
    });
  };

  const updateSchedule = (patch: Partial<BandwidthSchedule>) => {
    setForm((prev) => ({
      ...prev,
      bandwidth_schedule: {
        ...(prev.bandwidth_schedule ?? DEFAULT_SCHEDULE),
        ...patch,
      },
    }));
  };

  const saveMutation = useMutation({
    mutationFn: (payload: AppSettings) => api.saveSettings(payload),
    onSuccess: async (updated, submitted) => {
      await queryClient.cancelQueries({ queryKey: ['settings'], exact: true });
      queryClient.setQueryData(['settings'], updated);
      setDraft((current) => (current === submitted ? null : current));
      queryClient.invalidateQueries({ queryKey: ['tasks'] });
      notify.success('全局设置已保存');
      onSaved();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '保存设置失败');
    },
  });

  const handleProxyTest = () => runProxyTest(
    (signal) => api.testProxy(form.proxy_url.trim(), signal),
    (resp) => {
      if (resp.results.length === 0) {
        notify.info('当前尚未添加任何云端存储，请先添加存储连接后再测试连通性');
        return;
      }
      const okCount = resp.results.filter((r) => r.reachable).length;
      if (okCount === resp.results.length) {
        notify.success(`连通性测试完成：全部 ${okCount} 个已添加存储可用`);
      } else {
        notify.warning(`连通性测试完成：${okCount}/${resp.results.length} 个已添加存储可用`);
      }
    },
    (err) => notify.error(err instanceof Error ? err.message : '存储连通性测试失败'),
  );

  const cleanupMutation = useMutation({
    mutationFn: api.triggerCleanup,
    onSuccess: (res) => {
      setLastCleanup(res);
      notify.success(
        `已清理 ${res.logs_deleted} 条日志、${res.runs_deleted} 条批次记录、${res.trash_dirs_deleted} 个回收站目录`,
      );
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      queryClient.invalidateQueries({ queryKey: ['transfer-logs'] });
      queryClient.invalidateQueries({ queryKey: ['sync-runs'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '执行数据清理失败');
    },
  });

  const handleDownloadDiagnostics = async () => {
    setDownloadingDiag(true);
    try {
      const resp = await fetch(operationsApi.diagnosticsUrl(includeDiagnosticDetails));
      if (!resp.ok) {
        let message = `HTTP ${resp.status}`;
        try {
          const body = (await resp.json()) as { error?: { message?: string } };
          if (body.error?.message) {
            message = body.error.message;
          }
        } catch {
          // non-JSON response
        }
        throw new Error(message);
      }

      const blob = await resp.blob();
      const cd = resp.headers.get('Content-Disposition') || '';
      const filenameMatch = /filename\*?=(?:UTF-8'')?"?([^";\r\n]+)"?/i.exec(cd);
      const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
      let filename = `opensync-diagnostics-${stamp}.zip`;
      if (filenameMatch?.[1]) {
        try {
          filename = decodeURIComponent(filenameMatch[1].trim());
        } catch {
          filename = filenameMatch[1].trim();
        }
      }

      const objectUrl = window.URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = objectUrl;
      anchor.download = filename;
      anchor.style.display = 'none';
      document.body.appendChild(anchor);
      anchor.click();
      document.body.removeChild(anchor);
      window.setTimeout(() => window.URL.revokeObjectURL(objectUrl), 1000);

      notify.success(`脱敏诊断包已导出：${filename}`);
    } catch (err) {
      notify.error(err instanceof Error ? `导出诊断包失败：${err.message}` : '导出脱敏诊断包失败');
    } finally {
      setDownloadingDiag(false);
    }
  };

  const handleAuthorizeNewRoot = async () => {
    setAuthorizingRoot(true);
    try {
      const picked = await invokePickSharedFile();
      if (picked) {
        notify.success(`已选择目录：${picked}，正在刷新授权列表`);
        await refetchSysInfo();
      } else {
        notify.info('未选择新目录，如需调整目录权限也可打开 fnOS 应用设置');
      }
    } finally {
      setAuthorizingRoot(false);
    }
  };

  const handleOpenAppSettings = async () => {
    if (openingSettings) return;
    setOpeningSettings(true);
    try {
      const ok = await openFnOSAppSettings();
      if (!ok) {
        notify.warning('未能唤起系统应用设置，请从桌面「应用中心 → OpenSync → 应用设置」手动打开');
      }
    } finally {
      setOpeningSettings(false);
    }
  };

  const renderProxySourceTag = (record: ProxyTargetResult) => {
    if (record.proxy_source === 'direct') {
      return (
        <Tag size="small" color="grey" type="light">
          直连
        </Tag>
      );
    }
    if (record.proxy_source === 'remote_override') {
      const tag = (
        <Tag size="small" color="violet" type="light">
          连接独立代理
        </Tag>
      );
      return record.effective_proxy ? (
        <Tooltip content={record.effective_proxy}>{tag}</Tooltip>
      ) : (
        tag
      );
    }
    if (!record.effective_proxy) {
      return (
        <Tag size="small" color="grey" type="light">
          系统环境
        </Tag>
      );
    }
    const tag = (
      <Tag size="small" color="blue" type="light">
        全局代理
      </Tag>
    );
    return <Tooltip content={record.effective_proxy}>{tag}</Tooltip>;
  };

  const proxyColumns: ColumnProps<ProxyTargetResult>[] = [
    {
      title: '已添加存储',
      dataIndex: 'name',
      width: '30%',
      ellipsis: { showTitle: false },
      render: (name: string, record) => {
        const driverLabel = record.driver
          ? (DRIVER_META[record.driver as DriverKey]?.label ?? record.driver)
          : '';
        return (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 2, minWidth: 0 }}>
            <Space spacing={6} wrap>
              <Text strong>
                {name}
              </Text>
              {driverLabel && (
                <Tag size="small" color="grey" type="light">
                  {driverLabel}
                </Tag>
              )}
            </Space>
            <Text
              size="small"
              type="secondary"
              className="cs-mono"
              ellipsis={{ showTooltip: true }}
              style={{ display: 'block', maxWidth: '100%' }}
            >
              {record.url}
            </Text>
          </div>
        );
      },
    },
    {
      title: '出口方式',
      dataIndex: 'proxy_source',
      width: '16%',
      render: (_: unknown, record) => renderProxySourceTag(record),
    },
    {
      title: '状态',
      dataIndex: 'reachable',
      width: '11%',
      render: (reachable: boolean) =>
        <StatusTag
          label={reachable ? '可用' : '不可用'}
          color={reachable ? 'green' : 'red'}
        />,
    },
    {
      title: '延迟',
      dataIndex: 'latency_ms',
      width: '10%',
      render: (ms: number, record) => (
        <span
          className="cs-mono"
          style={{
            whiteSpace: 'nowrap',
            color: !record.reachable
              ? 'var(--semi-color-text-3)'
              : ms >= 1200
                ? 'var(--semi-color-warning)'
                : 'var(--semi-color-text-1)',
          }}
        >
          {ms} ms
        </span>
      ),
    },
    {
      title: '诊断信息',
      dataIndex: 'error',
      width: '33%',
      ellipsis: { showTitle: false },
      render: (err: string | undefined, record) =>
        record.reachable ? (
          <Text type="tertiary">
            连接正常
          </Text>
        ) : (
          <Text
            type="danger"
            className="cs-mono"
            ellipsis={{ showTooltip: true }}
            style={{ display: 'block', maxWidth: '100%' }}
          >
            {err || '连接失败'}
          </Text>
        ),
    },
  ];

  const authorizedRoots = sysInfo?.fnos?.authorized_roots ?? [];
  const watchUsed = sysStats?.watch_used ?? 0;
  const watchLimit =
    sysStats?.watch_limit ?? sysInfo?.fnos?.inotify?.max_user_watches ?? 0;
  const watchPercent =
    watchLimit > 0 ? Math.min(100, Math.round((watchUsed / watchLimit) * 100)) : 0;
  const watchRatioLabel =
    watchLimit > 0 ? `${((watchUsed / watchLimit) * 100).toFixed(1)}%` : '—';

  const memoryBudget = sysStats?.memory_budget;
  const memoryLimit = memoryBudget?.limit_bytes ?? 0;
  const memoryUsed = memoryBudget?.used_bytes ?? 0;
  const memoryCached = memoryBudget?.cached_bytes ?? 0;
  const memoryPeak = memoryBudget?.peak_bytes ?? 0;
  const memoryWaiting = memoryBudget?.waiting_requests ?? 0;
  const memoryPercent =
    memoryLimit > 0 ? Math.min(100, Math.round((memoryUsed / memoryLimit) * 100)) : 0;
  const memoryRatioLabel =
    memoryLimit > 0 ? `${((memoryUsed / memoryLimit) * 100).toFixed(1)}%` : '—';

  const canPickFolder = hasPickSharedFileSupport();
  const inFnOS = isInFnOSIframe();

  const bandwidthGrid = useMemo(() => schedule.grid ?? makeScheduleGrid((_, hour) => {
    if (schedule.start_hour === schedule.end_hour) return true;
    if (schedule.start_hour < schedule.end_hour) return hour >= schedule.start_hour && hour < schedule.end_hour;
    return hour >= schedule.start_hour || hour < schedule.end_hour;
  }), [schedule.grid, schedule.start_hour, schedule.end_hour]);

  const cardHeaderStyle = { padding: isMobile ? '10px 12px' : '12px 16px' };
  const cardBodyStyle = { padding: isMobile ? '12px' : '16px' };
  const isNotificationsTab = activeTab === 'notifications';
  const anySaving = saveMutation.isPending || notificationState.saving;
  const anyDirty = isDirty || notificationState.dirty;

  const handleRequestClose = () => {
    if (anySaving) return;
    if (!anyDirty) {
      onCancel();
      return;
    }
    Modal.confirm({
      title: '放弃未保存的更改？',
      content:
        notificationState.dirty && isDirty
          ? '全局设置与通知设置还有未保存的更改。关闭后，这些修改将丢失。'
          : notificationState.dirty
            ? '通知设置还有未保存的更改。关闭后，这些修改将丢失。'
            : '当前设置还有未保存的更改。关闭后，这些修改将丢失。',
      okText: '放弃更改',
      okType: 'danger',
      cancelText: '继续编辑',
      onOk: () => onCancel(),
    });
  };

  const handleSaveGlobalSettings = () => {
    if (notificationState.dirty) {
      Modal.confirm({
        title: '通知设置尚未保存',
        content: '保存全局设置并关闭抽屉后，通知标签页中未保存的更改将丢失。',
        okText: '保存全局设置并关闭',
        okType: 'danger',
        cancelText: '返回检查',
        onOk: () => saveMutation.mutate(form),
      });
      return;
    }
    saveMutation.mutate(form);
  };

  return (
    <SideSheet
      visible={visible}
      title="全局设置"
      placement="right"
      width="min(860px, 100vw)"
      className="cs-app-drawer"
      closable={!anySaving}
      maskClosable={!anySaving}
      closeOnEsc={!anySaving}
      onCancel={anySaving ? undefined : handleRequestClose}
      bodyStyle={{ paddingTop: 4 }}
      footer={
        <div className="cs-modal-footer">
          <Space spacing={8} wrap>
            {isNotificationsTab ? (
              <>
                {notificationState.dirty && (
                  <Tag size="small" color="amber" type="light">
                    通知有未保存的更改
                  </Tag>
                )}
                {isDirty && (
                  <Tag size="small" color="amber" type="light">
                    其他标签页有未保存的设置
                  </Tag>
                )}
              </>
            ) : (
              <>
                {isDirty && (
                  <Tag size="small" color="amber" type="light">
                    有未保存的更改
                  </Tag>
                )}
                {notificationState.dirty && (
                  <Tag size="small" color="amber" type="light">
                    通知有未保存的更改
                  </Tag>
                )}
              </>
            )}
          </Space>

          <Space spacing={8} wrap>
            {!isNotificationsTab && isDirty && (
              <Button
                theme="borderless"
                type="tertiary"
                icon={<IconRefresh />}
                disabled={saveMutation.isPending}
                onClick={() => {
                  setDraft(null);
                  notify.info('已还原未保存的更改');
                }}
              >
                重置
              </Button>
            )}
            <Button
              theme="borderless"
              type="tertiary"
              disabled={anySaving}
              onClick={handleRequestClose}
            >
              取消
            </Button>
            {!isNotificationsTab && (
              <Button
                theme="solid"
                type="primary"
                loading={saveMutation.isPending}
                disabled={(settingsLoading && !savedSettings) || notificationState.saving}
                onClick={handleSaveGlobalSettings}
              >
                保存设置
              </Button>
            )}
          </Space>
        </div>
      }
    >
      {settingsLoading && !savedSettings ? (
        <FormSkeleton rows={3} />
      ) : (
        <Tabs
          type="line"
          activeKey={activeTab}
          onChange={(k) => setActiveTab(k as SettingsTabKey)}
        >
          {/* Tab 1: Bandwidth */}
          <TabPane itemKey="bandwidth" tab="带宽限速">
            <div className="cs-modal-tab-body" style={{ gap: 16 }}>
              <Card
                title="全局速率上限"
                headerStyle={cardHeaderStyle}
                bodyStyle={cardBodyStyle}
              >
                <Row gutter={[16, 16]}>
                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <div className="cs-field-header">
                        <label className="cs-field-label">全局上传限速（KB/s）</label>
                        <Text size="small" type="tertiary" className="cs-mono">
                          {formatSpeedLimitHint(form.bandwidth_up_kbps)}
                        </Text>
                      </div>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={0}
                        step={256}
                        value={form.bandwidth_up_kbps}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            bandwidth_up_kbps: Math.max(0, Number(val) || 0),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 表示不限制；作为所有云端连接与任务的全局总上限。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <div className="cs-field-header">
                        <label className="cs-field-label">全局下载限速（KB/s）</label>
                        <Text size="small" type="tertiary" className="cs-mono">
                          {formatSpeedLimitHint(form.bandwidth_down_kbps)}
                        </Text>
                      </div>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={0}
                        step={256}
                        value={form.bandwidth_down_kbps}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            bandwidth_down_kbps: Math.max(0, Number(val) || 0),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 表示不限制；按需预留局域网影音与日常浏览带宽。
                      </Text>
                    </div>
                  </Col>
                </Row>
              </Card>

              <Card
                title={
                  <Space spacing={6}>
                    <IconClock size="small" style={{ color: 'var(--semi-color-text-1)' }} />
                    <span>定时限速</span>
                    <Tag size="small" color={schedule.enabled ? 'blue' : 'grey'} type="light">
                      {schedule.enabled ? '已启用' : '未启用'}
                    </Tag>
                  </Space>
                }
                headerExtraContent={
                  <Switch
                    checked={schedule.enabled}
                    onChange={(checked) => updateSchedule({ enabled: checked })}
                    style={{ flexShrink: 0 }}
                  />
                }
                headerStyle={cardHeaderStyle}
                bodyStyle={{ ...cardBodyStyle, display: 'flex', flexDirection: 'column', gap: 14 }}
              >
                <Text size="small" type="tertiary">
                  选中时段覆盖基础全局速率，切换对运行中的传输及抽样审计生效。任务默认继承连接限速，任务单独配置时优先，并与全局限速同时生效。
                </Text>

                {schedule.enabled && (
                  <Row gutter={[16, 16]}>
                    <Col xs={24}>
                      <div className="cs-field">
                        <label className="cs-field-label" htmlFor="bandwidth-time-zone">时区</label>
                        <Input
                          id="bandwidth-time-zone"
                          value={schedule.time_zone ?? ''}
                          placeholder="NAS 系统时区（例如 Asia/Shanghai）"
                          onChange={(value) => updateSchedule({ time_zone: value })}
                        />
                      </div>
                    </Col>
                    <Col xs={24} style={{ minWidth: 0 }}>
                      <ScheduleGrid7x24 bandwidthGrid={{ grid: bandwidthGrid, onChange: (grid) => updateSchedule({ grid }) }} />
                    </Col>
                    <Col xs={24} sm={12}>
                      <div className="cs-field">
                        <div className="cs-field-header">
                          <label className="cs-field-label">时段上传限速（KB/s）</label>
                          <Text size="small" type="tertiary" className="cs-mono">
                            {formatSpeedLimitHint(schedule.up_kbps)}
                          </Text>
                        </div>
                        <InputNumber
                          style={{ width: '100%' }}
                          min={0}
                          step={256}
                          value={schedule.up_kbps}
                          onChange={(val) =>
                            updateSchedule({ up_kbps: Math.max(0, Number(val) || 0) })
                          }
                        />
                      </div>
                    </Col>
                    <Col xs={24} sm={12}>
                      <div className="cs-field">
                        <div className="cs-field-header">
                          <label className="cs-field-label">时段下载限速（KB/s）</label>
                          <Text size="small" type="tertiary" className="cs-mono">
                            {formatSpeedLimitHint(schedule.down_kbps)}
                          </Text>
                        </div>
                        <InputNumber
                          style={{ width: '100%' }}
                          min={0}
                          step={256}
                          value={schedule.down_kbps}
                          onChange={(val) =>
                            updateSchedule({ down_kbps: Math.max(0, Number(val) || 0) })
                          }
                        />
                      </div>
                    </Col>
                  </Row>
                )}
              </Card>
              <Card title="空间保护与回读预算" headerStyle={cardHeaderStyle} bodyStyle={cardBodyStyle}>
                <Row gutter={[16, 16]}>
                  {([
                    ['local_space_reserve_mib', '每个 NAS 卷的预留空间（MiB）'],
                    ['cloud_space_reserve_mib', '每个连接的云端预留空间（MiB）'],
                    ['audit_read_budget_mib', '单次抽样审计的回读预算（MiB）'],
                  ] as const).map(([key, label]) => (
                    <Col key={key} xs={24} sm={12}>
                      <div className="cs-field">
                        <label className="cs-field-label" htmlFor={key}>{label}</label>
                        <InputNumber id={key} min={0} max={1073741824} precision={0}
                          style={{ width: '100%' }} value={form[key] ?? 0}
                          onChange={(value) => setForm((previous) => ({ ...previous, [key]: Number(value) || 0 }))}
                        />
                      </div>
                    </Col>
                  ))}
                </Row>
                <Text size="small" type="tertiary">NAS 预留同时适用于下载卷和密文暂存卷。回读预算设为 0 时，抽样文件将标记为未检查。</Text>
              </Card>
            </div>
          </TabPane>

          {/* Tab 2: Sync & Verification */}
          <TabPane itemKey="sync" tab="同步与校验">
            <div className="cs-modal-tab-body" style={{ gap: 16 }}>
              <Card
                title="一致性与哈希校验"
                headerStyle={cardHeaderStyle}
                bodyStyle={cardBodyStyle}
              >
                <Row gutter={[16, 16]}>
                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">目录树全量重扫周期（天）</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={1}
                        max={365}
                        value={form.full_rescan_interval_days}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            full_rescan_interval_days: Math.max(1, Math.min(365, Number(val) || 3)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        平时长期复用本地与远端持久化目录树并增量维护；到达该周期后自动执行一次全量重扫校验一致性（默认 3 天）。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">定时哈希校验周期（天）</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={0}
                        max={365}
                        value={form.audit_interval_days}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            audit_interval_days: Math.max(0, Math.min(365, Number(val) || 0)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 表示关闭。开启后会按周期完整读取本地文件内容做哈希校验，并核对云端哈希/ETag，占用较多磁盘 IO 与 CPU。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">无哈希云盘抽样审计周期（天）</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={0}
                        max={365}
                        value={form.hashless_audit_interval_days}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            hashless_audit_interval_days: Math.max(0, Math.min(365, Number(val) || 0)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 表示关闭。针对不提供内容哈希的云盘，按周期抽样下载并比对文件内容，发现同大小同修改时间的替换后生成冲突记录，不会自动覆盖任何一侧。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">抽样比例（%）</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={1}
                        max={100}
                        value={form.hashless_audit_sample_percent}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            hashless_audit_sample_percent: Math.max(1, Math.min(100, Number(val) || 20)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        每次审计从容积未变化的基准文件中抽取的比例，比例越高越可靠，但下载流量和耗时也越高（默认 20%）。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24}>
                    <div className="cs-field">
                      <div className="cs-field-header" style={{ minHeight: 32 }}>
                        <label className="cs-field-label">严格哈希校验</label>
                        <Switch
                          checked={form.strict_hash_verification}
                          onChange={(checked) =>
                            setForm((prev) => ({ ...prev, strict_hash_verification: checked }))
                          }
                          style={{ flexShrink: 0 }}
                        />
                      </div>
                      <Text size="small" type="tertiary">
                        开启后，无哈希的云端不适合用「大小 + 修改时间」判断首次同名文件相同，会按冲突策略处理。
                      </Text>
                    </div>
                  </Col>
                </Row>
              </Card>

              <Card
                title="本地实时监听"
                headerStyle={cardHeaderStyle}
                bodyStyle={cardBodyStyle}
              >
                <Row gutter={[16, 16]}>
                  <Col xs={24} sm={8}>
                    <div className="cs-field">
                      <label className="cs-field-label">逐个跟踪的变更路径上限</label>
                      <InputNumber
                        aria-label="逐个跟踪的变更路径上限"
                        style={{ width: '100%' }}
                        min={0}
                        max={100000}
                        step={256}
                        value={form.watch_dirty_path_limit}
                        formatter={(v) => (Number(v) === 0 ? '自动' : String(v))}
                        parser={(v) => (v === '自动' ? '0' : v)}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            watch_dirty_path_limit: clampWatchThreshold(val, 16, 100000),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 为自动：按监听目录数 ×8，范围 256–8192。超过后按目录合并扫描。
                      </Text>
                    </div>
                  </Col>
                  <Col xs={24} sm={8}>
                    <div className="cs-field">
                      <label className="cs-field-label">合并扫描的目录上限</label>
                      <InputNumber
                        aria-label="合并扫描的目录上限"
                        style={{ width: '100%' }}
                        min={0}
                        max={10000}
                        step={16}
                        value={form.watch_dirty_dir_limit}
                        formatter={(v) => (Number(v) === 0 ? '自动' : String(v))}
                        parser={(v) => (v === '自动' ? '0' : v)}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            watch_dirty_dir_limit: clampWatchThreshold(val, 1, 10000),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 为自动：按监听目录数 ÷4，范围 16–512。变更目录超过该值才退化为全量本地扫描。
                      </Text>
                    </div>
                  </Col>
                  <Col xs={24} sm={8}>
                    <div className="cs-field">
                      <label className="cs-field-label">inotify 配额占用上限（%）</label>
                      <InputNumber
                        aria-label="inotify 配额占用上限"
                        style={{ width: '100%' }}
                        min={0}
                        max={100}
                        value={form.watch_quota_percent}
                        formatter={(v) => (Number(v) === 0 ? '自动' : String(v))}
                        parser={(v) => (v === '自动' ? '0' : v)}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            watch_quota_percent: clampWatchThreshold(val, 10, 100),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        0 为默认 80%。最多占用系统 max_user_watches 的比例，超出的目录改为定时扫描。
                      </Text>
                    </div>
                  </Col>
                  <Col xs={24}>
                    <Text size="small" type="tertiary">
                      保存后立即生效，无需重启服务。
                    </Text>
                  </Col>
                </Row>
              </Card>

              <Card
                title="文件类别扩展名"
                headerStyle={cardHeaderStyle}
                bodyStyle={{ ...cardBodyStyle, display: 'flex', flexDirection: 'column', gap: 14 }}
              >
                <Text size="small" type="tertiary">
                  任务按类别排除文件时使用的扩展名，不区分大小写。可为每个类别追加扩展名（如视频追加 ts），修改后排除了该类别的任务会在下次同步时重新扫描。
                </Text>
                <Row gutter={[16, 16]}>
                  {FILE_CATEGORY_IDS.map((id) => {
                    const cat = fileCategories.find((c) => c.id === id);
                    const defaults = cat?.default_extensions ?? [];
                    return (
                      <Col xs={24} sm={12} key={id}>
                        <div className="cs-field">
                          <label className="cs-field-label">{cat?.label ?? id}</label>
                          <TagInput
                            aria-label={`${cat?.label ?? id}追加扩展名`}
                            value={form.category_extensions?.[id] ?? []}
                            onChange={(vals) => updateCategoryExtensions(id, vals)}
                            placeholder="追加扩展名，回车添加，如 ts"
                            addOnBlur
                            showClear
                          />
                          <Tooltip content={defaults.map((e) => `.${e}`).join(', ')}>
                            <Text size="small" type="tertiary" ellipsis style={{ maxWidth: '100%' }}>
                              内置：{defaults.map((e) => `.${e}`).join(', ')}
                            </Text>
                          </Tooltip>
                        </div>
                      </Col>
                    );
                  })}
                </Row>
              </Card>

              <Card
                title="并发调度"
                headerStyle={cardHeaderStyle}
                bodyStyle={cardBodyStyle}
              >
                <Row gutter={[16, 16]}>
                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">同一存储的并行同步文件夹数</label>
                      <Select
                        aria-label="同一存储的并行同步文件夹数"
                        style={{ width: '100%' }}
                        value={form.sync_folders_per_remote}
                        optionList={[1, 2, 3].map((value) => ({ value, label: String(value) }))}
                        onChange={(value) =>
                          setForm((prev) => ({ ...prev, sync_folders_per_remote: Number(value) }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        每个存储连接单独计算，达到上限的任务会排队等待。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <div className="cs-field-header">
                        <label className="cs-field-label">传输内存预算（MB）</label>
                        {form.transfer_memory_mb === 0 && memoryLimit > 0 && (
                          <Text size="small" type="tertiary" className="cs-mono">
                            自动生效 {formatBytes(memoryLimit)}
                          </Text>
                        )}
                      </div>
                      <InputNumber
                        aria-label="传输内存预算（MB）"
                        style={{ width: '100%' }}
                        min={0}
                        max={65536}
                        step={64}
                        precision={0}
                        value={form.transfer_memory_mb}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            transfer_memory_mb: Math.max(0, Math.min(65536, Number(val) || 0)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        所有任务与云盘分片共享的总缓冲上限。0 表示自动（按设备内存的 1/8，128 MB–1 GB）；
                        预算耗尽时分片缓冲会排队等待，传输变慢但不会报错。
                      </Text>
                    </div>
                  </Col>
                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">云端批量操作数量</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={1}
                        max={1000}
                        value={form.remote_batch_size}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            remote_batch_size: Math.max(1, Math.min(1000, Number(val) || 100)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        支持批量接口的云盘（如 115、123、夸克、阿里云盘）会把删除和移动按该数量合并提交，减少请求数；1 表示逐个提交。
                      </Text>
                    </div>
                  </Col>
                </Row>
              </Card>
            </div>
          </TabPane>

          {/* Tab 3: History & Retention */}
          <TabPane itemKey="retention" tab="历史与保留">
            <div className="cs-modal-tab-body" style={{ gap: 16 }}>
              <Card
                title="日志与回收站保留"
                headerStyle={cardHeaderStyle}
                bodyStyle={cardBodyStyle}
              >
                <Row gutter={[16, 16]}>
                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">传输日志保留天数</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={1}
                        max={365}
                        value={form.log_retention_days}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            log_retention_days: Math.max(1, Number(val) || 30),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        超期传输明细与批次记录自动清理，控制本地数据库体积。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">传输日志最多保留条数</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={5}
                        max={100000}
                        step={1000}
                        value={form.log_retention_max_entries}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            log_retention_max_entries: Math.max(5, Math.min(100000, Number(val) || 100000)),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        即使未超过保留天数，也会裁剪最旧记录，范围 5–100000 条。
                      </Text>
                    </div>
                  </Col>

                  <Col xs={24} sm={12}>
                    <div className="cs-field">
                      <label className="cs-field-label">本地回收站保留天数</label>
                      <InputNumber
                        style={{ width: '100%' }}
                        min={1}
                        max={365}
                        value={form.trash_retention_days}
                        onChange={(val) =>
                          setForm((prev) => ({
                            ...prev,
                            trash_retention_days: Math.max(1, Number(val) || 14),
                          }))
                        }
                      />
                      <Text size="small" type="tertiary">
                        适用于移入 <Text code size="small">.opensync_trash/</Text> 的本地删除文件。
                      </Text>
                    </div>
                  </Col>
                </Row>
              </Card>
            </div>
          </TabPane>

          {/* Tab 4: Network & Proxy */}
          <TabPane itemKey="network" tab="网络与代理">
            <div className="cs-modal-tab-body" style={{ gap: 16 }}>
              <Card
                title="全局代理配置"
                headerStyle={cardHeaderStyle}
                bodyStyle={cardBodyStyle}
              >
                <div className="cs-field">
                  <label className="cs-field-label">全局代理（HTTP / HTTPS / SOCKS5）</label>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                    <Input
                      className="cs-mono"
                      style={{ flex: '1 1 200px', minWidth: 0 }}
                      value={form.proxy_url}
                      onChange={(val) => setForm((prev) => ({ ...prev, proxy_url: val }))}
                      placeholder="direct 强制直连，留空继承环境代理"
                      showClear
                    />
                    <Button
                      type="primary"
                      theme="light"
                      icon={<IconBolt />}
                      loading={testingProxy}
                      onClick={() => void handleProxyTest()}
                    >
                      测试连通性
                    </Button>
                  </div>
                  <Text size="small" type="tertiary">
                    支持 http://、https://、socks5:// 格式；单个云端连接可在连接设置中单独覆盖。
                  </Text>
                </div>
              </Card>

              {testingProxy && !proxyResults ? (
                <Card bodyStyle={{ padding: 0 }}>
                  {isMobile ? <ListSkeleton rows={3} /> : <TableSkeleton rows={3} />}
                </Card>
              ) : proxyResults ? (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <Space spacing={8} wrap>
                    <Text size="small" type="secondary">
                      全局候选出口：
                    </Text>
                    <Text code size="small">
                      {testedProxyUrl === 'direct' ? '强制直连' : testedProxyUrl || '继承系统环境代理设置'}
                    </Text>
                  </Space>
                  {proxyResults.length === 0 ? (
                    <Card
                      bodyStyle={{ padding: '8px 12px' }}
                      style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                    >
                      <EmptyState
                        variant="noContent"
                        compact
                        title="尚未添加云端存储"
                        description="请先添加一个或多个云端连接，再来测试当前代理配置下的存储可用性"
                      />
                    </Card>
                  ) : isMobile ? (
                    <Card bodyStyle={{ padding: 0 }}>
                      <List
                        size="small"
                        split
                        dataSource={proxyResults}
                        renderItem={(record) => {
                          const driverLabel = record.driver
                            ? (DRIVER_META[record.driver as DriverKey]?.label ?? record.driver)
                            : '';
                          return (
                            <List.Item
                              key={record.remote_id || record.name}
                              className="cs-mobile-card-item"
                              main={
                                <div className="cs-mobile-card-body">
                                  <div className="cs-mobile-card-row">
                                    <Space spacing={6} wrap>
                                      <Text strong>
                                        {record.name}
                                      </Text>
                                      {driverLabel && (
                                        <Tag size="small" color="grey" type="light">
                                          {driverLabel}
                                        </Tag>
                                      )}
                                    </Space>
                                    <Space spacing={6}>
                                      <StatusTag
                                        label={record.reachable ? '可用' : '不可用'}
                                        color={record.reachable ? 'green' : 'red'}
                                      />
                                      <Text size="small" type="tertiary" className="cs-mono">
                                        {record.latency_ms} ms
                                      </Text>
                                    </Space>
                                  </div>
                                  <div className="cs-mobile-card-row">
                                    <div className="cs-mobile-card-path">{record.url}</div>
                                    {renderProxySourceTag(record)}
                                  </div>
                                  {record.reachable ? (
                                    <Text type="tertiary" size="small">
                                      连接正常
                                    </Text>
                                  ) : (
                                    <Text type="danger" size="small" className="cs-mono" style={{ wordBreak: 'break-word' }}>
                                      {record.error || '连接失败'}
                                    </Text>
                                  )}
                                </div>
                              }
                            />
                          );
                        }}
                      />
                    </Card>
                  ) : (
                    <Table
                      size="small"
                      rowKey={(r) => r?.remote_id || r?.name || ''}
                      loading={testingProxy}
                      columns={proxyColumns}
                      dataSource={proxyResults}
                      pagination={false}
                    />
                  )}
                </div>
              ) : (
                <Card
                  bodyStyle={{ padding: '8px 12px' }}
                  style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                >
                  <EmptyState
                    variant="idle"
                    compact
                    title="尚未执行连通性测试"
                    description="点击上方「测试连通性」将使用当前填写的代理配置，逐一检测所有已添加云端存储的可用性与响应延迟"
                  />
                </Card>
              )}
            </div>
          </TabPane>

          {/* Tab 5: Notifications */}
          <TabPane itemKey="notifications" tab="通知">
            {visible && notificationsVisited && (
              <div
                className="cs-modal-tab-body"
                style={{ display: activeTab === 'notifications' ? undefined : 'none' }}
              >
                <NotificationSettingsPanel onStateChange={setNotificationState} />
              </div>
            )}
          </TabPane>
          <TabPane itemKey="system" tab="系统与维护">
            <div className="cs-modal-tab-body" style={{ gap: 16 }}>
              {(sysInfoLoading || sysStatsLoading) && !sysInfo ? (
                <ListSkeleton rows={5} />
              ) : (
                <>
                  {/* fnOS Authorized Roots */}
                  <Card
                    title={`fnOS 已授权本地共享目录（${authorizedRoots.length}）`}
                    headerExtraContent={
                      <Space spacing={6}>
                        {canPickFolder && (
                          <Button
                            size="small"
                            theme="light"
                            type="tertiary"
                            icon={<IconPlus />}
                            loading={authorizingRoot}
                            onClick={() => void handleAuthorizeNewRoot()}
                          >
                            授权新目录
                          </Button>
                        )}
                        {inFnOS && (
                          <Button
                            size="small"
                            theme="light"
                            type="tertiary"
                            icon={<IconExternalOpen />}
                            loading={openingSettings}
                            onClick={() => void handleOpenAppSettings()}
                          >
                            打开应用设置
                          </Button>
                        )}
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          icon={<IconRefresh />}
                          loading={sysInfoFetching || sysStatsFetching}
                          onClick={() => {
                            void refetchSysInfo();
                            void refetchSysStats();
                          }}
                          aria-label="刷新系统状态"
                        />
                      </Space>
                    }
                    headerStyle={cardHeaderStyle}
                    bodyStyle={cardBodyStyle}
                  >
                    {authorizedRoots.length === 0 ? (
                      <EmptyState
                        variant="noAccess"
                        layout="horizontal"
                        compact
                        title="暂无已授权的 fnOS 共享目录"
                        description="请在 fnOS「应用中心 → OpenSync → 应用设置」中授权本地共享目录"
                      />
                    ) : (
                      <Space wrap spacing={6}>
                        {authorizedRoots.map((root) => (
                          <Tag
                            key={root}
                            size="small"
                            color="grey"
                            type="light"
                            prefixIcon={<IconFolder size="small" />}
                            style={{
                              maxWidth: '100%',
                              height: 'auto',
                              whiteSpace: 'normal',
                              wordBreak: 'break-all',
                            }}
                          >
                            <span className="cs-mono">{root}</span>
                          </Tag>
                        ))}
                      </Space>
                    )}
                  </Card>

                  {/* Runtime & Quota Info */}
                  <Card
                    title="运行状态与监听配额"
                    headerStyle={cardHeaderStyle}
                    bodyStyle={{ ...cardBodyStyle, display: 'flex', flexDirection: 'column', gap: 14 }}
                  >
                    <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                        <Text strong>
                          实时文件监听配额（inotify watches）
                        </Text>
                        <Text size="small" type="secondary" className="cs-mono">
                          {watchUsed.toLocaleString()} / {watchLimit > 0 ? watchLimit.toLocaleString() : '—'}{' '}
                          ({watchRatioLabel})
                        </Text>
                      </div>
                      <Progress
                        percent={watchPercent}
                        size="small"
                        stroke={
                          watchPercent >= 85
                            ? 'var(--semi-color-danger)'
                            : watchPercent >= 65
                              ? 'var(--semi-color-warning)'
                              : 'var(--semi-color-primary)'
                        }
                        aria-label="inotify watch quota"
                      />
                    </div>

                    <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                        <Text strong>
                          传输内存预算（实时）
                        </Text>
                        <Text size="small" type="secondary" className="cs-mono">
                          {formatBytes(memoryUsed)} / {memoryLimit > 0 ? formatBytes(memoryLimit) : '—'}{' '}
                          ({memoryRatioLabel})
                        </Text>
                      </div>
                      <Progress
                        percent={memoryPercent}
                        size="small"
                        stroke={
                          memoryPercent >= 85
                            ? 'var(--semi-color-danger)'
                            : memoryPercent >= 65
                              ? 'var(--semi-color-warning)'
                              : 'var(--semi-color-primary)'
                        }
                        aria-label="transfer memory budget"
                      />
                      <Space spacing={12} wrap>
                        <Text size="small" type="tertiary">
                          已缓存 {formatBytes(memoryCached)}
                        </Text>
                        <Text size="small" type="tertiary">
                          峰值 {formatBytes(memoryPeak)}
                        </Text>
                        <Text size="small" type="tertiary">
                          等待中的分片请求 {memoryWaiting}
                        </Text>
                      </Space>
                      <Text size="small" type="tertiary">
                        所有任务与云盘分片共享该上限；超出预算的分片缓冲会排队等待，传输变慢但不会报错。
                      </Text>
                    </div>

                    {sysInfo && (
                      <Descriptions
                        className="cs-desc-grid-4"
                        row
                        size="small"
                        data={[
                          { key: '应用版本', value: <span className="cs-mono">v{sysInfo.version}</span> },
                          { key: '运行时长', value: <span className="cs-mono">{formatDuration(sysInfo.uptime_sec)}</span> },
                          {
                            key: '数据库',
                            value: (
                              <span className="cs-mono">
                                {formatBytes(sysInfo.db.file_size_bytes)} · {sysInfo.db.journal_mode}
                              </span>
                            ),
                          },
                          {
                            key: '运行环境',
                            value: (
                              <span className="cs-mono">
                                {sysInfo.os}/{sysInfo.arch} · {sysInfo.go_version}
                              </span>
                            ),
                          },
                        ]}
                      />
                    )}
                  </Card>

                  {/* Maintenance Actions */}
                  <Card
                    title="维护工具"
                    headerStyle={cardHeaderStyle}
                    bodyStyle={{ padding: 0 }}
                  >
                    <List size="small" split>
                      <List.Item
                        className="cs-list-item-responsive"
                        style={{ padding: '12px 16px' }}
                        main={
                          <div style={{ minWidth: 0 }}>
                            <Text strong style={{ display: 'block' }}>
                              清理过期日志与残留数据
                            </Text>
                            <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 2 }}>
                              按已保存策略清理超期日志（{savedSettings?.log_retention_days ?? form.log_retention_days}{' '}
                              天）、执行批次与本地过期回收站（{savedSettings?.trash_retention_days ?? form.trash_retention_days}{' '}
                              天）。
                            </Text>
                            {lastCleanup && (
                              <div style={{ marginTop: 6 }}>
                                <Tag size="small" color="grey" type="light" prefixIcon={<IconTickCircle />}>
                                  已清理：{lastCleanup.logs_deleted} 条日志 · {lastCleanup.runs_deleted} 条批次 ·{' '}
                                  {lastCleanup.trash_dirs_deleted} 个回收站目录
                                </Tag>
                              </div>
                            )}
                          </div>
                        }
                        extra={
                          <Popconfirm
                            title="确认立即清理过期日志与残留数据？"
                            content="将按已保存的保留天数清理超期传输日志、执行批次及本地过期回收站目录，操作不可撤销。"
                            okType="warning"
                            okText="确认清理"
                            cancelText="取消"
                            onConfirm={async () => {
                              try {
                                await cleanupMutation.mutateAsync();
                              } catch {
                                // Error toast handled by cleanupMutation.onError
                              }
                            }}
                          >
                            <Button
                              size="small"
                              theme="light"
                              type="warning"
                              icon={<IconDelete />}
                              loading={cleanupMutation.isPending}
                            >
                              立即清理
                            </Button>
                          </Popconfirm>
                        }
                      />

                      <List.Item
                        className="cs-list-item-responsive"
                        style={{ padding: '12px 16px' }}
                        main={
                          <div style={{ minWidth: 0 }}>
                            <Text strong style={{ display: 'block' }}>
                              导出诊断报告（.zip）
                            </Text>
                            <Text size="small" type="tertiary">
                              包含系统信息、设置、连接和任务摘要、最近批次、冲突与日志。分享模式用代号替换路径，隐藏连接名称、文件名和错误原文。
                            </Text>
                            <div style={{ marginTop: 6 }}>
                              <Checkbox checked={includeDiagnosticDetails} onChange={(e) => setIncludeDiagnosticDetails(Boolean(e.target.checked))}>
                                保留连接名、目录及详细日志，供本机排查
                              </Checkbox>
                            </div>
                          </div>
                        }
                        extra={
                          <Button
                            size="small"
                            theme="light"
                            type="tertiary"
                            icon={<IconDownload />}
                            loading={downloadingDiag}
                            onClick={() => void handleDownloadDiagnostics()}
                          >
                            导出报告 (.zip)
                          </Button>
                        }
                      />

                      <List.Item
                        className="cs-list-item-responsive"
                        style={{ padding: '12px 16px' }}
                        main={
                          <div style={{ minWidth: 0 }}>
                            <Text strong style={{ display: 'block' }}>
                              配置备份与恢复
                            </Text>
                            <Text size="small" type="tertiary">
                              加密保存网盘连接、同步任务和全局设置，支持手动导出、导入预检及定时备份。
                            </Text>
                          </div>
                        }
                        extra={
                          <Space spacing={8} wrap>
                            <Button size="small" theme="light" type="tertiary" icon={<IconClock />} onClick={() => setBackupMode('automatic')}>
                              自动备份
                            </Button>
                            <Button
                              size="small"
                              theme="light"
                              type="tertiary"
                              icon={<IconDownload />}
                              onClick={() => setBackupMode('export')}
                            >
                              导出备份
                            </Button>
                            <Button
                              size="small"
                              theme="light"
                              type="tertiary"
                              icon={<IconUpload />}
                              onClick={() => setBackupMode('import')}
                            >
                              导入备份
                            </Button>
                          </Space>
                        }
                      />
                    </List>
                  </Card>
                </>
              )}
            </div>
          </TabPane>
        </Tabs>
      )}
      <ConfigBackupModal
        visible={backupMode !== null}
        mode={backupMode ?? 'export'}
        onCancel={() => setBackupMode(null)}
      />
    </SideSheet>
  );
}
