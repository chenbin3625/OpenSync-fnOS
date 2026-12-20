import { Banner, Button, Input, InputNumber, Select, TabPane, Tabs } from '@douyinfe/semi-ui';
import { IconKey } from '@douyinfe/semi-icons';
import { AuthField, AuthSection } from './shared/AuthFormPrimitives';
import {
  buildPikPakConfig,
  createDefaultPikPakAuthState,
  normalizedPikPakConcurrency,
  type PikPakAuthMode,
  type PikPakAuthState,
  type PikPakPlatform,
} from './providers/extraDriverConfigs';

export {
  buildPikPakConfig,
  createDefaultPikPakAuthState,
  type PikPakAuthMode,
  type PikPakAuthState,
  type PikPakPlatform,
};

export interface PikPakAuthFieldsProps {
  value: PikPakAuthState;
  onChange: (patch: Partial<PikPakAuthState>) => void;
  mode?: 'create' | 'edit';
  existingConfig?: Record<string, string>;
  disabled?: boolean;
  verifying?: boolean;
  onVerify?: () => void | Promise<void>;
}

const PLATFORM_OPTIONS = [
  { value: 'web', label: 'Web（默认）' },
  { value: 'android', label: 'Android' },
  { value: 'pc', label: 'PC' },
];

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
    <AuthSection>
      <Banner
        type="info"
        closeIcon={null}
        description="优先使用 Refresh Token 可绕开登录验证码；用户名密码模式在触发风控时需要在 captcha_token 中填入人工验证结果。"
      />
      <Tabs activeKey={value.authMode} onChange={(key) => onChange({ authMode: key as PikPakAuthMode })}>
        <TabPane tab="Refresh Token（推荐）" itemKey="token">
          <AuthSection>
            <AuthField
              label={
                <>
                  <IconKey /> Refresh Token
                </>
              }
              hint="Refresh Token 会自动续期并持久化；不会写入日志。"
            >
              <Input
                mode="password"
                value={value.refreshToken}
                disabled={disabled}
                placeholder={refreshPlaceholder}
                onChange={(refreshToken) => onChange({ refreshToken })}
              />
            </AuthField>
            <AuthField label="Access Token（可选）">
              <Input
                mode="password"
                value={value.accessToken}
                disabled={disabled}
                placeholder="没有 Refresh Token 时可临时填写"
                onChange={(accessToken) => onChange({ accessToken })}
              />
            </AuthField>
          </AuthSection>
        </TabPane>
        <TabPane tab="用户名 / 密码" itemKey="password">
          <AuthSection>
            <AuthField label="用户名">
              <Input
                value={value.username}
                disabled={disabled}
                placeholder="手机号或邮箱"
                onChange={(username) => onChange({ username })}
              />
            </AuthField>
            <AuthField label="密码">
              <Input
                mode="password"
                value={value.password}
                disabled={disabled}
                placeholder={passwordPlaceholder}
                onChange={(password) => onChange({ password })}
              />
            </AuthField>
          </AuthSection>
        </TabPane>
      </Tabs>

      <AuthField label="Captcha Token（可选）" hint="仅用于登录/风控验证，不需要填写账号密码。">
        <Input
          value={value.captchaToken}
          disabled={disabled}
          placeholder="触发人工验证时填写，或粘贴验证码接口返回的 token"
          onChange={(captchaToken) => onChange({ captchaToken })}
        />
      </AuthField>

      <AuthField label="客户端平台">
        <Select
          value={value.platform}
          disabled={disabled}
          optionList={PLATFORM_OPTIONS}
          onChange={(platform) => onChange({ platform: String(platform) as PikPakPlatform })}
        />
      </AuthField>

      <AuthField label="Device ID（可选）">
        <Input
          value={value.deviceId}
          disabled={disabled}
          placeholder="32 个字符；留空自动生成并持久化"
          onChange={(deviceId) => onChange({ deviceId })}
        />
      </AuthField>

      <AuthField label="根目录 ID（可选）">
        <Input
          value={value.rootFolderId}
          disabled={disabled}
          placeholder="留空使用 PikPak 网盘根目录"
          onChange={(rootFolderId) => onChange({ rootFolderId })}
        />
      </AuthField>

      <AuthField label="上传并发" hint="仅影响 OSS 分片上传并发，默认 4；API 请求仍由 AdaptivePacer 限频。">
        <InputNumber
          min={1}
          max={16}
          value={value.uploadConcurrency}
          disabled={disabled}
          onChange={(next) => onChange({ uploadConcurrency: normalizedPikPakConcurrency(Number(next) || 4) })}
        />
      </AuthField>

      <AuthField label="User-Agent（可选）">
        <Input
          value={value.userAgent}
          disabled={disabled}
          placeholder="留空使用所选平台默认 UA"
          onChange={(userAgent) => onChange({ userAgent })}
        />
      </AuthField>

      {onVerify ? (
        <Button theme="solid" type="primary" loading={verifying} disabled={disabled || verifying} onClick={() => void onVerify()}>
          测试连接
        </Button>
      ) : null}
    </AuthSection>
  );
}
