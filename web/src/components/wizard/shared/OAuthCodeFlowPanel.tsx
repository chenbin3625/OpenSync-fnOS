import { useMemo, type ReactNode } from 'react';
import { Banner, Button, Input, Space, Tag, Typography } from '@douyinfe/semi-ui';
import {
  IconCopy,
  IconExternalOpen,
  IconLink,
  IconRefresh,
  IconTickCircle,
} from '@douyinfe/semi-icons';
import { copyText } from '../../../lib/clipboard';
import { openExternalUrl } from '../../../lib/fnosSdk';
import { notify } from '../../../lib/notify';
import { AuthField, AuthSection, AUTH_HINT_STYLE } from './AuthFormPrimitives';
import { extractOAuthCode } from './credentialUtils';
import type { OAuthStartSession } from './useOAuthCodeFlow';

const { Text } = Typography;

export interface OAuthCodeFlowPanelProps {
  banner?: ReactNode;
  bannerType?: 'info' | 'warning';
  redirectUri?: string;
  redirectUriPlaceholder?: string;
  redirectUriHint?: ReactNode;
  onRedirectUriChange?: (value: string) => void;
  session: OAuthStartSession | null;
  starting: boolean;
  startDisabled?: boolean;
  exchanging: boolean;
  callbackInput: string;
  onCallbackInputChange: (value: string) => void;
  callbackPlaceholder?: string;
  callbackLabel?: string;
  alwaysShowCallback?: boolean;
  callbackRedirectDisplay?: string;
  callbackHint?: ReactNode;
  authorized: boolean;
  authorizedLabel?: string;
  expiry?: string;
  startLabel: string;
  restartLabel?: string;
  openLabel?: string;
  copyLabel?: string;
  copySuccessMessage?: string;
  extraTags?: ReactNode;
  headerSlot?: ReactNode;
  onStart: () => void;
  onExchange: () => void;
}

export default function OAuthCodeFlowPanel({
  banner,
  bannerType = 'info',
  redirectUri,
  redirectUriPlaceholder = 'oob（授权页直接显示 code），或应用后台配置的回调 URL',
  redirectUriHint = '默认使用 oob：授权页会直接显示授权码，粘贴到下方即可。若应用后台要求固定回调地址，请填写该地址。',
  onRedirectUriChange,
  session,
  starting,
  startDisabled = false,
  exchanging,
  callbackInput,
  onCallbackInputChange,
  callbackPlaceholder = '授权码，或 https://.../?code=...&state=...',
  callbackLabel = '粘贴授权码或回调 URL',
  alwaysShowCallback = false,
  callbackRedirectDisplay,
  callbackHint,
  authorized,
  authorizedLabel = 'Token 已换取并自动填入',
  expiry,
  startLabel,
  restartLabel = '重新生成授权链接',
  openLabel = '打开授权页',
  copyLabel = '复制链接',
  copySuccessMessage = '授权链接已复制',
  extraTags,
  headerSlot,
  onStart,
  onExchange,
}: OAuthCodeFlowPanelProps): JSX.Element {
  const parsedCode = useMemo(() => extractOAuthCode(callbackInput), [callbackInput]);
  const shownRedirectUri = callbackRedirectDisplay ?? session?.redirect_uri;

  const handleCopy = async () => {
    if (!session?.auth_url) return;
    const ok = await copyText(session.auth_url);
    if (ok) {
      notify.success(copySuccessMessage);
    } else {
      notify.warning('复制失败，请手动选中授权链接复制');
    }
  };

  return (
    <AuthSection style={{ paddingTop: 10 }}>
      {headerSlot}
      {banner && <Banner type={bannerType} fullMode={false} bordered closeIcon={null} description={banner} />}

      {onRedirectUriChange !== undefined && (
        <AuthField label="回调地址 (redirect_uri)" hint={redirectUriHint}>
          <Input
            className="cs-mono"
            value={redirectUri ?? ''}
            onChange={onRedirectUriChange}
            placeholder={redirectUriPlaceholder}
          />
        </AuthField>
      )}

      <Space wrap spacing={8}>
        <Button
          size="small"
          type={session?.auth_url ? 'tertiary' : 'primary'}
          theme={session?.auth_url ? 'light' : 'solid'}
          icon={session?.auth_url ? <IconRefresh /> : <IconLink />}
          loading={starting}
          disabled={starting || startDisabled}
          onClick={onStart}
        >
          {session?.auth_url ? restartLabel : startLabel}
        </Button>
        {session?.auth_url && (
          <>
            <Button
              size="small"
              type="primary"
              theme="solid"
              icon={<IconExternalOpen />}
              onClick={() => void openExternalUrl(session.auth_url)}
            >
              {openLabel}
            </Button>
            <Button
              size="small"
              theme="light"
              type="tertiary"
              icon={<IconCopy />}
              onClick={() => void handleCopy()}
            >
              {copyLabel}
            </Button>
          </>
        )}
      </Space>

      {(alwaysShowCallback || Boolean(session)) && (
        <>
          {(shownRedirectUri || callbackHint) && (
            <span style={AUTH_HINT_STYLE}>
              {shownRedirectUri && (
                <>
                  回调地址：<Text code size="small">{shownRedirectUri}</Text>
                </>
              )}
              {callbackHint ??
                '（授权后浏览器提示无法连接属正常现象，复制地址栏完整 URL 粘贴到下方）'}
            </span>
          )}
          <AuthField label={callbackLabel}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
              <Input
                style={{ flex: 1 }}
                className="cs-mono"
                value={callbackInput}
                onChange={onCallbackInputChange}
                placeholder={callbackPlaceholder}
              />
              <Button
                type="primary"
                theme="solid"
                loading={exchanging}
                disabled={exchanging || !session?.session_id || !callbackInput.trim()}
                onClick={onExchange}
              >
                换取 Token
              </Button>
            </div>
            {(parsedCode && !authorized) || authorized || extraTags ? (
              <Space wrap spacing={6}>
                {parsedCode && !authorized && (
                  <Tag size="small" color="blue" type="light">
                    已识别授权码：{parsedCode.slice(0, 14)}…（点击右侧换取 Token）
                  </Tag>
                )}
                {authorized && (
                  <Tag size="small" color="green" type="light" prefixIcon={<IconTickCircle />}>
                    {authorizedLabel}
                    {expiry ? ` · 有效期至 ${expiry}` : ''}
                  </Tag>
                )}
                {extraTags}
              </Space>
            ) : null}
          </AuthField>
        </>
      )}
    </AuthSection>
  );
}
