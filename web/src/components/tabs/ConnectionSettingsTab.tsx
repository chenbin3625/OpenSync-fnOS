import { useEffect, useMemo, useState } from 'react';
import {
  Button,
  Card,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  Space,
  Tag,
  Toast,
  Typography,
} from '@douyinfe/semi-ui';
import { IconKey, IconLock } from '@douyinfe/semi-icons';
import { api, type RemoteItem } from '../../lib/api';
import {
  formatDriverStatusText,
  formatSpeedLimitHint,
  getRemoteAccountSummary,
} from '../../lib/cloudsync';
import { DRIVER_META, formatBytes } from '../../lib/format';
import ProviderIcon from '../ProviderIcon';

const { Text } = Typography;

export interface ConnectionSettingsTabProps {
  remote: RemoteItem;
  onSaved: () => void;
  onOpenReauth: (remote: RemoteItem) => void;
  onOpenCryptGuide: (remote: RemoteItem) => void;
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
      remote.polling_interval_sec && remote.polling_interval_sec >= 30
        ? remote.polling_interval_sec
        : 120,
    bwUpKbps: Math.max(0, remote.bandwidth_up_kbps ?? 0),
    bwDownKbps: Math.max(0, remote.bandwidth_down_kbps ?? 0),
    proxyMode,
    proxyUrl: proxyMode === 'custom' ? (remote.proxy_url ?? '').trim() : '',
    rateLimitQps: Math.max(0, remote.rate_limit_qps ?? 0),
  };
}

