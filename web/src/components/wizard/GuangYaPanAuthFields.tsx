import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Card,
  Input,
  TabPane,
  Tabs,
  Tag,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import {
  IconCheckCircleStroked,
  IconKey,
  IconQrCode,
  IconRefresh,
  IconSync,
} from '@douyinfe/semi-icons';
import {
  api,
  type GuangYaPanQRPollResult,
  type GuangYaPanQRStartResult,
  type GuangYaPanVerifyPayload,
  type GuangYaPanVerifyResult,
} from '../../lib/api';
import { notify } from '../../lib/notify';

const { Text } = Typography;

export type GuangYaPanAuthTab = 'qr' | 'token';

export interface GuangYaPanAuthValues {
  tab: GuangYaPanAuthTab;
  accessToken: string;
  refreshToken: string;
  tokenExpiresAt: string;
  clientId: string;
  rootFolderId: string;
}

export type GuangYaPanConfigPayload = Record<string, string>;

export const DEFAULT_GUANGYAPAN_CLIENT_ID = 'aMe-8VSlkrbQXpUR';

export const DEFAULT_GUANGYAPAN_AUTH_VALUES: GuangYaPanAuthValues = {
  tab: 'qr',
  accessToken: '',
  refreshToken: '',
  tokenExpiresAt: '',
  clientId: DEFAULT_GUANGYAPAN_CLIENT_ID,
  rootFolderId: '',
};

export interface GuangYaPanAuthFieldsProps {
  values: GuangYaPanAuthValues;
  onChange: (patch: Partial<GuangYaPanAuthValues>) => void;
  isEdit?: boolean;
  existingConfig?: Record<string, string>;
  active?: boolean;
  disabled?: boolean;
  proxyUrl?: string;
  onVerify?: (payload: GuangYaPanVerifyPayload) => Promise<GuangYaPanVerifyResult | void>;
}

const SECTION_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

const FIELD_STYLE: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
  minWidth: 0,
};

const LABEL_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
  display: 'inline-flex',
  alignItems: 'center',
  gap: 6,
};

const HINT_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

const ERROR_STYLE: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-danger)',
  lineHeight: 1.5,
};

const QR_POLL_INTERVAL_MS = 2200;

function isMaskedSecret(value: string | undefined): boolean {
  const trimmed = (value ?? '').trim();
  return trimmed === '********' || trimmed === '******' || trimmed === '[REDACTED]' || /^\*+$/.test(trimmed);
}

function usableToken(value: string | undefined): string {
  const trimmed = (value ?? '').trim();
  return trimmed && !isMaskedSecret(trimmed) ? trimmed : '';
}

export function toGuangYaPanConfigPayload(values: GuangYaPanAuthValues): GuangYaPanConfigPayload {
  const payload: GuangYaPanConfigPayload = {
    client_id: values.clientId.trim() || DEFAULT_GUANGYAPAN_CLIENT_ID,
  };
  const accessToken = usableToken(values.accessToken);
  const refreshToken = usableToken(values.refreshToken);
  const rootFolderId = values.rootFolderId.trim();
  const tokenExpiresAt = values.tokenExpiresAt.trim();
  if (accessToken) payload.access_token = accessToken;
  if (refreshToken) payload.refresh_token = refreshToken;
  if (tokenExpiresAt) payload.token_expires_at = tokenExpiresAt;
  if (rootFolderId) payload.root_folder_id = rootFolderId;
  return payload;
}

function Field({
  label,
  hint,
  error,
  children,
}: {
  label: string;
  hint?: string;
  error?: string;
  children: React.ReactNode;
}): JSX.Element {
  return (
    <div style={FIELD_STYLE}>
      <div style={LABEL_STYLE}>{label}</div>
      {children}
      {error ? <div style={ERROR_STYLE}>{error}</div> : hint ? <div style={HINT_STYLE}>{hint}</div> : null}
    </div>
  );
}

