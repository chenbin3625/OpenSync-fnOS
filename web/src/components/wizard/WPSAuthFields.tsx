import { useMemo, useState } from 'react';
import { Banner, Button, Input, Radio, RadioGroup, Space, Tag, TextArea, Typography } from '@douyinfe/semi-ui';
import { IconCheckCircleStroked, IconRefresh } from '@douyinfe/semi-icons';

const { Text } = Typography;

export type WPSMode = 'auto' | 'personal' | 'business';

export interface WPSAuthState {
  cookie: string;
  mode: WPSMode;
  userAgent: string;
  cookieExpiresAt: string;
}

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
  authExpired?: boolean;
  disabled?: boolean;
  proxyUrl?: string;
  onVerify?: (state: WPSAuthState) => Promise<WPSVerifyResult>;
}

export const DEFAULT_WPS_AUTH_STATE: WPSAuthState = {
  cookie: '',
  mode: 'auto',
  userAgent: '',
  cookieExpiresAt: '',
};

const MASKED_COOKIE_VALUES = new Set(['', '********', '******', '[REDACTED]']);

function isMaskedCookieValue(raw: string | undefined): boolean {
  const value = (raw ?? '').trim();
  return MASKED_COOKIE_VALUES.has(value.toUpperCase()) || /^\*+$/u.test(value);
}

