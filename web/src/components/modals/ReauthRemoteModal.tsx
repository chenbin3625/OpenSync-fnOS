import { useEffect, useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Checkbox,
  Collapse,
  Input,
  InputNumber,
  Modal,
  Radio,
  RadioGroup,
  Space,
  Spin,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { IconTickCircle, IconWifi } from '@douyinfe/semi-icons';
import { api, type RemoteItem, type RemoteTestResult } from '../../lib/api';
import { DRIVER_META, formatBytes } from '../../lib/format';
import { notify } from '../../lib/notify';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import { useViewport } from '../../lib/useViewport';
import ProviderIcon from '../ProviderIcon';
import {
  DriverAuthPanel,
  createDefaultDriverAuthState,
  createDriverAuthStateFromRemote,
  getDefaultQpsForDriver,
  getQpsHintForDriver,
  validateAndBuildDriverConfig,
  type DriverAuthState,
} from '../wizard/CreateConnectionWizard';

const { Text } = Typography;

export interface ReauthRemoteModalProps {
  visible: boolean;
  remote: RemoteItem | null;
  onCancel: () => void;
  onSaved: () => void;
}

function getProxyModeFromUrl(url: string): 'global' | 'direct' | 'custom' {
  const trimmed = (url || '').trim();
  if (!trimmed) return 'global';
  if (trimmed === 'direct') return 'direct';
  return 'custom';
}

export default function ReauthRemoteModal({
  visible,
  remote,
  onCancel,
  onSaved,
}: ReauthRemoteModalProps) {
  const queryClient = useQueryClient();
  const { isMobile } = useViewport();

  const [name, setName] = useState('');
  const [proxyMode, setProxyMode] = useState<'global' | 'direct' | 'custom'>('global');
  const [customProxyUrl, setCustomProxyUrl] = useState('');
  const [rateLimitQps, setRateLimitQps] = useState<number>(0);
  const [authState, setAuthState] = useState<DriverAuthState>(() => createDefaultDriverAuthState());
  const [saving, setSaving] = useState(false);
  const [preserveSyncHistory, setPreserveSyncHistory] = useState(false);
  const { result: testResult, testing, run: runTest } = useConnectivityTest<RemoteTestResult>(
    visible && remote ? JSON.stringify([remote.id, remote.proxy_url, proxyMode, customProxyUrl]) : null,
  );

  useEffect(() => {
    if (!visible || !remote) return;
    setName(remote.name || '');
    const pMode = getProxyModeFromUrl(remote.proxy_url || '');
    setProxyMode(pMode);
    setCustomProxyUrl(pMode === 'custom' ? (remote.proxy_url || '').trim() : '');
    setRateLimitQps(remote.rate_limit_qps || 0);
    setAuthState(createDriverAuthStateFromRemote(remote));
    setPreserveSyncHistory(false);
    setSaving(false);
  }, [visible, remote]);

  const effectiveProxyUrl = useMemo(() => {
    if (proxyMode === 'direct') return 'direct';
    if (proxyMode === 'custom') return customProxyUrl.trim();
    return '';
  }, [proxyMode, customProxyUrl]);

  const handleTest = () => {
    if (!remote) return;
    return runTest(
      (signal) => api.testRemote(remote.id, signal),
      (res) => {
        if (res.ok) {
          const parts: string[] = [`连通正常 (${res.latency_ms} ms)`];
          if (res.account?.nickname) parts.push(`账号: ${res.account.nickname}`);
          if (typeof res.account?.total_bytes === 'number' && res.account.total_bytes > 0) {
            parts.push(
              `配额: ${formatBytes(res.account.used_bytes ?? 0)} / ${formatBytes(res.account.total_bytes)}`,
            );
          } else if (res.message) {
            parts.push(res.message);
          }
          notify.success(`${remote.name}：${parts.join(' · ')}`);
        } else {
          notify.error(
            `${remote.name} 连通性测试失败 (${res.latency_ms} ms)：${res.message || '请更新凭据或检查代理配置'}`,
          );
        }
        queryClient.invalidateQueries({ queryKey: ['remotes'] });
      },
      (err) => notify.error(err instanceof Error ? `测试失败：${err.message}` : '连通性测试失败'),
    );
  };

  const handleSave = async () => {
    if (!remote) return;
    const trimmedName = name.trim();
    if (!trimmedName) {
      notify.warning('连接名称不能为空');
      return;
    }
    if (proxyMode === 'custom' && !customProxyUrl.trim()) {
      notify.warning('已选择自定义代理，请填写代理地址');
      return;
    }

    const built = validateAndBuildDriverConfig({
      driver: remote.driver,
      mode: 'edit',
      state: authState,
      existingConfig: remote.config,
    });
    if ('error' in built) {
      notify.warning(built.error);
      return;
    }

    const defaultQps = getDefaultQpsForDriver(remote.driver);
    const effectiveQps =
      defaultQps > 0 ? (rateLimitQps > 0 ? rateLimitQps : defaultQps) : Math.max(0, rateLimitQps);

    setSaving(true);
    try {
      await api.updateRemote(remote.id, {
        name: trimmedName,
        proxy_url: effectiveProxyUrl,
        rate_limit_qps: effectiveQps,
        preserve_sync_history: preserveSyncHistory,
        ...(Object.keys(built.config).length > 0 ? { config: built.config } : {}),
      });
      queryClient.invalidateQueries({ queryKey: ['remotes'] });
      queryClient.invalidateQueries({ queryKey: ['system-info'] });
      notify.success('连接凭据与配置已更新');
      onSaved();
    } catch (err) {
      notify.error(err instanceof Error ? err.message : '更新连接凭据失败');
    } finally {
      setSaving(false);
    }
  };

  const isAuthExpired = remote?.status === 'auth_expired';

  return (
    <Modal
      visible={visible && Boolean(remote)}
      title={
        remote ? (
          <Space spacing={8} wrap>
            <ProviderIcon driver={remote.driver} size="xs" />
            <span>
              更新凭据与认证 — {remote.name} ({DRIVER_META[remote.driver].label})
            </span>
          </Space>
        ) : (
          '更新凭据与认证'
        )
      }
      width="min(660px, 94vw)"
      centered
      maskClosable={false}
      onCancel={saving ? undefined : onCancel}
      bodyStyle={isMobile ? { paddingTop: 8 } : { maxHeight: '72vh', overflowY: 'auto', paddingTop: 10 }}
      footer={
        <div className="cs-modal-footer">
          <Space spacing={8} wrap>
            {remote && (
              <Button
                theme="light"
                type="tertiary"
                icon={<IconWifi />}
                loading={testing}
                disabled={saving}
                onClick={() => void handleTest()}
              >
                测试连通性
              </Button>
            )}
            <Text type="tertiary" size="small">
              敏感凭据留空将保留原加密值
            </Text>
          </Space>
          <Space spacing={8}>
            <Button theme="light" type="tertiary" onClick={onCancel} disabled={saving}>
              取消
            </Button>
            <Button
              type="primary"
              theme="solid"
              loading={saving}
              onClick={() => void handleSave()}
            >
              保存更新
            </Button>
          </Space>
        </div>
      }
    >
      {remote && (
        <Spin spinning={saving} tip="正在保存连接凭据…">
          <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <Checkbox
              checked={preserveSyncHistory}
              onChange={(event) => setPreserveSyncHistory(Boolean(event.target.checked))}
            >
              仍使用同一账号，保留同步历史
            </Checkbox>
            {(isAuthExpired || remote.last_error) && (
              <Banner
                fullMode={false}
                type="danger"
                bordered
                closeIcon={null}
                title={isAuthExpired ? '当前连接凭据已过期' : '连接存在异常'}
                description={
                  remote.last_error ||
                  '请通过下方表单重新认证或更新有效凭据，保存后状态将自动恢复就绪。'
                }
              />
            )}

            {testResult && (
              <Banner
                fullMode={false}
                type={testResult.ok ? 'info' : 'danger'}
                bordered
                closeIcon={null}
                description={
                  <Space wrap spacing={8}>
                    {testResult.ok && <IconTickCircle style={{ color: 'var(--semi-color-success)' }} />}
                    <Text strong>
                      {testResult.ok
                        ? `已保存凭据连通正常 · ${testResult.latency_ms} ms`
                        : `连通性测试失败 · ${testResult.latency_ms} ms`}
                    </Text>
                    {testResult.account?.nickname && (
                      <Tag size="small" color="grey" type="light">
                        {testResult.account.nickname}
                      </Tag>
                    )}
                    {typeof testResult.account?.total_bytes === 'number' &&
                      testResult.account.total_bytes > 0 && (
                        <Text size="small" type="secondary" className="cs-mono">
                          {formatBytes(testResult.account.used_bytes ?? 0)} /{' '}
                          {formatBytes(testResult.account.total_bytes)}
                        </Text>
                      )}
                    {!testResult.ok && testResult.message && (
                      <Text size="small" type="danger">
                        {testResult.message}
                      </Text>
                    )}
                  </Space>
                }
              />
            )}

            <div className="cs-field">
              <label className="cs-field-label">连接名称 *</label>
              <Input value={name} onChange={setName} maxLength={48} />
            </div>

            <DriverAuthPanel
              driver={remote.driver}
              mode="edit"
              active={visible && Boolean(remote)}
              state={authState}
              proxyUrl={effectiveProxyUrl}
              onChange={(patch) => setAuthState((prev) => ({ ...prev, ...patch }))}
            />

            <Collapse>
              <Collapse.Panel header="网络与高级选项（代理覆盖与 API 限频）" itemKey="reauth-net">
                <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
                  <div className="cs-field">
                    <label className="cs-field-label">代理策略</label>
                    <RadioGroup
                      type="button"
                      buttonSize="small"
                      value={proxyMode}
                      onChange={(e) =>
                        setProxyMode(e.target.value as 'global' | 'direct' | 'custom')
                      }
                    >
                      <Radio value="global">继承全局代理</Radio>
                      <Radio value="direct">强制直连 (direct)</Radio>
                      <Radio value="custom">自定义代理</Radio>
                    </RadioGroup>
                    {proxyMode === 'custom' && (
                      <Input
                        value={customProxyUrl}
                        onChange={setCustomProxyUrl}
                        placeholder="例如：http://127.0.0.1:7890 或 socks5://127.0.0.1:7891"
                        className="cs-mono"
                      />
                    )}
                  </div>

                  <div className="cs-field">
                    <label className="cs-field-label">API 请求限频（QPS）</label>
                    <InputNumber
                      style={{ width: '100%', maxWidth: 220 }}
                      min={0}
                      max={100}
                      step={0.5}
                      value={rateLimitQps}
                      onChange={(val) => setRateLimitQps(Number(val) || 0)}
                    />
                    <Text size="small" type="tertiary">
                      {getQpsHintForDriver(remote.driver)}
                    </Text>
                  </div>
                </div>
              </Collapse.Panel>
            </Collapse>
          </div>
        </Spin>
      )}
    </Modal>
  );
}
