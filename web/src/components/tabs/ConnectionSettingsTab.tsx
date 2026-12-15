import { useEffect, useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Button,
  Card,
  Col,
  Input,
  InputNumber,
  Popover,
  Radio,
  RadioGroup,
  Row,
  Space,
  Spin,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { IconCopy, IconKey, IconLock } from '@douyinfe/semi-icons';
import { api, type RemoteItem, type RemoteTestResult } from '../../lib/api';
import { copyText } from '../../lib/clipboard';
import {
  formatDriverStatusText,
  formatSpeedLimitHint,
  getRemoteAccountSummary,
} from '../../lib/cloudsync';
import {
  DRIVER_META,
  defaultConnectionPollingIntervalSec,
  formatBytes,
  getQpsHintForDriver,
  isNutstoreWebDAV,
  MAX_CONNECTION_QPS,
} from '../../lib/format';
import { notify } from '../../lib/notify';
import { describeRemoteError } from '../../lib/remoteError';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import { useViewport } from '../../lib/useViewport';
import ProviderIcon from '../ProviderIcon';
import { StatusBadge, type StatusTone } from '../SemiFeedback';

const { Text } = Typography;

export interface ConnectionSettingsTabProps {
  remote: RemoteItem;
  onSaved: () => void;
  onOpenReauth: (remote: RemoteItem) => void;
  onOpenCryptGuide: (remote: RemoteItem) => void;
  onDirtyChange?: (dirty: boolean) => void;
}

type ProxyMode = 'global' | 'direct' | 'custom';

interface SettingsDraft {
  name: string;
  pollingIntervalSec: number;
  bwUpKbps: number;
  bwDownKbps: number;
  proxyMode: ProxyMode;
  proxyUrl: string;
  rateLimitQps: number;
}

function resolveProxyMode(rawProxy?: string): ProxyMode {
  const trimmed = (rawProxy ?? '').trim();
  if (!trimmed) return 'global';
  if (trimmed === 'direct') return 'direct';
  return 'custom';
}

function buildDraftFromRemote(remote: RemoteItem): SettingsDraft {
  const proxyMode = resolveProxyMode(remote.proxy_url);
  return {
    name: remote.name,
    pollingIntervalSec:
      remote.polling_interval_sec && remote.polling_interval_sec >= 10
        ? remote.polling_interval_sec
        : defaultConnectionPollingIntervalSec(remote.driver, remote.crypt_enabled),
    bwUpKbps: Math.max(0, remote.bandwidth_up_kbps ?? 0),
    bwDownKbps: Math.max(0, remote.bandwidth_down_kbps ?? 0),
    proxyMode,
    proxyUrl: proxyMode === 'custom' ? (remote.proxy_url ?? '').trim() : '',
    rateLimitQps: Math.max(0, remote.rate_limit_qps || Number(remote.config?.rate_limit_qps) || 0),
  };
}

export default function ConnectionSettingsTab({
  remote,
  onSaved,
  onOpenReauth,
  onOpenCryptGuide,
  onDirtyChange,
}: ConnectionSettingsTabProps) {
  const { isMobile, isWide } = useViewport();
  const initialDraft = useMemo(() => buildDraftFromRemote(remote), [remote]);
  const queryClient = useQueryClient();
  const [edits, setEdits] = useState<Partial<SettingsDraft>>({});
  const draft = useMemo(() => ({ ...initialDraft, ...edits }), [initialDraft, edits]);
  const [saving, setSaving] = useState<boolean>(false);
  const { testing, run: runTest } = useConnectivityTest<RemoteTestResult>(
    JSON.stringify([remote.id, remote.proxy_url, draft.proxyMode, draft.proxyUrl]),
  );

  const updateField = <K extends Exclude<keyof SettingsDraft, 'proxyMode' | 'proxyUrl'>>(
    key: K,
    value: SettingsDraft[K],
  ) => {
    setEdits((prev) => {
      if (value === initialDraft[key]) {
        if (!(key in prev)) return prev;
        const next = { ...prev };
        delete next[key];
        return next;
      }
      return { ...prev, [key]: value };
    });
  };

  const updateProxy = (patch: Partial<Pick<SettingsDraft, 'proxyMode' | 'proxyUrl'>>) => {
    setEdits((prev) => {
      const nextMode = patch.proxyMode ?? prev.proxyMode ?? initialDraft.proxyMode;
      const nextUrl = patch.proxyUrl ?? prev.proxyUrl ?? initialDraft.proxyUrl;
      const sameAsInitial =
        nextMode === initialDraft.proxyMode &&
        (nextMode !== 'custom' || nextUrl.trim() === initialDraft.proxyUrl.trim());
      if (sameAsInitial) {
        if (!('proxyMode' in prev) && !('proxyUrl' in prev)) return prev;
        const next = { ...prev };
        delete next.proxyMode;
        delete next.proxyUrl;
        return next;
      }
      return { ...prev, proxyMode: nextMode, proxyUrl: nextUrl };
    });
  };

  const isDirty = useMemo(() => {
    return (
      draft.name !== initialDraft.name ||
      draft.pollingIntervalSec !== initialDraft.pollingIntervalSec ||
      draft.bwUpKbps !== initialDraft.bwUpKbps ||
      draft.bwDownKbps !== initialDraft.bwDownKbps ||
      draft.proxyMode !== initialDraft.proxyMode ||
      (draft.proxyMode === 'custom' && draft.proxyUrl.trim() !== initialDraft.proxyUrl.trim()) ||
      draft.rateLimitQps !== initialDraft.rateLimitQps
    );
  }, [draft, initialDraft]);

  useEffect(() => {
    if (!isDirty && Object.keys(edits).length > 0) setEdits({});
    onDirtyChange?.(isDirty);
  }, [isDirty, edits, onDirtyChange]);

  useEffect(() => {
    return () => onDirtyChange?.(false);
  }, [onDirtyChange]);

  const driverMeta = DRIVER_META[remote.driver];
  const accountSummary = useMemo(() => getRemoteAccountSummary(remote), [remote]);
  const remoteErrorInfo = useMemo(
    () =>
      remote.last_error
        ? describeRemoteError(remote.last_error, remote.status)
        : null,
    [remote.last_error, remote.status],
  );
  const statusTone: StatusTone =
    remote.status === 'ready'
      ? 'normal'
      : remote.status === 'auth_expired' || remote.status === 'error'
        ? 'error'
        : 'paused';

  const handleTest = () => runTest(
    (signal) => api.testRemote(remote.id, signal),
    (res) => {
      if (res.ok) {
        const quotaPart =
          res.account?.total_bytes && res.account.total_bytes > 0
            ? ` · 已用 ${formatBytes(res.account.used_bytes ?? 0)} / ${formatBytes(res.account.total_bytes)}`
            : '';
        notify.success(`连接「${remote.name}」正常（延迟 ${res.latency_ms} ms${quotaPart}）`);
      } else {
        notify.error(res.message || '连接测试失败');
      }
    },
    (err) => notify.error(err instanceof Error ? err.message : '测试连接失败'),
  );

  const handleApply = async () => {
    const trimmedName = draft.name.trim();
    if (!trimmedName) {
      notify.warning('连接名称不能为空');
      return;
    }
    if (draft.proxyMode === 'custom' && !draft.proxyUrl.trim()) {
      notify.warning('请输入自定义代理地址，或切换为继承全局 / 强制直连');
      return;
    }

    const resolvedProxyUrl =
      draft.proxyMode === 'global'
        ? ''
        : draft.proxyMode === 'direct'
          ? 'direct'
          : draft.proxyUrl.trim();

    const submittedEdits = edits;

    setSaving(true);
    try {
      const saved = await api.updateRemote(remote.id, {
        name: trimmedName,
        polling_interval_sec: Math.max(10, Math.min(86400, Math.round(draft.pollingIntervalSec))),
        bandwidth_up_kbps: Math.max(0, Math.round(draft.bwUpKbps)),
        bandwidth_down_kbps: Math.max(0, Math.round(draft.bwDownKbps)),
        proxy_url: resolvedProxyUrl,
        rate_limit_qps: Math.max(0, Number(draft.rateLimitQps) || 0),
      });
      await queryClient.cancelQueries({ queryKey: ['remotes'], exact: true });
      queryClient.setQueryData<RemoteItem[]>(['remotes'], (items) =>
        items?.map((item) => item.id === saved.id ? saved : item),
      );
      setEdits((current) => {
        const next: Partial<SettingsDraft> = {};
        const keepProxy =
          current.proxyMode !== submittedEdits.proxyMode ||
          current.proxyUrl !== submittedEdits.proxyUrl;
        for (const key of Object.keys(current) as (keyof SettingsDraft)[]) {
          if (key === 'proxyMode' || key === 'proxyUrl') {
            if (keepProxy) {
              (next as Record<string, unknown>)[key] = current[key];
            }
          } else if (current[key] !== submittedEdits[key]) {
            (next as Record<string, unknown>)[key] = current[key];
          }
        }
        return next;
      });
      notify.success(`已保存「${trimmedName}」的连接设置`);
      onSaved();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '保存连接设置失败');
    } finally {
      setSaving(false);
    }
  };

  const handleCopyError = async () => {
    const copied = await copyText(remote.last_error);
    if (copied) {
      notify.success('原始错误已复制');
    } else {
      notify.error('复制失败，请手动选择错误详情');
    }
  };

  const qpsHint = getQpsHintForDriver(remote.driver, remote.config?.vendor);
  const nutstore = isNutstoreWebDAV(remote.driver, remote.config?.vendor);

  const filenameEncLabel = useMemo(() => {
    const mode = remote.crypt_config?.filename_encryption || 'standard';
    if (mode === 'standard') return '标准加密 (standard)';
    if (mode === 'obfuscate') return '文件名混淆 (obfuscate)';
    if (mode === 'off') return '仅内容加密 (off)';
    return mode;
  }, [remote.crypt_config]);

  const cardHeaderStyle = { padding: isMobile ? '10px 12px' : isWide ? '13px 18px' : '11px 16px' };
  const cardBodyPadding = isMobile ? '12px 12px' : isWide ? '16px 18px' : '14px 16px';

  return (
    <Spin spinning={saving} tip="正在保存连接设置…">
      <div className="cs-stack">
        <div className="cs-settings-grid">
          {/* 1. Basic Settings */}
          <Card
            title="基本设置"
            headerStyle={cardHeaderStyle}
            bodyStyle={{ padding: cardBodyPadding }}
            headerExtraContent={
              <Space spacing={8} align="center" wrap>
                {isDirty && !isMobile && (
                  <Tag size="small" color="amber" type="light">
                    未保存
                  </Tag>
                )}
                <Button
                  size="small"
                  theme="light"
                  type="tertiary"
                  disabled={!isDirty || saving}
                  onClick={() => setEdits({})}
                >
                  重置
                </Button>
                <Button
                  size="small"
                  theme="solid"
                  type="primary"
                  disabled={!isDirty}
                  loading={saving}
                  onClick={() => void handleApply()}
                >
                  保存
                </Button>
              </Space>
            }
          >
          <Row gutter={[16, 12]}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">连接名称</label>
                <Input
                  value={draft.name}
                  maxLength={64}
                  onChange={(val) => updateField('name', val)}
                  placeholder="例如：OneDrive 家庭备份"
                />
              </div>
            </Col>

            <Col xs={24} sm={12}>
              <div className="cs-field">
                <div className="cs-field-header">
                  <label className="cs-field-label">处理周期（秒）</label>
                  <Text size="small" type="tertiary" className="cs-mono">
                    10 ~ 86400s
                  </Text>
                </div>
                <InputNumber
                  min={10}
                  max={86400}
                  step={10}
                  value={draft.pollingIntervalSec}
                  onChange={(val) =>
                    updateField(
                      'pollingIntervalSec',
                      Math.max(
                        10,
                        Math.min(86400, Number(val) || defaultConnectionPollingIntervalSec(remote.driver, remote.crypt_enabled)),
                      ),
                    )
                  }
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  云端变更检测频率；支持增量的网盘按周期拉取 delta，其余网盘按周期比对远端目录。任务可在高级设置中单独覆盖。
                </Text>
              </div>
            </Col>

          </Row>
        </Card>

          {/* 2. Account & Credentials */}
          <Card
            title="账号与凭据"
            headerStyle={cardHeaderStyle}
            bodyStyle={{ padding: cardBodyPadding }}
          >
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              gap: 14,
              flexWrap: 'wrap',
            }}
          >
            <Card.Meta
              style={{ minWidth: 0, flex: '1 1 220px' }}
              avatar={
                <ProviderIcon
                  driver={remote.driver}
                  vendor={remote.config?.vendor}
                  size="md"
                  framed
                />
              }
              title={
                <Space spacing={8} wrap>
                  <Text strong>{driverMeta?.label ?? remote.driver}</Text>
                  <StatusBadge
                    tone={statusTone}
                    label={formatDriverStatusText(remote.status)}
                  />
                </Space>
              }
              description={
                <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                  <Text
                    size="small"
                    type="tertiary"
                    className="cs-mono"
                    style={{ wordBreak: 'break-all' }}
                  >
                    {accountSummary}
                  </Text>
                  {remote.last_error ? (
                    <div
                      style={{
                        display: 'flex',
                        flexDirection: 'column',
                        alignItems: 'flex-start',
                        gap: 2,
                        minWidth: 0,
                      }}
                    >
                      <Text size="small" type="danger" strong>
                        {remoteErrorInfo?.summary}
                      </Text>
                      <Text size="small" type="tertiary">
                        {remoteErrorInfo?.hint}
                      </Text>
                      <Popover
                        trigger="click"
                        position="bottomLeft"
                        content={
                          <div
                            style={{
                              maxWidth: 'min(520px, calc(100vw - 48px))',
                              display: 'flex',
                              flexDirection: 'column',
                              gap: 10,
                            }}
                          >
                            <Text strong size="small">
                              原始错误
                            </Text>
                            <div
                              style={{
                                maxHeight: 220,
                                overflowY: 'auto',
                                whiteSpace: 'pre-wrap',
                                wordBreak: 'break-word',
                                fontFamily:
                                  'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
                                fontSize: 12,
                                lineHeight: 1.6,
                              }}
                            >
                              {remote.last_error}
                            </div>
                            <div style={{ display: 'flex', justifyContent: 'flex-end' }}>
                              <Button
                                size="small"
                                theme="light"
                                type="tertiary"
                                icon={<IconCopy />}
                                onClick={() => void handleCopyError()}
                              >
                                复制
                              </Button>
                            </div>
                          </div>
                        }
                      >
                        <Button
                          size="small"
                          theme="borderless"
                          type="tertiary"
                          style={{ paddingInline: 0 }}
                        >
                          查看技术详情
                        </Button>
                      </Popover>
                    </div>
                  ) : (
                    <Text size="small" type="tertiary">
                      凭据已使用本地 AES-256-GCM 加密持久化保存
                    </Text>
                  )}
                </div>
              }
            />

            <Space wrap spacing={8}>
              <Button
                size="small"
                theme="light"
                type="tertiary"
                loading={testing}
                onClick={() => void handleTest()}
              >
                测试连接
              </Button>
              <Button
                size="small"
                theme={remote.status === 'auth_expired' ? 'solid' : 'light'}
                type={remote.status === 'auth_expired' ? 'danger' : 'primary'}
                icon={<IconKey />}
                onClick={() => onOpenReauth(remote)}
              >
                编辑连接与凭据
              </Button>
            </Space>
          </div>
        </Card>

          {/* 3. Traffic Control & Network */}
          <Card
            title="流量控制与网络"
            headerStyle={cardHeaderStyle}
            bodyStyle={{ padding: cardBodyPadding, display: 'flex', flexDirection: 'column', gap: 14 }}
          >
          <Row gutter={[16, 12]}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <div className="cs-field-header">
                  <label className="cs-field-label">连接级上传限速（KB/s）</label>
                  <Text size="small" type="tertiary" className="cs-mono">
                    {formatSpeedLimitHint(draft.bwUpKbps)}
                  </Text>
                </div>
                <InputNumber
                  min={0}
                  step={256}
                  value={draft.bwUpKbps}
                  onChange={(val) => updateField('bwUpKbps', Math.max(0, Number(val) || 0))}
                  style={{ width: '100%' }}
                />
              </div>
            </Col>

            <Col xs={24} sm={12}>
              <div className="cs-field">
                <div className="cs-field-header">
                  <label className="cs-field-label">连接级下载限速（KB/s）</label>
                  <Text size="small" type="tertiary" className="cs-mono">
                    {formatSpeedLimitHint(draft.bwDownKbps)}
                  </Text>
                </div>
                <InputNumber
                  min={0}
                  step={256}
                  value={draft.bwDownKbps}
                  onChange={(val) => updateField('bwDownKbps', Math.max(0, Number(val) || 0))}
                  style={{ width: '100%' }}
                />
              </div>
            </Col>
          </Row>

          <Row gutter={[16, 12]}>
            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">代理设置</label>
                <RadioGroup
                  className="cs-radio-wrap"
                  value={draft.proxyMode}
                  onChange={(e) => updateProxy({ proxyMode: e.target.value as ProxyMode })}
                >
                  <Radio value="global">继承全局代理</Radio>
                  <Radio value="direct">强制直连</Radio>
                  <Radio value="custom">自定义代理</Radio>
                </RadioGroup>
                {draft.proxyMode === 'custom' && (
                  <Input
                    className="cs-mono"
                    style={{ marginTop: 2 }}
                    value={draft.proxyUrl}
                    onChange={(val) => updateProxy({ proxyUrl: val })}
                    placeholder="例如 http://127.0.0.1:7890 或 socks5://127.0.0.1:7891"
                  />
                )}
              </div>
            </Col>

            <Col xs={24} sm={12}>
              <div className="cs-field">
                <label className="cs-field-label">API 速率限制（QPS）</label>
                <InputNumber
                  min={0}
                  max={MAX_CONNECTION_QPS}
                  step={nutstore ? 0.1 : 0.5}
                  value={draft.rateLimitQps}
                  onChange={(val) => updateField('rateLimitQps', Math.max(0, Number(val) || 0))}
                  style={{ width: '100%' }}
                />
                <Text size="small" type="tertiary">
                  {qpsHint}
                </Text>
              </div>
            </Col>
          </Row>
        </Card>

          {/* 4. Data Encryption (rclone crypt) */}
          <Card
            title="数据加密（rclone crypt）"
            headerStyle={cardHeaderStyle}
            bodyStyle={{ padding: cardBodyPadding }}
          >
          <div
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              gap: 12,
              flexWrap: 'wrap',
            }}
          >
            <Card.Meta
              style={{ minWidth: 0, flex: '1 1 220px' }}
              avatar={<IconLock style={{ color: 'var(--semi-color-text-2)', marginTop: 2 }} />}
              title={
                <Space spacing={8}>
                  <Text strong>客户端端到端加密</Text>
                  <Tag size="small" color="grey" type="light">
                    {remote.crypt_enabled ? '已启用' : '未启用'}
                  </Tag>
                </Space>
              }
              description={
                remote.crypt_enabled ? (
                  <Text size="small" type="tertiary">
                    文件名模式：{filenameEncLabel}
                    {remote.crypt_config?.directory_name_encryption === 'false'
                      ? ' · 目录名不加密'
                      : ' · 目录名加密'}
                    {remote.crypt_config?.password2 ? ' · 已配置盐值 (password2)' : ''}
                    。启用后不可停用或更改密码。
                  </Text>
                ) : (
                  <Text size="small" type="tertiary">
                    当前以明文方式同步至云端；数据加密仅支持在创建新连接时启用。
                  </Text>
                )
              }
            />

            {remote.crypt_enabled && (
              <Button
                size="small"
                theme="light"
                type="tertiary"
                onClick={() => onOpenCryptGuide(remote)}
              >
                查看 rclone 解密指南
              </Button>
            )}
          </div>
        </Card>
        </div>
      </div>
    </Spin>
  );
}
