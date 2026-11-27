import { useEffect, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Divider,
  Input,
  InputNumber,
  Popconfirm,
  Spin,
  Switch,
  Table,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import type { ColumnProps } from '@douyinfe/semi-ui/lib/es/table';
import {
  IconBolt,
  IconDelete,
  IconDownload,
  IconGlobe,
  IconRefresh,
  IconSetting,
  IconShield,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import { api, type AppSettings, type CleanupResult, type ProxyTargetResult } from '../lib/api';
import { notify } from '../lib/notify';

const { Text } = Typography;

const DEFAULT_SETTINGS: AppSettings = {
  proxy_url: '',
  bandwidth_up_kbps: 0,
  bandwidth_down_kbps: 0,
  log_retention_days: 30,
  trash_retention_days: 14,
  enable_beta_bidi_sync: true,
};

function formatSpeedHint(kbps: number): string {
  if (!kbps || kbps <= 0) return '不限速';
  if (kbps >= 1024) {
    return `约 ${(kbps / 1024).toFixed(2)} MB/s`;
  }
  return `${kbps} KB/s`;
}

export default function SettingsPage() {
  const queryClient = useQueryClient();

  const [form, setForm] = useState<AppSettings>(DEFAULT_SETTINGS);
  const [proxyResults, setProxyResults] = useState<ProxyTargetResult[] | null>(null);
  const [testedProxyUrl, setTestedProxyUrl] = useState<string>('');
  const [downloadingDiag, setDownloadingDiag] = useState(false);
  const [lastCleanup, setLastCleanup] = useState<CleanupResult | null>(null);

  const { data: savedSettings, isLoading } = useQuery({
    queryKey: ['settings'],
    queryFn: api.getSettings,
  });

  const { data: sysInfo } = useQuery({
    queryKey: ['system-info'],
    queryFn: api.getSystemInfo,
  });

  useEffect(() => {
    if (savedSettings) {
      setForm(savedSettings);
    }
  }, [savedSettings]);

  const isDirty = savedSettings
    ? JSON.stringify(form) !== JSON.stringify(savedSettings)
    : false;

  const saveMutation = useMutation({
    mutationFn: api.saveSettings,
    onSuccess: (updated) => {
      setForm(updated);
      queryClient.setQueryData(['settings'], updated);
      notify.success('系统设置已保存');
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
      const reachableCount = resp.results.filter((r) => r.reachable).length;
      if (reachableCount === resp.results.length) {
        notify.success(`代理连通性测试完成：全部 ${reachableCount} 项云端服务可达`);
      } else {
        notify.warning(`连通性测试完成：${reachableCount}/${resp.results.length} 项服务可达`);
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
        `已清理 ${res.logs_deleted} 条日志、${res.runs_deleted} 条运行记录、${res.trash_dirs_deleted} 个过期回收站目录`,
      );
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      queryClient.invalidateQueries({ queryKey: ['system-stats'] });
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
          // Response body is not JSON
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

  const proxyColumns: ColumnProps<ProxyTargetResult>[] = [
    {
      title: '目标云盘服务',
      dataIndex: 'name',
      width: 230,
      render: (name: string, record) => (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
          <Text strong>{name}</Text>
          <span className="fn-mono" style={{ color: 'var(--semi-color-text-2)' }}>
            {record.url}
          </span>
        </div>
      ),
    },
    {
      title: '连通状态',
      dataIndex: 'reachable',
      width: 126,
      render: (reachable: boolean, record) =>
        reachable ? (
          <Tag size="small" color="green" type="light">
            可达 {record.status_code ? `(${record.status_code})` : ''}
          </Tag>
        ) : (
          <Tag size="small" color="red" type="light">
            不可达
          </Tag>
        ),
    },
    {
      title: '响应延迟',
      dataIndex: 'latency_ms',
      width: 106,
      render: (ms: number, record) => (
        <Tag
          size="small"
          color={!record.reachable ? 'grey' : ms < 400 ? 'green' : ms < 1200 ? 'amber' : 'orange'}
          type="light"
        >
          {ms} ms
        </Tag>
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
          <Text type="danger" size="small" className="fn-mono">
            {err || '连接超时或被拒绝'}
          </Text>
        ),
    },
  ];

  if (isLoading && !savedSettings) {
    return (
      <div className="fn-loading-center">
        <Spin size="large" tip="正在读取系统设置..." />
      </div>
    );
  }

  return (
    <div className="fn-page">
      {/* Unified Settings Toolbar */}
      <div className="fn-page-toolbar">
        <div className="fn-inline-actions">
          <span className="fn-toolbar-desc">配置全局网络代理、传输限速与数据保留策略。</span>
          {isDirty ? (
            <Tag size="small" color="amber" type="light">
              有未保存的更改
            </Tag>
          ) : (
            <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
              已同步
            </Tag>
          )}
        </div>
        <div className="fn-toolbar-actions">
          <Button
            theme="light"
            type="tertiary"
            icon={<IconRefresh />}
            disabled={!isDirty}
            onClick={() => {
              if (savedSettings) {
                setForm(savedSettings);
                notify.info('已还原未保存的更改');
              }
            }}
          >
            重置
          </Button>
          <Button
            type="primary"
            theme="solid"
            disabled={!isDirty}
            loading={saveMutation.isPending}
            onClick={() => saveMutation.mutate(form)}
          >
            保存设置
          </Button>
        </div>
      </div>

      {/* Section 1: Global Proxy & Connectivity Probe */}
      <Card
        title={
          <span className="fn-card-title">
            <IconGlobe style={{ color: 'var(--semi-color-primary)' }} />
            <span>全局代理</span>
          </span>
        }
        bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 12 }}
      >
        <div className="fn-field">
          <label className="fn-field-label">全局代理地址（HTTP / HTTPS / SOCKS5）</label>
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
              测试连通性
            </Button>
          </div>
          <span className="fn-field-hint">
            未配置单网盘覆盖时默认继承此处代理；夸克网盘可在单网盘配置中设为 <code>direct</code> 直连。
          </span>
        </div>

        {proxyResults && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            <div className="fn-inline-actions">
              <Text size="small" type="secondary">
                探测出口：
              </Text>
              <span className="fn-code-pill">{testedProxyUrl || '直连 (Direct)'}</span>
            </div>
            <Table
              size="small"
              rowKey="name"
              columns={proxyColumns}
              dataSource={proxyResults}
              pagination={false}
            />
          </div>
        )}
      </Card>

      {/* Section 2: Bandwidth & Retention */}
      <Card
        title={
          <span className="fn-card-title">
            <IconSetting style={{ color: 'var(--semi-color-info)' }} />
            <span>限速与保留策略</span>
          </span>
        }
        bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 12 }}
      >
        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">全局上传限速（KB/s）</label>
            <InputNumber
              style={{ width: '100%' }}
              min={0}
              step={256}
              value={form.bandwidth_up_kbps}
              onChange={(val) =>
                setForm((prev) => ({ ...prev, bandwidth_up_kbps: Math.max(0, Number(val) || 0) }))
              }
            />
            <span className="fn-field-hint">
              当前：{formatSpeedHint(form.bandwidth_up_kbps)}（0 表示不限）
            </span>
          </div>

          <div className="fn-field">
            <label className="fn-field-label">全局下载限速（KB/s）</label>
            <InputNumber
              style={{ width: '100%' }}
              min={0}
              step={256}
              value={form.bandwidth_down_kbps}
              onChange={(val) =>
                setForm((prev) => ({ ...prev, bandwidth_down_kbps: Math.max(0, Number(val) || 0) }))
              }
            />
            <span className="fn-field-hint">
              当前：{formatSpeedHint(form.bandwidth_down_kbps)}（0 表示不限）
            </span>
          </div>
        </div>

        <div className="fn-two-col">
          <div className="fn-field">
            <label className="fn-field-label">传输日志保留天数</label>
            <InputNumber
              style={{ width: '100%' }}
              min={1}
              max={365}
              value={form.log_retention_days}
              onChange={(val) =>
                setForm((prev) => ({ ...prev, log_retention_days: Math.max(1, Number(val) || 30) }))
              }
            />
            <span className="fn-field-hint">超期传输明细自动清理，控制本地存储占用</span>
          </div>

          <div className="fn-field">
            <label className="fn-field-label">本地回收站保留天数</label>
            <InputNumber
              style={{ width: '100%' }}
              min={1}
              max={365}
              value={form.trash_retention_days}
              onChange={(val) =>
                setForm((prev) => ({ ...prev, trash_retention_days: Math.max(1, Number(val) || 14) }))
              }
            />
            <span className="fn-field-hint">
              适用于移入 <code>.fncloudsync_trash/</code> 的本地删除文件
            </span>
          </div>
        </div>
      </Card>

      {/* Section 3: Sync Policy & Maintenance */}
      <Card
        title={
          <span className="fn-card-title">
            <IconShield style={{ color: 'var(--semi-color-success)' }} />
            <span>同步策略与数据维护</span>
          </span>
        }
        bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 14 }}
      >
        <div className="fn-settings-row" style={{ alignItems: 'center' }}>
          <div className="fn-settings-row-info">
            <div className="fn-settings-row-title">允许创建双向同步任务</div>
            <div className="fn-field-hint">
              开启后支持新建双向同步任务（内置冲突保留副本与大量删除熔断保护）；关闭后仅允许新建单向任务，不影响已有双向任务。
            </div>
          </div>
          <Switch
            checked={form.enable_beta_bidi_sync}
            onChange={(checked) => setForm((prev) => ({ ...prev, enable_beta_bidi_sync: checked }))}
          />
        </div>

        <Divider margin="2px" />

        <div className="fn-settings-row">
          <div className="fn-settings-row-info">
            <div className="fn-settings-row-title">清理过期日志与回收站</div>
            <div className="fn-field-hint">
              按当前保留策略清理超期传输日志（{savedSettings?.log_retention_days ?? form.log_retention_days}{' '}
              天）、历史运行记录及本地过期回收站目录（
              {savedSettings?.trash_retention_days ?? form.trash_retention_days} 天）。
            </div>
            {lastCleanup && (
              <div style={{ marginTop: 2 }}>
                <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
                  最近清理：{lastCleanup.logs_deleted} 条日志 · {lastCleanup.runs_deleted} 条运行记录 ·{' '}
                  {lastCleanup.trash_dirs_deleted} 个回收站目录
                </Tag>
              </div>
            )}
          </div>
          <Popconfirm
            title="确认立即清理过期数据？"
            content="将按已保存的保留天数清理超期传输日志、历史运行记录与过期本地回收站目录，操作不可撤销。"
            okType="warning"
            okText="确认清理"
            cancelText="取消"
            onConfirm={() => cleanupMutation.mutate()}
          >
            <Button
              type="warning"
              theme="light"
              icon={<IconDelete />}
              loading={cleanupMutation.isPending}
            >
              立即清理
            </Button>
          </Popconfirm>
        </div>

        <Divider margin="2px" />

        <div className="fn-settings-row">
          <div className="fn-settings-row-info">
            <div className="fn-settings-row-title">导出脱敏诊断包</div>
            <div className="fn-field-hint">
              导出 <code>.zip</code> 排错日志包，自动抹除网盘密码、OAuth Token、Cookie 与代理凭据。
            </div>
          </div>
          <Button
            type="tertiary"
            theme="light"
            icon={<IconDownload />}
            loading={downloadingDiag}
            onClick={handleDownloadDiagnostics}
          >
            导出诊断包
          </Button>
        </div>
      </Card>

      {/* Compact version line */}
      <div
        className="fn-mono"
        style={{
          textAlign: 'center',
          color: 'var(--semi-color-text-3)',
          padding: '4px 0 8px',
        }}
      >
        fn-cloudsync v{sysInfo?.version ?? '0.1.0'} · Apache-2.0 · 客户端加密兼容开源 rclone crypt
      </div>
    </div>
  );
}
