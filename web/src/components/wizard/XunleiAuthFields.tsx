import { useState } from 'react';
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

const { Text } = Typography;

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

const GRID_STYLE: React.CSSProperties = {
  display: 'grid',
  gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))',
  gap: 12,
};

export type XunleiAuthMode = 'refresh_token' | 'access_token';

export interface XunleiAuthValues {
  authMode: XunleiAuthMode;
  accessToken: string;
  refreshToken: string;
  tokenExpiresAt?: string;
  clientId: string;
  clientSecret: string;
  clientVersion: string;
  packageName: string;
  deviceId: string;
  userId?: string;
  captchaToken: string;
  captchaTokenExpiresAt?: string;
  rootFolderId: string;
  space: string;
  apiBaseUrl: string;
  authBaseUrl: string;
  uploadConcurrency: number;
}

export interface XunleiAuthFieldErrors {
  accessToken?: string;
  refreshToken?: string;
  general?: string;
}

export type XunleiConfigPayload = Record<string, string>;

export const XUNLEI_DEFAULTS = {
  clientId: 'Xp6vsxz_7IYVw2BB',
  clientSecret: 'Xp6vsy4tN9toTVdMSpomVdXpRmES',
  clientVersion: '8.31.0.9726',
  packageName: 'com.xunlei.downloadprovider',
} as const;

export const DEFAULT_XUNLEI_AUTH_VALUES: XunleiAuthValues = {
  authMode: 'refresh_token',
  accessToken: '',
  refreshToken: '',
  clientId: XUNLEI_DEFAULTS.clientId,
  clientSecret: XUNLEI_DEFAULTS.clientSecret,
  clientVersion: XUNLEI_DEFAULTS.clientVersion,
  packageName: XUNLEI_DEFAULTS.packageName,
  deviceId: '',
  captchaToken: '',
  rootFolderId: '',
  space: '',
  apiBaseUrl: '',
  authBaseUrl: '',
  uploadConcurrency: 3,
};

export function validateXunleiAuthValues(values: XunleiAuthValues): XunleiAuthFieldErrors {
  const errors: XunleiAuthFieldErrors = {};
  const access = values.accessToken.trim();
  const refresh = values.refreshToken.trim();

  if (!access && !refresh) {
    errors.general = '迅雷云盘至少需要 Refresh Token 或 Access Token';
  }
  return errors;
}

export function toXunleiConfigPayload(values: XunleiAuthValues): XunleiConfigPayload {
  const payload: XunleiConfigPayload = {};
  const put = (key: string, value: string, trim = true) => {
    const normalized = trim ? value.trim() : value;
    if (normalized) payload[key] = normalized;
  };

  put('refresh_token', values.refreshToken);
  put('access_token', values.accessToken);
  if (values.tokenExpiresAt !== undefined) payload.token_expires_at = values.tokenExpiresAt;
  put('client_id', values.clientId);
  put('client_secret', values.clientSecret, false);
  put('client_version', values.clientVersion);
  put('package_name', values.packageName);
  put('device_id', values.deviceId);
  put('user_id', values.userId ?? '');
  put('captcha_token', values.captchaToken);
  put('captcha_token_expires_at', values.captchaTokenExpiresAt ?? '');
  payload.root_folder_id = values.rootFolderId.trim();
  payload.space = values.space.trim();
  payload.api_base_url = values.apiBaseUrl.trim();
  payload.auth_base_url = values.authBaseUrl.trim();
  if (Number.isFinite(values.uploadConcurrency) && values.uploadConcurrency > 0) {
    payload.upload_concurrency = String(Math.trunc(values.uploadConcurrency));
  }
  return payload;
}

