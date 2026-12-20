import { useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Input,
  TabPane,
  Tabs,
  Tag,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import { IconCheckCircleStroked, IconKey } from '@douyinfe/semi-icons';
import {
  api,
  type GuangYaPanQRPollResult,
  type GuangYaPanQRStartResult,
  type GuangYaPanVerifyPayload,
  type GuangYaPanVerifyResult,
} from '../../lib/api';
import { notify } from '../../lib/notify';
import { AUTH_ERROR_STYLE, AuthField, AuthSection } from './shared/AuthFormPrimitives';
import QrLoginCard from './shared/QrLoginCard';
import { useQrAuthSession } from './shared/useQrAuthSession';
import {
  DEFAULT_GUANGYAPAN_AUTH_VALUES,
  DEFAULT_GUANGYAPAN_CLIENT_ID,
  toGuangYaPanConfigPayload,
  usableGuangYaPanToken,
  type GuangYaPanAuthTab,
  type GuangYaPanAuthValues,
  type GuangYaPanConfigPayload,
} from './providers/extraDriverConfigs';

export {
  DEFAULT_GUANGYAPAN_AUTH_VALUES,
  DEFAULT_GUANGYAPAN_CLIENT_ID,
  toGuangYaPanConfigPayload,
  type GuangYaPanAuthTab,
  type GuangYaPanAuthValues,
  type GuangYaPanConfigPayload,
};

const { Text } = Typography;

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

const QR_POLL_INTERVAL_MS = 2200;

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
  const [verifying, setVerifying] = useState(false);
  const onChangeRef = useRef(onChange);
  const valuesRef = useRef(values);
  const mountedRef = useRef(true);
  const activeRef = useRef(active);
  const verifyGenRef = useRef(0);
  onChangeRef.current = onChange;
  valuesRef.current = values;
  activeRef.current = active;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      verifyGenRef.current += 1;
    };
  }, []);

  useEffect(() => {
    if (!active) {
      verifyGenRef.current += 1;
      setVerifying(false);
    }
  }, [active]);

  const accessToken = usableGuangYaPanToken(values.accessToken);
  const refreshToken = usableGuangYaPanToken(values.refreshToken);
  const savedAccessToken = isEdit && Boolean((existingConfig.access_token ?? '').trim());
  const savedRefreshToken = isEdit && Boolean((existingConfig.refresh_token ?? '').trim());
  const hasNewToken = Boolean(accessToken || refreshToken);
  const hasStoredToken = isEdit && (savedAccessToken || savedRefreshToken);
  const hasToken = hasNewToken || hasStoredToken;

  const qr = useQrAuthSession<GuangYaPanQRStartResult, GuangYaPanQRPollResult>({
    active: active && values.tab === 'qr',
    pollIntervalMs: QR_POLL_INTERVAL_MS,
    defaultExpiresInSec: 180,
    minExpiresInSec: 30,
    immediatePoll: true,
    initialMessage: '请使用光鸭云盘 App 扫描二维码，并在手机上确认登录',
    expiredMessage: '二维码已过期，请重新生成',
    startErrorMessage: '生成光鸭云盘登录二维码失败',
    startSession: () =>
      api.startGuangYaPanQR({
        client_id: valuesRef.current.clientId.trim() || DEFAULT_GUANGYAPAN_CLIENT_ID,
        proxy_url: proxyUrl.trim() || undefined,
      }),
    pollSession: (sid) => api.pollGuangYaPanQR(sid),
    cancelSession: (sid) => api.cancelGuangYaPanQR(sid),
    evaluatePoll: (result) => {
      if (result.status === 'confirmed') {
        return {
          kind: 'confirmed',
          message: result.message || '扫码登录成功，Token 已自动填入',
        };
      }
      if (result.status === 'expired') {
        return {
          kind: 'expired',
          message: result.message || '二维码已过期，请重新生成',
        };
      }
      if (result.status === 'denied') {
        return {
          kind: 'denied',
          message: result.message || '用户已拒绝扫描授权，请重新生成二维码',
        };
      }
      return {
        kind: 'continue',
        status: 'waiting',
        message: result.message || '等待使用光鸭云盘 App 扫描并确认登录',
      };
    },
    onConfirmed: (result) => {
      onChangeRef.current({
        accessToken: result.access_token?.trim() || valuesRef.current.accessToken,
        refreshToken: result.refresh_token?.trim() || valuesRef.current.refreshToken,
        tokenExpiresAt: result.token_expires_at?.trim() || valuesRef.current.tokenExpiresAt,
      });
      notify.success(
        result.sub?.trim()
          ? `光鸭云盘扫码登录成功（${result.sub.trim()}），Token 已自动填入`
          : '光鸭云盘扫码登录成功，Token 已自动填入',
      );
    },
    onPollError: (error) => ({
      status: 'waiting',
      stop: false,
      message: error instanceof Error ? `轮询暂遇异常：${error.message}` : '轮询暂遇异常，稍后重试…',
    }),
  });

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
    const gen = ++verifyGenRef.current;
    setVerifying(true);
    try {
      const result = await onVerify(toGuangYaPanConfigPayload(values));
      if (!mountedRef.current || !activeRef.current || gen !== verifyGenRef.current) return;
      if (result && !result.valid) {
        throw new Error('光鸭云盘凭据校验未通过');
      }
      notify.success('光鸭云盘连接验证成功');
    } catch (error) {
      if (!mountedRef.current || !activeRef.current || gen !== verifyGenRef.current) return;
      notify.error(error instanceof Error ? error.message : '验证光鸭云盘连接失败');
    } finally {
      if (mountedRef.current && gen === verifyGenRef.current) {
        setVerifying(false);
      }
    }
  };

  return (
    <AuthSection>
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
          <AuthSection style={{ paddingTop: 10 }}>
            <QrLoginCard
              title="光鸭云盘设备扫码登录"
              qrImage={qr.session?.qr_code_image}
              qrAlt="光鸭云盘扫码登录二维码"
              starting={qr.starting}
              disabled={disabled}
              status={qr.status}
              message={qr.message}
              remainingSec={qr.remainingSec}
              idleDescription="点击「获取登录二维码」开始设备授权。设备授权会话在切换标签或离开当前驱动时会自动取消。"
              scanGuide="打开光鸭云盘 App → 扫一扫 → 扫描二维码并在手机端确认登录。二维码过期或授权被拒绝后可重新生成。"
              confirmedLabel="已登录"
              startLabel="获取登录二维码"
              refreshLabel={qr.status === 'expired' || qr.status === 'denied' ? '重新生成二维码' : '刷新二维码'}
              onStart={() => void qr.start()}
              confirmedSlot={
                <Text size="small" type="success">
                  Access Token、Refresh Token 与有效期已自动填入，可切换到「Token 导入」查看或验证。
                </Text>
              }
            />
          </AuthSection>
        </TabPane>

        <TabPane tab="Token 导入" itemKey="token">
          <AuthSection style={{ paddingTop: 10 }}>
            <AuthField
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
            </AuthField>

            <AuthField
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
            </AuthField>

            {!hasToken && (
              <div style={AUTH_ERROR_STYLE}>请至少填写 Access Token 或 Refresh Token。</div>
            )}

            <AuthField label="Root Folder ID（可选）" hint="留空使用光鸭云盘根目录；也可填写要隔离同步的目录 ID">
              <Input
                className="cs-mono"
                value={values.rootFolderId}
                disabled={disabled}
                placeholder="留空使用根目录"
                onChange={(value) => onChange({ rootFolderId: value })}
              />
            </AuthField>

            {values.tokenExpiresAt.trim() && (
              <Tag size="small" color="grey" type="light" className="cs-mono">
                有效期至 {values.tokenExpiresAt.trim()}
              </Tag>
            )}

            <details>
              <summary style={{ cursor: 'pointer', fontSize: 'var(--fn-font-base)', fontWeight: 500 }}>
                高级参数
              </summary>
              <AuthSection style={{ marginTop: 12 }}>
                <AuthField label="Client ID" hint={`光鸭云盘 OAuth 客户端 ID，默认 ${DEFAULT_GUANGYAPAN_CLIENT_ID}`}>
                  <Input
                    className="cs-mono"
                    value={values.clientId}
                    disabled={disabled}
                    placeholder={DEFAULT_GUANGYAPAN_CLIENT_ID}
                    onChange={(value) => onChange({ clientId: value })}
                  />
                </AuthField>
              </AuthSection>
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
          </AuthSection>
        </TabPane>
      </Tabs>
    </AuthSection>
  );
}
