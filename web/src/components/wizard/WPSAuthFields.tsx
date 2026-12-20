import { useEffect, useMemo, useRef, useState } from 'react';
import { Banner, Button, Input, Radio, RadioGroup, Space, Tag, TextArea, Typography } from '@douyinfe/semi-ui';
import { IconCheckCircleStroked, IconRefresh } from '@douyinfe/semi-icons';
import { AuthField, AuthSection, AUTH_FIELD_STYLE } from './shared/AuthFormPrimitives';
import { isMaskedSecret } from './shared/credentialUtils';
import {
  buildWPSConfig,
  DEFAULT_WPS_AUTH_STATE,
  normalizeWPSCookie,
  validateWPSAuthState,
  type WPSAuthState,
  type WPSMode,
} from './providers/extraDriverConfigs';

export {
  buildWPSConfig,
  DEFAULT_WPS_AUTH_STATE,
  type WPSAuthState,
  type WPSMode,
};

const { Text } = Typography;

export interface WPSVerifyGroup {
  id: string;
  name: string;
}

export interface WPSVerifyResult {
  valid: boolean;
  mode?: string;
  personal?: boolean;
  company_id?: number;
  user_id?: number;
  is_company_account?: boolean;
  is_plus?: boolean;
  groups?: WPSVerifyGroup[];
}

export interface WPSAuthFieldsProps {
  state: WPSAuthState;
  onChange: (patch: Partial<WPSAuthState>) => void;
  isEdit?: boolean;
  maskedCookie?: boolean;
  disabled?: boolean;
  onVerify?: (state: WPSAuthState) => Promise<WPSVerifyResult>;
}

/** Keeps cookie names for diagnostics while hiding every value. */
function maskWPSCookie(raw: string): string {
  const normalized = normalizeWPSCookie(raw);
  if (!normalized) return '';
  const names = normalized
    .split(';')
    .map((part) => part.split('=')[0]?.trim())
    .filter((name): name is string => Boolean(name));
  return names.length > 0 ? names.map((name) => `${name}=****`).join('; ') : '****';
}

function isWPSCookieExpired(expiresAt: string): boolean {
  const parsed = Date.parse(expiresAt);
  return Number.isFinite(parsed) && parsed <= Date.now();
}

function isWPSCookieExpiringSoon(expiresAt: string, days = 3): boolean {
  const parsed = Date.parse(expiresAt);
  return Number.isFinite(parsed) && parsed > Date.now() && parsed - Date.now() <= days * 24 * 60 * 60 * 1000;
}

