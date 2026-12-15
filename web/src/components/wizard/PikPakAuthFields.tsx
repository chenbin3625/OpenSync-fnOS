import { Banner, Button, Input, InputNumber, Select, TabPane, Tabs, Typography } from '@douyinfe/semi-ui';
import { IconKey } from '@douyinfe/semi-icons';

const { Text } = Typography;

export type PikPakPlatform = 'web' | 'android' | 'pc';
export type PikPakAuthMode = 'token' | 'password';

export interface PikPakAuthState {
  authMode: PikPakAuthMode;
  platform: PikPakPlatform;
  refreshToken: string;
  accessToken: string;
  tokenExpiresAt: string;
  username: string;
  password: string;
  captchaToken: string;
  deviceId: string;
  rootFolderId: string;
  userAgent: string;
  uploadConcurrency: number;
}

export interface PikPakAuthFieldsProps {
  value: PikPakAuthState;
  onChange: (patch: Partial<PikPakAuthState>) => void;
  mode?: 'create' | 'edit';
  existingConfig?: Record<string, string>;
  disabled?: boolean;
  verifying?: boolean;
  onVerify?: () => void | Promise<void>;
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

const PLATFORM_OPTIONS = [
  { value: 'web', label: 'Web（默认）' },
  { value: 'android', label: 'Android' },
  { value: 'pc', label: 'PC' },
];

export function createDefaultPikPakAuthState(): PikPakAuthState {
  return {
    authMode: 'token',
    platform: 'web',
    refreshToken: '',
    accessToken: '',
    tokenExpiresAt: '',
    username: '',
    password: '',
    captchaToken: '',
    deviceId: '',
    rootFolderId: '',
    userAgent: '',
    uploadConcurrency: 4,
  };
}

function isMasked(value: string | undefined): boolean {
  const trimmed = (value ?? '').trim();
  return trimmed === '********' || trimmed === '******' || trimmed === '[REDACTED]';
}

function normalizedConcurrency(value: number): number {
  return Math.min(16, Math.max(1, Math.round(Number(value) || 4)));
}

export function validatePikPakAuthState(
  state: PikPakAuthState,
  mode: 'create' | 'edit' = 'create',
  existingConfig: Record<string, string> = {},
): string | null {
  const hasRefresh = Boolean(state.refreshToken.trim()) && !isMasked(state.refreshToken);
  const hasAccess = Boolean(state.accessToken.trim()) && !isMasked(state.accessToken);
  const existingHasRefresh = Boolean((existingConfig.refresh_token ?? '').trim());
  const existingHasAccess = Boolean((existingConfig.access_token ?? '').trim());
  const existingHasPassword = Boolean((existingConfig.password ?? '').trim());

  if (state.authMode === 'token') {
    if (!hasRefresh && !hasAccess && !(mode === 'edit' && (existingHasRefresh || existingHasAccess))) {
      return '请填写 PikPak Refresh Token；也可填写 Access Token 临时接入';
    }
  } else {
    if (!state.username.trim()) {
      return '请填写 PikPak 用户名（手机号或邮箱）';
    }
    if (!state.password.trim() && !(mode === 'edit' && existingHasPassword)) {
      return '请填写 PikPak 密码';
    }
  }
  if (state.deviceId.trim() && state.deviceId.trim().length !== 32) {
    return 'PikPak device_id 必须是 32 个字符';
  }
  if (state.rootFolderId.trim() && /[/\\\u0000]/.test(state.rootFolderId.trim())) {
    return 'PikPak 根目录 ID 不能包含斜杠或空字符';
  }
  return null;
}

export function buildPikPakConfig(
  state: PikPakAuthState,
  mode: 'create' | 'edit' = 'create',
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  const validationError = validatePikPakAuthState(state, mode, existingConfig);
  if (validationError) {
    return { error: validationError };
  }

  const config: Record<string, string> = {
    platform: state.platform,
    upload_concurrency: String(normalizedConcurrency(state.uploadConcurrency)),
  };
  const put = (key: string, value: string) => {
    const trimmed = value.trim();
    if (!trimmed || isMasked(trimmed)) {
      return;
    }
    config[key] = key === 'password' ? value : trimmed;
  };

  put('refresh_token', state.refreshToken);
  put('access_token', state.accessToken);
  if (state.authMode === 'password') {
    put('username', state.username);
    put('password', state.password);
  }
  put('token_expires_at', state.tokenExpiresAt);
  put('captcha_token', state.captchaToken);
  put('device_id', state.deviceId);
  put('root_folder_id', state.rootFolderId);
  put('user_agent', state.userAgent);
  return { config };
}

export default function PikPakAuthFields({
  value,
  onChange,
  mode = 'create',
  existingConfig = {},
  disabled = false,
  verifying = false,
  onVerify,
}: PikPakAuthFieldsProps): JSX.Element {
  const passwordPlaceholder =
    mode === 'edit' && existingConfig.password ? '已保存，留空保持不变' : 'PikPak 登录密码';
  const refreshPlaceholder =
    mode === 'edit' && existingConfig.refresh_token ? '已保存，留空保持 Refresh Token' : '推荐填写 Refresh Token';

  return (
    <div style={SECTION_STYLE}>
      <Banner
        type="info"
        closeIcon={null}
        description="优先使用 Refresh Token 可绕开登录验证码；用户名密码模式在触发风控时需要在 captcha_token 中填入人工验证结果。"
      />
      <Tabs activeKey={value.authMode} onChange={(key) => onChange({ authMode: key as PikPakAuthMode })}>
        <TabPane tab="Refresh Token（推荐）" itemKey="token">
          <div style={SECTION_STYLE}>
            <div style={FIELD_STYLE}>
              <Text style={LABEL_STYLE}>
                <IconKey /> Refresh Token
              </Text>
              <Input
                mode="password"
                value={value.refreshToken}
                disabled={disabled}
                placeholder={refreshPlaceholder}
                onChange={(refreshToken) => onChange({ refreshToken })}
              />
              <Text style={HINT_STYLE}>Refresh Token 会自动续期并持久化；不会写入日志。</Text>
            </div>
            <div style={FIELD_STYLE}>
              <Text style={LABEL_STYLE}>Access Token（可选）</Text>
              <Input
                mode="password"
                value={value.accessToken}
                disabled={disabled}
                placeholder="没有 Refresh Token 时可临时填写"
                onChange={(accessToken) => onChange({ accessToken })}
              />
            </div>
          </div>
        </TabPane>
        <TabPane tab="用户名 / 密码" itemKey="password">
          <div style={SECTION_STYLE}>
            <div style={FIELD_STYLE}>
              <Text style={LABEL_STYLE}>用户名</Text>
              <Input
                value={value.username}
                disabled={disabled}
                placeholder="手机号或邮箱"
                onChange={(username) => onChange({ username })}
              />
            </div>
            <div style={FIELD_STYLE}>
              <Text style={LABEL_STYLE}>密码</Text>
              <Input
                mode="password"
                value={value.password}
                disabled={disabled}
                placeholder={passwordPlaceholder}
                onChange={(password) => onChange({ password })}
              />
            </div>
          </div>
        </TabPane>
      </Tabs>

      <div style={FIELD_STYLE}>
        <Text style={LABEL_STYLE}>Captcha Token（可选）</Text>
        <Input
          value={value.captchaToken}
          disabled={disabled}
          placeholder="触发人工验证时填写，或粘贴验证码接口返回的 token"
          onChange={(captchaToken) => onChange({ captchaToken })}
        />
        <Text style={HINT_STYLE}>仅用于登录/风控验证，不需要填写账号密码。</Text>
      </div>

      <div style={FIELD_STYLE}>
        <Text style={LABEL_STYLE}>客户端平台</Text>
        <Select
          value={value.platform}
          disabled={disabled}
          optionList={PLATFORM_OPTIONS}
          onChange={(platform) => onChange({ platform: String(platform) as PikPakPlatform })}
        />
      </div>

      <div style={FIELD_STYLE}>
        <Text style={LABEL_STYLE}>Device ID（可选）</Text>
        <Input
          value={value.deviceId}
          disabled={disabled}
          placeholder="32 个字符；留空自动生成并持久化"
          onChange={(deviceId) => onChange({ deviceId })}
        />
      </div>

      <div style={FIELD_STYLE}>
        <Text style={LABEL_STYLE}>根目录 ID（可选）</Text>
        <Input
          value={value.rootFolderId}
          disabled={disabled}
          placeholder="留空使用 PikPak 网盘根目录"
          onChange={(rootFolderId) => onChange({ rootFolderId })}
        />
      </div>

      <div style={FIELD_STYLE}>
        <Text style={LABEL_STYLE}>上传并发</Text>
        <InputNumber
          min={1}
          max={16}
          value={value.uploadConcurrency}
          disabled={disabled}
          onChange={(next) => onChange({ uploadConcurrency: normalizedConcurrency(Number(next) || 4) })}
        />
        <Text style={HINT_STYLE}>仅影响 OSS 分片上传并发，默认 4；API 请求仍由 AdaptivePacer 限频。</Text>
      </div>

      <div style={FIELD_STYLE}>
        <Text style={LABEL_STYLE}>User-Agent（可选）</Text>
        <Input
          value={value.userAgent}
          disabled={disabled}
          placeholder="留空使用所选平台默认 UA"
          onChange={(userAgent) => onChange({ userAgent })}
        />
      </div>

      {onVerify ? (
        <Button theme="solid" type="primary" loading={verifying} disabled={disabled || verifying} onClick={() => void onVerify()}>
          测试连接
        </Button>
      ) : null}
    </div>
  );
}