export interface XunleiAuthFieldsProps {
  values: XunleiAuthValues;
  onChange: (patch: Partial<XunleiAuthValues>) => void;
  errors?: XunleiAuthFieldErrors;
  disabled?: boolean;
  isEdit?: boolean;
  verifying?: boolean;
  onVerify?: (payload: XunleiConfigPayload) => void | Promise<void>;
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

export default function XunleiAuthFields({
  values,
  onChange,
  errors,
  disabled: inactive = false,
  isEdit = false,
  verifying = false,
  onVerify,
}: XunleiAuthFieldsProps): JSX.Element {
  const [checking, setChecking] = useState(false);
  const [verifyError, setVerifyError] = useState('');
  const disabled = inactive || verifying || checking;
  const validation = { ...validateXunleiAuthValues(values), ...(errors || {}) };
  const set = (patch: Partial<XunleiAuthValues>) => {
    setVerifyError('');
    onChange(patch);
  };
  const handleVerify = async () => {
    if (!onVerify || disabled || validation.general) return;
    setChecking(true);
    setVerifyError('');
    try {
      await onVerify(toXunleiConfigPayload(values));
    } catch (error) {
      setVerifyError(error instanceof Error ? error.message : '迅雷云盘验证失败');
    } finally {
      setChecking(false);
    }
  };

  return (
    <div style={SECTION_STYLE}>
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

      <Field label="认证方式" hint="Refresh Token 可长期自动续期；Access Token 过期后需重新填写">
        <RadioGroup
          type="button"
          value={values.authMode}
          disabled={disabled}
          onChange={(event) => set({ authMode: event.target.value as XunleiAuthMode })}
        >
          <Radio value="refresh_token">Refresh Token</Radio>
          <Radio value="access_token">Access Token</Radio>
        </RadioGroup>
      </Field>

      {values.authMode === 'refresh_token' ? (
        <Field
          label="Refresh Token"
          hint={isEdit ? '留空或保留 ******** 表示不修改已保存的凭据' : '从可信客户端或 OpenList 迅雷驱动导出'}
          error={validation.refreshToken}
        >
          <TextArea
            rows={3}
            value={values.refreshToken}
            disabled={disabled}
            placeholder="粘贴 refresh_token"
            onChange={(value) => set({ refreshToken: value, tokenExpiresAt: undefined })}
          />
        </Field>
      ) : (
        <Field
          label="Access Token"
          hint="仅用于短期验证；建议同时填写 Refresh Token，避免一小时后中断"
          error={validation.accessToken}
        >
          <TextArea
            rows={3}
            value={values.accessToken}
            disabled={disabled}
            placeholder="粘贴 access_token"
            onChange={(value) => set({ accessToken: value, tokenExpiresAt: undefined })}
          />
        </Field>
      )}

      {values.authMode === 'refresh_token' && (
        <Field label="Access Token（可选）" hint="填写后可跳过首次刷新请求">
          <TextArea
            rows={2}
            value={values.accessToken}
            disabled={disabled}
            placeholder="可选：粘贴 access_token"
            onChange={(value) => set({ accessToken: value, tokenExpiresAt: undefined })}
          />
        </Field>
      )}
      {values.authMode === 'access_token' && (
        <Field label="Refresh Token（可选）" hint="建议同时填写，Access Token 过期后可自动续期">
          <TextArea
            rows={2}
            value={values.refreshToken}
            disabled={disabled}
            placeholder="可选：粘贴 refresh_token"
            onChange={(value) => set({ refreshToken: value, tokenExpiresAt: undefined })}
          />
        </Field>
      )}

      {validation.general && <div style={ERROR_STYLE}>{validation.general}</div>}

      <Field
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
      </Field>

      <details>
        <summary style={{ cursor: 'pointer', fontSize: 'var(--fn-font-base)', fontWeight: 500 }}>
          高级参数（客户端指纹 / API 地址）
        </summary>
        <div style={{ ...SECTION_STYLE, marginTop: 12 }}>
          <div style={GRID_STYLE}>
            <Field label="Client ID">
              <Input
                value={values.clientId}
                disabled={disabled}
                onChange={(value) => set({ clientId: value })}
              />
            </Field>
            <Field label="Client Secret" hint="默认值来自迅雷 Android 客户端，通常无需修改">
              <Input
                mode="password"
                value={values.clientSecret}
                disabled={disabled}
                prefix={<IconKey />}
                onChange={(value) => set({ clientSecret: value })}
              />
            </Field>
            <Field label="Client Version">
              <Input
                value={values.clientVersion}
                disabled={disabled}
                onChange={(value) => set({ clientVersion: value })}
              />
            </Field>
            <Field label="Package Name">
              <Input
                value={values.packageName}
                disabled={disabled}
                onChange={(value) => set({ packageName: value })}
              />
            </Field>
          </div>

          <Field label="验证码 Token（可选）" hint="仅在接口返回验证码错误时使用；会自动持久化">
            <TextArea
              rows={2}
              value={values.captchaToken}
              disabled={disabled}
              onChange={(value) => set({ captchaToken: value })}
            />
          </Field>

          <div style={GRID_STYLE}>
            <Field label="根目录 ID（可选）" hint="留空表示迅雷云盘根目录">
              <Input
                value={values.rootFolderId}
                disabled={disabled}
                onChange={(value) => set({ rootFolderId: value })}
              />
            </Field>
            <Field label="Space（可选）" hint="迅雷设备空间标识，普通云盘留空">
              <Input value={values.space} disabled={disabled} onChange={(value) => set({ space: value })} />
            </Field>
            <Field label="上传并发" hint="分片上传并发数，默认 3">
              <InputNumber
                min={1}
                max={16}
                value={values.uploadConcurrency}
                disabled={disabled}
                onChange={(value) => set({ uploadConcurrency: typeof value === 'number' ? value : 3 })}
              />
            </Field>
          </div>

          <div style={GRID_STYLE}>
            <Field label="API Base URL（可选）" hint="默认 https://api-pan.xunlei.com/drive/v1">
              <Input
                value={values.apiBaseUrl}
                disabled={disabled}
                placeholder="默认官方地址"
                onChange={(value) => set({ apiBaseUrl: value })}
              />
            </Field>
            <Field label="Auth Base URL（可选）" hint="默认 https://xluser-ssl.xunlei.com/v1">
              <Input
                value={values.authBaseUrl}
                disabled={disabled}
                placeholder="默认官方地址"
                onChange={(value) => set({ authBaseUrl: value })}
              />
            </Field>
          </div>
        </div>
      </details>

      {onVerify && (
        <div>
          <Button
            theme="light"
            loading={verifying || checking}
            disabled={disabled || Boolean(validation.general)}
            onClick={() => void handleVerify()}
          >
            验证迅雷凭据
          </Button>
          <Text style={{ marginLeft: 8, color: 'var(--semi-color-text-2)' }}>
            验证会检查所选目录，续期成功后自动回填凭据
          </Text>
          {verifyError && <div style={ERROR_STYLE}>{verifyError}</div>}
        </div>
      )}
    </div>
  );
}
