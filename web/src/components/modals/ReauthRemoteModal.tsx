import { useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Banner,
  Button,
  Collapse,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  SideSheet,
  Space,
  Spin,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { IconTickCircle, IconWifi } from '@douyinfe/semi-icons';
import { api, type RemoteItem, type RemoteTestResult } from '../../lib/api';
import { DRIVER_META, formatBytes, getQpsHintForDriver, MAX_CONNECTION_QPS } from '../../lib/format';
import { notify } from '../../lib/notify';
import { describeRemoteError } from '../../lib/remoteError';
import { useConnectivityTest } from '../../lib/useConnectivityTest';
import { useViewport } from '../../lib/useViewport';
import ProviderIcon from '../ProviderIcon';
import {
  DriverAuthPanel,
  createDefaultDriverAuthState,
  createDriverAuthStateFromRemote,
  validateAndBuildDriverConfig,
  type DriverAuthState,
} from '../wizard/providers/DriverAuthHost';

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

  const [currentRemote, setCurrentRemote] = useState<RemoteItem | null>(remote);
  const [name, setName] = useState('');
  const [proxyMode, setProxyMode] = useState<'global' | 'direct' | 'custom'>('global');
  const [customProxyUrl, setCustomProxyUrl] = useState('');
  const [rateLimitQps, setRateLimitQps] = useState<number>(0);
  const [authState, setAuthState] = useState<DriverAuthState>(() => createDefaultDriverAuthState());
  const [savingAction, setSavingAction] = useState<'save' | 'save-test' | null>(null);
  const savingRef = useRef(false);
  const mountedRef = useRef(true);
  const saveTestAbortRef = useRef<AbortController | null>(null);
  const [saveTestResult, setSaveTestResult] = useState<RemoteTestResult | null>(null);
  const [preserveSyncHistory, setPreserveSyncHistory] = useState(true);
  const saving = savingAction !== null;
  const activeRemote = currentRemote ?? remote;
  const {
    result: testResult,
    testing,
    run: runTest,
    cancel: cancelTest,
  } = useConnectivityTest<RemoteTestResult>(
    visible && activeRemote
      ? JSON.stringify([activeRemote.id, activeRemote.proxy_url, proxyMode, customProxyUrl])
      : null,
  );

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      saveTestAbortRef.current?.abort();
    };
  }, []);

  useEffect(() => {
    if (!visible) {
      saveTestAbortRef.current?.abort();
      saveTestAbortRef.current = null;
      return;
    }
    if (!remote) {
      setCurrentRemote(null);
      return;
    }
    setCurrentRemote(remote);
    setName(remote.name || '');
    const pMode = getProxyModeFromUrl(remote.proxy_url || '');
    setProxyMode(pMode);
    setCustomProxyUrl(pMode === 'custom' ? (remote.proxy_url || '').trim() : '');
    setRateLimitQps(remote.rate_limit_qps || Number(remote.config?.rate_limit_qps) || 0);
    setAuthState(createDriverAuthStateFromRemote(remote));
    setPreserveSyncHistory(true);
    savingRef.current = false;
    setSavingAction(null);
    setSaveTestResult(null);
    // Reset form only when opening or switching to a different remote ID, so post-save invalidation
    // refetches don't wipe the failure banner or overwrite live state mid-edit.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [visible, remote?.id]);

  const effectiveProxyUrl = useMemo(() => {
    if (proxyMode === 'direct') return 'direct';
    if (proxyMode === 'custom') return customProxyUrl.trim();
    return '';
  }, [proxyMode, customProxyUrl]);

  const handleTest = () => {
    if (!activeRemote || savingRef.current) return;
    setSaveTestResult(null);
    return runTest(
      (signal) => api.testRemote(activeRemote.id, signal),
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
          notify.success(`${activeRemote.name}：${parts.join(' · ')}`);
        } else {
          notify.error(
            `${activeRemote.name} 连通性测试失败 (${res.latency_ms} ms)：${res.message || '请编辑连接与凭据或检查代理配置'}`,
          );
        }
        void queryClient.invalidateQueries({ queryKey: ['remotes'] });
      },
      (err) => notify.error(err instanceof Error ? `测试失败：${err.message}` : '连通性测试失败'),
    );
  };

  const buildUpdatePayload = () => {
    if (!activeRemote) return null;
    const trimmedName = name.trim();
    if (!trimmedName) {
      notify.warning('连接名称不能为空');
      return null;
    }
    if (proxyMode === 'custom' && !customProxyUrl.trim()) {
      notify.warning('已选择自定义代理，请填写代理地址');
      return null;
    }

    const built = validateAndBuildDriverConfig({
      driver: activeRemote.driver,
      mode: 'edit',
      state: authState,
      existingConfig: activeRemote.config,
    });
    if ('error' in built) {
      notify.warning(built.error);
      return null;
    }

    return {
      name: trimmedName,
      proxy_url: effectiveProxyUrl,
      rate_limit_qps: rateLimitQps,
      preserve_sync_history: preserveSyncHistory,
      ...(Object.keys(built.config).length > 0 ? { config: built.config } : {}),
    };
  };

  const persistChanges = async (): Promise<RemoteItem | null> => {
    if (!activeRemote) return null;
    const payload = buildUpdatePayload();
    if (!payload) return null;

    try {
      const updated = await api.updateRemote(activeRemote.id, payload);
      if (mountedRef.current) {
        setCurrentRemote(updated);
      }
      void queryClient.invalidateQueries({ queryKey: ['remotes'] });
      void queryClient.invalidateQueries({ queryKey: ['system-info'] });
      return updated;
    } catch (err) {
      if (mountedRef.current) {
        notify.error(err instanceof Error ? err.message : '保存连接与凭据失败');
      }
      return null;
    }
  };

  const handleSave = async () => {
    if (!activeRemote || savingRef.current) return;
    cancelTest();
    savingRef.current = true;
    setSavingAction('save');
    try {
      const saved = await persistChanges();
      if (!saved || !mountedRef.current) return;
      notify.success('连接与凭据配置已保存');
      onSaved();
    } finally {
      savingRef.current = false;
      if (mountedRef.current) {
        setSavingAction(null);
      }
    }
  };

  const handleSaveAndTest = async () => {
    if (!activeRemote || savingRef.current) return;
    cancelTest();
    saveTestAbortRef.current?.abort();
    const controller = new AbortController();
    saveTestAbortRef.current = controller;
    savingRef.current = true;
    setSavingAction('save-test');
    setSaveTestResult(null);
    try {
      const saved = await persistChanges();
      if (!saved || controller.signal.aborted || !mountedRef.current) return;

      try {
        const result = await api.testRemote(saved.id, controller.signal);
        if (controller.signal.aborted || !mountedRef.current) return;
        void queryClient.invalidateQueries({ queryKey: ['remotes'] });
        if (result.ok) {
          notify.success(`已保存并连通「${saved.name}」（${result.latency_ms} ms）`);
          onSaved();
          return;
        }
        setSaveTestResult(result);
        notify.error(
          `配置已保存，但测试未通过：${result.message || '请检查连接配置后重试'}`,
        );
      } catch (err) {
        if (controller.signal.aborted || !mountedRef.current) return;
        void queryClient.invalidateQueries({ queryKey: ['remotes'] });
        const message = err instanceof Error ? err.message : '测试连接失败';
        setSaveTestResult({ ok: false, latency_ms: 0, message });
        notify.error(`配置已保存，但测试未通过：${message}`);
      }
    } finally {
      if (saveTestAbortRef.current === controller) {
        saveTestAbortRef.current = null;
      }
      savingRef.current = false;
      if (mountedRef.current) {
        setSavingAction(null);
      }
    }
  };

  const isAuthExpired = activeRemote?.status === 'auth_expired';
  const remoteErrorInfo = describeRemoteError(activeRemote?.last_error, activeRemote?.status);

  return (
    <SideSheet
      visible={visible && Boolean(activeRemote)}
      title={
        activeRemote ? (
          <Space spacing={8} wrap>
            <ProviderIcon
              driver={activeRemote.driver}
              vendor={activeRemote.config?.vendor}
              size="xs"
            />
            <span>编辑连接与凭据 — {activeRemote.name}</span>
            <Tag size="small" color="grey" type="light">
              {DRIVER_META[activeRemote.driver].label}
            </Tag>
          </Space>
        ) : (
          '编辑连接与凭据'
        )
      }
      placement="right"
      width="min(760px, 100vw)"
      className="cs-app-drawer"
      closable={!saving}
      maskClosable={!saving}
      closeOnEsc={!saving}
      onCancel={saving ? undefined : onCancel}
      bodyStyle={{ paddingTop: isMobile ? 8 : 10 }}
      footer={
        <div className="cs-modal-footer">
          <Space spacing={8} wrap>
            <Text type="tertiary" size="small">
              修改后的配置需保存后再测试
            </Text>
            <Text type="tertiary" size="small">
              敏感凭据留空将保留原加密值
            </Text>
          </Space>
          <Space spacing={8} wrap>
            {activeRemote && (
              <Button
                theme="light"
                type="tertiary"
                icon={<IconWifi />}
                loading={testing}
                disabled={saving}
                onClick={() => void handleTest()}
              >
                测试已保存配置
              </Button>
            )}
            <Button theme="borderless" type="tertiary" onClick={onCancel} disabled={saving}>
              取消
            </Button>
            <Button
              type="primary"
              theme="solid"
              loading={savingAction === 'save'}
              disabled={saving}
              onClick={() => void handleSave()}
            >
              保存更新
            </Button>
            <Button
              type="primary"
              theme="light"
              loading={savingAction === 'save-test'}
              disabled={saving}
              onClick={() => void handleSaveAndTest()}
            >
              保存并测试
            </Button>
          </Space>
        </div>
      }
    >
      {activeRemote && (
        <Spin
          spinning={saving}
          tip={savingAction === 'save-test' ? '正在保存并测试连接…' : '正在保存连接与凭据…'}
        >
          <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="cs-field">
              <label className="cs-field-label">同步历史处理方式</label>
              <RadioGroup
                type="button"
                direction="vertical"
                value={preserveSyncHistory ? 'preserve' : 'rebaseline'}
                onChange={(event) =>
                  setPreserveSyncHistory(event.target.value === 'preserve')
                }
                style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: 8 }}
              >
                <Radio value="preserve">仅续期凭据（推荐，保留同步历史）</Radio>
                <Radio value="rebaseline">更换账号或目录（会重建同步基线）</Radio>
              </RadioGroup>
              <Text size="small" type="tertiary" style={{ display: 'block', marginTop: 6 }}>
                仅续期不会重建目录树；修改服务地址、协议或根目录时请选择重建基线。
              </Text>
            </div>

            {!preserveSyncHistory && (
              <Banner
                fullMode={false}
                type="warning"
                bordered
                closeIcon={null}
                title="将重建同步基线"
                description="保存后会清空本地/远端目录树与基线、重置任务游标，并将待处理冲突标记为 stale；仅在更换账号、根目录或协议时使用。"
              />
            )}

            {(isAuthExpired || activeRemote.last_error) && (
              <Banner
                fullMode={false}
                type="danger"
                bordered
                closeIcon={null}
                title={isAuthExpired ? '当前连接凭据已过期' : remoteErrorInfo.summary}
                description={
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <span>
                      {activeRemote.last_error
                        ? remoteErrorInfo.hint
                        : '请通过下方表单编辑连接与凭据，保存后状态将自动恢复就绪。'}
                    </span>
                    {activeRemote.last_error && (
                      <Text
                        size="small"
                        type="tertiary"
                        className="cs-mono"
                        style={{ wordBreak: 'break-word', whiteSpace: 'pre-wrap' }}
                      >
                        {activeRemote.last_error}
                      </Text>
                    )}
                  </div>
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

            {saveTestResult && !saveTestResult.ok && (
              <Banner
                fullMode={false}
                type="danger"
                bordered
                closeIcon={null}
                title="保存已成功，但测试未通过"
                description={saveTestResult.message || '请检查连接配置后重试。'}
              />
            )}

            <div className="cs-field">
              <label className="cs-field-label">连接名称 *</label>
              <Input value={name} onChange={setName} maxLength={48} />
            </div>

            <DriverAuthPanel
              driver={activeRemote.driver}
              mode="edit"
              active={visible && Boolean(activeRemote)}
              state={authState}
              existingConfig={activeRemote.config}
              proxyUrl={effectiveProxyUrl}
              rateLimitQps={rateLimitQps}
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
                      max={MAX_CONNECTION_QPS}
                      step={activeRemote.driver === 'webdav' && authState.wdVendor === 'nutstore' ? 0.1 : 0.5}
                      value={rateLimitQps}
                      onChange={(val) => setRateLimitQps(Number(val) || 0)}
                    />
                    <Text size="small" type="tertiary">
                      {getQpsHintForDriver(activeRemote.driver, authState.wdVendor)}
                    </Text>
                  </div>
                </div>
              </Collapse.Panel>
            </Collapse>
          </div>
        </Spin>
      )}
    </SideSheet>
  );
}
