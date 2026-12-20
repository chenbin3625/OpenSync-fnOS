import { useEffect, useRef, useState } from 'react';
import {
  Banner,
  Button,
  Input,
  InputNumber,
  Radio,
  RadioGroup,
  TextArea,
  Typography,
} from '@douyinfe/semi-ui';
import { IconKey, IconLock } from '@douyinfe/semi-icons';
import {
  AUTH_ERROR_STYLE,
  AUTH_GRID_STYLE,
  AuthField,
  AuthSection,
} from './shared/AuthFormPrimitives';
import {
  DEFAULT_XUNLEI_AUTH_VALUES,
  toXunleiConfigPayload,
  validateXunleiAuthValues,
  XUNLEI_DEFAULTS,
  type XunleiAuthFieldErrors,
  type XunleiAuthMode,
  type XunleiAuthValues,
  type XunleiConfigPayload,
} from './providers/extraDriverConfigs';

export {
  DEFAULT_XUNLEI_AUTH_VALUES,
  toXunleiConfigPayload,
  validateXunleiAuthValues,
  XUNLEI_DEFAULTS,
  type XunleiAuthFieldErrors,
  type XunleiAuthMode,
  type XunleiAuthValues,
  type XunleiConfigPayload,
};

const { Text } = Typography;

export interface XunleiAuthFieldsProps {
  values: XunleiAuthValues;
  onChange: (patch: Partial<XunleiAuthValues>) => void;
  disabled?: boolean;
  isEdit?: boolean;
  hasStoredToken?: boolean;
  onVerify?: (payload: XunleiConfigPayload) => void | Promise<void>;
}

