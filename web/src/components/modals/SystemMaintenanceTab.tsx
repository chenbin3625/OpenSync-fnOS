import { useEffect, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Checkbox,
  Descriptions,
  List,
  Popconfirm,
  Progress,
  Space,
  Switch,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import {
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
import { api, readDownloadResponse, type CleanupResult } from '../../lib/api';
import { downloadBlob, parseContentDispositionFilename } from '../../lib/download';
import { formatBytes, formatDuration } from '../../lib/format';
import {
  hasPickSharedFileSupport,
  invokePickSharedFile,
  isInFnOSIframe,
  openFnOSAppSettings,
} from '../../lib/fnosSdk';
import { notify } from '../../lib/notify';
import { operationsApi } from '../../lib/operationsApi';
import { EmptyState, ListSkeleton } from '../SemiFeedback';
import type { ConfigBackupMode } from './ConfigBackupModal';

const { Text } = Typography;

export interface SystemMaintenanceTabProps {
  active: boolean;
  cardHeaderStyle: { padding: string };
  cardBodyStyle: { padding: string };
  logRetentionDays: number;
  trashRetentionDays: number;
  autoCheckUpdates: boolean;
  onAutoCheckUpdatesChange: (checked: boolean) => void;
  onOpenBackup: (mode: ConfigBackupMode) => void;
  onDiagBusyChange: (busy: boolean) => void;
}

/** Isolated System & Maintenance tab so its 3s system-stats polling never re-renders the settings form. */
export default function SystemMaintenanceTab({
  active,
  cardHeaderStyle,
  cardBodyStyle,
  logRetentionDays,
  trashRetentionDays,
  autoCheckUpdates,
  onAutoCheckUpdatesChange,
  onOpenBackup,
  onDiagBusyChange,
}: SystemMaintenanceTabProps) {
  const queryClient = useQueryClient();
  const [lastCleanup, setLastCleanup] = useState<CleanupResult | null>(null);
  const [downloadingDiag, setDownloadingDiag] = useState(false);
  const [includeDiagnosticDetails, setIncludeDiagnosticDetails] = useState(false);
  const [authorizingRoot, setAuthorizingRoot] = useState(false);
  const [openingSettings, setOpeningSettings] = useState(false);

  const mountedRef = useRef(true);
  const diagAbortRef = useRef<AbortController | null>(null);
  const onDiagBusyChangeRef = useRef(onDiagBusyChange);
  onDiagBusyChangeRef.current = onDiagBusyChange;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      diagAbortRef.current?.abort();
      onDiagBusyChangeRef.current(false);
    };
  }, []);

  useEffect(() => {
    onDiagBusyChangeRef.current(downloadingDiag);
  }, [downloadingDiag]);

  const {
    data: sysInfo,
    isLoading: sysInfoLoading,
    isFetching: sysInfoFetching,
    isError: sysInfoError,
    error: sysInfoErrorObj,
    refetch: refetchSysInfo,
  } = useQuery({
    queryKey: ['system-info'],
    queryFn: ({ signal }) => api.getSystemInfo(signal),
    enabled: active,
  });

  const {
    data: sysStats,
    isLoading: sysStatsLoading,
    isFetching: sysStatsFetching,
    isError: sysStatsError,
    error: sysStatsErrorObj,
    refetch: refetchSysStats,
  } = useQuery({
    queryKey: ['system-stats'],
    queryFn: ({ signal }) => api.getSystemStats(signal),
    enabled: active,
    // The system tab displays live transfer memory usage.
    refetchInterval: active ? 3000 : false,
  });

  const cleanupMutation = useMutation({
    mutationFn: api.triggerCleanup,
    onSuccess: (res) => {
      if (mountedRef.current) setLastCleanup(res);
      notify.success(
        `已清理 ${res.logs_deleted} 条日志、${res.runs_deleted} 条批次记录、${res.trash_dirs_deleted} 个回收站目录`,
      );
      void queryClient.invalidateQueries({ queryKey: ['system-info'] });
      void queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      void queryClient.invalidateQueries({ queryKey: ['transfer-logs'] });
      void queryClient.invalidateQueries({ queryKey: ['sync-runs'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '执行数据清理失败');
    },
  });

  const handleDownloadDiagnostics = async () => {
    if (downloadingDiag) return;
    diagAbortRef.current?.abort();
    const controller = new AbortController();
    diagAbortRef.current = controller;
    setDownloadingDiag(true);
    try {
      const resp = await fetch(operationsApi.diagnosticsUrl(includeDiagnosticDetails), {
        signal: controller.signal,
      });
      const blob = await readDownloadResponse(resp, ['application/zip']);
      if (controller.signal.aborted || !mountedRef.current) return;
      const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19);
      const filename = parseContentDispositionFilename(
        resp.headers.get('Content-Disposition') || '',
        `opensync-diagnostics-${stamp}.zip`,
      );
      downloadBlob(blob, filename);
      notify.success(`脱敏诊断包已导出：${filename}`);
    } catch (err) {
      if (controller.signal.aborted || !mountedRef.current) return;
      notify.error(err instanceof Error ? `导出诊断包失败：${err.message}` : '导出脱敏诊断包失败');
    } finally {
      if (diagAbortRef.current === controller) {
        diagAbortRef.current = null;
      }
      if (mountedRef.current) setDownloadingDiag(false);
    }
  };

  const handleAuthorizeNewRoot = async () => {
    setAuthorizingRoot(true);
    try {
      const picked = await invokePickSharedFile();
      if (!mountedRef.current) return;
      if (picked) {
        notify.success(`已选择目录：${picked}，正在刷新授权列表`);
        await refetchSysInfo();
      } else {
        notify.info('未选择新目录，如需调整目录权限也可打开 fnOS 应用设置');
      }
    } finally {
      if (mountedRef.current) setAuthorizingRoot(false);
    }
  };

  const handleOpenAppSettings = async () => {
    if (openingSettings) return;
    setOpeningSettings(true);
    try {
      const ok = await openFnOSAppSettings();
      if (!ok && mountedRef.current) {
        notify.warning('未能唤起系统应用设置，请从桌面「应用中心 → OpenSync → 应用设置」手动打开');
      }
    } finally {
      if (mountedRef.current) setOpeningSettings(false);
    }
  };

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

  if ((sysInfoLoading || sysStatsLoading) && !sysInfo) {
    return (
      <div className="cs-modal-tab-body" style={{ gap: 16 }}>
        <ListSkeleton rows={5} />
      </div>
    );
  }

  return (
    <div className="cs-modal-tab-body" style={{ gap: 16 }}>
      {(sysInfoError || sysStatsError) && (
        <Banner
          type="danger"
          fullMode={false}
          closeIcon={null}
          description={
            <Space spacing={8} wrap>
              <span>
                读取系统状态失败：
                {sysInfoErrorObj instanceof Error
                  ? sysInfoErrorObj.message
                  : sysStatsErrorObj instanceof Error
                    ? sysStatsErrorObj.message
                    : '请稍后重试'}
              </span>
              <Button
                size="small"
                onClick={() => {
                  void refetchSysInfo();
                  void refetchSysStats();
                }}
              >
                重试
              </Button>
            </Space>
          }
        />
      )}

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

      {/* Update Preferences */}
      <Card
        title="更新检查"
        headerStyle={cardHeaderStyle}
        bodyStyle={cardBodyStyle}
      >
        <div className="cs-field">
          <div className="cs-field-header" style={{ minHeight: 32 }}>
            <label className="cs-field-label">自动检查更新</label>
            <Switch
              aria-label="自动检查更新"
              checked={autoCheckUpdates}
              onChange={onAutoCheckUpdatesChange}
              style={{ flexShrink: 0 }}
            />
          </div>
          <Text size="small" type="tertiary">
            开启后将按周期自动检查 GitHub 正式版本更新；关闭后仍可在「版本与更新」中手动检查。
          </Text>
        </div>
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
                  按已保存策略清理超期日志（{logRetentionDays}{' '}
                  天）、执行批次与本地过期回收站（{trashRetentionDays}{' '}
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
                  <Checkbox
                    checked={includeDiagnosticDetails}
                    disabled={downloadingDiag}
                    onChange={(e) => setIncludeDiagnosticDetails(Boolean(e.target.checked))}
                  >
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
                <Button size="small" theme="light" type="tertiary" icon={<IconClock />} onClick={() => onOpenBackup('automatic')}>
                  自动备份
                </Button>
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={<IconDownload />}
                  onClick={() => onOpenBackup('export')}
                >
                  导出备份
                </Button>
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={<IconUpload />}
                  onClick={() => onOpenBackup('import')}
                >
                  导入备份
                </Button>
              </Space>
            }
          />
        </List>
      </Card>
    </div>
  );
}