export default function ConnectionSettingsTab({
  remote,
  onSaved,
  onOpenReauth,
  onOpenCryptGuide,
}: ConnectionSettingsTabProps) {
  const initialDraft = useMemo(() => buildDraftFromRemote(remote), [remote]);
  const [draft, setDraft] = useState<SettingsDraft>(initialDraft);
  const [saving, setSaving] = useState<boolean>(false);
  const [testing, setTesting] = useState<boolean>(false);

  useEffect(() => {
    setDraft(buildDraftFromRemote(remote));
  }, [remote]);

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

  const driverMeta = DRIVER_META[remote.driver];
  const accountSummary = useMemo(() => getRemoteAccountSummary(remote), [remote]);
  const statusDotClass =
    remote.status === 'ready'
      ? 'normal'
      : remote.status === 'auth_expired' || remote.status === 'error'
        ? 'error'
        : 'paused';

  const handleTest = async () => {
    setTesting(true);
    try {
      const res = await api.testRemote(remote.id);
      if (res.ok) {
        const quotaPart =
          res.account?.total_bytes && res.account.total_bytes > 0
            ? ` · 已用 ${formatBytes(res.account.used_bytes ?? 0)} / ${formatBytes(res.account.total_bytes)}`
            : '';
        Toast.success(`连接「${remote.name}」正常（延迟 ${res.latency_ms} ms${quotaPart}）`);
      } else {
        Toast.error(res.message || '连接测试失败');
      }
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '测试连接失败');
    } finally {
      setTesting(false);
    }
  };

  const handleApply = async () => {
    const trimmedName = draft.name.trim();
    if (!trimmedName) {
      Toast.warning('连接名称不能为空');
      return;
    }
    if (draft.proxyMode === 'custom' && !draft.proxyUrl.trim()) {
      Toast.warning('请输入自定义代理地址，或切换为继承全局 / 强制直连');
      return;
    }

    const resolvedProxyUrl =
      draft.proxyMode === 'global'
        ? ''
        : draft.proxyMode === 'direct'
          ? 'direct'
          : draft.proxyUrl.trim();

    setSaving(true);
    try {
      await api.updateRemote(remote.id, {
        name: trimmedName,
        polling_interval_sec: Math.max(30, Math.min(86400, Math.round(draft.pollingIntervalSec))),
        bandwidth_up_kbps: Math.max(0, Math.round(draft.bwUpKbps)),
        bandwidth_down_kbps: Math.max(0, Math.round(draft.bwDownKbps)),
        proxy_url: resolvedProxyUrl,
        rate_limit_qps: Math.max(0, Number(draft.rateLimitQps) || 0),
      });
      Toast.success(`已保存「${trimmedName}」的连接设置`);
      onSaved();
    } catch (err) {
      Toast.error(err instanceof Error ? err.message : '保存连接设置失败');
    } finally {
      setSaving(false);
    }
  };

  const qpsHint = useMemo(() => {
    if (remote.driver === 'quark' || remote.driver === 'uc') {
      return '夸克 / UC 网盘建议保持 2.0 QPS，过高易触发限频';
    }
    if (remote.driver === 'pan123') {
      return '123 云盘建议保持 2.0 ~ 5.0 QPS，默认 3.0';
    }
    return '0 表示使用默认速率（不额外限制 API 请求频率）';
  }, [remote.driver]);

  const filenameEncLabel = useMemo(() => {
    const mode = remote.crypt_config?.filename_encryption || 'standard';
    if (mode === 'standard') return '标准加密 (standard)';
    if (mode === 'obfuscate') return '文件名混淆 (obfuscate)';
    if (mode === 'off') return '仅内容加密 (off)';
    return mode;
  }, [remote.crypt_config]);

  return (
    <div className="cs-stack">
      {/* 1. Basic Settings */}
      <Card
        title="基本设置"
        headerStyle={{ padding: '11px 16px' }}
        bodyStyle={{ padding: '14px 16px' }}
      >
        <div className="cs-two-col">
          <div>
            <Text size="small" style={{ display: 'block', marginBottom: 6 }}>
              连接名称
            </Text>
            <Input
              value={draft.name}
              maxLength={64}
              onChange={(val) => setDraft((prev) => ({ ...prev, name: val }))}
              placeholder="例如：OneDrive 家庭备份"
            />
          </div>

          <div>
            <div style={{ display: 'flex', justifyContent: 'space-between', marginBottom: 6 }}>
              <Text size="small">轮询周期（秒）</Text>
              <Text size="small" type="tertiary" className="cs-mono">
                30 ~ 86400s
              </Text>
            </div>
            <InputNumber
              min={30}
              max={86400}
              step={10}
              value={draft.pollingIntervalSec}
              onChange={(val) =>
                setDraft((prev) => ({
                  ...prev,
                  pollingIntervalSec: Math.max(30, Math.min(86400, Number(val) || 120)),
                }))
              }
              style={{ width: '100%' }}
            />
          </div>
        </div>
      </Card>

      {/* 2. Account & Credentials */}
      <Card
        title="账号与凭据"
        headerStyle={{ padding: '11px 16px' }}
        bodyStyle={{ padding: '14px 16px' }}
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
          <div style={{ display: 'flex', alignItems: 'center', gap: 12, minWidth: 0 }}>
            <ProviderIcon driver={remote.driver} size="md" framed />
            <div style={{ minWidth: 0 }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                <Text strong>{driverMeta?.label ?? remote.driver}</Text>
                <Space spacing={5}>
                  <span className={`cs-dot ${statusDotClass}`} />
                  <Text size="small" type={statusDotClass === 'error' ? 'danger' : 'secondary'}>
                    {formatDriverStatusText(remote.status)}
                  </Text>
                </Space>
              </div>
              <Text
                size="small"
                type="tertiary"
                className="cs-mono"
                style={{ display: 'block', marginTop: 2, wordBreak: 'break-all' }}
              >
                {accountSummary}
              </Text>
              {remote.last_error ? (
                <Text size="small" type="danger" style={{ display: 'block', marginTop: 2 }}>
                  {remote.last_error}
                </Text>
              ) : (
                <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 2 }}>
                  凭据已使用本地 AES-256-GCM 加密持久化保存
                </Text>
              )}
            </div>
          </div>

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
              更新凭据 / 重新认证
            </Button>
          </Space>
        </div>
      </Card>

      {/* 3. Traffic Control & Network */}
      <Card
        title="流量控制与网络"
        headerStyle={{ padding: '11px 16px' }}
        bodyStyle={{ padding: '14px 16px', display: 'flex', flexDirection: 'column', gap: 14 }}
      >
        <div className="cs-two-col">
          <div>
            <div style={{ display: 'flex', justifyContent: 'space-between', marginBottom: 6 }}>
              <Text size="small">连接级上传限速（KB/s）</Text>
              <Text size="small" type="tertiary" className="cs-mono">
                {formatSpeedLimitHint(draft.bwUpKbps)}
              </Text>
            </div>
            <InputNumber
              min={0}
              step={256}
              value={draft.bwUpKbps}
              onChange={(val) =>
                setDraft((prev) => ({ ...prev, bwUpKbps: Math.max(0, Number(val) || 0) }))
              }
              style={{ width: '100%' }}
            />
          </div>

          <div>
            <div style={{ display: 'flex', justifyContent: 'space-between', marginBottom: 6 }}>
              <Text size="small">连接级下载限速（KB/s）</Text>
              <Text size="small" type="tertiary" className="cs-mono">
                {formatSpeedLimitHint(draft.bwDownKbps)}
              </Text>
            </div>
            <InputNumber
              min={0}
              step={256}
              value={draft.bwDownKbps}
              onChange={(val) =>
                setDraft((prev) => ({ ...prev, bwDownKbps: Math.max(0, Number(val) || 0) }))
              }
              style={{ width: '100%' }}
            />
          </div>
        </div>

        <div className="cs-two-col">
          <div>
            <Text size="small" style={{ display: 'block', marginBottom: 8 }}>
              代理设置
            </Text>
            <RadioGroup
              value={draft.proxyMode}
              onChange={(e) =>
                setDraft((prev) => ({ ...prev, proxyMode: e.target.value as ProxyMode }))
              }
            >
              <Radio value="global">继承全局代理</Radio>
              <Radio value="direct">强制直连</Radio>
              <Radio value="custom">自定义代理</Radio>
            </RadioGroup>
            {draft.proxyMode === 'custom' && (
              <Input
                style={{ marginTop: 8 }}
                value={draft.proxyUrl}
                onChange={(val) => setDraft((prev) => ({ ...prev, proxyUrl: val }))}
                placeholder="例如 http://127.0.0.1:7890 或 socks5://127.0.0.1:7891"
              />
            )}
          </div>

          <div>
            <Text size="small" style={{ display: 'block', marginBottom: 6 }}>
              API 速率限制（QPS）
            </Text>
            <InputNumber
              min={0}
              max={50}
              step={0.5}
              value={draft.rateLimitQps}
              onChange={(val) =>
                setDraft((prev) => ({ ...prev, rateLimitQps: Math.max(0, Number(val) || 0) }))
              }
              style={{ width: '100%' }}
            />
            <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 4 }}>
              {qpsHint}
            </Text>
          </div>
        </div>
      </Card>

      {/* 4. Data Encryption (rclone crypt) */}
      <Card
        title="数据加密（rclone crypt）"
        headerStyle={{ padding: '11px 16px' }}
        bodyStyle={{ padding: '14px 16px' }}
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
          <div style={{ display: 'flex', alignItems: 'flex-start', gap: 10 }}>
            <IconLock style={{ color: 'var(--semi-color-text-2)', marginTop: 2, flexShrink: 0 }} />
            <div>
              <Space spacing={8}>
                <Text strong>客户端端到端加密</Text>
                <Tag size="small" color="grey" type="light">
                  {remote.crypt_enabled ? '已启用' : '未启用'}
                </Tag>
              </Space>
              {remote.crypt_enabled ? (
                <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 4 }}>
                  文件名模式：{filenameEncLabel}
                  {remote.crypt_config?.directory_name_encryption === 'false'
                    ? ' · 目录名不加密'
                    : ' · 目录名加密'}
                  {remote.crypt_config?.password2 ? ' · 已配置盐值 (password2)' : ''}
                  。启用后不可停用或更改密码。
                </Text>
              ) : (
                <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 4 }}>
                  当前以明文方式同步至云端；数据加密仅支持在创建新连接时启用。
                </Text>
              )}
            </div>
          </div>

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

      {/* Footer Action Bar */}
      <Card
        bodyStyle={{
          padding: '10px 16px',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 12,
          flexWrap: 'wrap',
        }}
      >
        <div>
          {isDirty ? (
            <Tag size="small" color="amber" type="light">
              有未保存的连接设置
            </Tag>
          ) : (
            <Text size="small" type="tertiary">
              连接设置已保存
            </Text>
          )}
        </div>

        <Space spacing={8}>
          <Button
            size="small"
            theme="light"
            type="tertiary"
            disabled={!isDirty || saving}
            onClick={() => setDraft(initialDraft)}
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
            应用
          </Button>
        </Space>
      </Card>
    </div>
  );
}