export default function XunleiAuthFields({
  values,
  onChange,
  disabled: inactive = false,
  isEdit = false,
  hasStoredToken = false,
  onVerify,
}: XunleiAuthFieldsProps): JSX.Element {
  const [checking, setChecking] = useState(false);
  const [verifyError, setVerifyError] = useState('');
  const mountedRef = useRef(true);
  const verifyGenRef = useRef(0);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      verifyGenRef.current += 1;
    };
  }, []);

  const disabled = inactive || checking;
  const validation = validateXunleiAuthValues(values, { isEdit, hasStoredToken });
  const set = (patch: Partial<XunleiAuthValues>) => {
    verifyGenRef.current += 1;
    setChecking(false);
    setVerifyError('');
    onChange(patch);
  };
  const handleVerify = async () => {
    if (!onVerify || disabled || validation.general) return;
    const gen = ++verifyGenRef.current;
    setChecking(true);
    setVerifyError('');
    try {
      await onVerify(toXunleiConfigPayload(values));
    } catch (error) {
      if (mountedRef.current && gen === verifyGenRef.current) {
        setVerifyError(error instanceof Error ? error.message : '迅雷云盘验证失败');
      }
    } finally {
      if (mountedRef.current && gen === verifyGenRef.current) {
        setChecking(false);
      }
    }
  };

  return (
    <AuthSection>
      <Banner
        type="warning"
        closeIcon={null}
        description={
          <span>
            迅雷云盘使用客户端私有 API，不提供公开 Web 登录。生产环境建议粘贴 Refresh Token；
            Access Token 仅适合临时验证。验证码触发时需要人工在迅雷客户端完成校验。
          </span>
        }
      />

      <AuthField label="认证方式" hint="Refresh Token 可长期自动续期；Access Token 过期后需重新填写">
        <RadioGroup
          type="button"
          value={values.authMode}
          disabled={disabled}
          onChange={(event) => set({ authMode: event.target.value as XunleiAuthMode })}
        >
          <Radio value="refresh_token">Refresh Token</Radio>
          <Radio value="access_token">Access Token</Radio>
        </RadioGroup>
      </AuthField>

      {values.authMode === 'refresh_token' ? (
        <AuthField
          label="Refresh Token"
          hint={
            isEdit && hasStoredToken
              ? '留空或保留 ******** 表示不修改已保存的凭据'
              : '从可信客户端或 OpenList 迅雷驱动导出'
          }
          error={validation.refreshToken}
        >
          <TextArea
            rows={3}
            value={values.refreshToken}
            disabled={disabled}
            placeholder="粘贴 refresh_token"
            onChange={(value) => set({ refreshToken: value, tokenExpiresAt: undefined })}
          />
        </AuthField>
      ) : (
        <AuthField
          label="Access Token"
          hint={
            isEdit && hasStoredToken
              ? '留空或保留 ******** 表示不修改已保存的凭据'
              : '仅用于短期验证；建议同时填写 Refresh Token，避免一小时后中断'
          }
          error={validation.accessToken}
        >
          <TextArea
            rows={3}
            value={values.accessToken}
            disabled={disabled}
            placeholder="粘贴 access_token"
            onChange={(value) => set({ accessToken: value, tokenExpiresAt: undefined })}
          />
        </AuthField>
      )}

      {values.authMode === 'refresh_token' && (
        <AuthField label="Access Token（可选）" hint="填写后可跳过首次刷新请求">
          <TextArea
            rows={2}
            value={values.accessToken}
            disabled={disabled}
            placeholder="可选：粘贴 access_token"
            onChange={(value) => set({ accessToken: value, tokenExpiresAt: undefined })}
          />
        </AuthField>
      )}
      {values.authMode === 'access_token' && (
        <AuthField label="Refresh Token（可选）" hint="建议同时填写，Access Token 过期后可自动续期">
          <TextArea
            rows={2}
            value={values.refreshToken}
            disabled={disabled}
            placeholder="可选：粘贴 refresh_token"
            onChange={(value) => set({ refreshToken: value, tokenExpiresAt: undefined })}
          />
        </AuthField>
      )}

      {validation.general && <div style={AUTH_ERROR_STYLE}>{validation.general}</div>}

      <AuthField
        label="设备 ID（可选）"
        hint="使用稳定的设备标识，留空时自动生成并随凭据保存"
      >
        <Input
          value={values.deviceId}
          disabled={disabled}
          placeholder="留空自动生成"
          prefix={<IconLock />}
          onChange={(value) => set({ deviceId: value })}
        />
      </AuthField>

      <details>
        <summary style={{ cursor: 'pointer', fontSize: 'var(--fn-font-base)', fontWeight: 500 }}>
          高级参数（客户端指纹 / API 地址）
        </summary>
        <AuthSection style={{ marginTop: 12 }}>
          <div style={AUTH_GRID_STYLE}>
            <AuthField label="Client ID">
              <Input
                value={values.clientId}
                disabled={disabled}
                onChange={(value) => set({ clientId: value })}
              />
            </AuthField>
            <AuthField label="Client Secret" hint="默认值来自迅雷 Android 客户端，通常无需修改">
              <Input
                mode="password"
                value={values.clientSecret}
                disabled={disabled}
                prefix={<IconKey />}
                onChange={(value) => set({ clientSecret: value })}
              />
            </AuthField>
            <AuthField label="Client Version">
              <Input
                value={values.clientVersion}
                disabled={disabled}
                onChange={(value) => set({ clientVersion: value })}
              />
            </AuthField>
            <AuthField label="Package Name">
              <Input
                value={values.packageName}
                disabled={disabled}
                onChange={(value) => set({ packageName: value })}
              />
            </AuthField>
          </div>

          <AuthField label="验证码 Token（可选）" hint="仅在接口返回验证码错误时使用；会自动持久化">
            <TextArea
              rows={2}
              value={values.captchaToken}
              disabled={disabled}
              onChange={(value) => set({ captchaToken: value })}
            />
          </AuthField>

          <div style={AUTH_GRID_STYLE}>
            <AuthField label="根目录 ID（可选）" hint="留空表示迅雷云盘根目录">
              <Input
                value={values.rootFolderId}
                disabled={disabled}
                onChange={(value) => set({ rootFolderId: value })}
              />
            </AuthField>
            <AuthField label="Space（可选）" hint="迅雷设备空间标识，普通云盘留空">
              <Input value={values.space} disabled={disabled} onChange={(value) => set({ space: value })} />
            </AuthField>
            <AuthField label="上传并发" hint="分片上传并发数，默认 3">
              <InputNumber
                min={1}
                max={16}
                value={values.uploadConcurrency}
                disabled={disabled}
                onChange={(value) => set({ uploadConcurrency: typeof value === 'number' ? value : 3 })}
              />
            </AuthField>
          </div>

          <div style={AUTH_GRID_STYLE}>
            <AuthField label="API Base URL（可选）" hint="默认 https://api-pan.xunlei.com/drive/v1">
              <Input
                value={values.apiBaseUrl}
                disabled={disabled}
                placeholder="默认官方地址"
                onChange={(value) => set({ apiBaseUrl: value })}
              />
            </AuthField>
            <AuthField label="Auth Base URL（可选）" hint="默认 https://xluser-ssl.xunlei.com/v1">
              <Input
                value={values.authBaseUrl}
                disabled={disabled}
                placeholder="默认官方地址"
                onChange={(value) => set({ authBaseUrl: value })}
              />
            </AuthField>
          </div>
        </AuthSection>
      </details>

      {onVerify && (
        <div>
          <Button
            theme="light"
            loading={checking}
            disabled={disabled || Boolean(validation.general)}
            onClick={() => void handleVerify()}
          >
            验证迅雷凭据
          </Button>
          <Text style={{ marginLeft: 8, color: 'var(--semi-color-text-2)' }}>
            验证会检查所选目录，续期成功后自动回填凭据
          </Text>
          {verifyError && <div style={AUTH_ERROR_STYLE}>{verifyError}</div>}
        </div>
      )}
    </AuthSection>
  );
}