export default function GuangYaPanAuthFields({
  values,
  onChange,
  isEdit = false,
  existingConfig = {},
  active = true,
  disabled = false,
  proxyUrl = '',
  onVerify,
}: GuangYaPanAuthFieldsProps): JSX.Element {
  const [qrSession, setQrSession] = useState<GuangYaPanQRStartResult | null>(null);
  const [qrStarting, setQrStarting] = useState(false);
  const [qrStatus, setQrStatus] = useState<'idle' | GuangYaPanQRPollResult['status']>('idle');
  const [qrMessage, setQrMessage] = useState('');
  const [qrError, setQrError] = useState('');
  const [qrRemainingSec, setQrRemainingSec] = useState(0);
  const [verifying, setVerifying] = useState(false);

  const sessionIdRef = useRef<string | null>(null);
  const requestGenerationRef = useRef(0);
  const pollInFlightRef = useRef(false);
  const onChangeRef = useRef(onChange);
  const valuesRef = useRef(values);
  const mountedRef = useRef(true);
  const activeRef = useRef(active);
  onChangeRef.current = onChange;
  valuesRef.current = values;
  activeRef.current = active;

  const accessToken = usableToken(values.accessToken);
  const refreshToken = usableToken(values.refreshToken);
  const savedAccessToken = isEdit && Boolean((existingConfig.access_token ?? '').trim());
  const savedRefreshToken = isEdit && Boolean((existingConfig.refresh_token ?? '').trim());
  const hasNewToken = Boolean(accessToken || refreshToken);
  const hasStoredToken = isEdit && (savedAccessToken || savedRefreshToken);
  const hasToken = hasNewToken || hasStoredToken;

  const resetQR = useCallback(() => {
    requestGenerationRef.current += 1;
    const sessionId = sessionIdRef.current;
    sessionIdRef.current = null;
    pollInFlightRef.current = false;
    if (sessionId) {
      void api.cancelGuangYaPanQR(sessionId).catch(() => {});
    }
    setQrSession(null);
    setQrStatus('idle');
    setQrMessage('');
    setQrError('');
    setQrRemainingSec(0);
    setQrStarting(false);
  }, []);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      requestGenerationRef.current += 1;
      const sessionId = sessionIdRef.current;
      sessionIdRef.current = null;
      if (sessionId) {
        void api.cancelGuangYaPanQR(sessionId).catch(() => {});
      }
    };
  }, []);

  useEffect(() => {
    if (values.tab === 'qr') return;
    resetQR();
  }, [resetQR, values.tab]);

  useEffect(() => {
    if (active) return;
    resetQR();
  }, [active, resetQR]);

  useEffect(() => {
    if (!qrSession || qrStatus !== 'waiting') return;

    let disposed = false;
    const sessionId = qrSession.session_id;

    const pollOnce = async () => {
      if (disposed || pollInFlightRef.current || sessionIdRef.current !== sessionId) return;
      pollInFlightRef.current = true;
      try {
        const result = await api.pollGuangYaPanQR(sessionId);
        if (disposed || sessionIdRef.current !== sessionId) return;

        if (result.status === 'confirmed') {
          const nextAccessToken = result.access_token?.trim() || valuesRef.current.accessToken;
          const nextRefreshToken = result.refresh_token?.trim() || valuesRef.current.refreshToken;
          const nextExpiresAt = result.token_expires_at?.trim() || valuesRef.current.tokenExpiresAt;
          sessionIdRef.current = null;
          setQrStatus('confirmed');
          setQrError('');
          setQrRemainingSec(0);
          setQrMessage(result.message || '扫码登录成功，Token 已自动填入');
          onChangeRef.current({
            accessToken: nextAccessToken,
            refreshToken: nextRefreshToken,
            tokenExpiresAt: nextExpiresAt,
          });
          notify.success(
            result.sub?.trim()
              ? `光鸭云盘扫码登录成功（${result.sub.trim()}），Token 已自动填入`
              : '光鸭云盘扫码登录成功，Token 已自动填入',
          );
        } else if (result.status === 'expired' || result.status === 'denied') {
          sessionIdRef.current = null;
          setQrStatus(result.status);
          setQrMessage(
            result.message ||
              (result.status === 'denied'
                ? '用户已拒绝扫描授权，请重新生成二维码'
                : '二维码已过期，请重新生成'),
          );
        } else {
          setQrStatus('waiting');
          setQrMessage(result.message || '等待使用光鸭云盘 App 扫描并确认登录');
        }
      } catch (error) {
        if (!disposed && sessionIdRef.current === sessionId) {
          setQrStatus('waiting');
          setQrMessage(error instanceof Error ? `轮询暂遇异常：${error.message}` : '轮询暂遇异常，稍后重试…');
        }
      } finally {
        pollInFlightRef.current = false;
      }
    };

    void pollOnce();
    const pollTimer = window.setInterval(() => {
      void pollOnce();
    }, QR_POLL_INTERVAL_MS);
    const countdownTimer = window.setInterval(() => {
      setQrRemainingSec((previous) => Math.max(0, previous - 1));
    }, 1000);

    return () => {
      disposed = true;
      window.clearInterval(pollTimer);
      window.clearInterval(countdownTimer);
    };
  }, [qrSession, qrStatus]);

  useEffect(() => {
    if (qrStatus !== 'waiting' || qrRemainingSec > 0) return;
    const sessionId = sessionIdRef.current;
    sessionIdRef.current = null;
    if (sessionId) {
      void api.cancelGuangYaPanQR(sessionId).catch(() => {});
    }
    setQrStatus('expired');
    setQrMessage('二维码已过期，请重新生成');
  }, [qrRemainingSec, qrStatus]);

  const handleStartQR = async () => {
    if (disabled || qrStarting) return;
    const requestGeneration = requestGenerationRef.current + 1;
    requestGenerationRef.current = requestGeneration;
    const oldSessionId = sessionIdRef.current;
    sessionIdRef.current = null;
    pollInFlightRef.current = false;
    if (oldSessionId) {
      void api.cancelGuangYaPanQR(oldSessionId).catch(() => {});
    }

    setQrStarting(true);
    setQrSession(null);
    setQrStatus('idle');
    setQrMessage('');
    setQrError('');
    setQrRemainingSec(0);
    try {
      const result = await api.startGuangYaPanQR({
        client_id: values.clientId.trim() || DEFAULT_GUANGYAPAN_CLIENT_ID,
        proxy_url: proxyUrl.trim() || undefined,
      });
      if (requestGeneration !== requestGenerationRef.current) {
        void api.cancelGuangYaPanQR(result.session_id).catch(() => {});
        return;
      }
      sessionIdRef.current = result.session_id;
      setQrSession(result);
      setQrStatus('waiting');
      setQrRemainingSec(Math.max(0, Number(result.expires_in) || 0));
      setQrMessage('请使用光鸭云盘 App 扫描二维码，并在手机上确认登录');
    } catch (error) {
      if (requestGeneration !== requestGenerationRef.current) return;
      setQrError(error instanceof Error ? error.message : '生成光鸭云盘登录二维码失败');
    } finally {
      if (requestGeneration === requestGenerationRef.current) {
        setQrStarting(false);
      }
    }
  };

  const handleVerify = async () => {
    if (!onVerify) return;
    if (!hasNewToken) {
      notify.warning(
        hasStoredToken
          ? '已保存的 Token 无法重复验证；请填写新的 Access Token 或 Refresh Token，或保存后使用「测试连接」'
          : '请至少填写 Access Token 或 Refresh Token',
      );
      return;
    }
    setVerifying(true);
    try {
      const result = await onVerify(toGuangYaPanConfigPayload(values));
      if (!mountedRef.current || !activeRef.current) return;
      if (result && !result.valid) {
        throw new Error('光鸭云盘凭据校验未通过');
      }
      notify.success('光鸭云盘连接验证成功');
    } catch (error) {
      if (!mountedRef.current || !activeRef.current) return;
      notify.error(error instanceof Error ? error.message : '验证光鸭云盘连接失败');
    } finally {
      if (mountedRef.current) setVerifying(false);
    }
  };

  const qrTagColor =
    qrStatus === 'confirmed'
      ? 'green'
      : qrStatus === 'waiting'
        ? 'blue'
        : qrStatus === 'expired' || qrStatus === 'denied'
          ? 'red'
          : 'grey';
  const qrTagText =
    qrStatus === 'confirmed'
      ? '已登录'
      : qrStatus === 'waiting'
        ? `等待扫码（剩余 ${qrRemainingSec}s）`
        : qrStatus === 'expired'
          ? '二维码已过期'
          : qrStatus === 'denied'
            ? '已拒绝授权'
            : '尚未生成二维码';

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="info"
        closeIcon={null}
        description="推荐使用光鸭云盘 App 扫码登录；也可以粘贴已有 Access Token 或 Refresh Token。登录凭据仅提交给本机服务。"
      />

      <Tabs
        type="card"
        activeKey={values.tab}
        onChange={(key) => onChange({ tab: key as GuangYaPanAuthTab })}
      >
        <TabPane tab="扫码登录（推荐）" itemKey="qr">
          <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
            <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 10, flexWrap: 'wrap' }}>
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                <IconQrCode style={{ color: 'var(--semi-color-primary)' }} />
                <Text strong>光鸭云盘设备扫码登录</Text>
                <Tag size="small" color={qrTagColor} type="light">
                  {qrTagText}
                </Tag>
              </div>
              <Button
                size="small"
                type={qrSession ? 'tertiary' : 'primary'}
                theme={qrSession ? 'light' : 'solid'}
                icon={qrSession ? <IconRefresh /> : <IconSync />}
                loading={qrStarting}
                disabled={disabled}
                onClick={() => void handleStartQR()}
              >
                {qrSession
                  ? qrStatus === 'expired' || qrStatus === 'denied'
                    ? '重新生成二维码'
                    : '刷新二维码'
                  : '获取登录二维码'}
              </Button>
            </div>

            {qrError ? (
              <Banner
                fullMode={false}
                type="danger"
                bordered
                closeIcon={null}
                description={`获取二维码失败：${qrError}`}
              />
            ) : null}

            {qrSession ? (
              <Card bodyStyle={{ padding: 14, display: 'flex', alignItems: 'center', gap: 16, flexWrap: 'wrap' }}>
                <img
                  src={qrSession.qr_code_image}
                  alt="光鸭云盘扫码登录二维码"
                  style={{
                    width: 156,
                    height: 156,
                    objectFit: 'contain',
                    borderRadius: 8,
                    border: '1px solid var(--semi-color-border)',
                    background: '#fff',
                    opacity: qrStatus === 'expired' || qrStatus === 'denied' ? 0.3 : 1,
                  }}
                />
                <div style={{ flex: '1 1 220px', minWidth: 0, display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <Tag
                    color={
                      qrStatus === 'confirmed'
                        ? 'green'
                        : qrStatus === 'expired' || qrStatus === 'denied'
                          ? 'red'
                          : 'blue'
                    }
                    type="light"
                  >
                    {qrTagText}
                  </Tag>
                  <Text size="small">{qrMessage || '请使用光鸭云盘 App 扫描二维码'}</Text>
                  <Text size="small" type="tertiary">
                    打开光鸭云盘 App → 扫一扫 → 扫描二维码并在手机端确认登录。二维码过期或授权被拒绝后可重新生成。
                  </Text>
                  {qrStatus === 'confirmed' && (
                    <Text size="small" type="success">
                      Access Token、Refresh Token 与有效期已自动填入，可切换到「Token 导入」查看或验证。
                    </Text>
                  )}
                </div>
              </Card>
            ) : (
              !qrError && (
                <Text size="small" type="tertiary">
                  点击「获取登录二维码」开始设备授权。设备授权会话在切换标签或离开当前驱动时会自动取消。
                </Text>
              )
            )}
          </div>
        </TabPane>

        <TabPane tab="Token 导入" itemKey="token">
          <div style={{ ...SECTION_STYLE, paddingTop: 10 }}>
            <Field
              label={`Access Token${isEdit ? '（留空保持不变）' : ''}`}
              hint={
                isEdit && savedAccessToken
                  ? '已保存 Access Token，留空可保持不变'
                  : '可单独使用 Access Token 临时接入'
              }
            >
              <TextArea
                rows={3}
                className="cs-mono"
                value={values.accessToken}
                disabled={disabled}
                placeholder={
                  isEdit && savedAccessToken
                    ? '已保存，留空保持不变'
                    : '粘贴光鸭云盘 Access Token'
                }
                onChange={(value) => onChange({ accessToken: value, tokenExpiresAt: '' })}
              />
            </Field>

            <Field
              label={`Refresh Token${isEdit ? '（留空保持不变）' : ''}`}
              hint={
                isEdit && savedRefreshToken
                  ? '已保存 Refresh Token，留空可保持不变'
                  : '推荐填写 Refresh Token，Access Token 过期后可自动续期'
              }
            >
              <TextArea
                rows={3}
                className="cs-mono"
                value={values.refreshToken}
                disabled={disabled}
                placeholder={
                  isEdit && savedRefreshToken
                    ? '已保存，留空保持不变'
                    : '粘贴光鸭云盘 Refresh Token'
                }
                onChange={(value) => onChange({ refreshToken: value })}
              />
            </Field>

            {!hasToken && (
              <div style={ERROR_STYLE}>请至少填写 Access Token 或 Refresh Token。</div>
            )}

            <Field label="Root Folder ID（可选）" hint="留空使用光鸭云盘根目录；也可填写要隔离同步的目录 ID">
              <Input
                className="cs-mono"
                value={values.rootFolderId}
                disabled={disabled}
                placeholder="留空使用根目录"
                onChange={(value) => onChange({ rootFolderId: value })}
              />
            </Field>

            {values.tokenExpiresAt.trim() && (
              <Tag size="small" color="grey" type="light" className="cs-mono">
                有效期至 {values.tokenExpiresAt.trim()}
              </Tag>
            )}

            <details>
              <summary style={{ cursor: 'pointer', fontSize: 'var(--fn-font-base)', fontWeight: 500 }}>
                高级参数
              </summary>
              <div style={{ ...SECTION_STYLE, marginTop: 12 }}>
                <Field label="Client ID" hint={`光鸭云盘 OAuth 客户端 ID，默认 ${DEFAULT_GUANGYAPAN_CLIENT_ID}`}>
                  <Input
                    className="cs-mono"
                    value={values.clientId}
                    disabled={disabled}
                    placeholder={DEFAULT_GUANGYAPAN_CLIENT_ID}
                    onChange={(value) => onChange({ clientId: value })}
                  />
                </Field>
              </div>
            </details>

            {onVerify && (
              <div>
                <Button
                  theme="light"
                  icon={<IconCheckCircleStroked />}
                  loading={verifying}
                  disabled={disabled || !hasNewToken}
                  onClick={() => void handleVerify()}
                >
                  验证光鸭云盘凭据
                </Button>
                <Text style={{ marginLeft: 8, color: 'var(--semi-color-text-2)' }}>
                  验证会实际访问光鸭云盘账号接口，并可能刷新 Access Token
                </Text>
              </div>
            )}

            <Text size="small" type="tertiary">
              <IconKey style={{ marginRight: 4 }} />
              编辑时留空会保留服务端已加密保存的 Token，不会把掩码字符写回配置。
            </Text>
          </div>
        </TabPane>
      </Tabs>
    </div>
  );
}