export default function WPSAuthFields({
  state,
  onChange,
  isEdit = false,
  maskedCookie = false,
  disabled = false,
  onVerify,
}: WPSAuthFieldsProps): JSX.Element {
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<WPSVerifyResult | null>(null);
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

  const validationError = useMemo(
    () => validateWPSAuthState(state, { isEdit, maskedCookie }),
    [state, isEdit, maskedCookie],
  );
  const normalizedPreview = useMemo(() => normalizeWPSCookie(state.cookie), [state.cookie]);
  const expired = isWPSCookieExpired(state.cookieExpiresAt);
  const expiringSoon = isWPSCookieExpiringSoon(state.cookieExpiresAt);
  const usesStoredCookie =
    isEdit && maskedCookie && isMaskedSecret(state.cookie, { treatEmptyAsMasked: true });

  const handleVerify = async () => {
    if (!onVerify) return;
    if (usesStoredCookie) {
      setVerifyResult(null);
      setVerifyError('已保存的 Cookie 已脱敏，验证时请重新粘贴完整 Cookie');
      return;
    }
    const error = validateWPSAuthState(state, { isEdit, maskedCookie });
    if (error) {
      setVerifyError(error);
      setVerifyResult(null);
      return;
    }
    const gen = ++verifyGenRef.current;
    setVerifying(true);
    setVerifyError('');
    try {
      const result = await onVerify(state);
      if (mountedRef.current && gen === verifyGenRef.current) {
        setVerifyResult(result);
      }
    } catch (error) {
      if (mountedRef.current && gen === verifyGenRef.current) {
        setVerifyResult(null);
        setVerifyError(error instanceof Error ? error.message : 'WPS Cookie 验证失败');
      }
    } finally {
      if (mountedRef.current && gen === verifyGenRef.current) {
        setVerifying(false);
      }
    }
  };

  return (
    <AuthSection>
      {expired ? (
        <Banner type="danger" closeIcon={null} description="填写的 WPS Cookie 过期时间已到，请重新获取 Cookie。" />
      ) : null}
      {!expired && expiringSoon ? (
        <Banner type="warning" closeIcon={null} description="WPS Cookie 即将过期，建议重新复制 Cookie。" />
      ) : null}

      <AuthField
        label="浏览器 Cookie"
        hint={
          <>
            <div>Cookie 只用于本机请求 WPS 网页协议，不会写入日志。个人版与企业版共用该字段，模式可自动识别。</div>
            {normalizedPreview && !isMaskedSecret(normalizedPreview, { treatEmptyAsMasked: true }) ? (
              <Text size="small" type="tertiary" code>
                脱敏预览：{maskWPSCookie(normalizedPreview)}
              </Text>
            ) : null}
          </>
        }
      >
        <TextArea
          value={state.cookie}
          disabled={disabled || verifying}
          autosize={{ minRows: 3, maxRows: 6 }}
          placeholder={
            usesStoredCookie
              ? '已保存 Cookie，留空保持不变；如需更新请粘贴新的 wps_sid=...'
              : '粘贴 wps_sid=...，或从开发者工具复制整段 Cookie；也支持粘贴 Copy as cURL 中的 Cookie 行'
          }
          onChange={(value) => {
            verifyGenRef.current += 1;
            setVerifying(false);
            setVerifyResult(null);
            setVerifyError('');
            onChange({ cookie: value });
          }}
        />
      </AuthField>

      <AuthField
        label="账号模式"
        hint="自动模式会调用 WPS 登录状态接口判断个人/企业空间；企业账号需要当前账号已加入企业空间。"
      >
        <RadioGroup
          type="button"
          value={state.mode}
          disabled={disabled || verifying}
          onChange={(event) => {
            verifyGenRef.current += 1;
            setVerifying(false);
            setVerifyResult(null);
            onChange({ mode: event.target.value as WPSMode });
          }}
        >
          <Radio value="auto">自动识别</Radio>
          <Radio value="personal">个人版</Radio>
          <Radio value="business">企业版（WPS 365）</Radio>
        </RadioGroup>
      </AuthField>

      <AuthField label="User-Agent（可选）" hint="仅当 WPS 对默认 UA 返回风控异常时再填写与浏览器一致的 UA。">
        <Input
          value={state.userAgent}
          disabled={disabled || verifying}
          placeholder="留空使用内置 Chrome UA"
          onChange={(value) => {
            verifyGenRef.current += 1;
            setVerifying(false);
            setVerifyError('');
            setVerifyResult(null);
            onChange({ userAgent: value });
          }}
        />
      </AuthField>

      <AuthField
        label="Cookie 过期时间（可选）"
        hint="WPS 的 Cookie 本身不携带可解析的过期时间，此项用于本面板提醒；不填写不会影响同步。"
      >
        <Input
          value={state.cookieExpiresAt}
          disabled={disabled}
          placeholder="2026-01-01T00:00:00Z"
          onChange={(value) => onChange({ cookieExpiresAt: value })}
        />
      </AuthField>

      {validationError ? <Text type="danger">{validationError}</Text> : null}

      {onVerify ? (
        <Space>
          <Button
            theme="light"
            icon={verifying ? <IconRefresh /> : <IconCheckCircleStroked />}
            loading={verifying}
            disabled={disabled || usesStoredCookie || Boolean(validationError)}
            onClick={() => void handleVerify()}
          >
            验证 Cookie
          </Button>
          {verifyError ? <Text type="danger">{verifyError}</Text> : null}
        </Space>
      ) : null}

      {verifyResult ? (
        <div style={AUTH_FIELD_STYLE}>
          <Space wrap>
            <Tag color="green">Cookie 有效</Tag>
            <Tag color={verifyResult.personal ? 'blue' : 'violet'}>
              {verifyResult.personal ? '个人版' : '企业版'}
            </Tag>
            {verifyResult.company_id ? <Tag color="cyan">企业 ID {verifyResult.company_id}</Tag> : null}
            {verifyResult.user_id ? <Tag color="grey">用户 ID {verifyResult.user_id}</Tag> : null}
            {verifyResult.is_plus ? <Tag color="amber">会员账号</Tag> : null}
          </Space>
          {verifyResult.groups && verifyResult.groups.length > 0 ? (
            <Space wrap>
              {verifyResult.groups.map((group) => (
                <Tag key={group.id} color="light-blue">
                  {group.name}
                </Tag>
              ))}
            </Space>
          ) : (
            <Text type="tertiary">已认证，但账号下暂无可列出的空间。</Text>
          )}
        </div>
      ) : null}
    </AuthSection>
  );
}