/** Accepts a raw Cookie header, a `Cookie:` line, or a bare wps_sid value. */
export function normalizeWPSCookie(raw: string): string {
  let value = raw.trim();
  if ((value.startsWith('"') && value.endsWith('"')) || (value.startsWith("'") && value.endsWith("'"))) {
    value = value.slice(1, -1).trim();
  }
  const header = /(?:^|(['"]))cookie:\s*/iu.exec(value);
  if (header) {
    value = value.slice(header.index + header[0].length).split(/[\r\n]/u, 1)[0] ?? '';
    if (header[1]) value = value.split(header[1], 1)[0] ?? '';
    value = value.trim();
  }
  if (isMaskedCookieValue(value)) return '';
  if (!/[=;\s]/u.test(value)) {
    value = `wps_sid=${value}`;
  }
  return value
    .split(/[;\r\n]/u)
    .map((part) => part.trim())
    .filter(Boolean)
    .join('; ');
}

/** Keeps cookie names for diagnostics while hiding every value. */
export function maskWPSCookie(raw: string): string {
  const normalized = normalizeWPSCookie(raw);
  if (!normalized) return '';
  const names = normalized
    .split(';')
    .map((part) => part.split('=')[0]?.trim())
    .filter((name): name is string => Boolean(name));
  return names.length > 0 ? names.map((name) => `${name}=****`).join('; ') : '****';
}

export function validateWPSAuthState(
  state: WPSAuthState,
  options: { isEdit?: boolean; maskedCookie?: boolean } = {},
): string | null {
  const cookie = state.cookie.trim();
  const keepExisting = Boolean(options.isEdit && options.maskedCookie && isMaskedCookieValue(cookie));
  if (!keepExisting) {
    const normalized = normalizeWPSCookie(cookie);
    const sid = normalized.split('; ').find((part) => part.startsWith('wps_sid='));
    if (isMaskedCookieValue(sid?.slice('wps_sid='.length).trim().replace(/^"(.*)"$/u, '$1'))) {
      return '请粘贴包含有效 wps_sid 的 WPS 浏览器 Cookie';
    }
  }
  if (!['auto', 'personal', 'business'].includes(state.mode)) {
    return '请选择 WPS 账号模式';
  }
  if (state.cookieExpiresAt.trim() && Number.isNaN(Date.parse(state.cookieExpiresAt))) {
    return 'Cookie 过期时间格式不正确（建议 ISO 8601，如 2026-01-01T00:00:00Z）';
  }
  return null;
}

export function buildWPSConfig(
  state: WPSAuthState,
  options: { isEdit?: boolean; maskedCookie?: boolean; existingConfig?: Record<string, string> } = {},
): { config: Record<string, string> } | { error: string } {
  const error = validateWPSAuthState(state, options);
  if (error) return { error };
  const config: Record<string, string> = { mode: state.mode };
  const cookie = state.cookie.trim();
  if (!(options.isEdit && options.maskedCookie && isMaskedCookieValue(cookie))) {
    config.cookie = normalizeWPSCookie(cookie);
  }
  const userAgent = state.userAgent.trim();
  if (userAgent || options.existingConfig?.user_agent) config.user_agent = userAgent;
  const expiresAt = state.cookieExpiresAt.trim();
  if (expiresAt || options.existingConfig?.cookie_expires_at) {
    config.cookie_expires_at = expiresAt ? new Date(expiresAt).toISOString() : '';
  }
  return { config };
}

export function isWPSCookieExpired(expiresAt: string): boolean {
  const parsed = Date.parse(expiresAt);
  return Number.isFinite(parsed) && parsed <= Date.now();
}

export function isWPSCookieExpiringSoon(expiresAt: string, days = 3): boolean {
  const parsed = Date.parse(expiresAt);
  return Number.isFinite(parsed) && parsed > Date.now() && parsed - Date.now() <= days * 24 * 60 * 60 * 1000;
}

const sectionStyle: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 12,
};

const fieldStyle: React.CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  gap: 5,
};

const labelStyle: React.CSSProperties = {
  fontSize: 'var(--fn-font-base)',
  fontWeight: 500,
  color: 'var(--semi-color-text-0)',
};

const hintStyle: React.CSSProperties = {
  fontSize: 'var(--fn-font-xs)',
  color: 'var(--semi-color-text-2)',
  lineHeight: 1.5,
};

export default function WPSAuthFields({
  state,
  onChange,
  isEdit = false,
  maskedCookie = false,
  authExpired = false,
  disabled = false,
  onVerify,
}: WPSAuthFieldsProps): JSX.Element {
  const [verifying, setVerifying] = useState(false);
  const [verifyResult, setVerifyResult] = useState<WPSVerifyResult | null>(null);
  const [verifyError, setVerifyError] = useState('');

  const validationError = useMemo(
    () => validateWPSAuthState(state, { isEdit, maskedCookie }),
    [state, isEdit, maskedCookie],
  );
  const normalizedPreview = useMemo(() => normalizeWPSCookie(state.cookie), [state.cookie]);
  const expired = isWPSCookieExpired(state.cookieExpiresAt);
  const expiringSoon = isWPSCookieExpiringSoon(state.cookieExpiresAt);
  const usesStoredCookie = isEdit && maskedCookie && isMaskedCookieValue(state.cookie);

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
    setVerifying(true);
    setVerifyError('');
    try {
      const result = await onVerify(state);
      setVerifyResult(result);
    } catch (error) {
      setVerifyResult(null);
      setVerifyError(error instanceof Error ? error.message : 'WPS Cookie 验证失败');
    } finally {
      setVerifying(false);
    }
  };

  return (
    <div style={sectionStyle}>
      {authExpired ? (
        <Banner
          type="danger"
          closeIcon={null}
          description="WPS Cookie 已失效（HTTP 401）。请重新登录 WPS 网页版，复制新的 Cookie 后替换。"
        />
      ) : null}
      {expired ? (
        <Banner type="danger" closeIcon={null} description="填写的 WPS Cookie 过期时间已到，请重新获取 Cookie。" />
      ) : null}
      {!expired && expiringSoon ? (
        <Banner type="warning" closeIcon={null} description="WPS Cookie 即将过期，建议重新复制 Cookie。" />
      ) : null}

      <div style={fieldStyle}>
        <div style={labelStyle}>浏览器 Cookie</div>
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
            setVerifyResult(null);
            setVerifyError('');
            onChange({ cookie: value });
          }}
        />
        <div style={hintStyle}>
          Cookie 只用于本机请求 WPS 网页协议，不会写入日志。个人版与企业版共用该字段，模式可自动识别。
        </div>
        {normalizedPreview && !isMaskedCookieValue(normalizedPreview) ? (
          <Text size="small" type="tertiary" code>
            脱敏预览：{maskWPSCookie(normalizedPreview)}
          </Text>
        ) : null}
      </div>

      <div style={fieldStyle}>
        <div style={labelStyle}>账号模式</div>
        <RadioGroup
          type="button"
          value={state.mode}
          disabled={disabled || verifying}
          onChange={(event) => {
            setVerifyResult(null);
            onChange({ mode: event.target.value as WPSMode });
          }}
        >
          <Radio value="auto">自动识别</Radio>
          <Radio value="personal">个人版</Radio>
          <Radio value="business">企业版（WPS 365）</Radio>
        </RadioGroup>
        <div style={hintStyle}>
          自动模式会调用 WPS 登录状态接口判断个人/企业空间；企业账号需要当前账号已加入企业空间。
        </div>
      </div>

      <div style={fieldStyle}>
        <div style={labelStyle}>User-Agent（可选）</div>
        <Input
          value={state.userAgent}
          disabled={disabled || verifying}
          placeholder="留空使用内置 Chrome UA"
          onChange={(value) => {
            setVerifyError('');
            setVerifyResult(null);
            onChange({ userAgent: value });
          }}
        />
        <div style={hintStyle}>仅当 WPS 对默认 UA 返回风控异常时再填写与浏览器一致的 UA。</div>
      </div>

      <div style={fieldStyle}>
        <div style={labelStyle}>Cookie 过期时间（可选）</div>
        <Input
          value={state.cookieExpiresAt}
          disabled={disabled}
          placeholder="2026-01-01T00:00:00Z"
          onChange={(value) => onChange({ cookieExpiresAt: value })}
        />
        <div style={hintStyle}>
          WPS 的 Cookie 本身不携带可解析的过期时间，此项用于本面板提醒；不填写不会影响同步。
        </div>
      </div>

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
        <div style={fieldStyle}>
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
    </div>
  );
}
