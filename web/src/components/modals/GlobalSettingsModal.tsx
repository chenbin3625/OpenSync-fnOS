import { useEffect, useMemo, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Card,
  Descriptions,
  Divider,
  Input,
  InputNumber,
  Modal,
  Popconfirm,
  Progress,
  Select,
  Space,
  Spin,
  Switch,
  TabPane,
  Tabs,
  Table,
  Tag,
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
  IconGlobe,
  IconPlus,
  IconRefresh,
  IconSetting,
  IconShield,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import {
  api,
  type AppSettings,
  type BandwidthSchedule,
  type CleanupResult,
  type ProxyTargetResult,
} from '../../lib/api';
import { formatSpeedLimitHint } from '../../lib/cloudsync';
import { formatBytes, formatDuration } from '../../lib/format';
import {
  hasPickSharedFileSupport,
  invokePickSharedFile,
  isInFnOSIframe,
  openFnOSAppSettings,
} from '../../lib/fnosSdk';
import { notify } from '../../lib/notify';

const { Text } = Typography;

export interface GlobalSettingsModalProps {
  visible: boolean;
  onCancel: () => void;
  onSaved: () => void;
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
  log_retention_days: 30,
  trash_retention_days: 14,
  enable_beta_bidi_sync: true,
};

const HOUR_OPTIONS = Array.from({ length: 24 }, (_, hour) => ({
  value: hour,
  label: `${String(hour).padStart(2, '0')}:00`,
}));

function normalizeSettings(raw?: AppSettings): AppSettings {
  if (!raw) {
    return {
      ...DEFAULT_SETTINGS,
      bandwidth_schedule: { ...DEFAULT_SCHEDULE },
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
        }
      : { ...DEFAULT_SCHEDULE },
    log_retention_days: raw.log_retention_days ?? 30,
    trash_retention_days: raw.trash_retention_days ?? 14,
    enable_beta_bidi_sync: raw.enable_beta_bidi_sync ?? true,
  };
}

export default function GlobalSettingsModal({
  visible,
  onCancel,
  onSaved,
}: GlobalSettingsModalProps) {
  const queryClient = useQueryClient();
  const [activeTab, setActiveTab] = useState<'general' | 'network' | 'system'>('general');
  const [form, setForm] = useState<AppSettings>(() => normalizeSettings());
  const [proxyResults, setProxyResults] = useState<ProxyTargetResult[] | null>(null);
  const [testedProxyUrl, setTestedProxyUrl] = useState<string>('');
  const [lastCleanup, setLastCleanup] = useState<CleanupResult | null>(null);
  const [downloadingDiag, setDownloadingDiag] = useState(false);
  const [authorizingRoot, setAuthorizingRoot] = useState(false);

  const {
    data: savedSettings,
    isLoading: settingsLoading,
  } = useQuery({
    queryKey: ['settings'],
    queryFn: api.getSettings,
    enabled: visible,
  });

  const {
    data: sysInfo,
    isFetching: sysInfoFetching,
    refetch: refetchSysInfo,
  } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
    enabled: visible,
  });

  const {
    data: sysStats,
    isFetching: sysStatsFetching,
    refetch: refetchSysStats,
  } = useQuery({
    queryKey: ['system-stats'],
    queryFn: api.getSystemStats,
    enabled: visible,
  });

  useEffect(() => {
    if (visible && savedSettings) {
      setForm(normalizeSettings(savedSettings));
    }
  }, [visible, savedSettings]);

  useEffect(() => {
    if (!visible) {
      setProxyResults(null);
      setTestedProxyUrl('');
    }
  }, [visible]);

  const normalizedSaved = useMemo(() => normalizeSettings(savedSettings), [savedSettings]);
  const isDirty = savedSettings
    ? JSON.stringify(form) !== JSON.stringify(normalizedSaved)
    : false;

  const schedule = form.bandwidth_schedule ?? DEFAULT_SCHEDULE;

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
    onSuccess: (updated) => {
      const next = normalizeSettings(updated);
      setForm(next);
      queryClient.setQueryData(['settings'], updated);
      notify.success('全局设置已保存');
      onSaved();
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '保存设置失败');
    },
  });

  const proxyTestMutation = useMutation({
    mutationFn: (url: string) => api.testProxy(url),
    onSuccess: (resp) => {
      setProxyResults(resp.results);
      setTestedProxyUrl(resp.proxy_url);
      const okCount = resp.results.filter((r) => r.reachable).length;
      if (okCount === resp.results.length) {
        notify.success(`代理连通性测试完成：全部 ${okCount} 项云端服务可达`);
      } else {
        notify.warning(`连通性测试完成：${okCount}/${resp.results.length} 项服务可达`);
      }
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '代理连通性测试失败');
    },
  });

  const cleanupMutation = useMutation({
    mutationFn: api.triggerCleanup,
    onSuccess: (res) => {
      setLastCleanup(res);
      notify.success(
        `已清理 ${res.logs_deleted} 条日志、${res.runs_deleted} 条批次记录、${res.trash_dirs_deleted} 个回收站目录`,
      );
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      queryClient.invalidateQueries({ queryKey: ['system-stats'] });
      queryClient.invalidateQueries({ queryKey: ['global-logs-search'] });
      queryClient.invalidateQueries({ queryKey: ['global-runs'] });
    },
    onError: (err) => {
      notify.error(err instanceof Error ? err.message : '执行数据清理失败');
    },
  });

  const handleDownloadDiagnostics = async () => {
    setDownloadingDiag(true);
    try {
      const resp = await fetch(api.diagnosticsDownloadUrl());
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
      let filename = `fn-cloudsync-diagnostics-${stamp}.zip`;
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
    const ok = await openFnOSAppSettings();
    if (!ok) {
      notify.warning('未能唤起系统应用设置，请从桌面「应用中心 → 云盘同步 → 应用设置」手动打开');
    }
  };

  const proxyColumns: ColumnProps<ProxyTargetResult>[] = [
    {
      title: '目标云盘服务',
      dataIndex: 'name',
      width: 220,
      render: (name: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <Text strong size="small">
            {name}
          </Text>
          <span className="cs-mono" style={{ color: 'var(--semi-color-text-2)' }}>
            {record.url}
          </span>
        </div>
      ),
    },
    {
      title: '连通状态',
      dataIndex: 'reachable',
      width: 112,
      render: (reachable: boolean, record) =>
        reachable ? (
          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
            <span className="cs-status-dot cs-status-dot-ok" />
            <Text size="small">
              可达 {record.status_code ? `(${record.status_code})` : ''}
            </Text>
          </span>
        ) : (
          <Tag size="small" color="red" type="light">
            不可达
          </Tag>
        ),
    },
    {
      title: '延迟',
      dataIndex: 'latency_ms',
      width: 88,
      render: (ms: number, record) => (
        <span
          className="cs-mono"
          style={{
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
      render: (err: string | undefined, record) =>
        record.reachable ? (
          <Text type="tertiary" size="small">
            连接正常
          </Text>
        ) : (
          <Text type="danger" size="small" className="cs-mono">
            {err || '连接超时或被拒绝'}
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

  const canPickFolder = hasPickSharedFileSupport();
  const inFnOS = isInFnOSIframe();

  const scheduleWindowDesc = useMemo(() => {
    const startLabel = `${String(schedule.start_hour).padStart(2, '0')}:00`;
    const endLabel = `${String(schedule.end_hour).padStart(2, '0')}:00`;
    if (schedule.start_hour === schedule.end_hour) {
      return `全天生效（${startLabel} — 次日 ${endLabel}）`;
    }
    if (schedule.start_hour > schedule.end_hour) {
      return `跨午夜窗口：当日 ${startLabel} 至次日 ${endLabel}`;
    }
    return `每日 ${startLabel} 至 ${endLabel} 生效（覆盖基础全局限速）`;
  }, [schedule.start_hour, schedule.end_hour]);

  return (
    <Modal
      visible={visible}
      title="全局设置"
      width="min(760px, 94vw)"
      centered
      onCancel={saveMutation.isPending ? undefined : onCancel}
      bodyStyle={{ paddingTop: 4 }}
      footer={
        <div className="cs-modal-footer">
          <Space spacing={8}>
            {isDirty ? (
              <Tag size="small" color="amber" type="light">
                有未保存的更改
              </Tag>
            ) : (
              <Text size="small" type="tertiary">
                配置与服务端已同步
              </Text>
            )}
            {isDirty && (
              <Button
                size="small"
                theme="borderless"
                type="tertiary"
                icon={<IconRefresh />}
                onClick={() => {
                  setForm(normalizedSaved);
                  notify.info('已还原未保存的更改');
                }}
              >
                重置
              </Button>
            )}
          </Space>

          <Space spacing={8}>
            <Button
              theme="borderless"
              type="tertiary"
              disabled={saveMutation.isPending}
              onClick={onCancel}
            >
              取消
            </Button>
            <Button
              theme="solid"
              type="primary"
              loading={saveMutation.isPending}
              disabled={settingsLoading && !savedSettings}
              onClick={() => saveMutation.mutate(form)}
            >
              保存设置
            </Button>
          </Space>
        </div>
      }
    >
      {settingsLoading && !savedSettings ? (
        <div style={{ padding: '64px 0', textAlign: 'center' }}>
          <Spin size="large" tip="正在读取全局设置..." />
        </div>
      ) : (
        <Tabs
          type="line"
          activeKey={activeTab}
          onChange={(k) => setActiveTab(k as 'general' | 'network' | 'system')}
        >
          {/* Tab 1: General */}
          <TabPane
            itemKey="general"
            tab={
              <Space spacing={6}>
                <IconSetting size="small" />
                <span>常规</span>
              </Space>
            }
          >
            <div style={{ display: 'flex', flexDirection: 'column', gap: 14, paddingTop: 12, minHeight: 360 }}>
              <div className="cs-two-col">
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
              </div>

              {/* Scheduled Bandwidth Window */}
              <Card
                bodyStyle={{ padding: '12px 14px', display: 'flex', flexDirection: 'column', gap: 12 }}
                style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
              >
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12 }}>
                  <div>
                    <Space spacing={6}>
                      <IconClock size="small" style={{ color: 'var(--semi-color-text-1)' }} />
                      <Text strong>定时限速</Text>
                      <Tag size="small" color={schedule.enabled ? 'blue' : 'grey'} type="light">
                        {schedule.enabled ? '已启用' : '未启用'}
                      </Tag>
                    </Space>
                    <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 2 }}>
                      {schedule.enabled
                        ? scheduleWindowDesc
                        : '在指定时段内自动启用独立的上传/下载速率上限（支持跨午夜时段）。'}
                    </Text>
                  </div>
                  <Switch
                    checked={schedule.enabled}
                    onChange={(checked) => updateSchedule({ enabled: checked })}
                  />
                </div>

                {schedule.enabled && (
                  <>
                    <div className="cs-two-col">
                      <div className="cs-field">
                        <label className="cs-field-label">开始时间</label>
                        <Select
                          style={{ width: '100%' }}
                          value={schedule.start_hour}
                          onChange={(v) => updateSchedule({ start_hour: Number(v) || 0 })}
                          optionList={HOUR_OPTIONS}
                        />
                      </div>
                      <div className="cs-field">
                        <label className="cs-field-label">结束时间</label>
                        <Select
                          style={{ width: '100%' }}
                          value={schedule.end_hour}
                          onChange={(v) => updateSchedule({ end_hour: Number(v) || 0 })}
                          optionList={HOUR_OPTIONS}
                        />
                      </div>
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
                    </div>
                  </>
                )}
              </Card>

              <div className="cs-two-col">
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
                    适用于移入 <span className="cs-mono">.fncloudsync_trash/</span> 的本地删除文件。
                  </Text>
                </div>
              </div>

              <Divider margin={2} />

              <div
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  gap: 16,
                }}
              >
                <div>
                  <Text strong style={{ display: 'block' }}>
                    允许创建双向同步任务
                  </Text>
                  <Text size="small" type="tertiary">
                    开启后支持新建双向同步任务（内置冲突保留副本与大量删除熔断保护）；关闭后仅允许新建单向任务，不影响已有双向任务。
                  </Text>
                </div>
                <Switch
                  checked={form.enable_beta_bidi_sync}
                  onChange={(checked) =>
                    setForm((prev) => ({ ...prev, enable_beta_bidi_sync: checked }))
                  }
                />
              </div>
            </div>
          </TabPane>

          {/* Tab 2: Network & Proxy */}
          <TabPane
            itemKey="network"
            tab={
              <Space spacing={6}>
                <IconGlobe size="small" />
                <span>网络与代理</span>
              </Space>
            }
          >
            <div style={{ display: 'flex', flexDirection: 'column', gap: 14, paddingTop: 12, minHeight: 360 }}>
              <div className="cs-field">
                <label className="cs-field-label">全局代理地址（HTTP / HTTPS / SOCKS5）</label>
                <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                  <Input
                    style={{ flex: 1, minWidth: 260 }}
                    value={form.proxy_url}
                    onChange={(val) => setForm((prev) => ({ ...prev, proxy_url: val }))}
                    placeholder="例如 http://127.0.0.1:7890 或 socks5://127.0.0.1:7891（留空表示直连）"
                    showClear
                  />
                  <Button
                    type="primary"
                    theme="light"
                    icon={<IconBolt />}
                    loading={proxyTestMutation.isPending}
                    onClick={() => proxyTestMutation.mutate(form.proxy_url.trim())}
                  >
                    测试代理连通性
                  </Button>
                </div>
                <Text size="small" type="tertiary">
                  未设置单连接覆盖时默认继承此处代理；夸克网盘、UC 网盘与 123 云盘可在连接设置中指定{' '}
                  <span className="cs-mono">direct</span> 强制直连。
                </Text>
              </div>

              {proxyResults ? (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <Space spacing={8}>
                    <Text size="small" type="secondary">
                      探测出口：
                    </Text>
                    <span className="cs-code-pill">{testedProxyUrl || '直连 (Direct)'}</span>
                  </Space>
                  <Table
                    size="small"
                    rowKey="name"
                    columns={proxyColumns}
                    dataSource={proxyResults}
                    pagination={false}
                  />
                </div>
              ) : (
                <Card
                  bodyStyle={{ padding: '14px 16px' }}
                  style={{ backgroundColor: 'var(--semi-color-fill-0)' }}
                >
                  <Text size="small" type="secondary">
                    点击「测试代理连通性」将同时探测 OneDrive (Microsoft Graph)、Google Drive (Google
                    APIs) 与夸克网盘三项云端接口的可达性与响应延迟。
                  </Text>
                </Card>
              )}
            </div>
          </TabPane>

          {/* Tab 3: System & Maintenance */}
          <TabPane
            itemKey="system"
            tab={
              <Space spacing={6}>
                <IconShield size="small" />
                <span>系统与维护</span>
              </Space>
            }
          >
            <div style={{ display: 'flex', flexDirection: 'column', gap: 14, paddingTop: 12, minHeight: 360 }}>
              {/* fnOS Authorized Roots */}
              <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                  <Text strong size="small">
                    fnOS 已授权本地共享目录（{authorizedRoots.length}）
                  </Text>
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
                    />
                  </Space>
                </div>

                {authorizedRoots.length === 0 ? (
                  <Banner
                    fullMode={false}
                    type="warning"
                    bordered
                    closeIcon={null}
                    description="当前尚未检测到已授权的 fnOS 共享目录，请在 fnOS「应用中心 → 云盘同步 → 应用设置」中授权本地目录。"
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
                      >
                        <span className="cs-mono">{root}</span>
                      </Tag>
                    ))}
                  </Space>
                )}
              </div>

              {/* inotify Watch Quota */}
              <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                  <Text size="small" strong>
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

              {/* Runtime Info */}
              {sysInfo && (
                <Card bodyStyle={{ padding: '10px 14px' }} style={{ backgroundColor: 'var(--semi-color-fill-0)' }}>
                  <Descriptions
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
                </Card>
              )}

              <Divider margin={2} />

              {/* Maintenance Actions */}
              <div style={{ display: 'flex', alignItems: 'flex-start', justifyContent: 'space-between', gap: 12, flexWrap: 'wrap' }}>
                <div style={{ flex: 1, minWidth: 240 }}>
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
                    立即清理过期日志与残留数据
                  </Button>
                </Popconfirm>
              </div>

              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12, flexWrap: 'wrap' }}>
                <div style={{ flex: 1, minWidth: 240 }}>
                  <Text strong style={{ display: 'block' }}>
                    导出诊断报告（.zip）
                  </Text>
                  <Text size="small" type="tertiary">
                    导出脱敏诊断包，自动抹除网盘密码、OAuth Token、Cookie 与代理凭据。
                  </Text>
                </div>
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  icon={<IconDownload />}
                  loading={downloadingDiag}
                  onClick={() => void handleDownloadDiagnostics()}
                >
                  导出诊断报告 (.zip)
                </Button>
              </div>
            </div>
          </TabPane>
        </Tabs>
      )}
    </Modal>
  );
}
